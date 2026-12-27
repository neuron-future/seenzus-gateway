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
	if _, err := c.Do(t.Context(), "install", map[string]any{"domain": "xiaomi_home", "dry_run": true}); err == nil || len(requests) != 1 || requests[0] != "https://codeload.github.com/XiaoMi/ha_xiaomi_home/zip/"+trialCommit {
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

func TestHomeTrialEvidence(t *testing.T) {
	p := Plan{Integration: trialEntry(), Commit: trialCommit, LicenseSHA256: trialLicense, Notice: TrialNotice, Integrity: "catalog", ConfigFlow: true, DownloadSource: "github"}
	if err := checkTrialPlan(p); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Plan){
		func(p *Plan) { p.DownloadSource = "mirror-1-123456789abc" },
		func(p *Plan) { p.Repository = fixtureRepo },
		func(p *Plan) { p.Commit = fixtureSHA },
		func(p *Plan) { p.ArchiveSHA256 = "" },
		func(p *Plan) { p.LicenseSHA256 = "" },
		func(p *Plan) { p.Noncommercial = false },
		func(p *Plan) { p.Notice = "" },
		func(p *Plan) { p.Domain = "xiaomi_miio" },
	} {
		q := p
		change(&q)
		if checkTrialPlan(q) == nil {
			t.Fatal("accepted changed evidence")
		}
	}
	if VerifyTrial(t.Context(), t.TempDir()) == nil {
		t.Fatal("missing install")
	}
}

// Optional offline reproduction with the operator's own archive. Never fetch,
// execute or include third-party code in the repository or release.
func TestHomeTrialPinnedZIP(t *testing.T) {
	file := os.Getenv("XIAOMI_TRIAL_TEST_ZIP")
	if file == "" {
		t.Skip("supply the pinned ZIP separately")
	}
	data, err := os.ReadFile(file)
	if err != nil || hashBytes(data) != trialArchive {
		t.Fatal("wrong archive")
	}
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 18123, BrokerPort: 1883}); err != nil {
		t.Fatal(err)
	}
	s, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL", "noncommercial:"+s.InstallID)
	t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", "github")
	c := New(root)
	c.CheckEntries = func(context.Context) error { return nil }
	c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://codeload.github.com/XiaoMi/ha_xiaomi_home/zip/"+trialCommit {
			t.Fatal("wrong source")
		}
		return response(200, data), nil
	})
	calls := 0
	c.Activate = func(a Activation) error { calls++; return a.Verify(t.Context()) }
	raw, err := c.Do(t.Context(), "install", map[string]any{"domain": "xiaomi_home", "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	p := raw.(Plan)
	if p.Notice != TrialNotice || p.LicenseSHA256 != trialLicense || calls != 0 {
		t.Fatal("invalid preview")
	}
	args := confirmPending(p)
	delete(args, "approved_license_sha256")
	if _, err = c.Do(t.Context(), "install", args); err == nil || calls != 0 {
		t.Fatal("missing approval accepted")
	}
	if _, err = c.Do(t.Context(), "install", confirmPending(p)); err != nil || calls != 1 {
		t.Fatal("activation", err)
	}
	if err = VerifyTrial(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "engine", "custom_components", "xiaomi_home", "config_flow.py"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if VerifyTrial(t.Context(), root) == nil {
		t.Fatal("modified tree")
	}
}
