package flow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// A daemon reset replaces the engine client, but not its private registry.
// Never hold this lock over an engine call or acquire FlowMu inside it.
var registryLocks sync.Map // canonical data root -> *sync.Mutex

func registryLock(root string) *sync.Mutex {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if runtime.GOOS == "windows" {
		root = strings.ToLower(root)
	}
	mu, _ := registryLocks.LoadOrStore(filepath.Clean(root), new(sync.Mutex))
	return mu.(*sync.Mutex)
}

// registry returns a private snapshot. An edit runs against the latest disk
// state and returns true only when that state needs to be written back.
func registry(root string, edit func(sessions) (bool, error)) (sessions, error) {
	mu := registryLock(root)
	mu.Lock()
	defer mu.Unlock()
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
