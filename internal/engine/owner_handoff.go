package engine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// The single-use file is created inside the private engine mount. Keep it
// until the daemon's protected store is durable, including across restarts.
func (c *Client) importOwner(s *authState) error {
	path := filepath.Join(c.Root, "engine", ".seenzus-gateway-owner")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && (s.Password != "" || s.Token != "") {
		return nil
	}
	bad := config.NewError(4, "invalid_engine_owner", "Check the private engine ownership handoff.")
	if err != nil || !info.Mode().IsRegular() || info.Size() > 512 {
		return bad
	}
	b, err := os.ReadFile(path)
	var owner struct{ Username, Password string }
	if err != nil || json.Unmarshal(b, &owner) != nil || owner.Username != "seenzus-gateway" || len(owner.Password) != 43 {
		return bad
	}
	if s.Password != "" && (s.Username != owner.Username || s.Password != owner.Password) {
		return bad
	}
	if s.Password == "" {
		if s.Token != "" {
			return bad
		}
		s.Username, s.Password = owner.Username, owner.Password
		if err = config.WritePrivate(c.Root, "engine.json", s); err != nil {
			return err
		}
	}
	return os.Remove(path)
}
