package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const mirrorBase = "https://mirror.invalid/private-dir"

func pinnedFixture(t *testing.T, data []byte) *Catalog {
	t.Helper()
	t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", mirrorBase+",github")
	c := New(t.TempDir())
	body := fmt.Sprintf(`{"integrations":[{"domain":"fixture_lamp","repository":%q,"version":%q,"archive_sha256":"%x"}]}`, fixtureRepo, fixtureSHA, sha256.Sum256(data))
	if err := os.WriteFile(filepath.Join(c.root, "catalog.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return c
}

func response(status int, b []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b))}
}

func TestSourceOrderAndProvenance(t *testing.T) {
	data := fixture(t, "", 0)
	for _, first := range []int{200, 404, 429, 503, 0} {
		t.Run(fmt.Sprint(first), func(t *testing.T) {
			c := pinnedFixture(t, data)
			var calls []string
			c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
				calls = append(calls, r.URL.String())
				if r.URL.Host == "mirror.invalid" {
					if first == 0 {
						return nil, errors.New("transport error with private-dir")
					}
					return response(first, data), nil
				}
				return response(200, data), nil
			})
			raw, err := c.Do(t.Context(), "install", map[string]any{"domain": "fixture_lamp", "dry_run": true})
			if err != nil {
				t.Fatal(err)
			}
			p := raw.(Plan)
			path := "/example/fixture/zip/" + fixtureSHA
			want := []string{mirrorBase + path}
			if first != 200 {
				want = append(want, "https://codeload.github.com"+path)
			}
			if !slices.Equal(calls, want) || p.Integrity != "catalog" || p.ArchiveSHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) || p.LicenseSHA256 == p.ArchiveSHA256 || !p.Noncommercial ||
				(first == 200 && !mirrorLabel.MatchString(p.DownloadSource)) || (first != 200 && p.DownloadSource != "github") {
				t.Fatal("wrong source, pins or consent", calls)
			}
			args := map[string]any{"domain": p.Domain, "yes": true, "ref": p.Commit, "approved_commit": p.Commit, "approved_license_sha256": p.LicenseSHA256, "approved_archive_sha256": p.ArchiveSHA256}
			c.Activate = func(a Activation) error {
				if !a.FirstInstall || a.ConfigFlow {
					t.Fatal("invalid activation")
				}
				return nil
			}
			if _, err := c.Do(t.Context(), "install", args); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(c.root, "engine", "custom_components", p.Domain, provenance))
			var record Plan
			if err != nil || bytes.Contains(b, []byte("private-dir")) || json.Unmarshal(b, &record) != nil || record.DownloadSource != p.DownloadSource || record.ArchiveSHA256 != p.ArchiveSHA256 || record.Integrity != "catalog" {
				t.Fatal("incorrect provenance")
			}
		})
	}
}

func TestArchiveFailureStopsBeforeFallbackOrActivation(t *testing.T) {
	data := fixture(t, "", 0)
	for _, problem := range []string{"digest", "html", "size", "redirect", "401", "different approval", "wrong commit", "wrong repo", "timeout"} {
		t.Run(problem, func(t *testing.T) {
			c := pinnedFixture(t, data)
			c.Activate = func(Activation) error { t.Fatal("activated"); return nil }
			calls := 0
			c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "mirror.invalid" {
					t.Fatal("unsafe fallback or redirect")
				}
				res := response(200, data)
				switch problem {
				case "digest":
					return response(200, fixture(t, "custom_components/fixture_lamp/extra.py", 0600)), nil
				case "html":
					res.Header.Set("Content-Type", "text/html")
				case "size":
					res.ContentLength = maxDownload + 1
				case "redirect":
					res.StatusCode = 302
					res.Header.Set("Location", "https://other.invalid")
				case "401":
					res.StatusCode = 401
				case "timeout":
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return res, nil
			})
			args := map[string]any{"domain": "fixture_lamp", "yes": true, "approved_commit": fixtureSHA, "approved_license_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("Personal use only. Test license text."))), "approved_archive_sha256": fmt.Sprintf("%x", sha256.Sum256(data))}
			want := 1
			switch problem {
			case "wrong commit":
				args["ref"] = strings.Repeat("a", 40)
				want = 0
			case "wrong repo":
				args["repository"] = "https://github.com/other/fixture"
				want = 0
			case "different approval":
				args["approved_archive_sha256"] = strings.Repeat("0", 64)
			case "timeout":
				t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", mirrorBase)
				c.client.Timeout = 50 * time.Millisecond
			}
			_, err := c.Do(t.Context(), "install", args)
			if err == nil || calls != want || strings.Contains(err.Error(), "private-dir") || (want == 1 && !strings.Contains(err.Error(), "mirror-1")) {
				t.Fatalf("calls %d error %v", calls, err)
			}
			if _, err := os.Stat(filepath.Join(c.root, "engine")); !os.IsNotExist(err) {
				t.Fatal("published failed download")
			}
		})
	}
}

