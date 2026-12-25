package seenzus

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
)

func clientOptions(b Binding) *mqtt.ClientOptions { return (&Connector{}).clientOptions(b) }

func TestGatewayWireNamespace(t *testing.T) {
	// Fixed ASCII octets used by already deployed apps and cloud clients.
	scheme := string([]byte{109, 111, 116, 101})
	if v2Namespace != scheme || gatewayPrefix != "/api/seenzus/"+scheme+"/" {
		t.Fatal("incompatible v2 namespace")
	}
}

type fakeGateway struct{ calls int }

func (*fakeGateway) Changes() <-chan struct{} { return nil }
func (f *fakeGateway) Info(context.Context) (object, error) {
	f.calls++
	return object{"groups": []any{}}, nil
}
func (f *fakeGateway) Search(context.Context, string) (object, error) {
	f.calls++
	return object{"integrations": []any{}}, nil
}
func (f *fakeGateway) Auth(context.Context, context.Context, string, string, object) (object, error) {
	f.calls++
	return nil, nil
}

func checkPairingCapabilities(t *testing.T, c *Connector, b Binding, want bool) {
	t.Helper()
	caps := obj(c.presence(b, "online")["capabilities"])
	for _, k := range []string{"integration_pairing", "integration_pairing_language", "integration_pairing_cancel"} {
		if v, ok := caps[k]; ok != want || ok && v != true {
			t.Fatalf("%s: present=%t value=%v, want presence=%t", k, ok, v, want)
		}
	}
}

func TestRemoteGatewayBoundary(t *testing.T) {
	g := new(fakeGateway)
	binding, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := &Connector{bindingCtx: binding}
	b := Binding{Username: "fixture", Password: "fixture", WorldID: "world", SourceID: "source", BridgeID: "bridge", Environment: "cn", Source: "web_pair", Broker: "mqtts://broker.invalid"}
	owner := strings.Repeat("a", 64)
	r := command{Path: gatewayPrefix + "auth/start", Method: "POST", MsgID: "request", Body: object{"owner": owner, "domain": "xiaomi_home"}}
	checkPairingCapabilities(t, c, b, false)
	c.SetGateway(g)
	c.pending.Store(true)
	checkPairingCapabilities(t, c, b, false)
	c.pending.Store(false)
	for _, mutate := range []func(*Binding){
		func(v *Binding) { v.Broker = "mqtt://broker.invalid" }, func(v *Binding) { v.Environment = "custom" }, func(v *Binding) { v.Source = "lan_claim" }, func(v *Binding) { v.Pending = &pendingCommit{} }, func(v *Binding) { v.Retiring = true }, func(v *Binding) { v.WorldID = "" }, func(v *Binding) { v.SourceID = "" },
	} {
		v := b
		mutate(&v)
		checkPairingCapabilities(t, c, v, false)
		if c.dispatch(t.Context(), v, r).Status != 403 {
			t.Fatal("untrusted binding allowed")
		}
	}
	checkPairingCapabilities(t, c, b, true)
	for _, bad := range []command{
		{Method: "POST", Path: gatewayPrefix + "auth/remove", Body: r.Body},
		{Method: "GET", Path: r.Path, Body: r.Body},
		{Method: "GET", Path: gatewayPrefix + "integrations", Body: r.Body},
		{Method: "POST", Path: r.Path, Body: object{"owner": "bad"}},
	} {
		if c.dispatch(t.Context(), b, bad).Status < 400 {
			t.Fatal("unsafe request allowed")
		}
	}
	if g.calls != 0 || c.dispatch(t.Context(), b, r).Status != 200 || c.dispatch(t.Context(), b, r).Status != 409 || g.calls != 1 {
		t.Fatal("command executed more than once")
	}
	for _, path := range []string{"integrations", "integrations/search", "auth/status"} {
		body := object{"owner": owner}
		if path == "integrations/search" {
			body["query"] = "plug"
		}
		raw, _ := json.Marshal(object{"method": "GET", "path": gatewayPrefix + path, "msgId": "match", "body": body})
		if _, ok := parseCommand("other", raw); ok {
			t.Fatal("mismatched correlation")
		}
		req, ok := parseCommand("match", raw)
		if !ok || c.dispatch(t.Context(), b, req).Status != 200 {
			t.Fatal("invalid read path")
		}
	}
	cancel()
	if c.dispatch(t.Context(), b, r).Status != 403 {
		t.Fatal("cancelled binding still authorized")
	}
}

type sessionGateway struct {
	fakeGateway // Only Info and Search are stubbed.
	gate        sync.Mutex
	manager     *authsession.Manager
}

