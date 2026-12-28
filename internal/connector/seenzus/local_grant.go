package seenzus

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type localAction struct{ device, control, service string }
type localTarget struct {
	manualRequired bool
	ticket         string
	entity         string
	execute        func(context.Context) (any, error)
}

type localLease struct {
	grantID             string
	fingerprint         string
	keyHash             [32]byte
	aead                cipher.AEAD
	issuedAt, expiresAt int64
	deadline            time.Time
	window              *leaseWindow
	targets             map[localAction]localTarget
	used                map[string]bool
	challenges          map[string]time.Time
}

func (s *localServer) leaseLiveLocked(g *localLease, now time.Time) bool {
	if g == nil || s.grants[g.grantID] != g {
		return false
	}
	if (s.binding.Cloud != nil && g.window == nil) || !g.live(now) {
		delete(s.grants, g.grantID)
		return false
	}
	return true
}

func (s *localServer) leaseLive(g *localLease) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leaseLiveLocked(g, time.Now())
}

func (g *localLease) live(now time.Time) bool {
	if g.window != nil {
		return g.window.live(now) && now.Before(g.deadline)
	}
	return now.Before(g.deadline) && now.UnixMilli() < g.expiresAt
}

// Anchor attribution to the server's lease clock. A wall-clock adjustment
// cannot backdate a write or move it outside the signed ticket window.
func (g *localLease) operationTime(now time.Time) int64 {
	return g.expiresAt - (g.deadline.Sub(now) + time.Millisecond - 1).Milliseconds()
}

func (s *localServer) prune(now time.Time) {
	for id, g := range s.grants {
		if !g.live(now) {
			delete(s.grants, id)
		}
	}
	for id, until := range s.operations {
		if !now.Before(until) {
			delete(s.operations, id)
			delete(s.receipts, id)
		}
	}
	for key, attempt := range s.commands {
		if !now.Before(attempt.until) {
			delete(s.commands, key)
		}
	}
}

func localHex(raw string, n int) []byte {
	if len(raw) != 2*n || strings.ToLower(raw) != raw {
		return nil
	}
	b, err := hex.DecodeString(raw)
	if err != nil {
		return nil
	}
	return b
}

func localID(raw string) bool {
	return len(raw) > 0 && len(raw) <= 256 && strings.TrimSpace(raw) == raw
}

func (a localAction) allowed(entity string) bool {
	domain, service, _ := strings.Cut(a.service, ".")
	return localID(a.device) && localID(a.control) && localID(entity) &&
		(domain == "light" || domain == "switch" || domain == "fan") &&
		(service == "turn_on" || service == "turn_off") &&
		pool.SingleControlTarget(domain, entity)
}

// The ticket is a receipt for seenzus. Check its scope before accepting a
// mapping. Only the issuer can check its signature, so trust here comes from the
// authenticated grant that carries it. The second result reports the mark for a
// person's own press. It lifts the limits for agents and grants nothing else.
func (g *localLease) ticketUser(b Binding, ticket, entity, service string) (string, bool) {
	payload, sig, ok := strings.Cut(ticket, ".")
	if !ok || len(ticket) > 4096 || len(sig) != 43 {
		return "", false
	}
	mac, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || len(mac) != 32 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	var claim struct {
		AccountID, UserID, SourceID, BridgeID, EntityID, Service string
		IssuedAt, ExpiresAt                                      int64
	}
	if err != nil || json.Unmarshal(raw, &claim) != nil ||
		claim.AccountID != b.WorldID || claim.SourceID != b.SourceID || claim.BridgeID != b.BridgeID ||
		claim.EntityID != entity || claim.Service != service || claim.IssuedAt != g.issuedAt ||
		claim.ExpiresAt != g.expiresAt || !localID(claim.UserID) {
		return "", false
	}
	// Struct decoding ignores case. The mark must match exactly.
	var fields object
	if json.Unmarshal(raw, &fields) != nil {
		return "", false
	}
	return claim.UserID, officialIssuer(b) && jsontext.Value(raw).IsValid() && directMark(fields,
		"accountId", "userId", "sourceId", "bridgeId", "entityId", "service", "issuedAt", "expiresAt")
}

