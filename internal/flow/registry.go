package flow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func registry(root string, edit func(sessions) (bool, error)) (sessions, error) {
	return registryContext(context.Background(), root, edit)
}

// A Windows reader without delete sharing can temporarily block replacement
// with ERROR_ACCESS_DENIED (5) or ERROR_SHARING_VIOLATION (32). Never retry
// a failed read, permission setup, or a different file operation.
func registryBusy(root string, err error) bool {
	var rename *os.LinkError
	return runtime.GOOS == "windows" && errors.As(err, &rename) &&
		rename.Op == "rename" && rename.New == filepath.Join(root, "private", "flows.json") &&
		(errors.Is(rename, syscall.Errno(5)) || errors.Is(rename, syscall.Errno(32)))
}

// Each attempt gets a fresh snapshot. Edits must recheck ownership and
// produce their results from this attempt alone. Never replay an HTTP call.
func registryContext(ctx context.Context, root string, edit func(sessions) (bool, error)) (sessions, error) {
	for delay := 5 * time.Millisecond; ; delay *= 2 {
		state, err := registryOnce(root, edit)
		if err == nil || delay > 320*time.Millisecond || !registryBusy(root, err) {
			return state, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(err, ctx.Err())
		case <-time.After(delay):
		}
	}
}

func registryOnce(root string, edit func(sessions) (bool, error)) (sessions, error) {
	unlock := config.LockFlowRegistry(root)
	defer unlock()
	var state sessions
	if err := config.ReadPrivate(root, "flows.json", &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if state == nil {
		state = sessions{}
	}
	if edit != nil {
		changed, err := edit(state)
		if err != nil {
			return nil, err
		}
		if changed {
			return state, config.WritePrivate(root, "flows.json", state)
		}
	}
	return state, nil
}

// A step can span several network requests. Commit only its own change,
// provided that the request still owns the same record. Recheck any reauth
// transfer atomically with the claim against the latest set of owners.
func saveFlow(ctx context.Context, root string, before sessions, key string, next *session) error {
	// Receipt can win the race with cancellation. Finish the bounded local
	// commit so the ordinary Abort can still find its owner by request ID.
	_, err := registry(root, func(current sessions) (bool, error) {
		old, existed := before[key]
		live, exists := current[key]
		if exists != existed || !reflect.DeepEqual(old, live) {
			return false, config.NewError(3, "flow_expired", "The configuration request changed")
		}
		if next == nil {
			delete(current, key)
			return exists, nil
		}
		if strings.HasPrefix(key, "reauth/") && !next.Completed && !next.Abandoned {
			if err := claimReauth(ctx, current, key, next.EntryID, next.FlowID); err != nil {
				return false, err
			}
		}
		for other, s := range current {
			if other != key && s.FlowID == next.FlowID && s.AbortPending {
				return false, config.NewError(3, "flow_expired", "Previous authorization is no longer active")
			}
		}
		current[key] = *next
		return true, nil
	})
	if err == nil && next != nil {
		before[key] = *next
	}
	return err
}
