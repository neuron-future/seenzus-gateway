package daemon

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// No engine listens on the fixture's port. A request that got past the switch
// would report a connection error instead of the refusal.
func TestDeferredIntegrationSurfaces(t *testing.T) {
	const refusal = "This integration is not available in the current release."
	s, a := entryFixture(t)
	if err := config.Update(s.root, func(c *config.Settings) { c.Language = "en" }); err != nil {
		t.Fatal(err)
	}
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	_, agent, err := s.agents.Issue("automation", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	cli := func(path string, args map[string]any) string {
		r := entryReq(localOrigin, path, args, false)
		r.Header.Set("Authorization", "Bearer "+a.Admin)
		return entryResponse(s, r).Body.String()
	}
	mcp := func(tool string, args map[string]any) string {
		r := entryReq(localOrigin, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args}}, false)
		r.Header.Set("Authorization", "Bearer "+agent)
		return entryResponse(s, r).Body.String()
	}
	web := webReader(t, s, a.Admin)
	refused := func(name, body string) {
		t.Helper()
		if !strings.Contains(body, "integration_unavailable") || !strings.Contains(body, refusal) {
			t.Errorf("%s: %s", name, body)
		}
	}
	open := availability.Check(s.root, availability.XiaomiHome) == nil
	for _, domain := range []string{"xiaomi_home", "xiaomi_miio"} {
		if open && domain == availability.XiaomiHome {
			continue
		}
		args := map[string]any{"domain": domain}
		refused("cli connect", cli("/v1/integration/connect", args))
		refused("cli preview", cli("/v1/integration/connect", map[string]any{"domain": domain, "dry_run": true}))
		refused("cli install", cli("/v1/integration/install", args))
		refused("cli out of band", cli("/v1/auth/start", map[string]any{"kind": "integration", "operation": "connect", "domain": domain}))
		refused("cli search", cli("/v1/integration/search", map[string]any{"query": domain}))
		refused("agent search", mcp("seenzus_gateway_search_integrations", map[string]any{"query": domain}))
		for _, operation := range []string{"connect", "install"} {
			refused("agent "+operation, mcp("seenzus_gateway_connect_integration", map[string]any{"operation": operation, "domain": domain, "cloud_server": "cn"}))
		}
		refused("web", entryResponse(s, web("session", map[string]string{"action": "start", "kind": "integration", "domain": domain})).Body.String())
	}
	byName := mcp("seenzus_gateway_search_integrations", map[string]any{"query": "米家"})
	if open {
		if !strings.Contains(byName, "xiaomi_home") || strings.Contains(byName, refusal) {
			t.Fatal("missing Xiaomi Home", byName)
		}
	} else {
		refused("agent search by name", byName)
	}

	if err := config.WritePrivate(s.root, "flows.json", map[string]any{"connect/xiaomi_home/": map[string]string{"flow_id": "old", "domain": "xiaomi_home"}}); err != nil {
		t.Fatal(err)
	}
	preview := cli("/v1/integration/connect", map[string]any{"flow_id": "old", "dry_run": true})
	if !open {
		refused("saved preview", preview)
	} else if !strings.Contains(preview, "pending_integrity_failed") {
		t.Fatal("missing package verification", preview)
	}
	for _, action := range []string{"install", "connect"} {
		for _, dry := range []bool{true, false} {
			body := cli("/v1/integration/"+action, map[string]any{"domain": "mqtt", "id": "xiaomi_home", "dry_run": dry})
			if !strings.Contains(body, "conflicting integration targets") {
				t.Errorf("%s dry=%t: %s", action, dry, body)
			}
		}
	}
	// Local-only integrations of the vendor remain, with a note on what is missing.
	for name, body := range map[string]string{
		"cli":   cli("/v1/integration/search", map[string]any{"query": "xiaomi"}),
		"agent": mcp("seenzus_gateway_search_integrations", map[string]any{"query": "xiaomi"}),
	} {
		if !strings.Contains(body, "xiaomi_ble") || strings.Contains(body, refusal) == open || strings.Contains(body, "xiaomi_miio") || strings.Contains(body, "xiaomi_home") != open {
			t.Errorf("%s search: %s", name, body)
		}
	}
	if body := cli("/v1/integration/search", map[string]any{"query": "mqtt"}); strings.Contains(body, refusal) {
		t.Error("unrelated search carries the note")
	}

	// An icon that an earlier version cached stays out of the page as well.
	cache := filepath.Join(s.root, "cache", "icons")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	icon, err := os.ReadFile(filepath.Join("testdata", "icon.png"))
	if err != nil {
		t.Fatal(err)
	}
	for _, domain := range []string{"xiaomi_home", "xiaomi_ble", "mqtt"} {
		if err := os.WriteFile(filepath.Join(cache, domain+".png"), icon, 0600); err != nil {
			t.Fatal(err)
		}
	}
	status := func(domain string) int {
		post := web("me", map[string]string{})
		r := httptest.NewRequest("GET", localOrigin+"/api/web/icon/"+domain, nil).WithContext(post.Context())
		r.Header, r.RemoteAddr = post.Header, post.RemoteAddr
		return entryResponse(s, r).Code
	}
	if status("xiaomi_home") != 404 || status("xiaomi_ble") != 404 || status("mqtt") != 200 {
		t.Error("vendor logo served", status("xiaomi_home"), status("xiaomi_ble"), status("mqtt"))
	}
	if err := config.Update(s.root, func(c *config.Settings) { c.OfferDeferred = true }); err != nil {
		t.Fatal(err)
	}
	if status("xiaomi_home") != 404 {
		t.Error("legacy switch restored logo")
	}
	if body := cli("/v1/integration/search", map[string]any{"query": "xiaomi"}); strings.Contains(body, "xiaomi_home") != open || strings.Contains(body, refusal) == open {
		t.Error("legacy switch restored the catalog", body)
	}
}

