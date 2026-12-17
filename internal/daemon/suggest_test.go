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
	if body := status(reader); !strings.Contains(body, `"suggest":true`) {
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
