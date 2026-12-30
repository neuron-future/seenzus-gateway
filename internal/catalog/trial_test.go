//go:build xiaomi_home_trial

package catalog

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestHomeTrialScoped(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 18123, BrokerPort: 1883}); err != nil {
		t.Fatal(err)
	}
	s, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	const env = "SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL"
	for _, v := range []string{"", "1", "noncommercial:wrong", s.InstallID} {
		t.Setenv(env, v)
		if availability.Check(root, "xiaomi_home") == nil {
			t.Fatal("unscoped trial")
		}
	}
	t.Setenv(env, "noncommercial:"+s.InstallID)
	if availability.Check(root, "xiaomi_home") != nil || availability.Check(root, "xiaomi_miio") == nil {
		t.Fatal("wrong trial scope")
	}
	c := New(root)
	c.CheckEntries = func(context.Context) error { return nil }
	c.client.Transport = transport(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected network"); return nil, nil })
	for _, q := range []string{"xiaomi_home", "米家", "小米"} {
		out, err := c.Do(t.Context(), "search", map[string]any{"query": q})
		if err != nil {
			t.Fatal(err)
		}
		entries := out.([]Integration)
		if len(entries) != 1 || entries[0].Domain != "xiaomi_home" || !entries[0].Noncommercial || entries[0].Version != "75b3acb6325a3a8d295688b13904737d6738a6a5" || entries[0].ArchiveSHA256 != "8e66cba110aaf729fd58d6aace8d72deda7bd0022da56766f148bb929bf01059" {
			t.Fatal(entries)
		}
	}
	for _, args := range []map[string]any{{"domain": "xiaomi_miio"}, {"domain": "xiaomi_home", "ref": "HEAD"}, {"domain": "xiaomi_home", "repository": fixtureRepo}} {
		args["dry_run"] = true
		if _, err := c.Do(t.Context(), "install", args); err == nil {
			t.Fatal(args)
		}
	}
	t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", mirrorBase)
	var requests []string
	c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.URL.String())
		return response(200, []byte("wrong digest")), nil
	})
	if _, err := c.Do(t.Context(), "install", map[string]any{"domain": "xiaomi_home", "dry_run": true}); err == nil || len(requests) != 1 || requests[0] != xiaomiRawLicense {
		t.Errorf("unexpected trial requests %v, %v", requests, err)
	}
	c.CheckEntries = nil
	requests = nil
	if _, err := c.Do(t.Context(), "install", map[string]any{"domain": "xiaomi_home", "dry_run": true}); err == nil || len(requests) != 0 {
		t.Error("unchecked trial download")
	}
	if err := os.WriteFile(filepath.Join(root, "catalog.json"), []byte(`{"integrations":[{"domain":"xiaomi_home","version":"HEAD","repository":"https://github.com/example/fixture"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(t.Context(), "search", map[string]any{"query": "xiaomi_home"}); err == nil {
		t.Fatal("catalog override")
	}
	if err := config.Update(root, func(s *config.Settings) { s.OfferDeferred = true }); err != nil {
		t.Fatal(err)
	}
	if availability.Check(root, "xiaomi_home") == nil || availability.Check(root, "xiaomi_miio") == nil {
		t.Fatal("conflicting switches")
	}
}
