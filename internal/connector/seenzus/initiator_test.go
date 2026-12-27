package seenzus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// restrictedPool refuses everything to an agent and records who asked.
type restrictedPool struct {
	countedSwitch
	persons []bool
	late    bool
}

func (p *restrictedPool) PrepareControl(_, _ string, body object, person bool) (func(context.Context) (any, error), error) {
	p.persons = append(p.persons, person)
	if len(body) != 1 {
		return nil, invalid()
	}
	manual := config.NewError(3, pool.ManualCode, pool.ManualMessage)
	if !person && !p.late {
		return nil, manual
	}
	return func(context.Context) (any, error) {
		if !person {
			return nil, manual
		}
		p.calls++
		return object{"states": []map[string]any{}}, nil
	}, nil
}

func TestInitiatorMarkOnDeviceCommands(t *testing.T) {
	trusted := Binding{Environment: "cn", WorldID: "world", BridgeID: "bridge", SourceID: "source", Source: "web_pair", Broker: "mqtts://fixture.invalid", Username: "fixture", Password: "fixture", TopicRoot: "fixture"}
	manual := trusted
	manual.Source = "manual"
	plain := trusted
	plain.Broker = "mqtt://fixture.invalid"
	custom := trusted
	custom.Environment = "custom"
	optedIn := trusted
	optedIn.Environment = "lab"
	t.Setenv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS", "lab")
	if !(&Connector{}).trustedGateway(optedIn) {
		t.Fatal("fixture must have management access")
	}
	const body = `"body":{"entity_id":"lock.front"}`
	for name, c := range map[string]struct {
		fields  string
		binding Binding
		allowed bool
	}{
		"marked":               {`"initiator":"user_direct",` + body, trusted, true},
		"missing":              {body, trusted, false},
		"scene envelope":       {`"initiator":"user_direct","sceneId":"scene.space",` + body, trusted, false},
		"extra selector":       {`"initiator":"user_direct","targets":["switch.plug","switch.gas"],` + body, trusted, false},
		"resident":             {`"initiator":"resident_direct",` + body, trusted, false},
		"custom management":    {`"initiator":"user_direct",` + body, optedIn, false},
		"unknown value":        {`"initiator":"user",` + body, trusted, false},
		"other case":           {`"initiator":"USER_DIRECT",` + body, trusted, false},
		"padded":               {`"initiator":" user_direct",` + body, trusted, false},
		"other field case":     {`"Initiator":"user_direct",` + body, trusted, false},
		"boolean":              {`"initiator":true,` + body, trusted, false},
		"list":                 {`"initiator":["user_direct"],` + body, trusted, false},
		"object":               {`"initiator":{"type":"user_direct"},` + body, trusted, false},
		"null":                 {`"initiator":null,` + body, trusted, false},
		"existing actor value": {`"actor":"resident_direct",` + body, trusted, false},
		"inside the arguments": {`"body":{"entity_id":"lock.front","initiator":"user_direct"}`, trusted, false},
		"inside service data":  {`"body":{"entity_id":"lock.front","data":{"initiator":"user_direct"}}`, trusted, false},
		"manual binding":       {`"initiator":"user_direct",` + body, manual, false},
		"without TLS":          {`"initiator":"user_direct",` + body, plain, false},
		"custom environment":   {`"initiator":"user_direct",` + body, custom, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3}); err != nil {
				t.Fatal(err)
			}
			p := &restrictedPool{}
			connector := &Connector{root: root, pool: p}
			req, ok := parseCommand("delivery", []byte(`{"msgId":"delivery","method":"POST","path":"/api/services/lock/unlock","operationKey":"operation",`+c.fields+`}`))
			if !ok {
				t.Fatal("envelope rejected")
			}
			r := connector.dispatch(t.Context(), c.binding, req)
			if c.allowed != (r.Status == 200) || c.allowed != (p.calls == 1) || len(p.persons) != 1 || p.persons[0] != c.allowed {
				t.Fatalf("status %d, %d calls, person %v", r.Status, p.calls, p.persons)
			}
			if c.allowed || strings.HasPrefix(name, "inside") {
				return
			}
			raw, _ := json.Marshal(result(c.binding, "delivery", r.outcome))
			for _, want := range []string{`"success":false`, `"status":403`, `"error":"` + pool.ManualCode + `"`, `"message":"` + pool.ManualMessage + `"`} {
				if !strings.Contains(string(raw), want) {
					t.Errorf("reply lacks %s: %s", want, raw)
				}
			}
			// The refusal does not use up the operation key.
			req.Person = true
			if r = connector.dispatch(t.Context(), trusted, req); r.Status != 200 || p.calls != 1 {
				t.Error("a later press was refused", r.Status)
			}
		})
	}
}

