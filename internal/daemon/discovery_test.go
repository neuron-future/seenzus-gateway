package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type discoveryFixture struct {
	t         *testing.T
	response  any
	restarted bool
	wsErr     error
	available bool
	ws, rest  int
	onREST    func()
}

func (f *discoveryFixture) WS(ctx context.Context, cmd string, fields map[string]any) (any, error) {
	f.ws++
	want := "seenzus_loader/discover"
	if f.restarted {
		want = "seenzus_loader/verify_flow"
	}
	if _, ok := ctx.Deadline(); !ok || cmd != want || len(fields) != 1 || fields["domain"] != "fixture_light" {
		f.t.Fatal("unexpected discovery request")
	}
	if f.wsErr != nil {
		return nil, f.wsErr
	}
	if f.response == nil {
		return nil, errors.New("old engine")
	}
	return f.response, nil
}

func (f *discoveryFixture) REST(_ context.Context, method, path string, body any) (any, error) {
	f.rest++
	if method != "GET" || path != "/api/config/config_entries/flow_handlers" || body != nil {
		f.t.Fatal("must never start a test flow during installation")
	}
	if f.available {
		if f.onREST != nil {
			f.onREST()
		}
		return []any{"other", "fixture_light"}, nil
	}
	return []any{"other"}, nil
}

