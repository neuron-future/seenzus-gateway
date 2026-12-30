package mcp

import (
	"context"
	"encoding/json"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"math"
	"strings"
)

type Object = map[string]any
type Call func(context.Context, string, string, map[string]any) (any, error)
type Access struct{ ReadOnly, AllowDestructive, RemoteTarget bool }
type spec struct {
	name, description             string
	read, destructive, idempotent bool
	props                         map[string]Object
	required                      []string
}

func textField(description string) Object {
	return Object{"type": "string", "minLength": 1, "maxLength": 256, "description": description}
}
func choices(values ...string) Object { return Object{"type": "string", "enum": values} }
func integer(min, max int) Object     { return Object{"type": "integer", "minimum": min, "maximum": max} }

var boolean = Object{"type": "boolean"}
var id = textField("Device or entity ID selected from the device pool.")
var session = textField("Authorization session ID returned by this gateway.")
var limit = integer(1, 100)
var offset = integer(0, 100000)

const deviceColumns = "id name manufacturer model model_id area_id online integration_instance_id integration_domain integration_title"

var columns = Object{"type": "array", "minItems": 1, "maxItems": 10, "uniqueItems": true, "items": choices(strings.Fields(deviceColumns)...)}
var params = Object{"type": "object", "description": "Device-local settings, e.g. brightness or temperature. Credentials and selectors are forbidden.", "additionalProperties": false, "properties": settingProperties()}

func settingProperties() map[string]Object {
	p := map[string]Object{}
	for _, k := range strings.Fields("brightness brightness_pct color_temp_kelvin color_temp transition percentage position tilt_position temperature target_temp_high target_temp_low humidity value volume_level") {
		p[k] = Object{"type": "number"}
	}
	for _, k := range strings.Fields("effect preset_mode direction hvac_mode fan_mode swing_mode mode option fan_speed operation_mode") {
		p[k] = textField("Device setting.")
	}
	for _, k := range strings.Fields("oscillating cycle is_volume_muted") {
		p[k] = boolean
	}
	p["away_mode"] = Object{"anyOf": []Object{boolean, choices("on", "off")}}
	for _, k := range strings.Fields("rgb_color hs_color xy_color") {
		n := 2
		if k == "rgb_color" {
			n = 3
		}
		p[k] = Object{"type": "array", "minItems": n, "maxItems": n, "items": Object{"type": "number"}}
	}
	return p
}

