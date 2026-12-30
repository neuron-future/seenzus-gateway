package daemon

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
)

func TestSeenzusSuggestionOnceAndDeclined(t *testing.T) {
	fake := &deviceEngine{states: map[string]string{"lock.door": "locked", "climate.room": "cool", "switch.lamp": "off"}}
	s, a := deviceFixture(t, fake)
	count := 1
	done := authsession.Public{State: "completed", FirstConnection: true, Summary: &authsession.Summary{EntryID: "account", DeviceCount: &count}}
	tip := func(v string) {
		t.Helper()
		if err := config.Update(s.root, func(c *config.Settings) { c.SeenzusTip = v }); err != nil {
			t.Fatal(err)
		}
	}
	saved := func() string {
		c, err := config.Load(s.root)
		if err != nil {
			t.Fatal(err)
		}
		return c.SeenzusTip
	}
	if v := s.suggestSeenzus(t.Context(), authsession.Public{State: "completed"}); v.Suggestion != nil || saved() != "" {
		t.Error("suggested without a new integration")
	}
	count = 0
	if pending := s.suggestSeenzus(t.Context(), done); pending.Suggestion != nil || pending.Next == "" || saved() != "" {
		t.Fatal("other devices consumed the tip before discovery")
	}
	count = 1
	v := s.suggestSeenzus(t.Context(), done)
	raw, _ := json.Marshal(v)
	if v.Suggestion == nil || saved() != seenzus.TipShown || !strings.Contains(string(raw), seenzus.SignupCN) || !strings.Contains(string(raw), seenzus.SignupGlobal) {
		t.Fatalf("first device: %s", raw)
	}
	if s.suggestSeenzus(t.Context(), done).Suggestion != nil {
		t.Error("repeated")
	}

	_, agent, err := s.agents.Issue("automation", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, reader, err := s.agents.Issue("observer", access.ReadOnly, nil)
	if err != nil {
		t.Fatal(err)
	}
	mcp := func(token, method string, params map[string]any) string {
		r := entryReq(localOrigin, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}, false)
		r.Header.Set("Authorization", "Bearer "+token)
		return entryResponse(s, r).Body.String()
	}
	connector := func(token, action string) string {
		return mcp(token, "tools/call", map[string]any{"name": "seenzus_gateway_configure_connector", "arguments": map[string]any{"action": action}})
	}
	if hello := mcp(agent, "initialize", map[string]any{"protocolVersion": "2025-11-25"}); !strings.Contains(hello, "cannot set timers") || !strings.Contains(hello, seenzus.SignupCN) {
		t.Error("initialize: ", hello)
	}
	status := func(token string) string {
		return mcp(token, "tools/call", map[string]any{"name": "seenzus_gateway_get_status", "arguments": map[string]any{"section": "connectors"}})
	}
	if body := status(agent); !strings.Contains(body, `"access_mode":"configurable"`) || !strings.Contains(body, `"target_mode":"local"`) || strings.Contains(body, "binding_id") {
		t.Error("wrong admin mode")
	}
	if body := status(reader); !strings.Contains(body, `"access_mode":"read_only"`) || !strings.Contains(body, `"read_only_reason":"credential"`) || !strings.Contains(body, `"suggest":true`) {
		t.Error("status: ", body)
	}
	if body := connector(reader, "dismiss"); !strings.Contains(body, "read_only") || saved() != seenzus.TipShown {
		t.Error("observer changed the choice: ", body)
	}
	if body := connector(agent, "dismiss"); !strings.Contains(body, `"suggest":false`) || saved() != seenzus.TipDeclined {
		t.Error("dismiss: ", body)
	}
	if body := status(agent); !strings.Contains(body, `"suggest":false`) {
		t.Error("status after dismiss: ", body)
	}
	if s.suggestSeenzus(t.Context(), done).Suggestion != nil || saved() != seenzus.TipDeclined {
		t.Error("suggested after a refusal")
	}
	// The choice costs nothing locally.
	r := entryReq(localOrigin, "/v1/device/call", map[string]any{"id": "lamp", "service": "switch.turn_on"}, false)
	r.Header.Set("Authorization", "Bearer "+a.Admin)
	if w := entryResponse(s, r); w.Code != 200 {
		t.Error("local control after a refusal", w.Code, w.Body)
	}
	// The CLI offers the same command.
	tip("")
	r = entryReq(localOrigin, "/v1/connector/dismiss", map[string]any{}, false)
	r.Header.Set("Authorization", "Bearer "+a.Admin)
	if w := entryResponse(s, r); w.Code != 200 || saved() != seenzus.TipDeclined {
		t.Error("CLI dismiss", w.Code, w.Body)
	}

	// A connected gateway has nothing to suggest.
	tip("")
	if err := config.WritePrivate(s.root, "seenzus-binding.json", map[string]any{"broker": "mqtts://fixture.invalid", "bridge_id": "fixture"}); err != nil {
		t.Fatal(err)
	}
	if s.suggestSeenzus(t.Context(), done).Suggestion != nil || saved() != "" {
		t.Error("suggested to a connected gateway")
	}
}

