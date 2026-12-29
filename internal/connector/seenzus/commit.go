package seenzus

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Only serialized as part of the private binding. The MQTT worker cannot start
// until this record has been removed by an acknowledged, durable commit.
type pendingCommit struct {
	Owner                 string `json:",omitempty"`
	API, Token, RequestID string
	Expires               time.Time
}

func commitBody(b Binding) object {
	return object{"sessionId": b.SessionID, "commitToken": b.Pending.Token}
}
func cancelDeferred(api, id, token string) {
	if token == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = pairingRequest(ctx, api, "POST", "callback/cancel", object{"sessionId": id, "commitToken": token})
}

func (p *directPair) exchanged(payload object) (Binding, error) {
	if payload["sessionId"] != p.cloud.ID {
		return Binding{}, invalid()
	}
	m := obj(payload["mqtt"])
	if _, ok := brokerPorts[str(m["scheme"])]; !ok || m["port"] == nil || str(m["username"]) == "" || str(m["password"]) == "" || len(str(m["username"])) > 512 || len(str(m["password"])) > 4096 ||
		!segment.MatchString(first(str(m["bridgeId"]), str(payload["bridgeId"]))) ||
		payload["bridgeId"] != nil && m["bridgeId"] != nil && m["bridgeId"] != payload["bridgeId"] {
		return Binding{}, invalid()
	}
	for _, k := range []string{"path", "topicRoot", "bridgeId"} {
		if v, ok := m[k]; ok {
			if _, ok := v.(string); !ok {
				return Binding{}, invalid()
			}
		}
	}
	b, e := bindingFromPair(payload, p.cloud.ID)
	if e != nil || !secureCredentials(b) {
		return Binding{}, invalid()
	}
	b.Environment = p.environment
	if p.device != nil && (payload["ok"] != true || payload["commit"] == nil) {
		return Binding{}, invalid()
	}
	if _, ok := payload["commit"]; ok {
		commit := obj(payload["commit"])
		expiry, err := time.Parse(time.RFC3339Nano, str(commit["expiresAt"]))
		token := str(commit["token"])
		if err != nil || !expiry.After(time.Now()) || len(token) < 32 || len(token) > 256 {
			return Binding{}, invalid()
		}
		b.PairOwner = p.issuer.Owner
		b.Pending = &pendingCommit{Owner: b.PairOwner, API: p.cloud.API, Token: token, Expires: expiry, RequestID: p.requestID}
	}
	if p.cloud.UnbindV1 {
		if !p.cloud.V2 || b.Pending == nil || payload["ok"] != true {
			return Binding{}, invalid()
		}
		b.Cloud = &cloudBinding{API: p.cloud.API, ID: str(payload["bindingId"]), Proof: str(payload["bindingProof"])}
		if !b.Cloud.valid(b) || b.Cloud.Proof == b.Pending.Token || b.Cloud.Proof == b.Password {
			return Binding{}, invalid()
		}
	}
	if err := p.acceptRemoval(payload, &b); err != nil {
		return Binding{}, err
	}
	return b, nil
}

// Called and returned with life held. Consume before dropping the mutex, and
// recheck the invitation and its administrator at the local transaction boundary.
func (c *Connector) consume(p *directPair, q url.Values) (any, string, error) {
	if p.device != nil || !p.matches(q) {
		return nil, "", invalid()
	}
	return c.exchangePair(p, q.Get("code"), q.Has("error"))
}

func (c *Connector) exchangePair(p *directPair, code string, denied bool) (any, string, error) {
	if c.pairing != p || p.consumed || c.parent == nil || c.parent.Err() != nil {
		return nil, "", invalid()
	}
	p.consumed = true
	if p.listener != nil && p.rid == "" {
		p.listener.Close()
		p.listener = nil
	}
	if p.cancel != nil {
		p.cancel()
	}
	if denied || !time.Now().Before(p.expires) || guarded(p.issuer, func() error { return nil }) != nil {
		c.lastFailure = "pairing_denied"
		c.clearPair()
		return nil, "", invalid()
	}
	parent := c.parent

	body := object{
		"sessionId": p.cloud.ID, "state": p.cloud.State, "code": code, "commitMode": "deferred",
	}
	if p.removalVerifier != "" {
		body["catalogRemovalVersion"], body["catalogRemovalVerifier"] = 1, p.removalVerifier
		if p.device != nil {
			body["deviceSecret"] = p.device.secret
		}
	}
	c.life.Unlock()
	payload, err := pairingRequest(parent, p.cloud.API, "POST", "callback/exchange", body)
	token := str(obj(payload["commit"])["token"])
	var next Binding
	if err == nil {
		next, err = p.exchanged(payload)
	}
	c.life.Lock()
	var result any
	if err == nil {
		result, err = c.finishDirect(p, next)
	}
	if err != nil {
		if c.pairing == p {
			c.lastFailure = "pairing_failed"
			c.clearPair()
		}
		c.life.Unlock()
		cancelDeferred(p.cloud.API, p.cloud.ID, token)
		c.life.Lock()
		return nil, "", config.NewError(4, "pairing_failed", "Could not complete pairing. Start a new invitation.")
	}
	link := str(payload["appReturnUrl"])
	if next.Pending != nil {
		if next.Pending.RequestID != "" {
			c.browserCommitID, c.browserWindow = next.SessionID, p.issuer.Window
		}
		var final string
		result, final, err = c.resumeCommitGuarded(parent, next, p.removalVerifier)
		if final != "" {
			link = final
		}
		if err != nil || obj(result)["pending_commit"] == true {
			return result, "", err
		}
	}
	secrets := []string{p.cloud.State, code, token, next.Username, next.Password, p.removalVerifier, next.CatalogRemoval.Proof}
	if p.device != nil {
		secrets = append(secrets, p.device.secret)
	}
	if next.Cloud != nil {
		secrets = append(secrets, next.Cloud.Proof, next.Cloud.ID)
	}
	return result, safeReturn(p.cloud.API, link, secrets...), nil
}

