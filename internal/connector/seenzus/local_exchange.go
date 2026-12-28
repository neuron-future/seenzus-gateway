package seenzus

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// SZL2 uses a fresh, authenticated request header for each exchange. There
// must never be two replies encrypted with the same (key, response IV).
func (s *localServer) frame(ctx context.Context, line string) string {
	if len(line) > 8192 || strings.ContainsAny(line, "\r\n") {
		return ""
	}
	parts := strings.SplitN(line, " ", 4)
	if len(parts) != 4 || parts[0] != "SZL2" || localHex(parts[1], 16) == nil {
		return ""
	}
	iv := localHex(parts[2], 12)
	if iv == nil || iv[0]&128 != 0 {
		return ""
	}
	s.mu.Lock()
	g := s.grants[parts[1]]
	live := s.leaseLiveLocked(g, time.Now())
	s.mu.Unlock()
	if !live || !s.active() {
		return ""
	}
	aad := []byte(line[:len(line)-len(parts[3])-1])
	sealed, err := base64.StdEncoding.Strict().DecodeString(parts[3])
	if err != nil {
		return ""
	}
	plain, err := g.aead.Open(nil, iv, sealed, aad)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	if g.used[parts[2]] || len(g.used) >= 2048 || s.grants[parts[1]] != g {
		s.mu.Unlock()
		return ""
	}
	g.used[strings.Clone(parts[2])] = true
	s.mu.Unlock()
	run, cancel := context.WithDeadline(ctx, g.deadline)
	defer cancel()
	result := s.request(run, g, plain)
	if !s.leaseLive(g) || result == nil || run.Err() != nil || !s.active() {
		return ""
	}
	raw, err := json.Marshal(result)
	if err != nil || base64.StdEncoding.EncodedLen(len(raw)+g.aead.Overhead()) >= 262144 {
		return ""
	}
	iv[0] |= 128
	return base64.StdEncoding.EncodeToString(g.aead.Seal(nil, iv, raw, aad))
}

func (s *localServer) request(ctx context.Context, g *localLease, plain []byte) object {
	fields, ok := claimFields(plain, "action", "challenge", "operationId", "deviceId", "controlKey", "service")
	var req map[string]string
	if !ok || !utf8.Valid(plain) || json.Unmarshal(plain, &req) != nil || !s.active() ||
		!s.leaseLive(g) || ctx.Err() != nil {
		return nil
	}
	if req["action"] == "hello" && len(fields) == 1 {
		var nonce [16]byte
		rand.Read(nonce[:])
		challenge := hex.EncodeToString(nonce[:])
		now := time.Now()
		s.mu.Lock()
		defer s.mu.Unlock()
		for id, expiry := range g.challenges {
			if !now.Before(expiry) {
				delete(g.challenges, id)
			}
		}
		if len(g.challenges) >= 64 {
			return nil
		}
		g.challenges[challenge] = now.Add(5 * time.Second)
		return object{"bridgeId": s.binding.BridgeID, "sourceId": s.binding.SourceID, "challenge": challenge}
	}
	challenge := req["challenge"]
	s.mu.Lock()
	expiry := g.challenges[challenge]
	delete(g.challenges, challenge)
	s.mu.Unlock()
	if !time.Now().Before(expiry) {
		return nil
	}
	switch req["action"] {
	case "info":
		if len(fields) != 2 {
			return nil
		}
		info, err := s.connector.localInfo(ctx)
		if err != nil || info["groups"] == nil {
			return nil
		}
		result := object{"groups": info["groups"]}
		if v := info["companions"]; v != nil {
			result["companions"] = v
		}
		return result
	case "control":
		if len(fields) != 6 || localHex(req["operationId"], 16) == nil {
			return nil
		}
		action := localAction{req["deviceId"], req["controlKey"], req["service"]}
		return s.control(ctx, g, action, req["operationId"])
	}
	return nil
}

func (s *localServer) available(id string) bool {
	snapshot, _ := s.connector.pool.View()
	if snapshot.Ready {
		for _, d := range snapshot.Devices {
			for _, e := range d.Entities {
				if e.ID == id {
					return e.Available
				}
			}
		}
	}
	return false
}

func (s *localServer) control(ctx context.Context, g *localLease, a localAction, id string) object {
	target, ok := g.targets[a]
	if !ok {
		return object{"outcome": "rejected"}
	}
	s.mu.Lock()
	if _, duplicate := s.operations[id]; duplicate || len(s.operations) >= 16384 || len(s.receipts) >= 1024 || !s.active() {
		s.mu.Unlock()
		return nil
	}
	s.operations[id] = time.Now().Add(24 * time.Hour)
	s.receipts[id] = &localDelivery{}
	s.mu.Unlock()

	outcome := "rejected"
	manualRequired := target.manualRequired
	ready := target.execute != nil && s.available(target.entity)
	now := time.Now()
	if !s.leaseLive(g) || ctx.Err() != nil || !s.active() {
		s.abandon(id)
		return nil
	}
	occurredAt := g.operationTime(now)
	if ready {
		state := "on"
		if strings.HasSuffix(a.service, ".turn_off") {
			state = "off"
		}
		attempt := &localAttempt{entity: target.entity, state: state, until: time.Now().Add(5 * time.Second), done: make(chan struct{})}
		s.mu.Lock()
		if !s.leaseLiveLocked(g, time.Now()) || ctx.Err() != nil || !s.active() {
			s.mu.Unlock()
			s.abandon(id)
			return nil
		}
		s.commands[id] = attempt
		s.mu.Unlock()
		if s.binding.Cloud != nil {
			ctx = engine.WithServiceGuard(ctx, func() bool {
				return s.leaseLive(g) && s.active()
			})
		}
		result, err := target.execute(ctx)
		// Only the POST response can attribute an event. A later GET can
		// confirm current state but may already reflect a physical switch.
		rows, _ := obj(result)["service_changes"].([]object)
		s.mu.Lock()
		for _, row := range rows {
			if row["entity_id"] == target.entity && row["state"] == state {
				attempt.updated = str(row["last_updated"])
			}
		}
		if attempt.updated == "" {
			delete(s.commands, id)
		}
		close(attempt.done)
		s.mu.Unlock()
		switch {
		case manualRefusal(err):
			manualRequired = true
		case err == nil && obj(result)["confirmed"] == true:
			outcome = "confirmed"
		case err == nil || obj(result)["accepted"] == true:
			outcome = "accepted"
		case obj(result)["rejected"] == true:
			outcome = "rejected"
		default:
			// The engine might have written before losing its reply. Never retry.
			s.abandon(id)
			return nil
		}
	}
	s.record(localReceipt{target.ticket, id, occurredAt, outcome})
	if manualRequired {
		return object{"outcome": outcome, "error": pool.ManualCode, "message": pool.ManualMessage}
	}
	return object{"outcome": outcome}
}
