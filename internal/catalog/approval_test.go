package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func confirmPending(p Plan) map[string]any {
	return map[string]any{"domain": p.Domain, "ref": p.Commit, "yes": true, "approved_commit": p.Commit,
		"approved_license_sha256": p.LicenseSHA256, "approved_archive_sha256": p.ArchiveSHA256}
}

func verifiedPending(t *testing.T) (*Catalog, string, Plan) {
	t.Helper()
	data := fixture(t, "custom_components/fixture_lamp/lib/nested.py", 0600)
	c := pinnedFixture(t, data)
	c.client.Transport = transport(func(*http.Request) (*http.Response, error) { return response(200, data), nil })
	preview, err := c.Do(t.Context(), "install", map[string]any{"domain": "fixture_lamp", "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	p := preview.(Plan)
	stop := errors.New("activation interrupted")
	c.Activate = func(Activation) error { return stop }
	if _, err = c.Do(t.Context(), "install", confirmPending(p)); !errors.Is(err, stop) {
		t.Fatal("expected interrupted activation", err)
	}
	// Reopen to ensure recovery uses only durable state.
	c = New(c.root)
	c.client.Transport = transport(func(*http.Request) (*http.Response, error) { t.Fatal("network on retry"); return nil, nil })
	c.Activate = func(Activation) error { t.Fatal("activated unverified content"); return nil }
	return c, filepath.Join(c.root, "engine", "custom_components", p.Domain), p
}

func setPin(t *testing.T, c *Catalog, p Plan, commit, digest string) {
	t.Helper()
	body := fmt.Sprintf(`{"integrations":[{"domain":%q,"repository":%q,"version":%q,"archive_sha256":%q}]}`, p.Domain, p.Repository, commit, digest)
	if err := os.WriteFile(filepath.Join(c.root, "catalog.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPendingIntegrity(t *testing.T) {
	for _, scenario := range []string{"deleted", "edited", "manifest", "directory", "added", "empty dir", "hardlink", "replaced domain", "metadata", "receipt", "pin"} {
		t.Run(scenario, func(t *testing.T) {
			c, dir, p := verifiedPending(t)
			file := filepath.Join(dir, "lib", "nested.py")
			if _, err := c.Do(t.Context(), "install", map[string]any{"domain": p.Domain, "dry_run": true}); err != nil {
				t.Fatal(err)
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "deleted":
				must(os.Remove(file))
			case "edited":
				must(os.WriteFile(file, []byte("changed"), 0600))
			case "manifest":
				must(os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{}"), 0600))
			case "directory":
				must(os.Remove(file))
				must(os.Mkdir(file, 0700))
			case "added":
				must(os.WriteFile(filepath.Join(dir, "extra.py"), nil, 0600))
			case "empty dir":
				must(os.Mkdir(filepath.Join(dir, "extra"), 0700))
			case "hardlink":
				must(os.Link(file, filepath.Join(c.root, "other")))
			case "replaced domain":
				must(os.Rename(dir, dir+".old"))
				must(os.CopyFS(dir, os.DirFS(dir+".old")))
			case "metadata":
				p.Notice = "changed"
				savePendingRecord(t, dir, p)
			case "receipt":
				must(os.WriteFile(filepath.Join(c.root, "private", receiptName(p.Domain)), []byte("{}"), 0600))
			case "pin":
				setPin(t, c, p, p.Commit, strings.Repeat("0", 64))
			}
			for _, args := range []map[string]any{confirmPending(p), {"domain": p.Domain, "dry_run": true}} {
				if _, err := c.Do(t.Context(), "install", args); !errors.Is(err, changedTree) {
					t.Fatalf("expected integrity failure, got %v", err)
				}
				if _, err := os.Lstat(filepath.Join(dir, pending)); err != nil {
					t.Fatal("lost marker", err)
				}
			}
		})
	}
}

func TestPendingUsesApprovedVersionAfterCatalogAdvance(t *testing.T) {
	c, dir, p := verifiedPending(t)
	next := strings.Repeat("a", 40)
	setPin(t, c, p, next, strings.Repeat("b", 64))
	if _, err := c.Do(t.Context(), "install", map[string]any{"domain": p.Domain, "ref": next, "dry_run": true}); err == nil {
		t.Fatal("selected future pin")
	}
	raw, err := c.Do(t.Context(), "install", map[string]any{"domain": p.Domain, "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	plan := raw.(Plan)
	if plan.Commit != p.Commit || plan.ArchiveSHA256 != p.ArchiveSHA256 || plan.Repository != p.Repository {
		t.Fatal("lost original approval")
	}
	calls := 0
	c.Activate = func(a Activation) error {
		calls++
		if a.FirstInstall {
			t.Fatal("retry must restart")
		}
		return a.Verify(t.Context())
	}
	if _, err := c.Do(t.Context(), "install", confirmPending(plan)); err != nil || calls != 1 {
		t.Fatal("offline recovery", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, pending)); !os.IsNotExist(err) {
		t.Fatal("marker retained", err)
	}
}

func TestPendingRechecksWhileWaitingForEngine(t *testing.T) {
	c, dir, p := verifiedPending(t)
	c.Activate = func(a Activation) error {
		if err := os.WriteFile(filepath.Join(dir, "lib", "nested.py"), []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		return a.Verify(t.Context())
	}
	if _, err := c.Do(t.Context(), "install", confirmPending(p)); !errors.Is(err, changedTree) {
		t.Fatal("accepted changed file after lock wait", err)
	}
	if _, err := os.Stat(filepath.Join(dir, pending)); err != nil {
		t.Fatal("lost marker", err)
	}
}

func TestPendingRechecksAfterActivation(t *testing.T) {
	for _, scenario := range []string{"changed file", "changed receipt", "missing receipt", "daemon stopped"} {
		t.Run(scenario, func(t *testing.T) {
			c, dir, p := verifiedPending(t)
			want := changedTree
			if scenario == "daemon stopped" {
				want = context.Canceled
			}
			lifetime, stop := context.WithCancel(t.Context())
			defer stop()
			c.BeginActivation = func() (context.Context, func()) { return lifetime, stop }
			c.Activate = func(a Activation) error {
				if err := a.Verify(a.Context); err != nil {
					t.Fatal(err)
				}
				receipt := filepath.Join(c.root, "private", receiptName(p.Domain))
				switch scenario {
				case "changed file":
					return os.WriteFile(filepath.Join(dir, "lib", "nested.py"), []byte("# changed"), 0600)
				case "changed receipt":
					return os.WriteFile(receipt, []byte(`{"Directory":"other","Tree":"`+strings.Repeat("0", 64)+`"}`), 0600)
				case "missing receipt":
					return os.Remove(receipt)
				default:
					stop()
					return nil
				}
			}
			if result, err := c.Do(t.Context(), "install", confirmPending(p)); result != nil || !errors.Is(err, want) {
				t.Fatalf("unexpected completion: result=%v err=%v", result != nil, err)
			}
			if _, err := os.Stat(filepath.Join(dir, pending)); err != nil {
				t.Fatal("lost marker", err)
			}
		})
	}
}

func legacyArchive(t *testing.T, p Plan) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, data := range map[string]string{"LICENSE": p.LicenseText, "custom_components/" + p.Domain + "/manifest.json": `{"domain":"fixture_lamp","version":"1"}`} {
		w, err := z.Create("fixture-" + p.Commit + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestMigrateLegacyPendingOffline(t *testing.T) {
	for _, scenario := range []string{"pre-archive", "pre-tree", "missing pin", "different commit", "wrong digest", "modified tree", "late archive change"} {
		t.Run(scenario, func(t *testing.T) {
			c, dir, p := pendingFixture(t)
			data := legacyArchive(t, p)
			digest := hashBytes(data)
			if scenario == "pre-tree" {
				p.ArchiveSHA256 = digest
				p.DownloadSource = "github"
				p.Integrity = "github-preview"
				savePendingRecord(t, dir, p)
			}
			preview := map[string]any{"domain": p.Domain, "dry_run": true}
			if scenario != "missing pin" {
				setPin(t, c, p, p.Commit, digest)
			}
			if _, err := c.Do(t.Context(), "install", preview); !errors.Is(err, needsPackage) {
				t.Fatal("missing package accepted", err)
			}
			if err := os.Mkdir(filepath.Join(c.root, "private"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(c.root, "private", "community-"+p.Domain+".zip"), data, 0600); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "different commit":
				setPin(t, c, p, strings.Repeat("b", 40), digest)
			case "wrong digest":
				setPin(t, c, p, p.Commit, strings.Repeat("0", 64))
			case "modified tree":
				if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			c.Activate = func(Activation) error { calls++; return nil }
			raw, err := c.Do(t.Context(), "install", preview)
			if scenario != "pre-archive" && scenario != "pre-tree" && scenario != "late archive change" {
				if err == nil {
					t.Fatal("unsafe migration preview")
				}
				p.ArchiveSHA256 = digest
				if _, err = c.Do(t.Context(), "install", confirmPending(p)); err == nil || calls != 0 {
					t.Fatal("unsafe migration")
				}
				if _, err = os.Stat(filepath.Join(dir, pending)); err != nil {
					t.Fatal("lost marker", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := raw.(Plan)
			if got.ArchiveSHA256 != digest || got.DownloadSource != "offline" || got.Commit != p.Commit {
				t.Fatal("migration preview lacks trusted ZIP")
			}
			if scenario == "late archive change" {
				c.Activate = func(Activation) error {
					return os.WriteFile(filepath.Join(c.root, "private", "community-"+p.Domain+".zip"), []byte("changed"), 0600)
				}
				if _, err = c.Do(t.Context(), "install", confirmPending(got)); !errors.Is(err, changedTree) {
					t.Fatal("accepted changed offline archive", err)
				}
				if _, err = os.Stat(filepath.Join(dir, pending)); err != nil {
					t.Fatal("lost marker", err)
				}
				return
			}
			if _, err = c.Do(t.Context(), "install", confirmPending(got)); err != nil || calls != 1 {
				t.Fatal("migration failed", err)
			}
			if _, err = os.Stat(filepath.Join(dir, pending)); !os.IsNotExist(err) {
				t.Fatal("marker retained", err)
			}
		})
	}
}
