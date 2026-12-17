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
	Person, Ambiguous                 bool
}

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
		// Unmarshal silently replaces lone surrogate escapes. Validate the
		// original bytes before forwarding operator input to the gateway.
		if (path == gatewayPrefix+"auth/submit" || path == gatewayPrefix+"auth/callback" || path == gatewayPrefix+"lan/grant") && !jsontext.Value(raw).IsValid() {
			return command{}, false
		}
		if len(v) != 4 || v["msgId"] != topicID || (v["method"] != "GET" && v["method"] != "POST") || obj(v["body"]) == nil || len(path) > 128 {
			return command{}, false
		}
		return command{Method: str(v["method"]), Path: path, MsgID: topicID, Body: obj(v["body"])}, true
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

func packetLimit(b Binding) uint32 {
	if trustedGateway(b) {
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
	states   []pool.Entity
	catalog  object
	revision <-chan struct{}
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
	return environments[b.Environment] != "" && trustedGateway(b)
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
	s, revision := c.pool.View()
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
			rows, _ := obj(value)["states"].([]map[string]any)
			for _, row := range rows {
				raw, err := c.pool.Do(ctx, "get", object{"id": str(row["entity_id"])})
				if entity, ok := raw.(pool.Entity); ok && err == nil {
					entity.State = str(row["state"])
					entity.Attributes = obj(row["attributes"])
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
		cat := catalog(b, s, "command", req.MsgID)
		return response{outcome: outcome{Status: 200, Data: cat}, catalog: cat, revision: revision}
	case "/api/states":
		rows := []object{}
		for _, d := range s.Devices {
			for _, e := range d.Entities {
				rows = append(rows, e.WireState())
				touched = append(touched, e)
			}
		}
		data = rows
	default:
		if !strings.HasPrefix(path, "/api/states/") {
			return denied(404, "Endpoint unavailable")
		}
		raw, err := c.pool.Do(ctx, "get", object{"id": strings.TrimPrefix(path, "/api/states/")})
		e, ok := raw.(pool.Entity)
		if err != nil || !ok {
			return denied(404, "Entity not found")
		}
		data = e.WireState()
		touched = []pool.Entity{e}
	}
	return response{outcome: outcome{Status: 200, Data: data}, states: touched}
}