func (g *sessionGateway) Changes() <-chan struct{} { return g.manager.Changes() }

func (g *sessionGateway) Auth(ctx, binding context.Context, action, owner string, body object) (object, error) {
	if action == "submit" || action == "callback" {
		g.gate.Lock()
		defer g.gate.Unlock()
	}
	return g.manager.RemoteAuth(ctx, binding, action, owner, body)
}

func TestRemoteStartWire(t *testing.T) {
	g := new(sessionGateway)
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	g.manager = authsession.New(root, 1, func(_ context.Context, group, action string, _ object) (any, error) {
		switch group + "/" + action {
		case "device/list":
			return []object{}, nil
		case "integration/search":
			return []object{{"domain": "xiaomi_home", "source": "builtin"}}, nil
		}
		t.Error("unexpected engine call", group, action)
		return nil, nil
	}, &g.gate)
	defer g.manager.Close()
	c := &Connector{bindingCtx: t.Context()}
	c.SetGateway(g)
	b := Binding{Username: "fixture", Password: "fixture", WorldID: "world", SourceID: "source", BridgeID: "bridge", Environment: "cn", Source: "web_pair", Broker: "mqtts://broker.invalid"}
	owner := `"owner":"` + strings.Repeat("a", 64) + `"`
	start := owner + `,"domain":"xiaomi_home"`
	// Keep the body as raw wire members so duplicate keys survive until parsing.
	send := func(id, method, action, members string, want int) object {
		t.Helper()
		raw := fmt.Sprintf(`{"method":%q,"path":%q,"msgId":%q,"body":{%s}}`, method, gatewayPrefix+"auth/"+action, id, members)
		msgID, r := c.handleCommand(t.Context(), b, incoming{id: id, payload: []byte(raw)})
		wire := result(b, msgID, r.outcome)
		if wire["msgId"] != id || wire["status"] != want {
			t.Errorf("%s: status %v, want %d with matching message ID", id, wire["status"], want)
		}
		return wire
	}
	first := send("first", "POST", "start", start, 200)
	send("first", "POST", "start", start, 409)
	var current object
	deadline := time.After(5 * time.Second)
	for {
		current = obj(send("read", "GET", "status", owner, 200)["data"])
		if obj(current["step"])["kind"] == "select" {
			break
		}
		select {
		case <-g.Changes():
		case <-deadline:
			t.Fatal("no active region selection")
		}
	}
	if current["sessionId"] != obj(first["data"])["sessionId"] || current["sessionId"] == nil {
		t.Fatal("lost active session")
	}
	for id, members := range map[string]string{
		"language": start + `,"language":"zh"`,
		"unknown":  start + `,"extra":"en"`,
		"fourth":   start + `,"language":"en","extra":0`,
		"domain":   owner + `,"domain":"invalid-domain"`,
	} {
		if obj(send(id, "POST", "start", members, 400)["data"])["message"] != "Invalid gateway request" {
			t.Error("wrong validation response", id)
		}
	}
	for id, members := range map[string]string{
		"duplicate-null":    start + `,"language":null,"language":"zh-Hans"`,
		"duplicate-invalid": start + `,"language":"zh","language":"en"`,
		"duplicate-domain":  owner + `,"domain":"other","domain":"xiaomi_home"`,
		"duplicate-owner":   `"owner":null,` + start,
	} {
		if send(id, "POST", "start", members, 400)["error"] != "invalid_json" {
			t.Error("duplicate reached dispatch", id)
		}
	}
	for id, suffix := range map[string]string{"legacy": "", "localized": `,"language":"zh-Hans"`} {
		conflict := send("conflict-"+id, "POST", "start", owner+`,"domain":"midea"`+suffix, 409)
		if conflict["error"] != "authorization_conflict" || conflict["success"] != false || conflict["data"] != nil {
			t.Fatal("missing conflict code or leaked conflict details")
		}
		if got := send("reuse-"+id, "POST", "start", start+suffix, 200); !reflect.DeepEqual(got["data"], current) {
			t.Error("active snapshot changed", id)
		}
	}
	for i, members := range []string{
		"", `"owner":"bad"`, `"owner":null`, owner + `,"other":true`,
		owner + `,"sessionId":"id","other":true`, owner + `,"sessionId":""`,
		owner + `,"sessionId":" id"`, owner + `,"sessionId":"a b"`, owner + `,"sessionId":"a\nb"`,
		owner + `,"sessionId":"` + strings.Repeat("a", 129) + `"`, owner + `,"sessionId":null`,
		owner + `,"sessionId":123`, owner + `,"sessionId":[]`, owner + `,"sessionId":{}`,
	} {
		if obj(send(fmt.Sprint("bad-cancel-", i), "POST", "cancel", members, 400)["data"])["message"] != "Invalid gateway request" {
			t.Error("wrong cancel validation response", i)
		}
	}
	for i, members := range []string{owner + "," + owner, owner + `,"sessionId":null,"session\u0049d":"other"`} {
		if send(fmt.Sprint("dup-cancel-", i), "POST", "cancel", members, 400)["error"] != "invalid_json" {
			t.Error("duplicate reached cancel", i)
		}
	}
	checkCancel := func(id, members string, want bool) {
		t.Helper()
		if !reflect.DeepEqual(send(id, "POST", "cancel", members, 200)["data"], object{"cancelled": want}) {
			t.Fatal("wrong cancellation receipt", id)
		}
	}
	checkCancel("stale", owner+`,"sessionId":"other"`, false)
	checkCancel("different-owner", strings.ReplaceAll(owner, "a", "b"), false)
	if !reflect.DeepEqual(send("still-active", "GET", "status", owner, 200)["data"], current) {
		t.Fatal("cancelled another session")
	}
	checkCancel("cancel", owner+fmt.Sprintf(`,"sessionId":%q`, current["sessionId"]), true)
	if obj(send("cancel", "POST", "cancel", owner, 409)["data"])["message"] != "Duplicate or busy" {
		t.Fatal("cancel replay accepted")
	}
	raw, err := json.Marshal(send("empty", "GET", "status", owner, 200)["data"])
	if err != nil || string(raw) != "null" {
		t.Fatal("status was not null")
	}
	checkCancel("again", owner, false)
	send("next", "POST", "start", owner+`,"domain":"midea_auto_cloud"`, 200)
	b.Environment = "custom"
	send("untrusted", "POST", "start", start, 403)
	send("untrusted-cancel", "POST", "cancel", owner, 403)
}