// Management envelopes have a fixed shape. The mark must not loosen it.
func TestInitiatorMarkStaysOutOfManagement(t *testing.T) {
	if _, ok := parseCommand("m", []byte(`{"msgId":"m","method":"GET","path":"`+gatewayPrefix+`integrations","body":{}}`)); !ok {
		t.Fatal("baseline rejected")
	}
	if _, ok := parseCommand("m", []byte(`{"msgId":"m","method":"GET","path":"`+gatewayPrefix+`integrations","body":{},"initiator":"user_direct"}`)); ok {
		t.Fatal("extra management field accepted")
	}
}

func TestUnsupportedHighRiskServiceRefusal(t *testing.T) {
	c := &Connector{pool: &countedSwitch{}}
	for _, path := range []string{"water_heater/turn_on", "water_heater/set_temperature", "valve/open_valve"} {
		r := c.dispatch(t.Context(), Binding{}, command{Method: "POST", Path: "/api/services/" + path})
		if r.Status != 403 || r.Error != pool.ManualCode || obj(r.Data)["message"] != pool.ManualMessage {
			t.Errorf("%s: %+v", path, r.outcome)
		}
	}
}

func TestInitiatorRefusalAfterClaim(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	p := &restrictedPool{late: true}
	c := &Connector{root: root, pool: p}
	req := command{Method: "POST", Path: "/api/services/switch/turn_on", MsgID: "m", OperationKey: "o", Body: object{"entity_id": "switch.fixture"}}
	b := Binding{Broker: "mqtts://fixture.invalid", BridgeID: "bridge"}
	for range 2 { // the second is a replay from the ledger
		if r := c.dispatch(t.Context(), b, req); r.Status != 403 || r.Error != pool.ManualCode || obj(r.Data)["message"] != pool.ManualMessage || p.calls != 0 {
			t.Fatalf("%+v", r.outcome)
		}
	}
}