func TestMCPRemoteRequestsOnlyRead(t *testing.T) {
	s, a := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	for _, header := range []string{"Forwarded", "X-Forwarded-For", "X-Real-IP", "X-Forwarded-Proto", "Via", "X-Seenzus-Gateway-Remote-Target", "nonloopback"} {
		t.Run(header, func(t *testing.T) {
			call := func(name string, args map[string]any) string {
				r := entryReq(localOrigin, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}, false)
				r.Header.Set("Authorization", "Bearer "+a.Admin)
				if header == "nonloopback" {
					r.RemoteAddr = "192.0.2.2:443"
				} else {
					r.Header.Set(header, "1")
				}
				return entryResponse(s, r).Body.String()
			}
			body := call("seenzus_gateway_get_status", map[string]any{"section": "connectors"})
			if !strings.Contains(body, `"target_mode":"remote"`) || !strings.Contains(body, `"read_only_reason":"nonlocal"`) || !strings.Contains(body, `"access_mode":"read_only"`) {
				t.Fatal("incorrect remote scope")
			}
			for _, item := range []struct {
				name string
				args map[string]any
			}{
				{"seenzus_gateway_configure_connector", map[string]any{"action": "dismiss"}},
				{"seenzus_gateway_control_device", map[string]any{"id": "lamp", "service": "switch.turn_on"}},
				{"seenzus_gateway_connect_integration", map[string]any{"operation": "wait", "session_id": "fake"}},
			} {
				if !strings.Contains(call(item.name, item.args), `"code":"read_only"`) {
					t.Fatal("write not denied", item.name)
				}
			}
			if c, err := config.Load(s.root); err != nil || c.SeenzusTip != "" {
				t.Fatal("preference changed", err)
			}
		})
	}
}

func TestWebIndependentChoice(t *testing.T) {
	s, auth := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	for _, kind := range []string{"read", "header", "forwarded", "remote", "malformed", "admin"} {
		token := auth.Admin
		if kind == "read" {
			token = auth.Read
		}
		web := webReader(t, s, token)
		args := map[string]any{}
		if kind == "malformed" {
			args["fake"] = true
		}
		r := web("command", map[string]any{"group": "connector", "action": "dismiss", "args": args})
		switch kind {
		case "header":
			r.Header.Set("X-seenzus-gateway-Read-Only", "1")
		case "forwarded":
			r.Header.Set("Forwarded", "for=127.0.0.1")
		case "remote":
			r.RemoteAddr = "192.0.2.1:8080"
		}
		w := entryResponse(s, r)
		c, err := config.Load(s.root)
		if err != nil || (kind == "admin") != (w.Code == 200 && strings.Contains(w.Body.String(), `"ok":true`)) || (kind == "admin") != (c.SeenzusTip == seenzus.TipDeclined) {
			t.Fatal(kind, w.Code, err)
		}
	}
	s.connector = seenzus.New(s.root, s.pool)
	status, err := s.connector.Do(t.Context(), "status", nil)
	if err != nil || status.(map[string]any)["setup_choice"] != "independent" {
		t.Fatal("choice lost on restart")
	}
	count := 0
	done := authsession.Public{State: "completed", FirstConnection: true, Summary: &authsession.Summary{EntryID: "account", DeviceCount: &count}}
	if v := s.suggestSeenzus(t.Context(), done); v.Next == "" || v.Suggestion != nil {
		t.Fatal("discovery guidance suppressed")
	}
	count++
	if s.suggestSeenzus(t.Context(), done).Suggestion != nil {
		t.Fatal("repeated prompt")
	}
}

