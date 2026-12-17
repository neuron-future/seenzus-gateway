package catalog

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func pendingFixture(t *testing.T) (*Catalog, string, Plan) {
	t.Helper()
	c := New(t.TempDir())
	c.client.Transport = transport(func(*http.Request) (*http.Response, error) {
		t.Error("pending installation contacted upstream")
		return nil, errors.New("offline")
	})
	p := Plan{Integration: Integration{Domain: "fixture_lamp", Repository: fixtureRepo, Version: "HEAD", Source: "community"}, Installed: true, Commit: fixtureSHA, LicenseText: "Original license", LicenseURL: fixtureRepo + "/blob/" + fixtureSHA + "/LICENSE", Notice: "Original notice"}
	p.LicenseSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(p.LicenseText)))
	dir := filepath.Join(c.root, "engine", "custom_components", p.Domain)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		pending: nil, provenance: b, ".seenzus-gateway-license": []byte(p.LicenseText),
		"manifest.json": []byte(`{"domain":"fixture_lamp","version":"1"}`),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return c, dir, p
}

func TestPendingInstallCLI(t *testing.T) {
	for _, scenario := range []string{"offline", "moved_HEAD"} {
		t.Run(scenario, func(t *testing.T) {
			c, dir, p := verifiedPending(t)
			requests, activations := 0, 0
			c.client.Transport = transport(func(*http.Request) (*http.Response, error) {
				requests++
				if scenario == "offline" {
					return nil, errors.New("offline")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(advertisement(strings.Repeat("b", 40) + " HEAD")))}, nil
			})
			c.Activate = func(Activation) error { activations++; return nil }
			args := map[string]any{"domain": p.Domain, "repository": p.Repository, "dry_run": true}
			raw, err := c.Do(t.Context(), "install", args)
			if err != nil {
				t.Fatal(err)
			}
			preview := raw.(Plan)
			if !preview.DryRun || preview.Installed || preview.Commit != p.Commit || preview.LicenseURL != p.LicenseURL || preview.LicenseSHA256 != p.LicenseSHA256 || preview.LicenseText != p.LicenseText || preview.Notice != p.Notice || activations != 0 {
				t.Fatal("not a local preview")
			}
			delete(args, "dry_run")
			args["yes"] = true
			args["approved_commit"] = preview.Commit
			args["approved_license_sha256"] = preview.LicenseSHA256
			args["approved_archive_sha256"] = preview.ArchiveSHA256
			for _, key := range []string{"approved_commit", "approved_license_sha256", "approved_archive_sha256", "ref"} {
				old := args[key]
				args[key] = strings.Repeat("b", 40)
				var fault *config.Fault
				if _, err := c.Do(t.Context(), "install", args); !errors.As(err, &fault) || fault.Code != "approval_changed" {
					t.Fatal("accepted changed "+key, err)
				}
				if old == nil {
					delete(args, key)
				} else {
					args[key] = old
				}
			}
			if activations != 0 {
				t.Fatal("activated before approval")
			}
			result, err := c.Do(t.Context(), "install", args)
			if err != nil || !result.(Plan).Installed || result.(Plan).DryRun || activations != 1 || requests != 0 {
				t.Fatalf("retry: %v, activations=%d requests=%d", err, activations, requests)
			}
			if _, err := os.Lstat(filepath.Join(dir, pending)); !os.IsNotExist(err) {
				t.Fatal("marker not removed")
			}
		})
	}
}