// Older preparations stored the issuer only on the binding. Never treat an
// unknown or conflicting identity as a local administrator.
func (c *Connector) pairAgent(b Binding) (string, error) {
	owner := b.PairOwner
	if b.Pending.Owner == "" || b.Pending.Owner == owner {
		principal, _ := strings.CutPrefix(owner, "mcp/")
		if principal == "local-admin" {
			return "", nil
		}
		if id, ok := strings.CutPrefix(principal, "agent/"); ok && id != "" && c.agents != nil {
			return id, nil
		}
	}
	return "", config.NewError(3, "pairing_issuer_invalid", "The pairing administrator credential is no longer valid.")
}

func (c *Connector) whilePairAdmin(b Binding, f func() error) error {
	id, err := c.pairAgent(b)
	if err != nil {
		return err
	}
	if id == "" {
		return f()
	}
	return c.agents.WhileAdmin(id, f)
}

func (c *Connector) ownerContext(parent context.Context, b Binding) (context.Context, context.CancelFunc, error) {
	id, err := c.pairAgent(b)
	if err != nil {
		return nil, nil, err
	}
	if id == "" {
		return parent, func() {}, nil
	}
	return c.agents.AdminContext(parent, id)
}

// A stalled network call must not block status, wait, shutdown or cancellation.
func (c *Connector) attemptCommit(ctx context.Context, b Binding, deadline time.Time) (object, bool) {
	p := b.Pending
	ctx, cancel := context.WithDeadline(ctx, minTime(deadline, time.Now().Add(8*time.Second)))
	defer cancel()
	// Keep cancellation registered across both the HTTP calls and backoff.
	reqCtx, cleanup, err := c.ownerContext(ctx, b)
	if err != nil {
		return nil, false
	}
	defer cleanup()
	for i := 0; i < 3 && reqCtx.Err() == nil; i++ {
		// Registration checked the first attempt. Re-read durable permissions on retries.
		if i > 0 && c.whilePairAdmin(b, func() error { return nil }) != nil {
			break
		}
		if c.beforeCommit != nil {
			c.beforeCommit()
		}
		out, err := pairingRequest(reqCtx, p.API, "POST", "callback/commit", commitBody(b))
		if reqCtx.Err() != nil {
			return nil, false
		}
		if err == nil {
			if out["sessionId"] == b.SessionID && out["state"] == "committed" && out["ok"] == true &&
				(b.Cloud == nil || out["bindingId"] == b.Cloud.ID && str(out["sourceId"]) != "") {
				return out, false
			}
			break
		}
		var failure *pairingFailure
		if errors.As(err, &failure) {
			if failure.status == 410 && failure.reason == "pairing_commit_rejected" {
				return nil, true
			}
			if !failure.retry || failure.status != 409 && failure.status != 503 {
				break
			}
		}
		if i < 2 {
			select {
			case <-reqCtx.Done():
				return nil, false
			case <-time.After(time.Duration(i+1) * 150 * time.Millisecond):
			}
		}
	}
	return nil, false
}
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// life is held on entry and exit. Re-read the private record before applying
// any remote answer so a late response cannot overwrite restored state.
func (c *Connector) resumeCommit(ctx context.Context, b Binding) (any, string, error) {
	return c.resumeCommitGuarded(ctx, b, "")
}