func TestRemoteCancelNotification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		g := new(sessionGateway)
		root := t.TempDir()
		availabilitytest.Enable(t, root)
		g.manager = authsession.New(root, 1, func(ctx context.Context, group, action string, args object) (any, error) {
			if group == "integration" && action == "search" {
				return []object{{"domain": args["query"], "source": "builtin"}}, nil
			}
			if action == "connect" {
				switch args["domain"] {
				case "background":
					<-ctx.Done()
					return nil, ctx.Err()
				case "done":
					return object{"entry_id": "fixture", "state": "loaded"}, nil
				default:
					return object{"type": "abort"}, nil
				}
			}
			return []object{}, nil
		}, &g.gate)
		defer g.manager.Close()
		defer stop()
		b := Binding{Broker: "mqtts://broker.invalid", TopicRoot: "fixture", BridgeID: "bridge", Source: "web_pair", Environment: "cn", WorldID: "world", SourceID: "source", Username: "fixture", Password: "fixture"}
		c := &Connector{bindingCtx: ctx, pool: &syncFixturePool{changed: make(chan struct{})}}
		c.SetGateway(g)
		client := &syncClient{base: routes(b).base}
		go c.sessionWithClient(ctx, b, func(*mqtt.ClientOptions) mqtt.Client { return client })
		client.take()
		send := func(id, action string, body object, wantChange bool) object {
			t.Helper()
			body["owner"] = strings.Repeat("b", 64)
			method := "POST"
			if action == "status" {
				method = "GET"
			}
			raw, _ := json.Marshal(object{"method": method, "path": gatewayPrefix + "auth/" + action, "msgId": id, "body": body})
			client.handler(client, &syncMessage{topic: client.base + "/command/" + id, data: raw})
			var reply object
			changed := false
			for _, event := range client.take() {
				switch event.topic {
				case "result/" + id:
					reply = event.data
				case "state/auth_session_changed":
					if event.retained || len(event.data) != 0 {
						t.Fatal("unsafe change notification")
					}
					changed = true
				}
			}
			if changed != wantChange || reply["success"] != true {
				t.Fatal("unexpected notification or response", id, changed)
			}
			return obj(reply["data"])
		}
		send("start", "start", object{"domain": "xiaomi_home"}, true)
		send("wrong", "cancel", object{"sessionId": "stale"}, false)
		if send("match", "cancel", object{}, true)["cancelled"] != true {
			t.Fatal("owner-only cancellation failed")
		}
		send("missing", "cancel", object{}, false)
		for _, domain := range []string{"background", "done", "failed", "xiaomi_home"} {
			card := send("start-"+domain, "start", object{"domain": domain}, true)
			want := domain
			if domain == "xiaomi_home" {
				time.Sleep(10 * time.Minute)
				client.take()
				want = "failed"
			} else if domain == "background" {
				want = "waiting"
			}
			if obj(send("before-"+domain, "status", object{}, false)["step"])["kind"] != want {
				t.Fatal("wrong pre-cancel step", domain)
			}
			if send("cancel-"+domain, "cancel", object{"sessionId": card["sessionId"]}, true)["cancelled"] != (domain == "background") {
				t.Fatal("wrong cancellation receipt", domain)
			}
			if send("after-"+domain, "status", object{}, false) != nil {
				t.Fatal("cancelled card restored", domain)
			}
		}
	})
}

