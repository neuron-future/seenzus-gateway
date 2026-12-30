package authsession

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type githubFixture func(*http.Request) (*http.Response, error)

func (f githubFixture) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestResumePendingAuthorization(t *testing.T) {
	const domain = "fixture_lamp"
	for _, scenario := range []string{"offline", "moved_HEAD"} {
		t.Run(domain+"/"+scenario, func(t *testing.T) {
			root := t.TempDir()
			availabilitytest.Enable(t, root)
			if err := os.WriteFile(filepath.Join(root, "catalog.json"), []byte(`{"integrations":[{"domain":"fixture_lamp","repository":"https://github.com/example/fixture","version":"HEAD","license":"Fixture"}]}`), 0600); err != nil {
				t.Fatal(err)
			}
			commit := strings.Repeat("a", 40)
			var buf bytes.Buffer
			z := zip.NewWriter(&buf)
			for name, text := range map[string]string{"LICENSE": "Local license", "manifest.json": fmt.Sprintf(`{"domain":%q,"version":"1.0"}`, domain), "__init__.py": "# fixture"} {
				w, err := z.Create("test-" + commit + "/" + name)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(w, text); err != nil {
					t.Fatal(err)
				}
			}
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			original := http.DefaultTransport
			defer func() { http.DefaultTransport = original }()
			retry := false
			requests, activations, flows := 0, 0, 0
			http.DefaultTransport = githubFixture(func(r *http.Request) (*http.Response, error) {
				head := commit
				if retry {
					requests++
					if scenario == "offline" {
						return nil, errors.New("offline")
					}
					head = strings.Repeat("b", 40)
				}
				var body io.Reader
				switch r.URL.Host {
				case "github.com":
					line := head + " HEAD\n"
					body = strings.NewReader(fmt.Sprintf("001e# service=git-upload-pack\n0000%04x%s0000", 4+len(line), line))
				case "codeload.github.com":
					body = bytes.NewReader(buf.Bytes())
				default:
					t.Fatal("unexpected upstream")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}, nil
			})
			m := New(root, 41000, guarded(t, func(ctx context.Context, g, a string, args object) (any, error) {
				switch g + "/" + a {
				case "device/list":
					return []object{}, nil
				case "integration/search", "integration/install":
					c := catalog.New(root)
					c.Activate = func(catalog.Activation) error {
						activations++
						if activations == 1 {
							return errors.New("engine restart interrupted")
						}
						return nil
					}
					return c.Do(ctx, a, args)
				case "integration/connect":
					if activations != 2 || args["domain"] != domain {
						t.Fatal("flow before activation")
					}
					if pending, err := catalog.ActivationPending(root, domain); err != nil || pending {
						t.Fatal("pending at flow start", err)
					}
					flows++
					return object{"type": "form", "flow_id": "fixture", "step_id": "user"}, config.NewError(3, "flow_input_required", "fixture")
				}
				t.Fatal(g, a)
				return nil, nil
			}))
			defer m.Close()
			m.DefaultLanguage = "zh-Hans"
			authorize := func() View {
				p := start(t, m, Request{Kind: "integration", Domain: domain})
				v, err := m.View("browser", p.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				v = submit(t, m, p.SessionID, v.Revision, "start", nil)
				if v.Stage != "license" || v.License == nil || v.License.Commit != commit || v.License.Text != "Local license" {
					t.Fatalf("wrong license preview, got %s", v.Stage)
				}
				return submit(t, m, p.SessionID, v.Revision, "confirm", nil)
			}
			if v := authorize(); v.State != "failed" || activations != 1 || flows != 0 {
				t.Fatalf("expected interruption, got %s", v.State)
			}
			if pending, err := catalog.ActivationPending(root, domain); err != nil || !pending {
				t.Fatal("missing pending marker", err)
			}
			retry = true
			if v := authorize(); v.Stage != "form" || requests != 0 || activations != 2 || flows != 1 {
				t.Fatalf("retry stage=%s requests=%d activations=%d flows=%d", v.Stage, requests, activations, flows)
			}
		})
	}
}

// The OAuth fixtures supply their own synthetic flows without installing code.
func verifiedFixture(context.Context, string) error { return nil }

func TestXiaomiRejectsUntrustedLicense(t *testing.T) {
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	requests := 0
	http.DefaultTransport = githubFixture(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "raw.githubusercontent.com" || !strings.HasSuffix(r.URL.Path, "/LICENSE.md") {
			t.Fatal("download before approval")
		}
		requests++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("Local license"))}, nil
	})
	m := New(root, 41000, guarded(t, func(ctx context.Context, g, a string, args object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			return []object{}, nil
		case "integration/search", "integration/install":
			if a == "install" && args["dry_run"] != true {
				t.Fatal("unapproved installation")
			}
			return catalog.New(root).Do(ctx, a, args)
		}
		t.Fatal("flow before activation", g, a)
		return nil, nil
	}))
	defer m.Close()
	m.DefaultLanguage = "zh-Hans"
	for _, agent := range []bool{false, true} {
		v, err := m.Create(t.Context(), "owner", base, Request{Kind: "integration", Domain: "xiaomi_home", Agent: agent})
		if err != nil || v.State != "failed" || requests != 1 {
			t.Fatal("unexpected license result", err, v.State, requests)
		}
		requests = 0
	}
}
