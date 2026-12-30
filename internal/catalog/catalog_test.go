package catalog

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const fixtureSHA = "0123456789abcdef0123456789abcdef01234567"
const fixtureRepo = "https://github.com/example/fixture"

type transport func(*http.Request) (*http.Response, error)

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }

func fixture(t *testing.T, extra string, mode os.FileMode) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	top := "fixture-" + fixtureSHA + "/"
	files := map[string]string{
		"LICENSE": "Personal use only. Test license text.",
		"custom_components/fixture_lamp/manifest.json": `{"domain":"fixture_lamp","version":"1.0"}`,
		"custom_components/fixture_lamp/__init__.py":   "# local test fixture\n",
	}
	if extra != "" {
		files[extra] = "fixture"
	}
	for name, value := range files {
		h := zip.FileHeader{Name: top + name, Method: zip.Deflate}
		if name == extra {
			h.SetMode(mode)
		} else {
			h.SetMode(0600)
		}
		f, err := z.CreateHeader(&h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(f, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestMideaAutoCloudCatalog(t *testing.T) {
	const domain = "midea_auto_cloud"
	const repo = "https://github.com/sususweet/midea_auto_cloud"
	c := New(t.TempDir())
	for _, query := range []string{"midea", domain, "Midea Auto Cloud", "美的", "美居", "美的美居", "MSmartHome"} {
		result, err := c.Do(t.Context(), "search", map[string]any{"query": query, "limit": 40})
		if err != nil {
			t.Fatal(err)
		}
		rows := result.([]Integration)
		i := slices.IndexFunc(rows, func(r Integration) bool { return r.Domain == domain })
		if i < 0 || query == domain && i != 0 {
			t.Fatal("missing or misranked integration", query)
		}
		row := rows[i]
		if row.Name != "Midea Auto Cloud" || row.Source != "community" || row.Repository != repo || row.Version != "116515622725f5ec67893a6ec40f70697c20f864" || row.ArchiveSHA256 != "e0282277c274c085978ea46486904dcfa68ab815406164d2bf41f8e7d4accb05" || row.License != "Apache-2.0" || row.Noncommercial {
			t.Fatal("incorrect community metadata")
		}
	}
	t.Run("mirror without refs", func(t *testing.T) {
		t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", mirrorBase)
		calls := 0
		c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.String() != mirrorBase+"/sususweet/midea_auto_cloud/zip/"+MideaCommit {
				t.Fatalf("unexpected request: %s", r.URL)
			}
			return response(200, []byte("unreviewed bytes")), nil
		})
		_, err := c.Do(t.Context(), "install", map[string]any{"domain": domain, "dry_run": true})
		if calls != 1 || err == nil || !strings.Contains(err.Error(), "SHA-256 differs") {
			t.Fatalf("mirror calls=%d, error=%v", calls, err)
		}
	})
	// Pin a separate synthetic archive to exercise activation offline.
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, value := range map[string]string{
		"LICENSE": "Apache License, Version 2.0\n" + strings.Repeat("test terms\n", 1027),
		"custom_components/midea_auto_cloud/manifest.json":  `{"domain":"midea_auto_cloud","name":"Midea Auto Cloud","version":"1.0.0","config_flow":true,"requirements":["lupa>=2.0"]}`,
		"custom_components/midea_auto_cloud/__init__.py":    "# fixture",
		"custom_components/midea_auto_cloud/config_flow.py": "# fixture",
	} {
		f, err := z.Create(domain + "-" + fixtureSHA + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", "github")
	body := fmt.Sprintf(`{"integrations":[{"domain":%q,"repository":%q,"version":%q,"archive_sha256":"%x","license":"Apache-2.0"}]}`, domain, repo, fixtureSHA, sha256.Sum256(buf.Bytes()))
	if err := os.WriteFile(filepath.Join(c.root, "catalog.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://codeload.github.com/sususweet/midea_auto_cloud/zip/"+fixtureSHA {
			t.Fatalf("unexpected request: %s", r.URL)
		}
		return response(200, buf.Bytes()), nil
	})
	activated := false
	c.Activate = func(a Activation) error { activated = a.FirstInstall && a.ConfigFlow && a.Domain == domain; return nil }
	raw, err := c.Do(t.Context(), "install", map[string]any{"domain": domain, "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	p := raw.(Plan)
	if activated || p.Noncommercial || p.Notice != LicenseNotice || p.Commit != fixtureSHA || len(p.LicenseText) < 11000 {
		t.Fatal("wrong preview")
	}
	raw, err = c.Do(t.Context(), "install", map[string]any{"domain": domain, "yes": true, "ref": p.Commit, "approved_commit": p.Commit, "approved_license_sha256": p.LicenseSHA256, "approved_archive_sha256": p.ArchiveSHA256})
	if err != nil || !activated || !raw.(Plan).Installed {
		t.Fatal("installation not activated", err)
	}
}

func TestOfflineSearchAndConsent(t *testing.T) {
	root := t.TempDir()
	c := New(root)
	c.client.Transport = transport(func(*http.Request) (*http.Response, error) {
		t.Fatal("search or missing consent performed network I/O")
		return nil, nil
	})
	res, err := c.Do(t.Context(), "search", nil)
	want := len(builtins()) // midea_auto_cloud added, xiaomi_miio held back
	if availability.Check(root, availability.XiaomiHome) == nil {
		want++
	}
	if err != nil || len(res.([]Integration)) != want {
		t.Fatal("incomplete index", err)
	}
	if err = os.WriteFile(filepath.Join(root, "catalog.json"), []byte(`{"integrations":[{"domain":"fixture_lamp","name":"Fixture Lamp","repository":"https://github.com/example/fixture","version":"v1","license":"fixture","noncommercial":true}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	res, err = c.Do(t.Context(), "search", map[string]any{"query": "fixture_lamp"})
	if err != nil || len(res.([]Integration)) != 1 {
		t.Fatal("community entry missing", err)
	}
	if _, err = c.Do(t.Context(), "install", map[string]any{"id": "fixture_lamp"}); err == nil {
		t.Fatal("missing consent")
	}
	if _, err = c.Do(t.Context(), "install", map[string]any{"id": "seenzus_bridge", "repository": fixtureRepo, "ref": fixtureSHA, "yes": true}); err == nil {
		t.Fatal("reserved bridge domain accepted")
	}
}
func TestCompanionServiceHints(t *testing.T) {
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	c := New(root)
	for domain, want := range map[string][]string{"mqtt": {"mosquitto"}, "matter": {"matter-server"}, "xiaomi_home": nil} {
		rows, err := c.Do(t.Context(), "search", map[string]any{"query": domain, "limit": 1})
		if err != nil {
			t.Fatal(err)
		}
		items := rows.([]Integration)
		if len(items) != 1 || items[0].Domain != domain || !slices.Equal(items[0].CompanionServices, want) {
			t.Errorf("search %q returned %v, want companion services %v", domain, items, want)
		}
	}
}

func TestPinnedInstallation(t *testing.T) {
	root := t.TempDir()
	c := New(root)
	b := fixture(t, "", 0)
	currentCommit := fixtureSHA
	c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		var body io.Reader
		switch r.URL.String() {
		case fixtureRepo + ".git/info/refs?service=git-upload-pack":
			body = strings.NewReader(advertisement(currentCommit + " refs/tags/v1"))
		case "https://codeload.github.com/example/fixture/zip/" + fixtureSHA:
			body = bytes.NewReader(b)
		default:
			return nil, errors.New("unexpected network request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(body), Header: http.Header{}}, nil
	})
	args := map[string]any{"id": "fixture_lamp", "repository": fixtureRepo, "ref": "v1", "dry_run": true}
	raw, err := c.Do(t.Context(), "install", args)
	if err != nil {
		t.Fatal(err)
	}
	preview := raw.(Plan)
	if !preview.Noncommercial || preview.LicenseURL != fixtureRepo+"/blob/"+fixtureSHA+"/LICENSE" ||
		preview.LicenseText != "Personal use only. Test license text." || len(preview.LicenseSHA256) != 64 {
		t.Fatal("preview did not show the actual pinned license")
	}
	delete(args, "dry_run")
	args["yes"] = true
	args["approved_commit"] = preview.Commit
	args["approved_archive_sha256"] = preview.ArchiveSHA256
	args["approved_license_sha256"] = strings.Repeat("0", 64)
	if _, err = c.Do(t.Context(), "install", args); err == nil {
		t.Fatal("mismatched license was accepted")
	}
	args["approved_license_sha256"] = preview.LicenseSHA256
	currentCommit = strings.Repeat("a", 40)
	if _, err = c.Do(t.Context(), "install", args); err == nil {
		t.Fatal("a moved upstream ref was accepted")
	}
	if _, err = os.Stat(filepath.Join(root, "engine", "custom_components")); !os.IsNotExist(err) {
		t.Fatal("unconfirmed plugin content was published")
	}
	currentCommit = fixtureSHA
	activations := 0
	c.Activate = func(a Activation) error {
		activations++
		if a.FirstInstall != (activations == 1) || a.ConfigFlow {
			t.Fatal("pending activation was misclassified")
		}
		if _, err := os.Stat(filepath.Join(root, "engine", "custom_components", "fixture_lamp", "manifest.json")); err != nil {
			t.Fatal("activated before publication")
		}
		if activations == 1 {
			return errors.New("interrupted activation")
		}
		return nil
	}
	if _, err := c.Do(t.Context(), "install", args); err == nil {
		t.Fatal("activation failure swallowed")
	}
	if retry, err := ActivationPending(root, "fixture_lamp"); err != nil || !retry {
		t.Fatal("lost pending activation", err)
	}
	if _, err := c.Do(t.Context(), "install", args); err == nil {
		t.Fatal("explicit tag must not override a pending commit")
	}
	args["ref"] = preview.Commit
	for i := 0; i < 2; i++ {
		if i == 1 {
			args["ref"] = "v1" // ordinary idempotent install after the marker is gone
		}
		result, err := c.Do(t.Context(), "install", args)
		if err != nil {
			t.Fatal(err)
		}
		p := result.(Plan)
		if p.Commit != fixtureSHA || !p.Installed || !p.Noncommercial {
			t.Fatal("unexpected install plan")
		}
	}
	base := filepath.Join(root, "engine", "custom_components", "fixture_lamp")
	if retry, err := ActivationPending(root, "fixture_lamp"); err != nil || retry || activations != 2 {
		t.Fatal("failed to finish activation exactly once", err)
	}
	if _, err := os.Stat(filepath.Join(base, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(base, ".seenzus-gateway-license")); err != nil || !bytes.Contains(b, []byte("Personal use")) {
		t.Fatal("license missing")
	}
}
func TestRejectUnsafeZIP(t *testing.T) {
	for _, bad := range []struct {
		name string
		mode os.FileMode
	}{
		{"custom_components/fixture_lamp/../other", 0600},
		{"custom_components/fixture_lamp/out", os.ModeSymlink | 0777},
		{"custom_components/fixture_lamp/.seenzus-gateway-install.json", 0600},
		{"custom_components/fixture_lamp/" + pending, 0600},
		{"custom_components/fixture_lamp/asset:fork", 0600},
	} {
		b := fixture(t, bad.name, bad.mode)
		z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = inspectZIP(z, "fixture_lamp", fixtureSHA); err == nil {
			t.Fatal("unsafe entry accepted")
		}
	}
}

func TestIntegrationSpecificLicense(t *testing.T) {
	name := "custom_components/fixture_lamp/LICENCE.MD"
	b := fixture(t, name, 0600)
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	layout, err := inspectZIP(zr, "fixture_lamp", fixtureSHA)
	if err != nil || layout.licenseName != name || string(layout.license) != "fixture" {
		t.Fatal("wrong license chosen for integration in monorepo", err)
	}
}

func TestDeferredIntegrations(t *testing.T) {
	root := t.TempDir()
	c := New(root)
	c.client.Transport = transport(func(*http.Request) (*http.Response, error) {
		t.Error("a withheld integration reached the network")
		return nil, errors.New("offline")
	})
	search := func(query string) ([]string, error) {
		rows, err := c.Do(t.Context(), "search", map[string]any{"query": query})
		if err != nil {
			return nil, err
		}
		domains := []string{}
		for _, row := range rows.([]Integration) {
			domains = append(domains, row.Domain)
		}
		return domains, nil
	}
	unavailable := func(err error) bool {
		var fault *config.Fault
		return errors.As(err, &fault) && fault.Code == "integration_unavailable"
	}
	open := availability.Check(root, availability.XiaomiHome) == nil
	for _, query := range []string{"xiaomi_home", "Xiaomi Home", "小米", "米家", "Mi Home", "mijia", "mihome"} {
		rows, err := search(query)
		if open && (err != nil || !slices.Equal(rows, []string{"xiaomi_home"})) || !open && !unavailable(err) {
			t.Errorf("%q returned %v, %v", query, rows, err)
		}
	}
	local := []string{"xiaomi", "xiaomi_aqara", "xiaomi_ble", "xiaomi_tv", "xiaomi_weather"}
	if open {
		local = slices.Insert(local, 3, "xiaomi_home")
	}
	if rows, err := search("xiaomi"); err != nil || !slices.Equal(rows, local) {
		t.Errorf("local integrations: %v, %v", rows, err)
	}
	if rows, err := search("no such brand"); err != nil || len(rows) != 0 {
		t.Errorf("an ordinary miss changed: %v, %v", rows, err)
	}
	for _, args := range []map[string]any{
		{"domain": "xiaomi_home", "dry_run": true},
		{"domain": "xiaomi_home", "yes": true, "ref": strings.Repeat("a", 40),
			"approved_commit": strings.Repeat("a", 40), "approved_license_sha256": strings.Repeat("b", 64),
			"approved_archive_sha256": strings.Repeat("c", 64)},
		{"id": "xiaomi_home", "repository": fixtureRepo, "ref": fixtureSHA, "dry_run": true},
		{"domain": "xiaomi_miio"},
	} {
		if open && args["domain"] != "xiaomi_miio" {
			continue
		}
		if _, err := c.Do(t.Context(), "install", args); !unavailable(err) {
			t.Errorf("install %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"listen":"127.0.0.1:9792","engine_port":8123,"broker_port":1883,"offer_deferred_integrations":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, domain := range []string{"xiaomi_home", "xiaomi_miio"} {
		if open && domain == availability.XiaomiHome {
			if rows, err := search(domain); err != nil || !slices.Equal(rows, []string{domain}) {
				t.Fatal("legacy setting changed public availability", rows, err)
			}
			continue
		}
		if rows, err := search(domain); !unavailable(err) || len(rows) != 0 {
			t.Errorf("legacy override %s: %v, %v", domain, rows, err)
		}
	}
}
