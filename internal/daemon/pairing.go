package daemon

import (
	"context"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type discoveryApproval struct{}

func (s *Server) pairingContext(ctx context.Context, p principal, source, base string) context.Context {
	a := access.PairingAuthority{Owner: p.id, MCP: source == "mcp", Browser: source == "web", ReviewURL: base + "/#pair"}
	if a.MCP {
		a.Owner = "mcp/" + p.id
	}
	if id, ok := strings.CutPrefix(p.id, "agent/"); ok {
		store := s.agents
		a.Commit = func(f func() error) error { return store.WhileAdmin(id, f) }
	} else {
		var auth config.Auth
		expected := ""
		if p.id == "local-admin" && s.scope(p) == access.Admin && config.ReadPrivate(s.root, "daemon.json", &auth) == nil {
			expected = fingerprint(auth.Admin)
		}
		a.Commit = func(f func() error) error {
			var current config.Auth
			if expected == "" || config.ReadPrivate(s.root, "daemon.json", &current) != nil || !sameToken(fingerprint(current.Admin), expected) {
				return forbidden()
			}
			return f()
		}
		if owner, approved := ctx.Value(discoveryApproval{}).(bool); approved && a.Browser && expected != "" {
			commit := a.Commit
			a.Discovery = func(f func() error) error {
				return commit(func() error { return config.WithCurrentOwner(s.root, owner, f) })
			}
		}
	}
	return access.WithPairingAuthority(ctx, a)
}