func TestInitiatorMarkOnLocalTicket(t *testing.T) {
	c := newLocalClient(t)
	p := &restrictedPool{}
	c.connector.pool = p
	target := obj(c.body["targets"].([]any)[0])
	payload, sig, _ := strings.Cut(str(target["ticket"]), ".")
	raw, _ := base64.RawURLEncoding.DecodeString(payload)
	grant := func(change func(object)) *localLease {
		claim := object{}
		_ = json.Unmarshal(raw, &claim)
		claim["issuedAt"], claim["expiresAt"] = int64(claim["issuedAt"].(float64)), int64(claim["expiresAt"].(float64))
		change(claim)
		signed, _ := json.Marshal(claim)
		target["ticket"] = base64.RawURLEncoding.EncodeToString(signed) + "." + sig
		return c.parseGrant(c.ctx, c.body)
	}
	for name, v := range map[string]struct {
		change func(object)
		person bool
	}{
		"missing": {func(object) {}, false},
		"marked":  {func(o object) { o["initiator"] = "user_direct" }, true},
		"extra selector": {func(o object) {
			o["initiator"], o["targets"] = "user_direct", []string{"switch.fixture", "switch.other"}
		}, false},
		"resident":    {func(o object) { o["initiator"] = "resident_direct" }, false},
		"unknown":     {func(o object) { o["initiator"] = "agent" }, false},
		"wrong type":  {func(o object) { o["initiator"] = true }, false},
		"other case":  {func(o object) { o["INITIATOR"] = "user_direct" }, false},
		"actor value": {func(o object) { o["actor"] = "resident_direct" }, false},
	} {
		p.persons = nil
		g := grant(v.change)
		if g == nil || len(p.persons) != 1 || p.persons[0] != v.person {
			t.Errorf("%s: grant %v, person %v", name, g != nil, p.persons)
			continue
		}
		for _, x := range g.targets {
			if (x.execute != nil) != v.person {
				t.Errorf("%s: executable %v", name, x.execute != nil)
			}
		}
	}
	t.Setenv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS", "lab")
	c.binding.Environment = "lab"
	if g := grant(func(o object) { o["initiator"] = "user_direct" }); g == nil || p.persons[len(p.persons)-1] {
		t.Error("custom management environment lifted action limits")
	}
	c.binding.Environment = "cn"
	// The mark does not widen a ticket's scope.
	if grant(func(o object) { o["initiator"], o["entityId"] = "user_direct", "switch.other" }) != nil {
		t.Error("mark bypassed the ticket scope")
	}
	// The fixed-shape records around the ticket accept no such field, and
	// neither does the request a client sends over the LAN.
	grant(func(object) {})
	target["initiator"] = "user_direct"
	if c.parseGrant(c.ctx, c.body) != nil {
		t.Error("target accepted the field")
	}
	delete(target, "initiator")
	c.body["initiator"] = "user_direct"
	if c.parseGrant(c.ctx, c.body) != nil {
		t.Error("grant accepted the field")
	}
	delete(c.body, "initiator")
	req := c.controlRequest()
	req["initiator"] = "user_direct"
	if r := c.send(req); r != nil && r["outcome"] != "rejected" || p.calls+int(c.pool.calls.Load()) != 0 {
		t.Error("client request carried the field", r)
	}
}

func (p *restrictedPool) View() (pool.Snapshot, <-chan struct{}) {
	return (&localPool{}).View()
}

func TestLANManualRefusalAtGrantAndExecution(t *testing.T) {
	for _, late := range []bool{false, true} {
		c := newLocalClient(t)
		p := &restrictedPool{late: late}
		c.connector.pool = p
		id := str(c.body["grantId"])
		delete(c.grants, id)
		if r := c.connector.localGrant(c.ctx, c.binding, c.body); r.Status != 200 {
			t.Fatalf("grant failed: %d", r.Status)
		}
		req := c.controlRequest()
		r := c.send(req)
		if r["outcome"] != "rejected" || r["error"] != pool.ManualCode || r["message"] != pool.ManualMessage || p.calls != 0 {
			t.Errorf("late=%v reply=%v calls=%d", late, r, p.calls)
		}
		req["challenge"] = c.hello()
		if c.send(req) != nil {
			t.Error("duplicate operation ID accepted")
		}
	}
}

func TestSinglePressMQTTBoundary(t *testing.T) {
	b := Binding{Environment: "cn", WorldID: "world", BridgeID: "bridge", SourceID: "source", Source: "web_pair", Broker: "mqtts://fixture.invalid", Username: "fixture", Password: "fixture", TopicRoot: "fixture"}
	for name, v := range map[string]struct {
		target any
		single bool
	}{
		"single": {"switch.fixture", true}, "singleton": {[]any{"switch.fixture"}, true},
		"mixed": {[]any{"switch.plug", "switch.gas"}, false}, "reverse": {[]any{"switch.gas", "switch.plug"}, false},
		"duplicate": {[]any{"switch.gas", "switch.gas"}, false}, "empty": {[]any{}, false}, "missing": {nil, false},
		"ambiguous": {"switch.gas,switch.plug", false}, "group": {"group.space", false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3}); err != nil {
				t.Fatal(err)
			}
			p := &restrictedPool{}
			c := &Connector{root: root, pool: p}
			raw, _ := json.Marshal(object{"msgId": "m", "method": "POST", "path": "/api/services/switch/turn_on", "operationKey": "op", "initiator": "user_direct", "body": object{"entity_id": v.target}})
			req, ok := parseCommand("m", raw)
			if !ok {
				t.Fatal("parse")
			}
			r := c.dispatch(t.Context(), b, req)
			if v.single {
				if r.Status != 200 || p.calls != 1 {
					t.Fatalf("single status=%d calls=%d", r.Status, p.calls)
				}
			} else if r.Status != 403 || r.Error != pool.ManualCode || obj(r.Data)["message"] != pool.ManualMessage || p.calls != 0 {
				t.Fatalf("reply=%+v calls=%d", r.outcome, p.calls)
			}
		})
	}
}

