package flow

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type remoteCreateKey struct{}

// WithRemoteCreate enables late receipt cleanup for the initial remote POST.
// Run calls detach synchronously if it transfers ownership to the reader.
func WithRemoteCreate(ctx context.Context, detach func()) context.Context {
	return context.WithValue(ctx, remoteCreateKey{}, detach)
}

// A cancelled POST can still have created a flow. Give just this request a
// short grace period to receive its ID, without holding the session, daemon
// or flow lock. The normal HTTP client timeout still bounds an active POST.
func remoteCreate(ctx context.Context, c *engine.Client, key, domain string, body map[string]any, retiring map[string]bool, detach func()) (any, error) {
	type reply struct {
		value any
		err   error
	}
	result := make(chan reply, 1)
	post, stop := context.WithCancel(context.Background())
	go func() {
		if err := ctx.Err(); err != nil {
			result <- reply{err: err}
			return
		}
		value, err := c.REST(post, "POST", path, body)
		result <- reply{value, err}
	}()
	select {
	case r := <-result:
		stop()
		return r.value, r.err
	case <-ctx.Done():
		detach()
		go func() {
			defer stop()
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
				return
			case r := <-result:
				id := str(obj(r.value), "flow_id")
				if r.err == nil && identifier.MatchString(id) && !retiring[id] {
					retireLateCreate(c, key, domain, id)
				}
			}
		}()
		return nil, ctx.Err()
	}
}

func retireLateCreate(c *engine.Client, key, domain, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if lockForCleanup(ctx, c) != nil {
		return
	}
	defer c.FlowMu.Unlock()
	// Other sessions may have progressed since Run released FlowMu. Never
	// use its old registry or claim an ID that another request already owns.
	state := sessions{}
	if err := config.ReadPrivate(c.Root, "flows.json", &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	if _, exists := state[key]; exists || state == nil {
		return
	}
	for _, other := range state {
		if other.FlowID == id {
			return
		}
	}
	state[key] = session{Domain: domain, FlowID: id}
	// Persist the exact request as abandoned before DELETE. A failed DELETE
	// stays pending for the existing retry and startup orphan sweep.
	err := abandonLocked(ctx, c, state, func(k string, _ session) bool { return k == key })
	if err != nil || !state[key].Abandoned || state[key].AbortPending {
		return
	}
	delete(state, key)
	_ = config.WritePrivate(c.Root, "flows.json", state)
}
