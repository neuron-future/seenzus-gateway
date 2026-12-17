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
	const body = `"body":{"entity_id":"lock.front"}`
	for name, c := range map[string]struct {
		fields  string
		binding Binding
		allowed bool
	}{
		"marked":               {`"initiator":"user_direct",` + body, trusted, true},
		"missing":              {body, trusted, false},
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
		"missing":     {func(object) {}, false},
		"marked":      {func(o object) { o["initiator"] = "user_direct" }, true},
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