func TestSinglePressLANGrant(t *testing.T) {
	c := newLocalClient(t)
	p := &restrictedPool{}
	c.connector.pool = p
	target := obj(c.body["targets"].([]any)[0])
	payload, sig, _ := strings.Cut(str(target["ticket"]), ".")
	raw, _ := base64.RawURLEncoding.DecodeString(payload)
	var claim object
	if err := json.Unmarshal(raw, &claim); err != nil {
		t.Fatal(err)
	}
	claim["initiator"] = "user_direct"
	raw, _ = json.Marshal(claim)
	target["ticket"] = base64.RawURLEncoding.EncodeToString(raw) + "." + sig
	for _, multi := range []bool{true, false} {
		targets := []any{target}
		if multi {
			other := object{}
			for k, v := range target {
				other[k] = v
			}
			other["controlKey"] = "another"
			targets = append(targets, other)
		}
		c.body["targets"] = targets
		delete(c.grants, str(c.body["grantId"]))
		if r := c.connector.localGrant(c.ctx, c.binding, c.body); r.Status != 200 {
			t.Fatal("grant", r.Status)
		}
		r := c.send(c.controlRequest())
		if multi && (r["outcome"] != "rejected" || r["error"] != pool.ManualCode || p.calls != 0) {
			t.Fatalf("grant widened a manual press: %v calls=%d", r, p.calls)
		}
		if multi {
			c.connector.pool = c.pool
			delete(c.grants, str(c.body["grantId"]))
			if grant := c.connector.localGrant(c.ctx, c.binding, c.body); grant.Status != 200 {
				t.Fatal(grant.Status)
			}
			if normal := c.send(c.controlRequest()); normal["outcome"] != "confirmed" || c.pool.calls.Load() != 1 {
				t.Fatalf("ordinary controls lost: %v", normal)
			}
			c.connector.pool = p
		}
		if !multi && (r["outcome"] != "accepted" || p.calls != 1) {
			t.Fatalf("single denied: %v calls=%d", r, p.calls)
		}
	}
}

func TestSinglePressLANRejectsAmbiguousGrant(t *testing.T) {
	raw := []byte(`{"msgId":"m","method":"POST","path":"` + gatewayPrefix + `lan/grant","body":{"targets":[{},{}],"targets":[{}]}}`)
	if _, ok := parseCommand("m", raw); ok {
		t.Fatal("duplicate targets in grant")
	}
}

func TestSinglePressDuplicateCommandFields(t *testing.T) {
	for _, fields := range []string{
		`"initiator":"agent","initiator":"user_direct","body":{"entity_id":"switch.fixture"}`,
		`"body":{"entity_id":"switch.gas","entity_id":"switch.fixture"}`,
		`"body":{"entity_id":"switch.gas"},"body":{"entity_id":"switch.fixture"}`,
	} {
		p := &countedSwitch{}
		c := &Connector{root: t.TempDir(), pool: p}
		req, ok := parseCommand("m", []byte(`{"msgId":"m","method":"POST","path":"/api/services/switch/turn_on","operationKey":"op",`+fields+`}`))
		if !ok {
			t.Fatal("missing refusal")
		}
		r := c.dispatch(t.Context(), Binding{Broker: "mqtts://fixture.invalid", BridgeID: "bridge"}, req)
		if req.Person || r.Status != 403 || r.Error != pool.ManualCode || obj(r.Data)["message"] != pool.ManualMessage || p.calls != 0 {
			t.Errorf("fields=%s result=%v calls=%d", fields, r.outcome, p.calls)
		}
	}
}
