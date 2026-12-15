package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
)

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
	if ReadPrivate(root, "flows.json", &flows) == nil {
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
