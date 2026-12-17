package flow

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Target identifies the durable owner even when a failed call saved a flow
// before returning its ID to the browser session.
type Target struct{ Action, Domain, EntryID, RequestID, FlowID string }

func Abort(ctx context.Context, c *engine.Client, t Target) error {
	if !identifier.MatchString(t.RequestID) || !domainID.MatchString(t.Domain) {
		return required("Invalid authorization owner")
	}
	key := "connect/" + t.Domain + "/" + t.RequestID
	if t.Action == "reauth" && identifier.MatchString(t.EntryID) {
		key = "reauth/" + t.EntryID + "/" + t.RequestID
	} else if t.Action != "connect" {
		return required("Invalid authorization action")
	}
	return abandon(ctx, c, key, t)
}

// CleanupOrphans runs once after onboarding, before the daemon admits new sessions.
func CleanupOrphans(ctx context.Context, c *engine.Client) error {
	return abandon(ctx, c, "", Target{})
}

func abandon(ctx context.Context, c *engine.Client, only string, t Target) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := lockForCleanup(ctx, c); err != nil {
		return err
	}
	defer c.FlowMu.Unlock()
	return abandonLocked(ctx, c, func(k string, s session) bool {
		return only == "" || (k == only && s.Domain == t.Domain && (t.FlowID == "" || s.FlowID == t.FlowID))
	})
}

func lockForCleanup(ctx context.Context, c *engine.Client) error {
	for !c.FlowMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return nil
}

// Only retry owners that were pending when this request started.
func retryPending(ctx context.Context, c *engine.Client, state sessions, domain string) map[string]bool {
	if !domainID.MatchString(domain) {
		return nil
	}
	var ids map[string]bool
	for _, s := range state {
		if s.AbortPending && !s.Completed && s.Domain == domain {
			if ids == nil {
				ids = make(map[string]bool)
			}
			ids[s.FlowID] = true
		}
	}
	if len(ids) == 0 {
		return nil
	}
	retry, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	_ = abandonLocked(retry, c, func(key string, s session) bool {
		return s.AbortPending && s.Domain == domain && state[key].FlowID == s.FlowID && state[key].AbortPending
	})
	return ids
}

// Called under this client's FlowMu. The root lock covers only the local
// transition to pending, never the HTTP requests or the batch deadline.
func abandonLocked(ctx context.Context, c *engine.Client, match func(string, session) bool) error {
	var keys []string
	state, err := registryContext(ctx, c.Root, func(state sessions) (bool, error) {
		keys = keys[:0]
		owners := map[string]int{}
		for _, s := range state {
			if !s.Abandoned || s.AbortPending {
				owners[s.FlowID]++
			}
		}
		// Retire the entire batch before any DELETE can exhaust the shared
		// deadline. Even unattempted requests must remain closed and retryable.
		changed := false
		for k, s := range state {
			if !match(k, s) || s.Completed || (s.Abandoned && !s.AbortPending) || reserved(k) || !identifier.MatchString(s.FlowID) || owners[s.FlowID] != 1 {
				continue
			}
			parts := strings.Split(k, "/")
			if len(parts) != 3 || !identifier.MatchString(parts[2]) {
				continue
			}
			switch parts[0] {
			case "connect":
				if !domainID.MatchString(s.Domain) || parts[1] != s.Domain {
					continue
				}
			case "reauth":
				if !identifier.MatchString(s.EntryID) || parts[1] != s.EntryID {
					continue
				}
			default:
				continue
			}
			keys = append(keys, k)
			if !s.Abandoned || !s.AbortPending {
				s.Abandoned = true
				s.AbortPending = true
				state[k] = s
				changed = true
			}
		}
		return changed, nil
	})
	if err != nil {
		return err
	}

	// Only acknowledged deletions leave the retry set. A crash before the
	// second write is safe because a repeat DELETE may return 404.
	// Serve untried requests first, including after a daemon restart.
	slices.SortFunc(keys, func(a, b string) int {
		if n := cmp.Compare(state[a].AbortAttempts, state[b].AbortAttempts); n != 0 {
			return n
		}
		return cmp.Compare(a, b)
	})
	var result error
	deadline, bounded := ctx.Deadline()
	for i, k := range keys {
		if err := ctx.Err(); err != nil {
			result = errors.Join(result, err)
			break
		}
		// Split the remaining time dynamically so fast responses give time
		// back to later requests. Keep a useful minimum for large batches.
		itemCtx := ctx
		var cancel context.CancelFunc
		if remaining := len(keys) - i; bounded && remaining > 1 {
			left := time.Until(deadline)
			if left <= 0 {
				result = errors.Join(result, context.DeadlineExceeded)
				break
			}
			share := min(left, max(250*time.Millisecond, left/time.Duration(remaining)))
			itemCtx, cancel = context.WithTimeout(ctx, share)
		}
		err := deletePending(itemCtx, c, k, state[k], false)
		if cancel != nil {
			cancel()
		}
		result = errors.Join(result, err)
	}
	return result
}

// DELETE is idempotent, but its result belongs only to the exact pending
// record. A different client may have completed cleanup or registered other
// requests while the engine was responding.
func deletePending(ctx context.Context, c *engine.Client, key string, pending session, forget bool) error {
	current, err := registry(c.Root, nil)
	if err != nil || !pending.Abandoned || !pending.AbortPending || !reflect.DeepEqual(current[key], pending) {
		return err
	}
	_, requestErr := c.REST(ctx, "DELETE", path+"/"+pending.FlowID, nil)
	if engine.StatusIs(requestErr, 404) {
		requestErr = nil
	}
	_, err = registryContext(ctx, c.Root, func(state sessions) (bool, error) {
		if !reflect.DeepEqual(state[key], pending) {
			return false, nil
		}
		next := pending
		if requestErr != nil {
			if next.AbortAttempts >= 1<<30 {
				return false, nil
			}
			next.AbortAttempts++
			state[key] = next
			return true, nil
		}
		if err := removePrompt(c, pending.FlowID); err != nil {
			return false, err
		}
		if forget {
			delete(state, key)
		} else {
			next.AbortPending = false
			next.AbortAttempts = 0
			state[key] = next
		}
		return true, nil
	})
	return errors.Join(requestErr, err)
}
