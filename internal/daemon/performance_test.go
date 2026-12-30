package daemon

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/service"
)

func TestManagedServiceIdentity(t *testing.T) {
	rows := []map[string]any{
		{"entry_id": "local", "domain": "mqtt"},
		{"entry_id": "retained", "domain": "matter"},
		{"entry_id": "external", "domain": "mqtt", "title": "mosquitto", "managed_by_service": "mosquitto"},
		{"entry_id": "local", "domain": "xiaomi_home"},
		{"entry_id": "fake", "domain": "mqtt"},
	}
	markManaged(rows, engine.ServiceStates{"mosquitto": {EntryID: "local", Enabled: true}, "matter-server": {EntryID: "retained"}, "other": {EntryID: "fake", Enabled: true}})
	for i, want := range []any{"mosquitto", "matter-server", nil, nil, nil} {
		if got := rows[i]["managed_by_service"]; got != want {
			t.Errorf("row %d got %v want %v", i, got, want)
		}
	}
}

// Re-exec only the temporary copy selected through this test process's PATH.
func TestMain(m *testing.M) {
	if dir := os.Getenv("SEENZUS_GATEWAY_TEST_PS_DIR"); dir != "" && strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "docker" {
		f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(1)
		}
		fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
		f.Close()
		if _, err := os.Stat(filepath.Join(dir, "block")); err == nil {
			time.Sleep(time.Minute)
		}
		fmt.Println("mosquitto\nunknown\nseenzus-gateway-engine")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeCompanionDocker(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "docker")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(bin, data, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("SEENZUS_GATEWAY_TEST_PS_DIR", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	if path, err := engine.DockerPath(); err != nil || !strings.EqualFold(bin, path) {
		t.Skip("protected Docker selection ignores test PATH")
	}
	return dir
}

func TestNativeStatusWithoutDocker(t *testing.T) {
	dir := fakeCompanionDocker(t)
	s, _ := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	for _, backend := range []string{"wsl2", "lima-vz", "podman"} {
		s.bootBackend = backend
		for _, section := range []string{"services", "all"} {
			v, err := s.gateway(t.Context(), section)
			if err != nil {
				t.Fatal(err)
			}
			if rows, ok := v.(map[string]any)["services"].([]map[string]any); !ok || rows == nil || len(rows) != 0 {
				t.Errorf("%s %s should return an empty services array", backend, section)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Fatal("native status invoked Docker")
	}
}

func TestCompanionReadLatency(t *testing.T) {
	dir := fakeCompanionDocker(t)
	s, a := entryFixture(t)
	availabilitytest.Enable(t, s.root)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	s.sessions.DefaultLanguage = ""
	calls := func() string { b, _ := os.ReadFile(filepath.Join(dir, "calls")); return string(b) }
	expected := "ps --filter label=com.docker.compose.project=" + s.client.Project() + " --filter status=running --format " + `{{.Label "com.docker.compose.service"}}` + "\n"
	listed, err := service.Run(t.Context(), s.client, "list", nil)
	if err != nil || calls() != expected {
		t.Fatalf("standalone err=%v calls=%q", err, calls())
	}
	rows := listed.([]map[string]any)
	if len(rows) != 3 {
		t.Fatal(len(rows))
	}
	for _, row := range rows {
		if row["running"] != (row["name"] == "mosquitto") || row["running_unknown"] != nil {
			t.Fatal(row)
		}
	}
	s.companions = s.client.WatchCompanions(t.Context())
	defer s.companions.Close()
	s.companions.WaitFirst(t.Context())
	var times []time.Duration
	for range 101 {
		start := time.Now()
		_, err := s.gateway(t.Context(), "services")
		times = append(times, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(times)
	t.Logf("gateway services (101 warm reads): p50=%v p95=%v", times[50], times[95])
	if times[50] >= 50*time.Millisecond || calls() != expected+expected {
		t.Fatal("warm read budget exceeded or extra ps")
	}
	if err := os.WriteFile(filepath.Join(dir, "block"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.companions.Changed(nil)
	deadline := time.Now().Add(8 * time.Second)
	for calls() != strings.Repeat(expected, 3) {
		if time.Now().After(deadline) {
			t.Fatal("refresh did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	web := webReader(t, s, a.Admin)
	start := time.Now()
	s.client.ServiceMu.Lock()
	done := make(chan int, 1)
	go func() {
		w := entryResponse(s, web("command", map[string]any{"group": "gateway", "action": "status", "args": map[string]string{"section": "all"}}))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "running_unknown") {
			done <- 0
			return
		}
		w = entryResponse(s, web("session", map[string]string{"action": "start", "kind": "integration", "domain": "xiaomi_home"}))
		if !strings.Contains(w.Body.String(), "auth_url") {
			done <- 0
			return
		}
		done <- w.Code
	}()
	select {
	case code := <-done:
		s.client.ServiceMu.Unlock()
		if code != 200 {
			t.Fatal("missing gateway status or authorization link")
		}
		t.Logf("gateway all + auth start during blocked ps: %v", time.Since(start))
	case <-time.After(4 * time.Second):
		s.client.ServiceMu.Unlock()
		<-done
		t.Fatal("gateway/auth waited for refresh or ServiceMu")
	}
}

func webReader(t *testing.T, s *Server, token string) func(string, any) *http.Request {
	login := entryResponse(s, entryReq(localOrigin, "/api/web/login", map[string]string{"token": token}, true))
	proof := entryData(t, login)["proof"]
	cookie := login.Result().Cookies()[0]
	return func(path string, body any) *http.Request {
		r := entryReq(localOrigin, "/api/web/"+path, body, true)
		r.AddCookie(cookie)
		r.Header.Set("X-seenzus-gateway-Session-Proof", proof)
		return r
	}
}

func TestClientReadConcurrency(t *testing.T) {
	for _, op := range []string{"device list", "device get", "device history", "integration search", "integration list", "service list", "connector status", "backup list", "gateway status", "auth status", "update status", "update check"} {
		g, a, _ := strings.Cut(op, " ")
		if !readCommand(g, a) {
			t.Errorf("exclusive read: %s", op)
		}
	}
	for _, op := range []string{"auth start", "auth submit", "service disable", "service enable", "backup restore", "connector bind", "device call", "unknown action"} {
		g, a, _ := strings.Cut(op, " ")
		if readCommand(g, a) {
			t.Errorf("unprotected mutation: %s", op)
		}
	}
	s, a := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	web := webReader(t, s, a.Admin)
	session, err := s.sessions.Create(t.Context(), "local-admin", localOrigin, authsession.Request{Kind: "connector"})
	if err != nil {
		t.Fatal(err)
	}
	mcp := func(name string, args any) *http.Request {
		r := entryReq(localOrigin, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}, false)
		r.Header.Set("Authorization", "Bearer "+a.Admin)
		r.Header.Set("Accept", "application/json")
		return r
	}
	var requests []*http.Request
	for range 8 {
		requests = append(requests,
			web("me", map[string]string{}),
			web("session", map[string]string{"action": "view", "session_id": session.SessionID}),
			web("command", map[string]any{"group": "gateway", "action": "status", "args": map[string]string{"section": "integrations"}}),
			mcp("seenzus_gateway_search_integrations", map[string]string{"query": "mqtt"}),
			mcp("seenzus_gateway_list_devices", map[string]string{}),
			mcp("seenzus_gateway_connect_integration", map[string]string{"operation": "status", "session_id": session.SessionID}))
	}
	s.gate.RLock() // another HTTP reader must not exclude any of these
	done := make(chan int, len(requests))
	for _, r := range requests {
		go func() { w := entryResponse(s, r); done <- w.Code }()
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for i := range requests {
		select {
		case code := <-done:
			if code != 200 {
				t.Errorf("unexpected HTTP %d", code)
			}
		case <-timer.C:
			s.gate.RUnlock()
			for range requests[i:] {
				<-done
			}
			t.Fatal("readers blocked behind shared gate")
		}
	}
	s.gate.RUnlock()
}

// Signal when WaitCLI detaches its bounded context, before ServeHTTP can
// acquire the gate. The parent itself never expires during this request.
type coldListContext struct {
	context.Context
	done     chan struct{}
	detached chan struct{}
}

func (c coldListContext) Done() <-chan struct{} { return c.done }
func (c coldListContext) AfterFunc(func()) func() bool {
	return func() bool {
		select {
		case c.detached <- struct{}{}:
		default:
		}
		return true
	}
}

func TestColdCLIRechecksAfterGate(t *testing.T) {
	s, auth := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	if _, err := engine.DockerPath(); err == nil {
		t.Skip("protected Docker selection ignores test PATH")
	}
	s.companions = s.client.WatchCompanions(t.Context())
	defer s.companions.Close()
	list := func() *http.Request {
		r := entryReq(localOrigin, "/v1/service/list", map[string]any{}, false)
		r.Header.Set("Authorization", "Bearer "+auth.Admin)
		return r
	}
	if w := entryResponse(s, list()); w.Code != 503 || !strings.Contains(w.Body.String(), "docker_unavailable") {
		t.Fatalf("missing cold failure: HTTP %d", w.Code)
	}
	r := list()
	ctx := coldListContext{r.Context(), make(chan struct{}), make(chan struct{}, 1)}
	s.gate.Lock()
	done := make(chan bool, 1)
	go func() {
		w := entryResponse(s, r.WithContext(ctx))
		done <- w.Code == 200 && strings.Contains(w.Body.String(), "running_unknown")
	}()
	select {
	case <-ctx.detached:
		// The retry failed, but a concurrent up invalidates it before unlock.
		s.companions.Changed(nil)
		s.gate.Unlock()
	case <-time.After(5 * time.Second):
		s.gate.Unlock()
		<-done
		t.Fatal("cold retry blocked on the gate")
	}
	if !<-done {
		t.Fatal("stale cold failure won over the published snapshot")
	}
}
