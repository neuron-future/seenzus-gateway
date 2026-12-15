// Package access maintains revocable MCP credentials outside the restorable
// snapshot so restoring an old archive cannot reverse a revocation.
package access

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const ReadOnly = "read_only"
const Admin = "admin"
const tokenFile = "agent-tokens.json"

type Token struct {
	ID      string     `json:"id"`
	Name    string     `json:"name"`
	Scope   string     `json:"scope"`
	Created time.Time  `json:"created_at"`
	Expires *time.Time `json:"expires_at,omitempty"`
}
type saved struct {
	Token
	Digest string `json:"digest"`
}
type Store struct {
	root   string
	mu     sync.Mutex
	active map[string]map[*adminLease]struct{}
}

func New(root string) *Store     { return &Store{root: filepath.Join(root, "runtime")} }
func digest(value string) string { v := sha256.Sum256([]byte(value)); return hex.EncodeToString(v[:]) }
func (s *Store) read() ([]saved, error) {
	var rows []saved
	err := config.ReadPrivate(s.root, tokenFile, &rows)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return rows, err
}
func (s *Store) List() ([]Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]Token, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Token)
	}
	return out, nil
}
func (s *Store) Issue(name, scope string, expiry *time.Time) (Token, string, error) {
	name = strings.TrimSpace(name)
	if scope == "" {
		scope = ReadOnly
	}
	if len(name) == 0 || len(name) > 96 || strings.IndexFunc(name, unicode.IsControl) >= 0 || scope != ReadOnly && scope != Admin || expiry != nil && !expiry.After(time.Now()) {
		return Token{}, "", config.NewError(2, "invalid_agent", "Supply a name, valid scope and a future optional expiration.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.read()
	if err != nil {
		return Token{}, "", err
	}
	if len(rows) >= 256 {
		return Token{}, "", config.NewError(2, "agent_limit", "Revoke unused tokens before issuing another.")
	}
	secret, err := config.Random()
	if err != nil {
		return Token{}, "", err
	}
	secret = "seenzus_gateway_agent_" + secret
	id, err := config.Random()
	if err != nil {
		return Token{}, "", err
	}
	token := Token{ID: id[:24], Name: name, Scope: scope, Created: time.Now().UTC(), Expires: expiry}
	if err = config.WritePrivate(s.root, tokenFile, append(rows, saved{token, digest(secret)})); err != nil {
		return Token{}, "", err
	}
	return token, secret, nil
}
func (s *Store) Revoke(id string) error {
	leases, err := s.revokeLocked(id)
	// Cancel every operation before waiting on any individual socket.
	for lease := range leases {
		lease.cancel()
	}
	for lease := range leases {
		lease.close()
	}
	return err
}

func (s *Store) revokeLocked(id string) (map[*adminLease]struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.read()
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		if row.ID == id {
			if err := config.WritePrivate(s.root, tokenFile, append(rows[:i], rows[i+1:]...)); err != nil {
				return nil, err
			}
			leases := s.active[id]
			delete(s.active, id)
			for lease := range leases {
				lease.revoked = true
			}
			return leases, nil
		}
	}
	return nil, config.NewError(2, "unknown_token", "No token has this ID.")
}
func (s *Store) Check(secret string) (Token, bool) {
	if len(secret) != len("seenzus_gateway_agent_")+64 || !strings.HasPrefix(secret, "seenzus_gateway_agent_") {
		return Token{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.read()
	if err != nil {
		return Token{}, false
	}
	h := digest(secret)
	for _, row := range rows {
		if subtle.ConstantTimeCompare([]byte(h), []byte(row.Digest)) == 1 && (row.Scope == Admin || row.Scope == ReadOnly) && (row.Expires == nil || row.Expires.After(time.Now())) {
			return row.Token, true
		}
	}
	return Token{}, false
}
