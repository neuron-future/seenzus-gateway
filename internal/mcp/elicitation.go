package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// URL-mode clients retry the original tool after the user finishes. Correlate
// that retry to the original handoff, even when it uses a new JSON-RPC ID.
type pendingOperation struct {
	session string
	owner   [32]byte
	expires time.Time
	busy    chan struct{}
}

var operations = struct {
	sync.Mutex
	entries map[[32]byte]*pendingOperation
}{entries: map[[32]byte]*pendingOperation{}}

func resumeElicitation(receipt string, owner [32]byte, call Call) Call {
	return func(ctx context.Context, g, a string, args Object) (any, error) {
		if g == "auth" && (a == "status" || a == "wait") {
			v, err := call(ctx, g, a, args)
			if err == nil {
				var result struct {
					Status string
					ID     string `json:"session_id"`
				}
				raw, _ := json.Marshal(v)
				if json.Unmarshal(raw, &result) == nil && result.ID != "" && result.ID == args["session_id"] && terminalAuthorization(result.Status) {
					operations.Lock()
					for k, p := range operations.entries {
						if p.busy == nil && p.owner == owner && p.session == result.ID {
							delete(operations.entries, k)
						}
					}
					operations.Unlock()
				}
			}
			return v, err
		}
		if g != "auth" || a != "start" && a != "submit" {
			return call(ctx, g, a, args)
		}
		payload, _ := json.Marshal(args)
		key := sha256.Sum256(append([]byte(receipt+"\x00"), payload...))
		var op *pendingOperation
		for {
			operations.Lock()
			for k, p := range operations.entries {
				if p.busy == nil && time.Now().After(p.expires) {
					delete(operations.entries, k)
				}
			}
			op = operations.entries[key]
			if op == nil {
				if len(operations.entries) >= 256 {
					operations.Unlock()
					return nil, config.NewError(4, "authorization_busy", "Retry after an authorization session finishes.")
				}
				op = &pendingOperation{owner: owner}
				operations.entries[key] = op
			}
			if op.busy == nil {
				op.busy = make(chan struct{})
				operations.Unlock()
				break
			}
			wait := op.busy
			operations.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-wait:
			}
		}
		var v any
		var err error
		if op.session == "" {
			v, err = call(ctx, g, a, args)
		} else {
			v, err = call(ctx, "auth", "status", Object{"session_id": op.session})
		}
		var handoff struct {
			Status  string    `json:"status"`
			Session string    `json:"session_id"`
			Expires time.Time `json:"expires_at"`
		}
		if err == nil {
			raw, _ := json.Marshal(v)
			_ = json.Unmarshal(raw, &handoff)
		}
		operations.Lock()
		if err == nil && handoff.Status == "action_required" && handoff.Session != "" {
			op.session = handoff.Session
			op.expires = handoff.Expires
			if op.expires.IsZero() {
				op.expires = time.Now().Add(10 * time.Minute)
			}
		} else if err == nil || op.session == "" {
			delete(operations.entries, key)
		}
		close(op.busy)
		op.busy = nil
		operations.Unlock()
		return v, err
	}
}
