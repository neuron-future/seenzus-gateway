package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type offlineRuntime struct {
	engine.Runtime
	attempts int
}

func (o *offlineRuntime) Start(context.Context) error { o.attempts++; return errors.New("offline") }
func (*offlineRuntime) Info() engine.RuntimeInfo {
	return engine.RuntimeInfo{Backend: "fixture", State: "unknown"}
}

func TestR1CommittedOfflineControl(t *testing.T) {
	s, a := entryFixture(t)
	if e := config.Update(s.root, func(c *config.Settings) { c.Backend = "fixture"; c.Generation = "installed"; c.Desired = true }); e != nil {
		t.Fatal(e)
	}
	if e := s.reset(); e != nil {
		t.Fatal(e)
	}
	defer s.sessions.Close()
	cfg, e := config.Load(s.root)
	if e != nil {
		t.Fatal(e)
	}
	exe := filepath.Join(t.TempDir(), "gateway")
	receipt := exe + ".install.json"
	save := func(installing bool, phase, pending string) {
		b, _ := json.Marshal(map[string]any{"Binary": exe, "Data": s.root, "Scope": "user", "Backend": cfg.Backend, "Installing": installing})
		if e := os.WriteFile(receipt, b, 0600); e != nil {
			t.Fatal(e)
		}
		dir := receipt + ".runtime"
		if e := os.MkdirAll(dir, 0700); e != nil {
			t.Fatal(e)
		}
		if e := config.WritePrivate(dir, "deployment.json", map[string]any{"Identity": cfg.InstallID, "Phase": phase, "Pending": pending, "Active": strings.Repeat("a", 64), "Backend": cfg.Backend}); e != nil {
			t.Fatal(e)
		}
	}
	for _, state := range []struct {
		installing     bool
		phase, pending string
	}{{true, "ready", ""}, {false, "trial", "candidate"}, {false, "activating", ""}, {false, "ready", "pending"}} {
		save(state.installing, state.phase, state.pending)
		if !supervisedStartup(exe, s.root, cfg) {
			t.Fatal("trial/upgrade must fail closed")
		}
	}
	save(false, "ready", "")
	offline := &offlineRuntime{Runtime: s.runtime}
	s.runtime = offline
	if s.start(t.Context()) == nil || supervisedStartup(exe, s.root, cfg) || !fatalStartup(s.root, cfg, true) || s.startupReady.Load() {
		t.Fatal("startup policy")
	}
	if w := entryResponse(s, httptest.NewRequest("GET", localOrigin+"/", nil)); w.Code != 200 {
		t.Fatal("local Web", w.Code)
	}
	for _, path := range []string{"/v1/doctor", "/v1/status"} {
		r := httptest.NewRequest("GET", localOrigin+path, nil)
		if entryResponse(s, r).Code != 401 {
			t.Fatal("unauthenticated access")
		}
		r.Header.Set("Authorization", "Bearer "+a.Read)
		w := entryResponse(s, r)
		if w.Code != 200 || path == "/v1/doctor" && !strings.Contains(w.Body.String(), "\"engine_api\":\"offline\"") {
			t.Fatal("offline diagnostics", w.Code)
		}
	}
	up := func(credential string) int {
		r := entryReq(localOrigin, "/v1/up", map[string]any{}, false)
		r.Header.Set("Authorization", "Bearer "+credential)
		return entryResponse(s, r).Code
	}
	if up(a.Read) != 403 || offline.attempts != 1 {
		t.Fatal("unauthorized recovery")
	}
	up(a.Admin)
	if offline.attempts != 2 || s.startupReady.Load() {
		t.Fatal("recovery unavailable or false readiness")
	}
}
