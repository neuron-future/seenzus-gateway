package daemon

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

// Retain the original manager pointer across reset. Connector shutdown can
// join MQTT workers while holding gate, so callbacks must never wait for it.
type remoteGateway struct {
	server  *Server
	manager *authsession.Manager
}

func (g remoteGateway) Changes() <-chan struct{} { return g.manager.Changes() }
func (g remoteGateway) Auth(ctx, binding context.Context, action, owner string, body map[string]any) (map[string]any, error) {
	// Starting only queues work. Cancellation must reach an in-flight call
	// even while it holds gate. Reset unpublishes the manager before Close.
	if action == "start" || action == "cancel" {
		if g.manager != g.server.waiter.Load() || g.server.readOnly {
			return nil, invalidArgs()
		}
	} else if action != "status" {
		if !g.server.gate.TryLock() {
			return nil, invalidArgs()
		}
		defer g.server.gate.Unlock()
		if g.manager != g.server.sessions || g.server.readOnly {
			return nil, invalidArgs()
		}
	}
	return g.manager.RemoteAuth(ctx, binding, action, owner, body)
}

var gatewayEntry = regexp.MustCompile("^[a-zA-Z0-9_.:-]{1,160}$")

func gatewayTitle(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(utf16.Encode([]rune(value))) > 120 || strings.ContainsAny(value, "\r\n\x00") {
		return fallback
	}
	return value
}
func (g remoteGateway) Info(ctx context.Context) (map[string]any, error) {
	s := g.server
	if !s.gate.TryRLock() {
		return nil, invalidArgs()
	}
	defer s.gate.RUnlock()
	if s.sessions != g.manager || ctx.Err() != nil || s.readOnly {
		return nil, invalidArgs()
	}
	v, err := s.gateway(ctx, "integrations")
	if err != nil {
		return nil, err
	}
	summary := v.(map[string]any)
	if summary["integrations_available"] != true {
		return nil, invalidArgs()
	}
	rows, _ := summary["integrations"].([]map[string]any)
	groups := []map[string]string{}
	for _, row := range rows {
		id := control.Str(row, "entry_id")
		name := gatewayTitle(control.Str(row, "title"), control.Str(row, "domain"))
		if gatewayEntry.MatchString(id) && name != "" {
			groups = append(groups, map[string]string{"id": id, "name": name})
			if len(groups) == 256 {
				break
			}
		}
	}
	services, err := s.gateway(ctx, "services")
	if err != nil {
		return nil, err
	}
	companions := []string{}
	running, _ := services.(map[string]any)["services"].([]map[string]any)
	for _, row := range running {
		if row["running"] == true {
			companions = append(companions, control.Str(row, "name"))
		}
	}
	return map[string]any{"groups": groups, "companions": companions}, nil
}

func (g remoteGateway) Search(ctx context.Context, query string) (map[string]any, error) {
	s := g.server
	if !s.gate.TryRLock() {
		return nil, invalidArgs()
	}
	defer s.gate.RUnlock()
	if s.sessions != g.manager || ctx.Err() != nil || s.readOnly {
		return nil, invalidArgs()
	}
	args := map[string]any{"query": query, "limit": 40}
	raw, err := s.coreCall(ctx, "integration", "search", args)
	var fault *config.Fault
	if errors.As(err, &fault) && fault.Code == availability.Code {
		// The channel reports any error as an unreachable gateway.
		return map[string]any{"integrations": []map[string]string{}, "note": fault.Message}, nil
	}
	if err != nil {
		return nil, err
	}
	rows, ok := raw.([]catalog.Integration)
	if !ok {
		return nil, invalidArgs()
	}
	items := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		items = append(items, map[string]string{"name": gatewayTitle(row.Name, row.Domain), "domain": row.Domain})
	}
	result := map[string]any{"integrations": items}
	if note := s.searchNote("integration", "search", args, nil); note != "" {
		result["note"] = note
	}
	return result, nil
}