func (c *Connector) resumeCommitGuarded(ctx context.Context, b Binding, verifier string) (any, string, error) {
	if c.syncBindingRecord() != nil {
		return nil, "", unavailable()
	}
	p := b.Pending
	c.committing = true
	// The browser grants authority only for the lifetime of its claimed window.
	// A restart loses that authority. Ordinary relay invitations have no RequestID
	// and retain their durable restart semantics.
	window := c.browserWindow
	browser := p.RequestID != ""
	active := func() bool {
		return !browser || (window != nil && c.browserCommitID == b.SessionID && window.Err() == nil)
	}
	var reply object
	var rejected bool
	if active() {
		attempt := ctx
		if browser {
			// Revoking the window must synchronously cancel a commit about to be sent.
			var cancel context.CancelFunc
			attempt, cancel = context.WithCancel(window)
			defer cancel()
			stop := context.AfterFunc(ctx, cancel)
			defer stop()
			if ctx.Err() != nil {
				cancel()
			}
		}
		c.life.Unlock()
		reply, rejected = c.attemptCommit(attempt, b, p.Expires)
		// A lost commit response is ambiguous even after the commit token
		// expires. Only query the already-prepared generation. Never exchange
		// the one-use code again, or derive a fresh identity on recovery.
		var verified bindingAnswer
		if reply == nil && !rejected && b.Cloud != nil && attempt.Err() == nil {
			verified = b.Cloud.status(attempt)
			if verified.active(*b.Cloud) {
				if first(str(verified.body["sourceId"]), b.SourceID) != "" {
					reply = verified.body
				} else if !time.Now().Before(p.Expires) {
					// The active response may omit sourceId. Once activation is
					// proven, replay only the original committed session to read
					// its result, even if the preparation window has closed.
					reply, _ = c.attemptCommit(attempt, b, time.Now().Add(8*time.Second))
				}
			} else if verified.code == 401 && !time.Now().Before(p.Expires) {
				// Prepared generations cannot authenticate binding-status.
				// Only the original session ledger can distinguish an expired
				// preparation from a committed request whose reply was lost.
				reply, rejected = c.attemptCommit(attempt, b, time.Now().Add(8*time.Second))
			}
		}
		c.life.Lock()
		if b.Cloud != nil && reply == nil && active() && c.parent != nil && c.parent.Err() == nil && ctx.Err() == nil {
			if ack, ok := verified.terminal(*b.Cloud); ok {
				c.committing = false
				current, err := c.load()
				if err != nil || current.Pending == nil || *current.Pending != *p || current.SessionID != b.SessionID || !sameCloud(current.Cloud, b.Cloud) {
					return nil, "", unavailable()
				}
				current.Pending = nil
				if c.stageReceipt(current, ack) != nil {
					return nil, "", unavailable()
				}
				if _, err = c.clearCloud(ctx, current); err != nil {
					return nil, "", err
				}
				return nil, "", changedBinding()
			}
		}
	}
	c.committing = false
	if c.parent == nil || c.parent.Err() != nil || ctx.Err() != nil {
		return nil, "", unavailable()
	}
	current, e := c.load()
	if e != nil || current.Pending == nil || *current.Pending != *p || current.SessionID != b.SessionID || current.PairOwner != b.PairOwner || !sameCloud(current.Cloud, b.Cloud) || current.CatalogRemoval != b.CatalogRemoval {
		return nil, "", unavailable()
	}
	// As in finishDirect, take life before the token-store lock. The final
	// check, durable activation and worker launch are ordered against Revoke.
	var out any
	authorized := false
	e = c.whilePairAdmin(current, func() error {
		if !active() {
			return invalid()
		}
		authorized = true
		if reply == nil {
			return nil
		}
		source := first(str(reply["sourceId"]), current.SourceID)
		if proof := current.CatalogRemoval.Proof; proof != "" && (strings.Contains(source, proof) || verifier != "" && strings.Contains(source, verifier)) {
			return invalid()
		}
		current.Pending = nil
		current.SourceID = source
		var err error
		out, err = c.storeBinding(b, current)
		return err
	})
	// An ambiguous v1 ledger result must not invalidate a still-live
	// administrator window just because the preparation lease expired.
	if browser && (!authorized || rejected || reply != nil && e == nil || b.Cloud == nil && !time.Now().Before(p.Expires)) {
		c.browserCommitID, c.browserWindow = "", nil
	}
	if !authorized {
		// Drop the complete candidate in one private write. A failed write leaves
		// an inert pending record for the next recovery pass.
		if c.writeBinding(Binding{}) == nil {
			c.lastOwner, c.lastFailure = "", ""
			c.notify()
			if c.synchronizeIndex(Binding{}) != nil {
				e = unavailable()
			}
		} else {
			e = unavailable()
		}
		c.life.Unlock()
		cancelDeferred(p.API, b.SessionID, p.Token)
		c.life.Lock()
		return nil, "", e
	}
	if e != nil {
		return nil, "", e
	}
	if rejected || reply == nil && !time.Now().Before(p.Expires) && b.Cloud == nil {
		c.stop()
		if c.writeBinding(Binding{}) != nil {
			return nil, "", unavailable()
		}
		c.lastFailure = "pairing_commit_rejected"
		c.notify()
		if c.synchronizeIndex(Binding{}) != nil {
			return nil, "", unavailable()
		}
		return nil, "", config.NewError(4, c.lastFailure, "seenzus did not confirm the binding. Pair again.")
	}
	if reply == nil {
		out := c.status(current)
		out["mode"], out["status"], out["expires_at"] = "relay", "waiting", p.Expires
		return out, "", nil
	}
	obj(out)["mode"], obj(out)["status"] = "relay", "bound"
	return out, str(reply["appReturnUrl"]), nil
}