func TestLegacyGitHubPreviewBindsEntireZIP(t *testing.T) {
	c := New(t.TempDir())
	args := map[string]any{"domain": "fixture_lamp", "repository": fixtureRepo, "ref": fixtureSHA, "dry_run": true}
	t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", mirrorBase)
	data := fixture(t, "", 0)
	calls := 0
	c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "codeload.github.com" {
			t.Fatal("unpinned mirror")
		}
		return response(200, data), nil
	})
	if _, err := c.Do(t.Context(), "install", args); err == nil || calls != 0 {
		t.Fatal("implicit fallback")
	}
	t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", mirrorBase+",github")
	raw, err := c.Do(t.Context(), "install", args)
	if err != nil {
		t.Fatal(err)
	}
	p := raw.(Plan)
	if p.Integrity != "github-preview" || p.DownloadSource != "github" {
		t.Fatal("wrong integrity")
	}
	args["dry_run"] = false
	args["yes"] = true
	args["approved_commit"] = p.Commit
	args["approved_license_sha256"] = p.LicenseSHA256
	if _, err = c.Do(t.Context(), "install", args); err == nil || calls != 1 {
		t.Fatal("accepted license-only approval")
	}
	args["approved_archive_sha256"] = p.ArchiveSHA256
	data = fixture(t, "custom_components/fixture_lamp/new.py", 0600)
	if _, err = c.Do(t.Context(), "install", args); err == nil || calls != 2 {
		t.Fatal("changed code with unchanged license accepted")
	}
}

func TestSourceAndPinValidation(t *testing.T) {
	for _, raw := range []string{"http://mirror.invalid", "https://private-dir@example.org", "https://example.org/?private-dir", "https://example.org/#private-dir", "github,", "https://example.org/../path", "github,github,github,github,github"} {
		t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", raw)
		if _, err := archiveSources(true); err == nil || strings.Contains(err.Error(), "private-dir") {
			t.Fatal("invalid or unredacted source")
		}
	}
	for _, pin := range []string{"null", `""`, `"bad"`, `"ABC"`} {
		c := New(t.TempDir())
		body := fmt.Sprintf(`{"integrations":[{"domain":"fixture_lamp","repository":%q,"version":%q,"archive_sha256":%s}]}`, fixtureRepo, fixtureSHA, pin)
		if err := os.WriteFile(filepath.Join(c.root, "catalog.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.community(); err == nil {
			t.Fatal("invalid pin")
		}
	}
	for _, domain := range []string{"seenzus_loader", "seenzus_bridge", "mqtt"} {
		if !reserved(domain) {
			t.Fatal("unreserved", domain)
		}
	}
}

func TestCanceledDownload(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := pinnedFixture(t, fixture(t, "", 0))
	c.client.Transport = transport(func(*http.Request) (*http.Response, error) { t.Fatal("request after cancellation"); return nil, nil })
	if _, err := c.Do(ctx, "install", map[string]any{"domain": "fixture_lamp", "dry_run": true}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTrustedDigestDoesNotBypassZIPInspection(t *testing.T) {
	for name, data := range map[string][]byte{
		"error page":   []byte("<html>login required</html>"),
		"traversal":    fixture(t, "custom_components/fixture_lamp/../other", 0600),
		"link":         fixture(t, "custom_components/fixture_lamp/other", os.ModeSymlink|0777),
		"wrong commit": bytes.ReplaceAll(fixture(t, "", 0), []byte(fixtureSHA), bytes.Repeat([]byte("a"), 40)),
	} {
		t.Run(name, func(t *testing.T) {
			c := pinnedFixture(t, data)
			calls := 0
			c.client.Transport = transport(func(*http.Request) (*http.Response, error) {
				calls++
				return response(200, data), nil
			})
			_, err := c.Do(t.Context(), "install", map[string]any{"domain": "fixture_lamp", "dry_run": true})
			if err == nil || calls != 1 || !strings.Contains(err.Error(), "mirror-1") {
				t.Fatalf("calls %d, err %v", calls, err)
			}
		})
	}
}

func TestCatalogChangeCannotOverwriteInstalledCommit(t *testing.T) {
	data := fixture(t, "", 0)
	c := pinnedFixture(t, data)
	c.client.Transport = transport(func(*http.Request) (*http.Response, error) {
		return response(200, data), nil
	})
	install := func(commit string) error {
		_, err := c.Do(t.Context(), "install", map[string]any{
			"domain": "fixture_lamp", "yes": true, "approved_commit": commit,
			"approved_license_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("Personal use only. Test license text."))),
			"approved_archive_sha256": fmt.Sprintf("%x", sha256.Sum256(data)),
		})
		return err
	}
	if err := install(fixtureSHA); err != nil {
		t.Fatal(err)
	}
	next := strings.Repeat("a", 40)
	data = bytes.ReplaceAll(data, []byte(fixtureSHA), []byte(next))
	body := fmt.Sprintf(`{"integrations":[{"domain":"fixture_lamp","repository":%q,"version":%q,"archive_sha256":"%x"}]}`, fixtureRepo, next, sha256.Sum256(data))
	if err := os.WriteFile(filepath.Join(c.root, "catalog.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := install(next); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatal("overwrite", err)
	}
	b, err := os.ReadFile(filepath.Join(c.root, "engine", "custom_components", "fixture_lamp", provenance))
	var record Plan
	if err != nil || json.Unmarshal(b, &record) != nil || record.Commit != fixtureSHA {
		t.Fatal("original approval lost")
	}
}
