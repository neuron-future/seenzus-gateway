package daemon

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
	"github.com/neuron-future/seenzus-gateway/internal/service"
)

type auditEvent struct {
	Time   time.Time `json:"time"`
	Client string    `json:"client"`
	Group  string    `json:"group"`
	Action string    `json:"action"`
	OK     bool      `json:"ok"`
}
type auditLog struct {
	mu     sync.Mutex
	events []auditEvent
}

func (a *auditLog) record(client, group, action string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.events) == 100 {
		copy(a.events, a.events[1:])
		a.events = a.events[:99]
	}
	a.events = append(a.events, auditEvent{time.Now().UTC(), client, group, action, err == nil})
}
func (a *auditLog) list() []auditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	result := make([]auditEvent, 0, len(a.events))
	for i := len(a.events) - 1; i >= 0; i-- {
		result = append(result, a.events[i])
	}
	return result
}

// Only a locally recorded entry ID can establish service ownership. Keep
// the association while disabled so the same entry can be enabled again.
func markManaged(entries []map[string]any, states engine.ServiceStates) {
	byID := map[string]string{}
	for name, state := range states {
		if state.EntryID != "" && (name == "mosquitto" || name == "matter-server") {
			byID[state.EntryID] = name
		}
	}
	for _, entry := range entries {
		delete(entry, "managed_by_service")
		name := byID[control.Str(entry, "entry_id")]
		for _, allowed := range service.ForIntegration(control.Str(entry, "domain")) {
			if name == allowed {
				entry["managed_by_service"] = name
			}
		}
	}
}

func (s *Server) gateway(ctx context.Context, section string) (any, error) {
	result := map[string]any{}
	all := section == "" || section == "all"
	if all {
		value, e := s.info(ctx)
		if e != nil {
			return nil, e
		}
		result = value.(map[string]any)
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		result["memory_bytes"] = mem.Sys - mem.HeapReleased
		result["memory_kind"] = "go_runtime"
	}
	if all || section == "update" {
		// Keep the periodic dashboard payload small. Configuration details,
		// image references and the staged hash remain in update status.
		status := s.updates.Status()
		summary := map[string]any{}
		for _, key := range []string{"engine_result", "engine_result_version", "current_engine_version", "latest_engine_version", "engine_apply_allowed", "engine_locked", "engine_update_available", "signing_key_configured", "manual_install_required", "current_version", "channel", "mode", "state", "latest_version", "notes_url", "notes_summary", "checked_at", "dismissed_version", "last_error", "upgrade_hint", "failed_version", "enabled"} {
			if v, ok := status[key]; ok {
				summary[key] = v
			}
		}
		result["update"] = summary
	}
	if section == "connectors" {
		v, e := s.connector.Do(ctx, "status", nil)
		if e != nil {
			return nil, e
		}
		result["connector"] = v
	}
	if section == "audit" || all {
		result["audit"] = s.audit.list()
	}
	if section == "services" || all {
		result["services"] = []map[string]any{}
		if engine.IsDocker(s.bootBackend) {
			v, e := service.Run(ctx, s.client, "list", nil)
			if e != nil {
				return nil, e
			}
			result["services"] = v
		}
	}
	if section == "integrations" || all {
		rows := []map[string]any{}
		var states engine.ServiceStates
		if engine.IsDocker(s.bootBackend) && !config.ExternalEngine(s.root) {
			var err error
			states, err = s.client.Services()
			if err != nil {
				return nil, err
			}
		}
		snap, _ := s.pool.View()
		if s.workers != nil {
			entries, e := flow.List(ctx, s.client)
			if e != nil {
				result["integrations_available"] = false
			} else {
				result["integrations_available"] = true
				if states != nil {
					markManaged(entries, states)
				}
				counts := map[string]int{}
				for _, d := range snap.Devices {
					for _, src := range d.Sources {
						counts[src.ID]++
					}
				}
				health, _ := s.pool.Do(ctx, "health", nil)
				values, _ := health.(map[string]any)
				alerts, _ := values["alerts"].([]pool.Alert)
				states := map[string]string{}
				for _, a := range alerts {
					states[a.ID] = a.State
				}
				for _, r := range entries {
					if !pool.AccountVisible(control.Str(r, "domain"), control.Str(r, "source")) {
						continue
					}
					id := control.Str(r, "entry_id")
					r["device_count"] = counts[id]
					if state := states[id]; state != "" {
						r["state"] = state
					}
					rows = append(rows, r)
				}
			}
		}
		result["integrations"] = rows
	}
	return result, nil
}
func (s *Server) coreCall(ctx context.Context, group, action string, args map[string]any) (any, error) {
	cmd, ok := control.Lookup(group, action)
	if !ok {
		return nil, invalidArgs()
	}
	if err := cmd.Validate(args); err != nil {
		return nil, err
	}
	return s.dispatch(ctx, cmd, args)
}

// Only direct pairing queries are reads. A legacy open with no active
// invitation creates one and returns its connection code.
func pairingRead(cmd control.Command, args map[string]any, result any) bool {
	if cmd.Group != "connector" || cmd.Action != "bind" || (args["mode"] != "lan" && args["mode"] != "relay") {
		return false
	}
	switch args["operation"] {
	case "inspect", "poll":
		return true
	case "open":
		view, ok := result.(map[string]any)
		return ok && view["connection_code"] == nil
	}
	return false
}