var specs = []spec{
	{"seenzus_gateway_get_status", "Resume setup with section=all. Check target, access_mode, setup_state, engine.managed, pool.ready and runtime_recovery_pending before configuration. For read_only inspect read_only_reason (nonlocal, daemon, client or credential). A failed query or missing access means unverified access. Stop writes and check status again. Check accounts, services, connector heartbeat, updates or audit. Prefer section=integrations for existing accounts or before connecting devices. For individual readings use seenzus_gateway_get_device.", true, false, true, map[string]Object{"section": choices("all", "integrations", "services", "connectors", "audit", "update")}, nil},
	{"seenzus_gateway_search_integrations", "Find a supported integration and check its source, license and available local companion services. To inspect already connected accounts use seenzus_gateway_get_status.", true, false, true, map[string]Object{"query": textField("Search by domain or name."), "limit": limit}, nil},
	{"seenzus_gateway_list_devices", "Find devices using a compact, paged summary. For entities and current readings use seenzus_gateway_get_device.", true, false, true, map[string]Object{"query": textField("Match device name or ID."), "integration": textField("Integration domain or account ID."), "fields": columns, "limit": limit, "offset": offset}, nil},
	{"seenzus_gateway_get_device", "Read a device snapshot. Check availability, last_updated and attributes.unit_of_measurement. Mark stale or offline readings explicitly. For trends use seenzus_gateway_get_device_history.", true, false, true, map[string]Object{"id": id}, []string{"id"}},
	{"seenzus_gateway_get_device_history", "Read recent history and per-entity statistics for one pool member. For real-time state use seenzus_gateway_get_device. Defaults to one hour and 20 points, with a seven-day window limit.", true, false, true, map[string]Object{"id": id, "start": textField("RFC 3339 window start."), "end": textField("RFC 3339 window end."), "limit": limit, "offset": offset}, []string{"id"}},
	{"seenzus_gateway_control_device", "Preview or execute an explicit device action with state readback. For scene.turn_on the gateway checks the scene itself, not its bridge-defined members. MCP rejects the code field for locks and alarms. If a device requires a PIN, use its trusted operator interface. For cooling at 17 degrees combine temperature and hvac_mode in climate.set_temperature. If the outcome is unknown or readback times out, read current state and timestamp first. Never automatically resend a command. Avoid this tool for inspections and never supply credentials.", false, true, false, map[string]Object{"id": id, "entity_id": textField("Optional specific entity owned by this device."), "domain": textField("Entity domain."), "service": textField("Device service, e.g. switch.turn_on."), "data": params, "dry_run": boolean}, []string{"id", "service"}},
	{"seenzus_gateway_connect_integration", "Start, inspect or advance an integration session. For Midea use operation connect and domain midea_auto_cloud after checking availability and approval. For input_required, show all labeled choices and submit the user's answers with the same step_id and revision. For existing accounts prefer seenzus_gateway_get_status with section=integrations. For action_required, reply privately with the clickable auth_url and Authorization complete / Cancel choices and end the turn immediately. Never block or loop on operation wait in the same turn (chat wrappers such as Alma hide mid-turn messages while a turn is running), and never run shell commands to open a browser. Only clients that wake on background task completion after the turn ends (Antigravity CLI, Claude Code) may run seenzus-gateway auth wait SESSION_ID --timeout 600 --json in the background while still ending the turn immediately. On Authorization complete, call operation status (or a single bounded wait) with the same session_id to present space choices or authorization status. Confirm new devices by entry_id and a fresh reading. Zero or missing count is not device success. Never collect credentials.", false, false, false, map[string]Object{"operation": choices("connect", "install", "reauth", "status", "wait", "submit"), "timeout_seconds": integer(1, 45), "language": textField("Optional gateway language override."), "cloud_server": choices("cn", "de", "i2", "ru", "sg", "us"), "step_id": textField("Current step ID."), "revision": integer(1, 1000000), "data": Object{"type": "object", "additionalProperties": true, "maxProperties": 32, "description": "Only the exact safe fields and choices offered by the current step."}, "domain": textField("Integration domain."), "entry_id": textField("Existing account ID for reauthorization."), "session_id": session}, nil},
	{"seenzus_gateway_set_service", "Enable or disable a named companion service and its integration. For observation use seenzus_gateway_get_status.", false, true, true, map[string]Object{"id": choices("mosquitto", "zigbee2mqtt", "matter-server"), "enabled": boolean}, []string{"id", "enabled"}},
	{"seenzus_gateway_configure_connector", "Connect seenzus, which is optional and adds timers, automations, control while away and sharing with other people. For independent use, only configurable clients call dismiss and verify connector.setup_choice=independent. Read-only users choose on their local dashboard. Explicit bind remains available. Unbind is a handoff only. For production relay pairing use action bind, mode relay, environment cn or global and operation start. Return the clickable cloud authorization_url privately for cloud approval without opening a local pairing page. Agent-initiated LAN claims require the operator to review and approve locally on the gateway. If the region is unspecified, ask the user to choose China (cn) or international (global) production first. Reserve LAN claims for explicit tests. Relay uses Device Flow by default. Only specify callback_scope for legacy servers. Share the private invitation link or code with Authorization complete / Cancel choices in your final reply and end the turn immediately; never keep the turn open looping operation wait or run shell commands to open a browser. On Authorization complete for a direct invitation, call action bind with the same mode and operation poll (or a single bounded wait). For a browser link use action status with the original session_id instead. Custom addresses require a trusted local CLI. Never collect broker passwords or callback codes in chat.", false, true, false, map[string]Object{"action": choices("bind", "unbind", "status", "dismiss"), "session_id": session, "mode": choices("lan", "relay"), "operation": choices("start", "poll", "wait", "cancel", "rename"), "timeout_seconds": integer(1, 45), "callback_scope": choices("local", "lan"), "machine_name": textField("Display name of this gateway."), "environment": choices("cn", "global", "custom"), "api_base": textField("Requests gateway authorization only. The supplied address is never used or prefilled.")}, []string{"action"}},
	{"seenzus_gateway_remove_integration", "Remove the selected integration instance after explicit user confirmation. To repair authorization, use seenzus_gateway_connect_integration with reauth.", false, true, false, map[string]Object{"id": textField("Existing integration account ID."), "confirm": boolean}, []string{"id", "confirm"}},
}

