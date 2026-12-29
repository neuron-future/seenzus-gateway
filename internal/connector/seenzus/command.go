package seenzus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type command struct {
	Method, Path, MsgID, OperationKey string
	Body                              object
	RawBody                           json.RawMessage
	Person, Ambiguous                 bool
}

const bindingChangedPath = gatewayPrefix + "binding/changed"

func parseCommand(topicID string, raw []byte) (command, bool) {
	if !segment.MatchString(topicID) || len(raw) > maxGrantBytes || len(raw) > maxCommandBytes && !grantEnvelope(raw) {
		return command{}, false
	}
	var v object
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return command{}, false
	}
	if len(raw) > maxCommandBytes && (v["path"] != gatewayPrefix+"lan/grant" || v["method"] != "POST") {
		return command{}, false
	}
	if path, ok := v["path"].(string); ok && strings.HasPrefix(path, gatewayPrefix) {
		// Unmarshal merges duplicate names and replaces lone surrogate escapes.
		// Check the original bytes before forwarding operator input.
		switch path {
		case bindingChangedPath, gatewayPrefix + "auth/start", gatewayPrefix + "auth/submit", gatewayPrefix + "auth/callback", gatewayPrefix + "auth/cancel", gatewayPrefix + "lan/grant":
			if !jsontext.Value(raw).IsValid() {
				return command{}, false
			}
		}
		if len(v) != 4 || v["msgId"] != topicID || (v["method"] != "GET" && v["method"] != "POST") || obj(v["body"]) == nil || len(path) > 128 {
			return command{}, false
		}
		cmd := command{Method: str(v["method"]), Path: path, MsgID: topicID, Body: obj(v["body"])}
		if path == gatewayPrefix+"lan/grant" {
			// The issuer hashes the exact UTF-8 JSON value, including inner
			// whitespace and escape sequences. RawMessage omits outer spacing.
			var fields map[string]json.RawMessage
			if json.Unmarshal(raw, &fields) != nil {
				return command{}, false
			}
			cmd.RawBody = fields["body"]
		}
		return cmd, true
	}
	// A wake is not a device command. Ignore even message IDs, operation
	// keys and paths from its payload; reply using the validated topic ID.
	if topicID == "update_check" || v["type"] == "update_check" || v["event"] == "update_check" ||
		(strings.EqualFold(str(v["method"]), "POST") && v["path"] == "/api/seenzus/update_check") {
		return command{Method: "POST", Path: "/api/seenzus/update_check", MsgID: topicID}, true
	}
	id := first(str(v["msgId"]), str(v["correlationId"]), topicID)
	if !segment.MatchString(id) {
		return command{}, false
	}
	c := command{
		Method: strings.ToUpper(first(str(v["method"]), "GET")), Path: first(str(v["path"]), "/"),
		MsgID: id, OperationKey: strings.TrimSpace(str(v["operationKey"])), Body: obj(v["body"]),
		Ambiguous: !jsontext.Value(raw).IsValid(),
	}
	c.Person = !c.Ambiguous && directMark(v, "msgId", "correlationId", "method", "path", "operationKey", "body")
	if len(c.OperationKey) > 512 || len(c.Path) > 512 {
		return command{}, false
	}
	return c, true
}

const maxCommandBytes = 64 << 10
const maxGrantBytes = 2 << 20

func (c *Connector) packetLimit(b Binding) uint32 {
	if c.trustedGateway(b) {
		return maxGrantBytes
	}
	return maxCommandBytes
}

// A signed ticket for each target makes LAN grants larger than device commands.
// Check the envelope before decoding the body into maps.
func grantEnvelope(raw []byte) bool {
	var e struct{ Method, Path string }
	return json.Unmarshal(raw, &e) == nil && e.Method == "POST" && e.Path == gatewayPrefix+"lan/grant"
}

