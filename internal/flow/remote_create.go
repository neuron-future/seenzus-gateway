package flow

import (
	"context"
	"log/slog"
	"strings"
	"time"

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
func remoteCreate(ctx context.Context, c *engine.Client, key, domain string, body map[string]any, retiring map[string]bool, detach, release func()) (any, error) {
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
		release()
		return r.value, r.err
	case <-ctx.Done():
		detach()
		// The reader owns the removal fence through late flow retirement.
		// Cancellation requests a stop; only the result joins the actual POST.
		go func() {
			defer release()
			defer stop()
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			var r reply
			select {
			case <-timer.C:
				stop()
				r = <-result
			case r = <-result:
			}
			id := str(obj(r.value), "flow_id")
			if r.err == nil && identifier.MatchString(id) && !retiring[id] {
				retireLateCreate(c, key, domain, id)
			}
		}()
		return nil, ctx.Err()
	}
}

func retireLateCreate(c *engine.Client, key, domain, id string) {
	request, ok := strings.CutPrefix(key, "connect/"+domain+"/")
	if !ok || !identifier.MatchString(request) || !domainID.MatchString(domain) || !identifier.MatchString(id) || reserved(key) {
		return
	}
	// Record ownership immediately, even while a replacement POST owns
	// FlowMu. A failed or interrupted DELETE is now safe to retry.
	pending := session{Domain: domain, FlowID: id, Abandoned: true, AbortPending: true}
	registered := false
	_, err := registry(c.Root, func(state sessions) (bool, error) {
		registered = false
		if _, exists := state[key]; exists {
			return false, nil
		}
		for _, other := range state {
			if other.FlowID == id {
				return false, nil
			}
		}
		state[key] = pending
		registered = true
		return true, nil
	})
	if err != nil {
		// The original caller has already gone away. Report the failure
		// without disclosing private paths, flow IDs or response data.
		slog.Warn("Unable to persist cancelled configuration flow for cleanup")
		return
	}
	if !registered {
		return
	}
	// Prefer normal client ordering after persistence, but a stalled
	// replacement cannot prevent the exact DELETE from getting its own budget.
	wait, done := context.WithTimeout(context.Background(), 3*time.Second)
	if lockForCleanup(wait, c) == nil {
		defer c.FlowMu.Unlock()
	}
	done()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = deletePending(ctx, c, key, pending, true)
}