// Only a known, empty, healthy installation is eligible for the first question.
func setupState(result map[string]any, hasSession bool) string {
	engine, _ := result["engine"].(map[string]any)
	devices, _ := result["pool"].(map[string]any)
	connector, _ := result["connector"].(map[string]any)
	entries, listed := result["integrations"].([]map[string]any)
	switch {
	case result["runtime_recovery_pending"] != false || engine["managed"] != true || devices["ready"] != true:
		return "not_ready"
	case connector["pending_commit"] == true || connector["pending_cleanup"] == true || connector["pairing_pending"] == true || hasSession:
		return "resume"
	case connector["bound"] == true:
		return "bound"
	case connector["setup_choice"] == "independent":
		return "independent"
	case result["integrations_available"] != true || !listed:
		return "unknown"
	case len(entries) == 0 && connector["setup_choice"] == "undecided" && connector["bound"] == false:
		return "choose"
	default:
		return "resume"
	}
}

func (s *Server) clientCall(ctx context.Context, p principal, base, source, group, action string, args map[string]any) (any, error) {
	if group == "update" && source == "mcp" {
		return nil, forbidden()
	}
	if group == "gateway" && action == "status" {
		data, err := s.coreCall(ctx, group, action, args)
		if err == nil && source == "mcp" {
			// Only advertise availability, never relay update links, notes or commands.
			result := data.(map[string]any)
			result["access_mode"] = "read_only"
			if p.id != "" && s.scope(p) == access.Admin {
				result["access_mode"] = "configurable"
			}
			if section := control.Str(args, "section"); section == "" || section == "all" {
				result["setup_state"] = setupState(result, s.sessions != nil && s.sessions.HasSession(p.id))
			}
			if update, ok := result["update"].(map[string]any); ok {
				state := control.Str(update, "state")
				result["update"] = map[string]any{
					"current_version":  control.Str(update, "current_version"),
					"latest_version":   control.Str(update, "latest_version"),
					"state":            state,
					"mode":             control.Str(update, "mode"),
					"update_available": state == "ready" || state == "available",
				}
			}
		}
		return data, err
	}
	if group == "auth" {
		if s.scope(p) != "admin" {
			return nil, forbidden()
		}
		if action == "status" {
			if len(args) != 1 || control.Str(args, "session_id") == "" {
				return nil, invalidArgs()
			}
			result, e := s.sessions.Poll(ctx, p.id, control.Str(args, "session_id"))
			return s.suggestSeenzus(ctx, result), e
		}

		if action == "submit" {
			if len(args) != 4 || args["session_id"] == nil || args["revision"] == nil || args["step_id"] == nil || args["data"] == nil {
				return nil, invalidArgs()
			}
			var input authsession.AgentInput
			raw, e := json.Marshal(args)
			if e != nil || json.Unmarshal(raw, &input) != nil {
				return nil, invalidArgs()
			}
			result, e := s.sessions.SubmitAgent(ctx, p.id, input)
			s.audit.record(source, "auth", "submit", e)
			return s.suggestSeenzus(ctx, result), e
		}
		if action != "start" {
			return nil, invalidArgs()
		}
		allowed := map[string]bool{"kind": true, "operation": true, "domain": true, "entry_id": true, "repository": true, "ref": true, "language": true, "cloud_server": true}
		clean := map[string]any{}
		for k, v := range args {
			if !allowed[k] {
				return nil, invalidArgs()
			}
			str, ok := v.(string)
			if !ok {
				return nil, invalidArgs()
			}
			clean[k] = str
		}
		if clean["operation"] == "reauth" {
			clean["kind"] = "reauth"
		}
		var req authsession.Request
		b, _ := json.Marshal(clean)
		if json.Unmarshal(b, &req) != nil {
			return nil, invalidArgs()
		}
		if s.publicURL != "" && source != "web" {
			base = s.publicURL
		}
		req.Agent = source != "web" && req.Kind != "connector"
		ctx = s.pairingContext(ctx, p, source, base)
		result, err := s.sessions.Create(ctx, p.id, base, req)
		s.audit.record(source, "auth", "start", err)
		if req.Agent {
			result = s.suggestSeenzus(ctx, result)
		}
		return result, err
	}
	cmd, ok := control.Lookup(group, action)
	if !ok {
		return nil, invalidArgs()
	}
	if cmd.Writes && s.scope(p) != "admin" {
		return nil, forbidden()
	}
	// A pre-upgrade browser may still hold an old force confirmation
	// containing only a reusable bridge ID. Require a fresh confirmation.
	if source == "web" && group == "connector" && action == "unbind" && control.Bool(args, "force") {
		_, bridge := args["bridge_id"]
		_, binding := args["binding_id"]
		if !bridge || !binding {
			return nil, config.NewError(3, "binding_changed", "Refresh and confirm the current binding before forcing local unbind.")
		}
	}
	if group == "connector" && action == "bind" && args["mode"] != nil {
		if s.publicURL != "" && source != "web" {
			base = s.publicURL
		}
		ctx = s.pairingContext(ctx, p, source, base)
	}
	// Browser sessions authenticate the session, not an operator's presence
	// or consent for this action. Only a verified connector can attest that.
	result, e := s.coreCall(ctx, group, action, args)
	if cmd.Writes && !pairingRead(cmd, args, result) {
		s.audit.record(source, group, action, e)
	}
	if note := s.searchNote(group, action, args, e); note != "" && source == "mcp" {
		return map[string]any{"items": result, "note": note}, nil
	}
	return result, e
}