func TestRemoteAuthUnicode(t *testing.T) {
	for _, path := range []string{"auth/start", "auth/submit", "auth/callback", "auth/cancel"} {
		for input, want := range map[string]bool{
			`\uD800`: false, `\uDFFF`: false, `\uD800x`: false,
			`\ud83d\ude00`: true, `\\uD800`: true, `\ufffd`: true,
		} {
			raw := []byte(`{"method":"POST","path":"` + gatewayPrefix + path + `","msgId":"id","body":{"data":{"values":{"name":"` + input + `"}}}}`)
			if _, ok := parseCommand("id", raw); ok != want {
				t.Fatal("wrong Unicode validation", path, input)
			}
		}
	}
}

func TestGatewayGrantTransport(t *testing.T) {
	client := newLocalClient(t)
	c, b := client.connector, client.binding
	c.bindingCtx = client.ctx
	c.SetGateway(&fakeGateway{})
	if clientOptions(b).MaxIncomingPacketSize != maxGrantBytes+1024 {
		t.Fatal("missing grant capacity")
	}
	payload := object{"method": "POST", "path": gatewayPrefix + "lan/grant", "msgId": "match", "body": client.body}
	raw, _ := json.Marshal(payload)
	raw = append(raw, []byte(strings.Repeat(" ", maxCommandBytes))...)
	req, ok := parseCommand("match", raw)
	if !ok || c.dispatch(t.Context(), b, req).Status != 200 {
		t.Fatal("grant not routed")
	}
	for _, p := range []string{"auth/start", "lan/receipt/ack", "integrations"} {
		if _, ok := parseCommand("match", []byte(strings.Replace(string(raw), "lan/grant", p, 1))); ok {
			t.Fatal("oversize request accepted")
		}
	}
	if _, ok := parseCommand("match", make([]byte, maxGrantBytes+1)); ok {
		t.Fatal("grant exceeded hard limit")
	}
}

func TestTrustedCustomGateway(t *testing.T) {
	const variable = "SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS"
	client := newLocalClient(t)
	c, b := client.connector, client.binding
	c.bindingCtx = client.ctx
	c.SetGateway(&fakeGateway{})
	read := command{Method: "GET", Path: gatewayPrefix + "integrations", Body: object{"owner": strings.Repeat("a", 64)}}
	grant := command{Method: "POST", Path: gatewayPrefix + "lan/grant", Body: client.body}
	for _, tc := range []struct {
		list, label string
		allow       bool
	}{
		{"", "staging-lab", false}, {"staging-lab", "other-lab", false},
		{"custom", "custom", false}, {"staging-lab,custom", "staging-lab", false},
		{"staging-lab,", "staging-lab", false}, {"staging-lab,UPPER", "staging-lab", false},
		{"staging-lab, other", "staging-lab", false}, {"staging-lab,中文", "staging-lab", false},
		{"staging-lab," + strings.Repeat("a", 33), "staging-lab", false},
		{"staging-lab", "staging-lab", true}, {"demo,staging-lab", "staging-lab", true},
		{"malformed!", "cn", true}, {"", "global", true},
	} {
		t.Setenv(variable, tc.list)
		b.Environment = tc.label
		client.binding = b
		checkPairingCapabilities(t, c, b, tc.allow)
		status := c.dispatch(t.Context(), b, read).Status
		if (tc.allow && status != 200) || (!tc.allow && status != 403) {
			t.Fatal(tc, status)
		}
		if !tc.allow && c.dispatch(t.Context(), b, grant).Status != 403 {
			t.Fatal("untrusted LAN grant", tc)
		}
	}
	t.Setenv(variable, "staging-lab")
	b.Environment = "staging-lab"
	client.binding = b
	if c.dispatch(t.Context(), b, grant).Status != 200 {
		t.Fatal("trusted grant rejected")
	}
	b.Broker = "mqtt://broker.invalid"
	if c.trustedGateway(b) {
		t.Fatal("custom trust bypassed TLS")
	}
}