func TestDeferredGateMatrix(t *testing.T) {
	s, a := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	settings, err := config.Load(s.root)
	if err != nil {
		t.Fatal(err)
	}
	const key = "SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL"
	valid := "noncommercial:" + settings.InstallID
	standard := availability.Check(s.root, availability.XiaomiHome) == nil
	g := remoteGateway{s, s.sessions}
	binding, stop := access.WithBindingLifetime(t.Context())
	defer stop()
	for _, legacy := range []bool{false, true} {
		if err := config.Update(s.root, func(c *config.Settings) { c.OfferDeferred = legacy }); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{"<unset>", "", "bad", "noncommercial:other", valid} {
			t.Setenv(key, v)
			if v == "<unset>" {
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
			for _, domain := range []string{"xiaomi_home", "xiaomi_miio"} {
				allowed := (standard || availability.TrialRequested() && !legacy && v == valid) && domain == "xiaomi_home"
				result, err := g.Search(t.Context(), domain)
				if err != nil || (len(result["integrations"].([]map[string]string)) == 1) != allowed {
					t.Fatalf("remote search legacy=%v scope=%q %s: %v %v", legacy, v, domain, result, err)
				}
				if allowed {
					continue
				}
				started, err := g.Auth(t.Context(), binding, "start", "owner", map[string]any{"owner": "owner", "domain": domain})
				step, _ := started["step"].(map[string]any)
				if err != nil || step["kind"] != "failed" || step["code"] != "unsupported_step" {
					t.Fatalf("remote auth legacy=%v scope=%q %s: %v", legacy, v, domain, err)
				}
				for _, path := range []string{"integration/search", "integration/connect", "integration/install", "auth/start"} {
					args := map[string]any{"domain": domain}
					switch path {
					case "integration/search":
						args = map[string]any{"query": domain}
					case "auth/start":
						args["kind"] = "integration"
						args["operation"] = "connect"
					}
					r := entryReq(localOrigin, "/v1/"+path, args, false)
					r.Header.Set("Authorization", "Bearer "+a.Admin)
					if body := entryResponse(s, r).Body.String(); !strings.Contains(body, availability.Code) {
						t.Errorf("legacy=%v scope=%q %s %s: %s", legacy, v, domain, path, body)
					}
				}
			}
		}
	}
}

func TestDeferredIntegrationRemote(t *testing.T) {
	s, _ := entryFixture(t)
	if err := config.Update(s.root, func(c *config.Settings) { c.Language = "zh-Hans"; c.OfferDeferred = true }); err != nil {
		t.Fatal(err)
	}
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	g := remoteGateway{s, s.sessions}
	const refusal = "当前版本暂不提供此集成。"
	open := availability.Check(s.root, availability.XiaomiHome) == nil
	for query, want := range map[string]int{"小米": 0, "xiaomi_home": 0, "xiaomi": 5} {
		if open {
			want++
		}
		result, err := g.Search(t.Context(), query)
		if err != nil {
			t.Fatal(query, err)
		}
		if rows := result["integrations"].([]map[string]string); len(rows) != want || open && result["note"] != nil || !open && result["note"] != refusal {
			t.Errorf("%s: %v", query, result)
		}
	}
	binding, stop := access.WithBindingLifetime(t.Context())
	defer stop()
	for _, domain := range []string{"xiaomi_home", "xiaomi_miio"} {
		if open && domain == availability.XiaomiHome {
			continue
		}
		started, err := g.Auth(t.Context(), binding, "start", "owner", map[string]any{"owner": "owner", "domain": domain})
		if err != nil {
			t.Fatal(err)
		}
		current, err := g.Auth(t.Context(), binding, "status", "owner", map[string]any{"owner": "owner"})
		if err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(started)
		b, _ := json.Marshal(current)
		step, _ := started["step"].(map[string]any)
		if string(a) != string(b) || started["domain"] != domain || step["kind"] != "failed" || step["code"] != "unsupported_step" || step["detail"] != refusal {
			t.Errorf("start %s, status %s", a, b)
		}
	}
}

func TestRestoreKeepsOperatorChoices(t *testing.T) {
	restored := config.Settings{OfferDeferred: true, EngineImage: "from-backup", DockerTarget: "foreign", Language: "en"}
	keepOperatorChoices(&restored, config.Settings{EngineImage: "current", DockerTarget: "local"})
	if restored.OfferDeferred || restored.EngineImage != "current" || restored.DockerTarget != "local" || restored.Language != "en" {
		t.Fatal("a backup changed the operator's choices", restored)
	}
}