func TestInvalidPendingInstall(t *testing.T) {
	for _, name := range []string{"domain", "repo", "commit", "uppercase", "url", "license", "digest", "missing", "broken", "marker_dir", "manifest_dir", "manifest_missing", "wrong_request"} {
		t.Run(name, func(t *testing.T) {
			c, dir, p := pendingFixture(t)
			c.Activate = func(Activation) error { t.Fatal("activated invalid installation"); return nil }
			args := map[string]any{"domain": p.Domain, "repository": p.Repository, "ref": p.Commit, "approved_commit": p.Commit, "approved_license_sha256": p.LicenseSHA256, "yes": true}
			switch name {
			case "domain":
				p.Domain = "other"
			case "repo":
				p.Repository = "https://github.com/another/repo"
			case "commit":
				p.Commit = "HEAD"
			case "uppercase":
				p.Commit = strings.ToUpper(p.Commit)
			case "url":
				p.LicenseURL = "http://example.org/license"
			case "license":
				p.LicenseText = ""
			case "digest":
				p.LicenseSHA256 = strings.Repeat("0", 64)
			case "wrong_request":
				args["repository"] = "https://github.com/another/repo"
			case "marker_dir", "manifest_dir", "manifest_missing":
				file := filepath.Join(dir, "manifest.json")
				if name == "marker_dir" {
					file = filepath.Join(dir, pending)
				}
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if name != "manifest_missing" {
					if err := os.Mkdir(file, 0700); err != nil {
						t.Fatal(err)
					}
				}
			}
			record := filepath.Join(dir, provenance)
			b, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if name == "broken" {
				b = []byte("{")
			}
			if name == "missing" {
				err = os.Remove(record)
			} else {
				err = os.WriteFile(record, b, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, dry := range []bool{true, false} {
				args["dry_run"] = dry
				if _, err := c.Do(t.Context(), "install", args); !errors.Is(err, invalidPending) {
					t.Fatal("expected invalid pending error", err)
				}
			}
			if _, err := os.Lstat(filepath.Join(dir, pending)); err != nil {
				t.Fatal("lost pending marker", err)
			}
		})
	}
}

// No explicit ref: even approval of the exact values in the edited JSON
// must not let an inconsistent local installation reach activation.
func rejectPendingLicense(t *testing.T, c *Catalog, dir string, p Plan) {
	t.Helper()
	marker := filepath.Join(dir, pending)
	before, err := os.Lstat(marker)
	if err != nil {
		t.Fatal(err)
	}
	c.Activate = func(Activation) error { t.Fatal("activated inconsistent installation"); return nil }
	for _, args := range []map[string]any{
		{"domain": p.Domain, "repository": p.Repository, "dry_run": true},
		{"domain": p.Domain, "repository": p.Repository, "yes": true, "approved_commit": p.Commit, "approved_license_sha256": p.LicenseSHA256},
	} {
		if _, err := c.Do(t.Context(), "install", args); !errors.Is(err, invalidPending) {
			t.Fatalf("expected invalidPending (dry_run=%v), got %v", args["dry_run"], err)
		}
		after, err := os.Lstat(marker)
		if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			t.Fatal("pending marker changed", err)
		}
	}
}

func TestPendingLicenseBinding(t *testing.T) {
	other := strings.Repeat("b", 40)
	prefix := fixtureRepo + "/blob/" + fixtureSHA + "/"
	for name, link := range map[string]string{
		"changed_commit_only": prefix + "LICENSE",
		"other_repo":          "https://github.com/example/other/blob/" + fixtureSHA + "/LICENSE",
		"other_commit":        fixtureRepo + "/blob/" + other + "/LICENSE",
		"query":               prefix + "LICENSE?raw=1", "fragment": prefix + "LICENSE#text",
		"empty": prefix, "traversal": prefix + "../LICENSE", "escaped": prefix + "%4cICENSE",
		"wrong_domain": prefix + "custom_components/another/LICENSE",
		"directory":    prefix + "docs/LICENSE", "wrong_name": prefix + "README.md",
		"backslash": prefix + "custom_components\\fixture_lamp\\LICENSE",
		"stream":    prefix + "LICENSE:stream", "control": prefix + "LICENSE\t",
	} {
		t.Run(name, func(t *testing.T) {
			c, dir, p := pendingFixture(t)
			if name == "changed_commit_only" {
				p.Commit = other
			}
			p.LicenseURL = link
			savePendingRecord(t, dir, p)
			rejectPendingLicense(t, c, dir, p)
		})
	}
}

func savePendingRecord(t *testing.T, dir string, p Plan) {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, provenance), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPendingDiskLicense(t *testing.T) {
	for name, text := range map[string]string{
		"deleted": "", "disk_only": "Edited disk license", "record_only": "Edited text and digest",
		"too_large": strings.Repeat("a", (256<<10)+1), "invalid_utf8": "\xff",
		"bidi": "Terms\u202e", "control": "Terms\x00", "bare_cr": "Terms\r",
	} {
		t.Run(name, func(t *testing.T) {
			c, dir, p := pendingFixture(t)
			file := filepath.Join(dir, ".seenzus-gateway-license")
			if name == "deleted" {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			} else if name != "record_only" {
				if err := os.WriteFile(file, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if name != "disk_only" && name != "deleted" && name != "invalid_utf8" {
				p.LicenseText = text
				p.LicenseSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
				savePendingRecord(t, dir, p)
			}
			rejectPendingLicense(t, c, dir, p)
		})
	}
}

func TestPendingLicenseLocations(t *testing.T) {
	c, dir, p := pendingFixture(t)
	for _, prefix := range []string{"", "custom_components/fixture_lamp/"} {
		for _, name := range []string{"LICENSE", "License.md", "LICENSE.TXT", "licence", "LICENCE.md", "Licence.txt", "COPYING", "copying.txt"} {
			p.LicenseURL = fixtureRepo + "/blob/" + p.Commit + "/" + prefix + name
			savePendingRecord(t, dir, p)
			if ok, err := ActivationPending(c.root, p.Domain); !ok || err != nil {
				t.Fatal("rejected valid license", prefix+name, err)
			}
		}
	}
}

func TestPendingRejectsLinks(t *testing.T) {
	for _, name := range []string{"engine", "custom_components", "fixture_lamp", pending, provenance, "manifest.json", ".seenzus-gateway-license"} {
		t.Run(name, func(t *testing.T) {
			c, dir, p := pendingFixture(t)
			file := filepath.Join(dir, name)
			switch name {
			case "engine":
				file = filepath.Join(c.root, name)
			case "custom_components":
				file = filepath.Dir(dir)
			case p.Domain:
				file = dir
			}
			if err := os.Rename(file, file+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Base(file)+".real", file); err != nil {
				t.Skip("symlink privilege unavailable", err)
			}
			if name == ".seenzus-gateway-license" {
				rejectPendingLicense(t, c, dir, p)
			}
			if _, err := ActivationPending(c.root, p.Domain); err == nil || errors.Is(err, os.ErrNotExist) {
				t.Fatal("linked path accepted")
			}
			if _, err := c.Do(t.Context(), "install", map[string]any{"domain": p.Domain, "repository": p.Repository, "dry_run": true}); err == nil {
				t.Fatal("linked preview")
			}
		})
	}
}
