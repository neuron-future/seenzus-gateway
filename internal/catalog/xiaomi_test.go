package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestXiaomiEvidence(t *testing.T) {
	p := Plan{Integration: xiaomiEntry(), Commit: xiaomiCommit, LicenseSHA256: xiaomiLicense, LicenseURL: xiaomiLicenseURL, Notice: xiaomiNotice(), Integrity: "catalog", ConfigFlow: true, DownloadSource: "github"}
	if err := checkXiaomiPlan(p); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Plan){
		func(p *Plan) { p.DownloadSource = "mirror-1-123456789abc" },
		func(p *Plan) { p.Repository = fixtureRepo },
		func(p *Plan) { p.Commit = fixtureSHA },
		func(p *Plan) { p.Version = "HEAD" },
		func(p *Plan) { p.ConfigFlow = false },
		func(p *Plan) { p.Integrity = "github-preview" },
		func(p *Plan) { p.LicenseURL = fixtureRepo },
		func(p *Plan) { p.ArchiveSHA256 = "" },
		func(p *Plan) { p.LicenseSHA256 = "" },
		func(p *Plan) { p.Noncommercial = false },
		func(p *Plan) { p.Notice = "" },
		func(p *Plan) { p.Domain = "xiaomi_miio" },
	} {
		q := p
		change(&q)
		if checkXiaomiPlan(q) == nil {
			t.Fatal("accepted changed evidence")
		}
	}
	if VerifyXiaomiHome(t.Context(), t.TempDir()) == nil {
		t.Fatal("missing install")
	}
}

func TestXiaomiReceiptRequired(t *testing.T) {
	c := New(t.TempDir())
	if err := os.Mkdir(filepath.Join(c.root, "private"), 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	p := Plan{Integration: xiaomiEntry(), Commit: xiaomiCommit}
	// Missing evidence must stop here, before looking for a legacy ZIP.
	if _, err := c.pendingApproval(t.Context(), dir, &p, p.Integration); !errors.Is(err, changedTree) {
		t.Fatal("allowed legacy recovery", err)
	}
	if err := c.verifyXiaomiTree(t.Context(), dir, p); !errors.Is(err, changedTree) {
		t.Fatal("missing active receipt", err)
	}
	id, err := directoryIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := []byte("synthetic record")
	p.recordSHA = hashBytes(record)
	if err := dir.WriteFile(provenance, record, 0600); err != nil {
		t.Fatal(err)
	}
	tree := fileTree{pending: hashBytes(nil), provenance: p.recordSHA}
	if err := config.WritePrivate(c.root, receiptName(p.Domain), approval{Directory: id, Tree: tree.digest()}); err != nil {
		t.Fatal(err)
	}
	if err := c.verifyXiaomiTree(t.Context(), dir, p); err != nil {
		t.Fatal(err)
	}
	if err := dir.WriteFile("unexpected", []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.verifyXiaomiTree(t.Context(), dir, p); !errors.Is(err, changedTree) {
		t.Fatal("altered active tree", err)
	}
}

// Optional offline reproduction with the operator's own archive. Never fetch,
// execute or include third-party code in the repository or release.
func TestXiaomiPinnedZIP(t *testing.T) {
	file := os.Getenv("XIAOMI_TRIAL_TEST_ZIP")
	if file == "" {
		t.Skip("supply the pinned ZIP separately")
	}
	data, err := os.ReadFile(file)
	if err != nil || hashBytes(data) != xiaomiArchive {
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
		if r.URL.String() == xiaomiRawLicense {
			z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			layout, err := inspectZIP(z, "xiaomi_home", xiaomiCommit)
			if err != nil {
				t.Fatal(err)
			}
			return response(200, layout.license), nil
		}
		if r.URL.String() != "https://codeload.github.com/XiaoMi/ha_xiaomi_home/zip/"+xiaomiCommit {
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
	if p.Notice != xiaomiNotice() || p.LicenseSHA256 != xiaomiLicense || calls != 0 {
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
	if err = VerifyXiaomiHome(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "engine", "custom_components", "xiaomi_home", "config_flow.py"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if VerifyXiaomiHome(t.Context(), root) == nil {
		t.Fatal("modified tree")
	}
}