func (s *localServer) parseGrant(ctx context.Context, body object) *localLease {
	b := s.binding
	key := localHex(str(body["key"]), 32)
	issued, _ := body["issuedAt"].(float64)
	ttl, _ := body["ttlMs"].(float64)
	targets, ok := body["targets"].([]any)
	now := time.Now()
	if len(body) != 7 || body["sourceId"] != b.SourceID || body["bridgeId"] != b.BridgeID ||
		localHex(str(body["grantId"]), 16) == nil || key == nil || !ok || len(targets) > 1024 ||
		ttl < 1 || ttl > 120000 || float64(int64(ttl)) != ttl || float64(int64(issued)) != issued ||
		issued <= 0 || issued > 1<<53-120000 || b.Cloud == nil && (issued > float64(now.UnixMilli()+5000) || issued < float64(now.UnixMilli()-5000) ||
		issued+ttl <= float64(now.UnixMilli())) {
		return nil
	}
	// Wall time bounds a delayed delivery. The monotonic deadline also caps
	// lifetime if the local clock moves back during an outage.
	remaining := min(int64(ttl), int64(issued+ttl)-now.UnixMilli())
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil
	}
	grant := &localLease{grantID: str(body["grantId"]), fingerprint: digest(body), keyHash: sha256.Sum256(key), aead: aead,
		issuedAt: int64(issued), expiresAt: int64(issued + ttl), deadline: now.Add(time.Duration(remaining) * time.Millisecond),
		targets: make(map[localAction]localTarget), used: make(map[string]bool), challenges: make(map[string]time.Time)}
	user := ""
	for _, raw := range targets {
		if ctx.Err() != nil {
			return nil
		}
		t := obj(raw)
		a := localAction{str(t["deviceId"]), str(t["controlKey"]), str(t["service"])}
		entity, ticket := str(t["entityId"]), str(t["ticket"])
		if len(t) != 5 || !a.allowed(entity) {
			return nil
		}
		owner, person := grant.ticketUser(b, ticket, entity, a.service)
		if owner == "" || user != "" && owner != user {
			return nil
		}
		user = owner
		if _, dup := grant.targets[a]; dup {
			return nil
		}
		// Freeze the entity registry identity at grant issuance. PrepareControl
		// rechecks it against live engine registries at execution time.
		domain, service, _ := strings.Cut(a.service, ".")
		// A multi-control lease can still grant ordinary switches, but a
		// personal press requires a dedicated, single-target ticket and lease.
		execute, err := s.connector.pool.PrepareControl(domain, service, object{"entity_id": entity}, person && len(targets) == 1)
		if err != nil {
			execute = nil
		}
		grant.targets[a] = localTarget{ticket: ticket, entity: entity, execute: execute, manualRequired: manualRefusal(err)}
	}
	return grant
}

func (c *Connector) acceptGrant(ctx context.Context, b Binding, cmd command) response {
	s := c.local.Load()
	if s == nil || !c.trustedGateway(b) || s.binding != b || !s.active() || ctx.Err() != nil {
		return denied(403, "LAN unavailable")
	}
	body := cmd.Body
	if b.Cloud != nil {
		// Decode only the bytes covered by the HTTPS verification.
		body = nil
		if json.Unmarshal(cmd.RawBody, &body) != nil {
			return denied(400, "Invalid LAN grant")
		}
	}
	g := s.parseGrant(ctx, body)
	if g == nil {
		return denied(400, "Invalid LAN grant")
	}
	id := str(body["grantId"])
	if b.Cloud != nil && !g.verify(ctx, *b.Cloud, cmd.RawBody) {
		return denied(403, "LAN grant verification unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.address == "" || !s.active() || ctx.Err() != nil || !g.live(now) {
		return denied(403, "LAN unavailable")
	}
	s.prune(now)
	ok := response{outcome: outcome{Status: 200, Data: object{"grantId": id}}}
	if prior := s.grants[id]; prior != nil {
		if prior.fingerprint == g.fingerprint {
			return ok
		}
		return denied(409, "LAN grant conflict")
	}
	if len(s.grants) >= 32 {
		return denied(429, "LAN busy")
	}
	for _, prior := range s.grants {
		if prior.keyHash == g.keyHash {
			return denied(409, "LAN grant conflict")
		}
	}
	s.grants[id] = g
	return ok
}