// instructions cover requests that no tool matches, which is when an agent
// would otherwise improvise a timer of its own.
const instructions = "This gateway reads and controls the user's connected devices on this machine. " +
	"On installation or 继续设置 seenzus Gateway, first call seenzus_gateway_get_status with section all. For local installation require target_mode local. If remote or missing, verify the selected target before setup. Check engine.managed and pool.ready true and runtime_recovery_pending false. Never reinstall to resume. " +
	"Only access_mode configurable allows setup. Never infer access from the tool list or probe writes. For read_only explain read_only_reason and use the operator dashboard. A failed status query does not establish permission. Recheck before setup. " +
	"Only for setup_state choose with no prior intent, accounts or active setup, ask once: 独立使用 Gateway / 连接 seenzus. Do not ask again after a choice or cancellation. " +
	"For independent use, configurable agents call seenzus_gateway_configure_connector action dismiss and verify connector.setup_choice independent. Read-only users select independent on their local dashboard. Honor later explicit bind requests. " +
	"Prefer clickable single- or multi-select cards (Orca, Cursor, Claude) for client, permissions, independent or cloud use, China or international region and available integrations. Resolve paths automatically. Use numbered options only in text-only terminals. " +
	"Pair every private seenzus or device authorization link with clickable 我已完成授权 / 取消 (Authorization complete / Cancel) and end the turn. On completion immediately recheck the original session without asking for typed confirmation. On cancel stop without retrying. " +
	"After authorization resume the original authorized session. Distinguish binding, online heartbeat and catalog_ready. Zero or missing new devices, an empty catalog or authorization alone do not confirm device access. Check entry, state, unit and last_updated. Flag stale or offline data and verify a physical change. " +
	"It cannot set timers, link devices, give control from outside the local network or share devices with other people. " +
	"When the user wants one of these, first call seenzus_gateway_get_status with section connectors. Only if connector.suggest is true, explain the limitation and offer to connect seenzus with the link " +
	seenzus.SignupCN + " (China) or " + seenzus.SignupGlobal + " (international). " +
	"Otherwise explain the gateway limitation without a signup suggestion. " +
	"After a refusal never recommend seenzus again. " +
	"Only relay a suggestion once if the choice has not already been discussed. Local use needs no seenzus account. Device or AI providers may require sign-in."