func TestSetupState(t *testing.T) {
	conn := map[string]any{"bound": false, "setup_choice": "undecided"}
	result := map[string]any{"engine": map[string]any{"managed": true}, "pool": map[string]any{"ready": true}, "runtime_recovery_pending": false, "connector": conn, "integrations_available": true, "integrations": []map[string]any{}}
	if setupState(result, false) != "choose" || setupState(result, true) != "resume" {
		t.Fatal("fresh or active setup")
	}
	result["integrations"] = []map[string]any{{"entry_id": "existing"}}
	if setupState(result, false) != "resume" {
		t.Fatal("repeat for configured user")
	}
	conn["setup_choice"] = "independent"
	if setupState(result, false) != "independent" {
		t.Fatal("lost choice")
	}
	conn["bound"] = true
	if setupState(result, false) != "bound" {
		t.Fatal("bound")
	}
	result["runtime_recovery_pending"] = true
	if setupState(result, false) != "not_ready" {
		t.Fatal("pending")
	}
}

func TestSeenzusSuggestionWaitsForADevice(t *testing.T) {
	s, _ := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	if s.suggestSeenzus(t.Context(), authsession.Public{FirstConnection: true}).Suggestion != nil {
		t.Error("suggested before any device appeared")
	}
	if c, _ := config.Load(s.root); c.SeenzusTip != "" {
		t.Error("the only suggestion was used up")
	}
}

// Links may name this product and nothing else.
func TestSignupLinksCarryNoPrivateData(t *testing.T) {
	for link, host := range map[string]string{seenzus.SignupCN: "app.seenzus.cn", seenzus.SignupGlobal: "seenzus.ai"} {
		u, err := url.Parse(link)
		if err != nil || u.Scheme != "https" || u.Host != host || u.RawQuery != "source=gateway" || u.Path != "/" || u.Fragment != "" {
			t.Error(link)
		}
	}
}

func TestRestoreKeepsDeclinedSuggestion(t *testing.T) {
	for _, c := range [][3]string{{"", "declined", "declined"}, {"declined", "", "declined"}, {"shown", "declined", "declined"}, {"declined", "shown", "declined"}} {
		restored := config.Settings{SeenzusTip: c[0]}
		keepOperatorChoices(&restored, config.Settings{SeenzusTip: c[1]})
		if restored.SeenzusTip != c[2] {
			t.Error(c, restored.SeenzusTip)
		}
	}
}

func TestMCPReadOnlyReason(t *testing.T) {
	for _, reason := range []string{"client", "daemon"} {
		s, a := entryFixture(t)
		s.readOnly = reason == "daemon"
		if err := s.reset(); err != nil {
			t.Fatal(err)
		}
		defer s.sessions.Close()
		r := entryReq(localOrigin, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "seenzus_gateway_get_status", "arguments": map[string]any{"section": "connectors"}}}, false)
		r.Header.Set("Authorization", "Bearer "+a.Admin)
		if reason == "client" {
			r.Header.Set("X-Seenzus-Gateway-Read-Only", "1")
		}
		body := entryResponse(s, r).Body.String()
		if !strings.Contains(body, `"read_only_reason":"`+reason+`"`) {
			t.Fatal("incorrect reason", reason)
		}
	}
}
