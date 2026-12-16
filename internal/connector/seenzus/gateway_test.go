package seenzus

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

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
	for _, k := range []string{"integration_pairing", "integration_pairing_language"} {
		if v, ok := caps[k]; ok != want || ok && v != true {
			t.Fatalf("%s: present=%t value=%v, want presence=%t", k, ok, v, want)
		}
	}
}

type invalidStartGateway struct{ fakeGateway }

func (*invalidStartGateway) Auth(context.Context, context.Context, string, string, object) (object, error) {
	return nil, config.NewError(2, "invalid_authorization", "fixture")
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
	c.SetGateway(&invalidStartGateway{})
	invalid := r
	invalid.MsgID = "bad-language"
	invalid.Body = object{"owner": owner, "domain": "xiaomi_home", "language": "zh"}
	if c.dispatch(t.Context(), b, invalid).Status != 400 {
		t.Fatal("invalid start did not return 400")
	}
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

func TestRemoteAuthUnicode(t *testing.T) {
	for _, path := range []string{"auth/submit", "auth/callback"} {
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
	if trustedGateway(b) {
		t.Fatal("custom trust bypassed TLS")
	}
}