func TestActivationCompletionIntegrity(t *testing.T) {
	const domain = "fixture_light"
	commit := strings.Repeat("a", 40)
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	for name, body := range map[string]string{
		"LICENSE": "Fixture license", "__init__.py": "# original", "config_flow.py": "# fixture",
		"manifest.json": `{"domain":"fixture_light","version":"1","config_flow":true}`,
	} {
		w, err := z.Create("fixture-" + commit + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", "github")
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	http.DefaultTransport = pairTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archive.Bytes()))}, nil
	})
	for _, tc := range []struct {
		name            string
		restart, change bool
		legacy          bool
	}{
		{name: "probe changed", change: true},
		{name: "restart and resync changed", restart: true, change: true},
		{name: "probe clean"},
		{name: "restart and resync clean", restart: true},
		{name: "legacy loader then missing dependency", restart: true, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			c := catalog.New(root)
			s := &Server{client: &engine.Client{}, ctx: t.Context()}
			c.BeginActivation = s.beginIntegrationActivation
			request, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			args := map[string]any{"domain": domain, "repository": "https://github.com/example/fixture", "ref": commit, "dry_run": true}
			raw, err := c.Do(request, "install", args)
			if err != nil {
				t.Fatal(err)
			}
			p := raw.(catalog.Plan)
			args["dry_run"], args["yes"] = false, true
			args["approved_commit"], args["approved_license_sha256"], args["approved_archive_sha256"] = p.Commit, p.LicenseSHA256, p.ArchiveSHA256
			complete := func() {
				disconnect()
				if tc.change {
					file := filepath.Join(root, "engine", "custom_components", domain, "__init__.py")
					if err := os.WriteFile(file, []byte("# modified"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			f := &discoveryFixture{t: t, available: true}
			if !tc.restart {
				f.response = map[string]any{"domain": domain, "ready": true, "flow_imported": true}
				f.onREST = complete
			} else if tc.legacy {
				f.response = map[string]any{"domain": domain, "ready": true}
			}
			restarted := false
			c.Activate = func(a catalog.Activation) error {
				if _, bounded := a.Context.Deadline(); !bounded || s.client.ServiceMu.TryLock() {
					t.Fatal("activation needs a deadline and engine lock")
				}
				return activatePublished(a.Context, a, f, func(context.Context) error {
					restarted = true
					f.restarted = true
					if tc.legacy && a.FirstInstall {
						f.wsErr = engine.ErrUnknownCommand
					} else if !tc.legacy {
						f.response = map[string]any{"domain": domain, "ready": true, "flow_imported": true}
					}
					complete()
					return nil
				})
			}
			result, err := c.Do(request, "install", args)
			if !s.client.ServiceMu.TryLock() {
				t.Fatal("engine lock not released")
			}
			s.client.ServiceMu.Unlock()
			if tc.legacy {
				// REST always advertises the domain. Neither an unsupported
				// command nor an upgraded helper's failed import consumes pending.
				for attempt := range 2 {
					pending, statErr := catalog.ActivationPending(root, domain)
					var fault *config.Fault
					if result != nil || !errors.As(err, &fault) || fault.Code != "activation_pending" ||
						!pending || statErr != nil || !restarted || f.rest != 0 || f.ws != 2+attempt {
						t.Fatalf("attempt %d: pending=%v (%v), WS %d REST %d: %v", attempt, pending, statErr, f.ws, f.rest, err)
					}
					f.wsErr = nil
					f.response = map[string]any{"domain": domain, "ready": true, "flow_imported": attempt == 1}
					restarted = false
					result, err = c.Do(t.Context(), "install", args)
				}
			}
			wantWS, wantREST := 1, 1
			if tc.restart {
				if tc.change {
					wantREST = 0
				} else {
					wantWS = 2
				}
			}
			if tc.legacy {
				wantWS = 4
			}
			if f.ws != wantWS || f.rest != wantREST || restarted != tc.restart || request.Err() == nil {
				t.Fatalf("unexpected activation path: WS %d REST %d restart %v err %v", f.ws, f.rest, restarted, err)
			}
			pending, statErr := catalog.ActivationPending(root, domain)
			var fault *config.Fault
			if tc.change {
				if result != nil || !errors.As(err, &fault) || fault.Code != "pending_integrity_failed" || !pending || statErr != nil {
					t.Fatalf("changed installation: success=%v err=%v pending=%v (%v)", result != nil, err, pending, statErr)
				}
			} else if err != nil || !result.(catalog.Plan).Installed || pending || statErr != nil {
				t.Fatalf("clean installation: err=%v pending=%v (%v)", err, pending, statErr)
			}
		})
	}
}

func TestDiscoverOrRestart(t *testing.T) {
	ready := map[string]any{"domain": "fixture_light", "ready": true, "flow_imported": true}
	legacy := map[string]any{"domain": "fixture_light", "ready": true}
	failed := map[string]any{"domain": "fixture_light", "ready": false, "flow_imported": false}
	for _, tc := range []struct {
		name                                                        string
		response, after                                             any
		afterErr                                                    error
		missing, retry, noFlow, restartFails, stillMissing, wantErr bool
		wantWS, wantREST, wantRestart                               int
	}{
		{name: "new", response: ready, wantWS: 1, wantREST: 1},
		{name: "manifest only", response: legacy, after: ready, wantWS: 2, wantREST: 1, wantRestart: 1},
		{name: "legacy helper", response: legacy, afterErr: engine.ErrUnknownCommand, wantWS: 2, wantRestart: 1, wantErr: true},
		{name: "manifest only after restart", response: legacy, after: legacy, wantWS: 2, wantRestart: 1, wantErr: true},
		{name: "cold import fixed by restart", response: failed, after: ready, wantWS: 2, wantREST: 1, wantRestart: 1},
		{name: "missing dependency after restart", response: failed, after: failed, wantWS: 2, wantRestart: 1, wantErr: true},
		{name: "transport failure after restart", afterErr: errors.New("timeout"), wantWS: 2, wantRestart: 1, wantErr: true},
		{name: "wrong domain", response: map[string]any{"domain": "other", "ready": true, "flow_imported": true}, after: ready, wantWS: 2, wantREST: 1, wantRestart: 1},
		{name: "not discovered", response: ready, missing: true, after: ready, wantWS: 2, wantREST: 2, wantRestart: 1},
		{name: "pending", retry: true, after: ready, wantWS: 1, wantREST: 1, wantRestart: 1},
		{name: "no config flow", noFlow: true, wantRestart: 1},
		{name: "restart failed", restartFails: true, wantWS: 1, wantRestart: 1, wantErr: true},
		{name: "still unavailable", stillMissing: true, after: ready, wantWS: 2, wantREST: 1, wantRestart: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &discoveryFixture{t: t, response: tc.response, available: !tc.missing}
			a := catalog.Activation{Domain: "fixture_light", ConfigFlow: !tc.noFlow, FirstInstall: !tc.retry}
			restarts := 0
			err := activatePublished(t.Context(), a, f, func(context.Context) error {
				restarts++
				if tc.restartFails {
					return errors.New("restart failed")
				}
				f.restarted, f.response, f.wsErr, f.available = true, tc.after, tc.afterErr, !tc.stillMissing
				return nil
			})
			if (err != nil) != tc.wantErr || f.ws != tc.wantWS || f.rest != tc.wantREST || restarts != tc.wantRestart {
				t.Fatalf("WS %d REST %d restart %d: %v", f.ws, f.rest, restarts, err)
			}
		})
	}
}

func TestVerifyBeforeDiscoveryAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		first      bool
		failAt, ws int
	}{
		{"changed while waiting for lock", true, 1, 0},
		{"changed during probe", true, 2, 1},
		{"changed before pending restart", false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &discoveryFixture{t: t}
			changed := errors.New("changed")
			checks := 0
			a := catalog.Activation{Domain: "fixture_light", FirstInstall: tc.first, ConfigFlow: true, Verify: func(context.Context) error {
				checks++
				if checks == tc.failAt {
					return changed
				}
				return nil
			}}
			err := activatePublished(t.Context(), a, f, func(context.Context) error { t.Fatal("restart after failed verification"); return nil })
			if !errors.Is(err, changed) || checks != tc.failAt || f.ws != tc.ws {
				t.Fatal("wrong verification boundary", err, checks, f.ws)
			}
		})
	}
}
