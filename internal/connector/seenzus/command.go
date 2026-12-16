package seenzus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type command struct {
	Method, Path, MsgID, OperationKey string
	Body                              object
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
		// Unmarshal merges duplicate names and replaces lone surrogate escapes.
		// Check the original bytes before forwarding operator input.
		switch path {
		case gatewayPrefix + "auth/start", gatewayPrefix + "auth/submit", gatewayPrefix + "auth/callback", gatewayPrefix + "auth/cancel":
			if !jsontext.Value(raw).IsValid() {
				return command{}, false
			}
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
	c := command{strings.ToUpper(first(str(v["method"]), "GET")), first(str(v["path"]), "/"), id, strings.TrimSpace(str(v["operationKey"])), obj(v["body"])}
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
	states            []pool.Entity
	stateGeneration   uint64
	fullSnapshotReady bool
	fullSnapshot      stateSnapshot
	catalog           object
	catalogSnapshot   poolView
}

// A result PUBACK can straddle a pool rebuild. Pin command states to the
// ready generation at readback, before recording or publishing the result.
func (r *response) pinReadbacks(p devicePool) {
	if len(r.states) == 0 {
		return
	}
	v, _ := p.View()
	if !v.Ready {
		r.states = nil
		return
	}
	r.stateGeneration = v.Generation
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
	s := captureView(c.pool)
	if req.Method == "POST" && path == "/api/template" {
		return denied(403, "Template rendering disabled by bridge security policy")
	}
	if req.Method == "POST" && strings.HasPrefix(path, "/api/events/") {
		return denied(403, "Events unavailable for device-scoped bridges")
	}
	if req.Method == "POST" && strings.HasPrefix(path, "/api/services/") {
		parts := strings.Split(strings.TrimPrefix(path, "/api/services/"), "/")
		if len(parts) != 2 {
			return denied(404, "Endpoint unavailable")
		}
		allowed, _ := pool.Services()[parts[0]].(object)
		if _, ok := allowed[parts[1]]; !ok {
			return denied(403, "Service blocked by bridge security policy")
		}
		if !s.Ready {
			return denied(503, "Device pool unavailable")
		}
		execute, e := c.pool.PrepareControl(parts[0], parts[1], req.Body)
		if e != nil {
			return denied(403, "Service or target outside the device pool")
		}
		key, replay := c.claim(b, req)
		if replay != nil {
			return response{outcome: *replay}
		}
		value, e := execute(ctx)
		var r response
		if e != nil {
			r = denied(503, "Service execution could not be confirmed")
		} else {
			r = response{outcome: outcome{Status: 200, Data: []any{}}}
			rows, _ := obj(value)["states"].([]map[string]any)
			for _, row := range rows {
				raw, err := c.pool.Do(ctx, "get", object{"id": str(row["entity_id"])})
				if entity, ok := raw.(pool.Entity); ok && err == nil {
					entity.State = str(row["state"])
					entity.Attributes = obj(row["attributes"])
					if changed := str(row["last_changed"]); changed != "" {
						entity.LastChanged = changed
					}
					if updated := str(row["last_updated"]); updated != "" {
						entity.LastUpdated = updated
					}
					entity.Available = entity.State != "unavailable"
					r.states = append(r.states, entity)
				}
			}
		}
		r.pinReadbacks(c.pool)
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
		raw, err := c.pool.Do(ctx, "get", object{"id": strings.TrimPrefix(path, "/api/states/")})
		e, ok := raw.(pool.Entity)
		if err != nil || !ok {
			return denied(404, "Entity not found")
		}
		data = e.WireState()
		touched = []pool.Entity{e}
	}
	r := response{outcome: outcome{Status: 200, Data: data}, states: touched}
	r.pinReadbacks(c.pool)
	return r
}