func digest(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type response struct {
	outcome
	checkBinding      bool
	states            []pool.Entity
	stateGeneration   uint64
	fullSnapshotReady bool
	fullSnapshot      stateSnapshot
	catalog           object
	catalogSnapshot   poolView
}

// The service sets this envelope field only when the user pressed the control in
// the seenzus interface. It sits beside method and path, where no action
// argument can reach it. Anything else, or nothing, means an agent.
const initiatorField = "initiator"
const initiatorUser = "user_direct"

// Unknown envelope fields may carry a second selector or scene context.
// Retain ordinary controls, but never infer a manual press in that case.
func directMark(fields object, allowed ...string) bool {
	if fields[initiatorField] != initiatorUser {
		return false
	}
	for key := range fields {
		if key != initiatorField && !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

// A host can opt a custom environment into gateway management. That does
// not make it an official issuer of user gestures.
func officialIssuer(b Binding) bool {
	return environments[b.Environment] != "" && secureWebPair(b)
}

func manualRefusal(err error) bool {
	var f *config.Fault
	return errors.As(err, &f) && f.Code == pool.ManualCode
}
func manualOnly() response {
	return response{outcome: outcome{Status: 403, Error: pool.ManualCode, Data: object{"message": pool.ManualMessage}}}
}

func denied(status int, reason string) response {
	return response{outcome: outcome{Status: status, Data: object{"message": reason}}}
}
func (c *Connector) dispatch(ctx context.Context, b Binding, req command) response {
	// This wake grants no authority, including on custom environments.
	// The operation and endpoint are learned only from authenticated HTTPS.
	if req.Path == bindingChangedPath {
		if req.Method != "POST" || b.Cloud == nil || ctx.Err() != nil || len(req.Body) != 3 ||
			req.Body["type"] != "binding_changed" || req.Body["bindingId"] != b.Cloud.ID ||
			!generationID.MatchString(str(req.Body["operationId"])) {
			return denied(409, "Binding unavailable")
		}
		return response{outcome: outcome{Status: 202}, checkBinding: true}
	}
	if strings.HasPrefix(req.Path, gatewayPrefix) {
		return c.manage(ctx, b, req)
	}
	if req.Method == "POST" && req.Path == "/api/seenzus/update_check" {
		c.wakeMu.Lock()
		defer c.wakeMu.Unlock()
		if c.updates == nil || b.Broker == "" || b.BridgeID == "" || b.Retiring || c.pending.Load() || ctx.Err() != nil {
			return denied(403, "Update checks unavailable")
		}
		if time.Since(c.lastWake) >= time.Minute {
			c.lastWake = time.Now()
			c.updates.Wake()
		}
		return response{outcome: outcome{Status: 202}}
	}
	path := strings.TrimSuffix(req.Path, "/")
	s := captureView(c.mqttPool(b))
	if req.Method == "POST" && path == "/api/template" {
		return denied(403, "Template rendering disabled by bridge security policy")
	}
	if req.Method == "POST" && strings.HasPrefix(path, "/api/events/") {
		return denied(403, "Events unavailable for device-scoped bridges")
	}
	if req.Method == "POST" && strings.HasPrefix(path, "/api/services/") {
		// A repeated body or selector might otherwise leave only the
		// ordinary target after JSON decoding.
		if req.Ambiguous {
			return manualOnly()
		}
		parts := strings.Split(strings.TrimPrefix(path, "/api/services/"), "/")
		if len(parts) != 2 {
			return denied(404, "Endpoint unavailable")
		}
		// A user gesture can only attest to one explicit control. Pass
		// ordinary batches through the same policy as an unmarked request.
		person := req.Person && officialIssuer(b) && pool.SingleControlTarget(parts[0], req.Body["entity_id"])
		if err := pool.CheckService(parts[0], parts[1], req.Body, person); err != nil {
			if manualRefusal(err) {
				return manualOnly()
			}
			return denied(403, "Service blocked by bridge security policy")
		}
		if !s.Ready {
			return denied(503, "Device pool unavailable")
		}
		execute, e := c.pool.PrepareControl(parts[0], parts[1], req.Body, person)
		if manualRefusal(e) {
			return manualOnly()
		}
		if e != nil {
			return denied(403, "Service or target outside the device pool")
		}
		key, replay := c.claim(b, req)
		if replay != nil {
			return response{outcome: *replay}
		}
		value, e := execute(ctx)
		var r response
		if manualRefusal(e) {
			r = manualOnly()
		} else if e != nil {
			r = denied(503, "Service execution could not be confirmed")
		} else {
			r = response{outcome: outcome{Status: 200, Data: []any{}}}
			// A service can finish across a rebuild. Keep the confirmed
			// result, but never project its rows onto a replacement pool.
			v, _ := c.mqttPool(b).View()
			rows, _ := obj(value)["states"].([]map[string]any)
			if !v.Ready || v.Generation != s.Generation {
				rows = nil
			}
			r.stateGeneration = v.Generation
			for _, row := range rows {
				if entity, ok := snapshotMember(v, str(row["entity_id"])); ok {
					entity.State = str(row["state"])
					entity.Attributes = obj(row["attributes"])
					if changed := str(row["last_changed"]); changed != "" {
						entity.LastChanged = changed
					}
					// Only the service observation can date this state. The
					// cached entity may still describe an earlier event.
					entity.LastUpdated = str(row["last_updated"])
					entity.Available = entity.State != "unavailable"
					r.states = append(r.states, entity)
				}
			}
		}
		if !c.complete(key, r.outcome) {
			return response{outcome: outcome{Status: 409, Error: "control_outcome_unknown"}}
		}
		return r
	}
	if req.Method != "GET" {
		return denied(404, "Endpoint unavailable")
	}
	if !s.Ready {
		return denied(503, "Device pool unavailable")
	}
	var data any
	var touched []pool.Entity
	switch path {
	case "/api":
		data = object{"message": "API running.", "version": s.EngineVersion}
	case "/api/config":
		data = object{"version": s.EngineVersion}
	case "/api/services":
		data = pool.Services()
	case "/api/seenzus/device-catalog", "/api/seenzus/devices":
		cat := catalog(b, s.Snapshot, "command", req.MsgID)
		return response{outcome: outcome{Status: 200, Data: cat}, catalog: cat, catalogSnapshot: s}
	case "/api/states":
		rows := []object{}
		for _, d := range s.Devices {
			for _, e := range d.Entities {
				rows = append(rows, e.WireState())
				touched = append(touched, e)
			}
		}
		return response{outcome: outcome{Status: 200, Data: rows}, fullSnapshotReady: true, fullSnapshot: s.states(touched)}
	default:
		if !strings.HasPrefix(path, "/api/states/") {
			return denied(404, "Endpoint unavailable")
		}
		e, ok := snapshotMember(s.Snapshot, strings.TrimPrefix(path, "/api/states/"))
		if !ok {
			return denied(404, "Entity not found")
		}
		data = e.WireState()
		touched = []pool.Entity{e}
	}
	return response{outcome: outcome{Status: 200, Data: data}, states: touched, stateGeneration: s.Generation}
}