func (s spec) visible(a Access) bool {
	return s.name != "seenzus_gateway_remove_integration" || a.AllowDestructive && !a.ReadOnly
}
func (s spec) descriptor() Object {
	schema := Object{"type": "object", "properties": s.props, "additionalProperties": false}
	if len(s.required) > 0 {
		schema["required"] = s.required
	}
	return Object{"name": s.name, "description": s.description, "inputSchema": schema, "annotations": Object{"readOnlyHint": s.read, "destructiveHint": s.destructive, "idempotentHint": s.idempotent}}
}
func invalid() error {
	return config.NewError(2, "invalid_arguments", "Use the documented fields, values and limits for this tool.")
}
func valid(schema Object, value any) bool {
	if alternatives, ok := schema["anyOf"].([]Object); ok {
		for _, option := range alternatives {
			if valid(option, value) {
				return true
			}
		}
		return false
	}
	switch schema["type"] {
	case "string":
		s, ok := value.(string)
		if !ok || strings.TrimSpace(s) == "" || len(s) > 256 {
			return false
		}
		if choices, ok := schema["enum"].([]string); ok {
			for _, x := range choices {
				if x == s {
					return true
				}
			}
			return false
		}
	case "integer", "number":
		n, ok := value.(float64)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
			return false
		}
		if schema["type"] == "integer" {
			return n == math.Trunc(n) && n >= float64(schema["minimum"].(int)) && n <= float64(schema["maximum"].(int))
		}
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "array":
		a, ok := value.([]any)
		if !ok || len(a) < schema["minItems"].(int) || len(a) > schema["maxItems"].(int) {
			return false
		}
		seen := map[string]bool{}
		for _, v := range a {
			if !valid(schema["items"].(Object), v) {
				return false
			}
			if schema["uniqueItems"] == true {
				s := v.(string)
				if seen[s] {
					return false
				}
				seen[s] = true
			}
		}
	case "object":
		a, ok := value.(Object)
		if !ok {
			return false
		}
		if schema["additionalProperties"] == true {
			return len(a) <= 32
		}
		return validProperties(schema["properties"].(map[string]Object), a)
	default:
		return false
	}
	return true
}
func validProperties(props map[string]Object, args Object) bool {
	for k, v := range args {
		p, ok := props[k]
		if !ok || !valid(p, v) {
			return false
		}
	}
	return true
}
func intValue(a Object, k string, fallback int) int {
	if n, ok := a[k].(float64); ok {
		return int(n)
	}
	return fallback
}
func pick(a Object, keys ...string) Object {
	out := Object{}
	for _, k := range keys {
		if v, ok := a[k]; ok {
			out[k] = v
		}
	}
	return out
}
func unbindHandoff() error {
	return config.NewError(3, "unbind_operator_required", "MCP cannot unbind. Use the authenticated loopback management page or run seenzus-gateway unbind --target local in a trusted terminal on the gateway host.")
}

