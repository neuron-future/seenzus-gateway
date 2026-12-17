package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
)

var flowRegistryLocks sync.Map // canonical data root -> *sync.Mutex

// LockFlowRegistry serializes local flows.json access across daemon resets.
// Release it before waiting for a client lock, network I/O or a retry.
func LockFlowRegistry(root string) (unlock func()) {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if runtime.GOOS == "windows" {
		root = strings.ToLower(root)
	}
	value, _ := flowRegistryLocks.LoadOrStore(filepath.Clean(root), new(sync.Mutex))
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

var temporaryPrompt = regexp.MustCompile(`(?i)^private/(seenzus-pairing-[0-9a-f]{64}|flow-(auth|form)-[a-z0-9_-]{1,128})\.json$`)

// TemporaryPrompt recognizes the per-flow and per-browser scratch files in
// the gateway's private directory. Durable account bindings and CLI flow
// ownership records have different names.
func TemporaryPrompt(relative string) bool { return temporaryPrompt.MatchString(relative) }

// DiscardPrompts runs under the daemon lock, before accepting requests for a
// new session manager. A resumed CLI flow regenerates its form or link from
// the engine. This removes stale sensitive values even after a hard stop.
func DiscardPrompts(root string) error {
	dir := filepath.Join(root, "private")
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("expected private directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	// A failed engine DELETE leaves its prompt under flow cleanup ownership.
	// Only an acknowledged retry should discard these two private files.
	var flows map[string]struct {
		FlowID       string `json:"flow_id"`
		AbortPending bool   `json:"abort_pending"`
	}
	pending := map[string]bool{}
	unlock := LockFlowRegistry(root)
	err = ReadPrivate(root, "flows.json", &flows)
	unlock()
	if err == nil {
		for _, s := range flows {
			if s.AbortPending {
				pending["flow-auth-"+s.FlowID+".json"] = true
				pending["flow-form-"+s.FlowID+".json"] = true
			}
		}
	}
	for _, entry := range entries {
		if !TemporaryPrompt("private/" + entry.Name()) {
			continue
		}
		if !entry.Type().IsRegular() {
			return errors.New("unexpected file type for temporary authorization prompt")
		}
		if pending[entry.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