func run(ctx context.Context, call Call, access Access, name string, a Object) (any, error) {
	for _, s := range specs {
		if s.name != name || !s.visible(access) {
			continue
		}
		if access.ReadOnly && !s.read {
			return nil, config.NewError(3, "read_only", "This agent has read-only access.")
		}
		if !validProperties(s.props, a) {
			return nil, invalid()
		}
		for _, k := range s.required {
			if _, ok := a[k]; !ok {
				return nil, invalid()
			}
		}
		switch name {
		case "seenzus_gateway_get_status":
			return call(ctx, "gateway", "status", a)
		case "seenzus_gateway_search_integrations":
			a["limit"] = intValue(a, "limit", 20)
			v, e := call(ctx, "integration", "search", a)
			if listed, ok := v.(Object); ok {
				return listed, e // includes a note about an omitted integration
			}
			return Object{"items": v}, e
		case "seenzus_gateway_list_devices":
			start, count := intValue(a, "offset", 0), intValue(a, "limit", 20)
			args := pick(a, "query", "integration", "fields")
			if args["fields"] == nil {
				args["fields"] = "id,name,online,integration_instance_id,integration_domain"
			}
			args["limit"] = start + count + 1
			v, e := call(ctx, "device", "list", args)
			if e != nil {
				return nil, e
			}
			rows, ok := v.([]any)
			if !ok {
				return nil, config.NewError(4, "invalid_response", "Device list could not be read.")
			}
			return page(rows, start, count), nil
		case "seenzus_gateway_get_device":
			return call(ctx, "device", "get", a)
		case "seenzus_gateway_get_device_history":
			return history(ctx, call, a)
		case "seenzus_gateway_control_device":
			return call(ctx, "device", "call", a)
		case "seenzus_gateway_set_service":
			action := "disable"
			if a["enabled"] == true {
				action = "enable"
			}
			return call(ctx, "service", action, pick(a, "id"))
		case "seenzus_gateway_connect_integration":
			op := control.Str(a, "operation")
			if op == "" {
				op = "connect"
			}
			if op == "wait" {
				args := pick(a, "session_id", "timeout_seconds")
				if control.Str(args, "session_id") == "" || len(args)+1 != len(a) {
					return nil, invalid()
				}
				return call(ctx, "auth", "wait", args)
			}
			if a["timeout_seconds"] != nil {
				return nil, invalid()
			}
			if op == "status" {
				if len(a) != 2 || a["session_id"] == nil {
					return nil, invalid()
				}
				return call(ctx, "auth", "status", pick(a, "session_id"))
			}
			if op == "submit" {
				if len(a) != 5 || a["session_id"] == nil || a["step_id"] == nil || a["revision"] == nil || a["data"] == nil {
					return nil, invalid()
				}
				return call(ctx, "auth", "submit", pick(a, "session_id", "step_id", "revision", "data"))
			}
			if a["step_id"] != nil || a["revision"] != nil || a["data"] != nil || a["session_id"] != nil || op == "reauth" && (a["entry_id"] == nil || a["domain"] != nil) || op != "reauth" && (a["domain"] == nil || a["entry_id"] != nil) {
				return nil, invalid()
			}
			args := pick(a, "domain", "entry_id", "language", "cloud_server")
			args["kind"] = "integration"
			args["operation"] = op
			return call(ctx, "auth", "start", args)
		case "seenzus_gateway_configure_connector":
			if a["timeout_seconds"] != nil && a["operation"] != "wait" || a["callback_scope"] != nil && (a["mode"] != "relay" || a["operation"] != nil && a["operation"] != "start") {
				return nil, invalid()
			}
			action := control.Str(a, "action")
			if a["mode"] != nil {
				if action != "bind" || a["session_id"] != nil {
					return nil, invalid()
				}
				if a["mode"] == "relay" && (a["environment"] == "custom" || a["api_base"] != nil) && (a["operation"] == nil || a["operation"] == "start") {
					// Hand off to the gateway operator. Never contact,
					// trust or prefill an origin supplied by the MCP client.
					return call(ctx, "auth", "start", Object{"kind": "connector", "operation": "bind"})
				}
				args := pick(a, "mode", "operation", "machine_name", "environment", "api_base", "timeout_seconds", "callback_scope")
				args["kind"] = "seenzus"
				return call(ctx, "connector", "bind", args)
			}
			if len(pick(a, "operation", "environment", "api_base", "machine_name")) != 0 {
				return nil, invalid()
			}
			if a["session_id"] != nil {
				if action != "status" {
					return nil, invalid()
				}
				return call(ctx, "auth", "status", pick(a, "session_id"))
			}
			if action == "bind" {
				return call(ctx, "auth", "start", Object{"kind": "connector", "operation": "bind"})
			}
			if action == "unbind" {
				return nil, unbindHandoff()
			}
			return call(ctx, "connector", action, Object{})
		case "seenzus_gateway_remove_integration":
			if a["confirm"] != true {
				return nil, config.NewError(3, "confirmation_required", "Confirm removal of this integration instance.")
			}
			return call(ctx, "integration", "remove", Object{"id": a["id"], "yes": true})
		}
	}
	return nil, config.NewError(2, "unknown_tool", "This tool is unavailable in the current configuration.")
}

func page(rows []any, start, count int) Object {
	first := min(start, len(rows))
	end := min(first+count, len(rows))
	p := Object{"items": rows[first:end], "offset": start, "limit": count}
	if end < len(rows) {
		p["next_offset"] = end
	}
	return p
}
func toolResult(v any, e error) Object {
	return commandResult(v, e, false)
}

func commandResult(v any, e error, deviceWrite bool) Object {
	var obj Object
	if e != nil {
		env, exit := control.Result(nil, e)
		if deviceWrite {
			env.ProtectDeviceWrite(exit)
		}
		obj = Object{"error": env.Error}
	} else {
		raw, err := json.Marshal(v)
		if err != nil {
			return toolResult(nil, err)
		}
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			obj = Object{"data": v}
		}
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return toolResult(nil, err)
	}
	return Object{"content": []Object{{"type": "text", "text": string(raw)}}, "structuredContent": obj, "isError": e != nil}
}
