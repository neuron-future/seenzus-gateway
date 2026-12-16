package authsession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestGatewayRemoteXiaomi(t *testing.T) {
	for _, mode := range []string{"manual", "lan", "race", "race-local-first", "race-cloud-first", "revoked"} {
		t.Run(mode, func(t *testing.T) { gatewayRemoteXiaomi(t, mode) })
	}
}

func gatewayRemoteXiaomi(t *testing.T, mode string) {
	const owner = "conversation"
	const state = "synthetic-return-state"
	const path = "/api/webhook/fixture"
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	var callbacks, refresh atomic.Int32
	received, resume := make(chan struct{}, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	probing, advance := make(chan struct{}), make(chan struct{})
	unblockProbe := sync.OnceFunc(func() { close(advance) })
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.URL.Query().Get("code") != "a&b" || r.URL.Query().Get("state") != state {
			t.Error("wrong callback")
			w.WriteHeader(400)
			return
		}
		callbacks.Add(1)
		if mode == "race-local-first" || mode == "race-cloud-first" {
			received <- struct{}{}
			<-resume
		}
	}))
	defer receiver.Close()
	login := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"state": {state}, "redirect_uri": {"http://homeassistant.local:8123" + path}, "response_type": {"code"}}.Encode()
	license := "fixture terms"
	hash := sha256.Sum256([]byte(license))
	commit := strings.Repeat("b", 40)
	var gate sync.Mutex
	phase := 0
	m := New(root, receiver.Listener.Addr().(*net.TCPAddr).Port, func(ctx context.Context, group, action string, a object) (any, error) {
		switch group + "/" + action {
		case "device/list":
			return []object{}, nil
		case "integration/search":
			return []object{{"domain": "xiaomi_home", "source": "community"}}, nil
		case "integration/install":
			if a["dry_run"] == true {
				return object{"license_url": "https://example.invalid/license", "license_text": license, "commit": commit, "license_sha256": hex.EncodeToString(hash[:])}, nil
			}
			if a["approved_commit"] != commit || a["approved_license_sha256"] != hex.EncodeToString(hash[:]) || a["yes"] != true {
				t.Error("unpinned install")
			}
			return object{"installed": true}, nil
		case "integration/connect":
			phase++
			switch phase {
			case 1:
				if err := config.WritePrivate(root, "flow-auth-fixture.json", object{"url": login}); err != nil {
					t.Error(err)
				}
				return object{"type": "external", "flow_id": "fixture", "step_id": "oauth"}, nil
			case 2:
				if mode == "lan" {
					close(probing)
					<-advance
				}
				return object{"type": "form", "flow_id": "fixture", "step_id": "homes_select", "fields": []object{
					{"name": "home_infos", "type": "multi_select", "options": object{"private_id": "Home"}},
					{"name": "area_name_rule", "type": "select", "options": object{"room": "Room"}, "default": "room"},
					{"name": "advanced_options", "type": "boolean"},
				}}, nil
			case 3:
				data := mapAt(a["data"])
				choices, _ := data["home_infos"].([]any)
				if len(choices) != 1 || choices[0] != "private_id" || data["advanced_options"] != false || data["area_name_rule"] != "room" {
					t.Error("home scope lost")
				}
				return object{"type": "progress_done", "flow_id": "fixture"}, config.NewError(4, "flow_pending", "pending")
			case 4:
				if a["data"] != nil || a["flow_id"] != "fixture" {
					t.Error("replayed home choices")
				}
				return object{"state": "loaded", "entry_id": "entry"}, nil
			}
		}
		t.Error("unexpected engine request", group, action)
		return nil, invalid()
	}, &gate)
	defer m.Close()
	defer release()
	defer unblockProbe()
	relay := make(chan *xiaomi.Window, 1)
	m.startRelay = func(w *xiaomi.Window) { relay <- w }
	m.OnRemoteComplete = func() { refresh.Add(1) }
	binding, cancel := access.WithBindingLifetime(t.Context())
	defer cancel()
	call := func(action string, body object) (object, error) {
		gate.Lock()
		defer gate.Unlock()
		body["owner"] = owner
		return m.RemoteAuth(t.Context(), binding, action, owner, body)
	}
	v, err := call("start", object{"domain": "xiaomi_home"})
	if err != nil {
		t.Fatal(err)
	}
	id := stringAt(v, "sessionId")
	if _, e := m.View("local", id); e == nil {
		t.Fatal("browser claimed remote session")
	}
	if other, e := m.RemoteAuth(t.Context(), binding, "status", "other", object{"owner": "other"}); e != nil || other != nil {
		t.Fatal("owner mismatch")
	}
	waitStep := func(kind string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			v, err = m.RemoteAuth(t.Context(), binding, "status", owner, object{"owner": owner})
			if err != nil {
				t.Fatal(err)
			}
			step := mapAt(v["step"])
			if step["kind"] == kind {
				return
			}
			if step["kind"] != "waiting" && !(kind == "select" && step["kind"] == "oauth") {
				t.Fatal("expected", kind, "received", step["kind"])
			}
			select {
			case <-deadline:
				t.Fatal("no wake", kind)
			case <-m.Changes():
			}
		}
	}
	send := func(action string, data object, want bool) {
		t.Helper()
		body := object{"sessionId": id, "revision": float64(v["revision"].(int)), "stepId": v["stepId"], "data": data}
		next, e := call(action, body)
		if (e == nil) != want {
			t.Fatal("unexpected submission result", action, e)
		}
		if want {
			if next["revision"].(int) <= v["revision"].(int) {
				t.Fatal("revision did not advance")
			}
			if _, e = call(action, body); e == nil {
				t.Fatal("stale command accepted")
			}
		}
	}
	waitStep("license")
	send("submit", object{"accepted": false}, false)
	send("submit", object{"accepted": true}, true)
	waitStep("select")
	send("submit", object{"region": "unsupported"}, false)
	send("submit", object{"region": "cn"}, true)
	waitStep("oauth")
	send("callback", object{"state": "wrong", "code": "a&b"}, false)
	send("callback", object{"state": state, "code": "a&b", "url": "http://example.invalid"}, false)
	send("submit", object{"state": state, "code": "a&b"}, false)
	var window *xiaomi.Window
	select {
	case window = <-relay:
	default:
		t.Fatal("remote relay not started")
	}
	local := func() int {
		r := httptest.NewRequest("GET", path+"?code=a%26b&state="+state, nil)
		r.Host = "homeassistant.local:8123"
		w := httptest.NewRecorder()
		window.ServeHTTP(w, r)
		return w.Code
	}
	select {
	case <-m.Changes():
	default:
	}
	switch mode {
	case "manual":
		t.Setenv("SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND", "disabled")
		if window.StartLAN() {
			t.Fatal("unexpected listener")
		}
		send("callback", object{"state": state, "code": "a&b"}, true)
	case "revoked":
		cancel()
		<-window.Done()
		if local() == 200 || callbacks.Load() != 0 {
			t.Fatal("revoked callback forwarded")
		}
		return
	case "lan":
		if local() != 200 {
			t.Fatal("local callback rejected")
		}
		select {
		case <-probing:
		case <-time.After(3 * time.Second):
			t.Fatal("engine probe did not start")
		}
		pending, err := m.RemoteAuth(t.Context(), binding, "status", owner, object{"owner": owner})
		if err != nil || mapAt(pending["step"])["kind"] != "waiting" || pending["revision"].(int) <= v["revision"].(int) {
			t.Fatal("local receipt did not publish waiting before probe")
		}
		select {
		case <-m.Changes():
		case <-time.After(3 * time.Second):
			t.Fatal("no wake after local callback")
		}
		unblockProbe()
		send("callback", object{"state": state, "code": "a&b"}, false)
	case "race-local-first", "race-cloud-first":
		// Hold the first exchange open at the engine. The second callback
		// must lose while the first is still in flight, before any receipt.
		result := make(chan int, 1)
		if mode == "race-local-first" {
			go func() { result <- local() }()
		} else {
			send("callback", object{"state": state, "code": "a&b"}, true)
		}
		select {
		case <-received:
		case <-time.After(3 * time.Second):
			t.Fatal("winner did not reach engine")
		}
		if mode == "race-local-first" {
			send("callback", object{"state": state, "code": "a&b"}, false)
			release()
			if <-result != http.StatusOK {
				t.Fatal("first local callback lost")
			}
		} else {
			if local() != http.StatusBadRequest {
				t.Fatal("second local callback accepted")
			}
			release()
		}
	case "race":
		result := make(chan int, 1)
		go func() { result <- local() }()
		_, err := call("callback", object{"sessionId": id, "revision": float64(v["revision"].(int)), "stepId": v["stepId"], "data": object{"state": state, "code": "a&b"}})
		if (<-result == 200) == (err == nil) {
			t.Fatal("expected exactly one winner")
		}
	}
	waitStep("select")
	select {
	case <-window.Done():
	default:
		t.Fatal("relay window not closed")
	}
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), "private_id") || strings.Contains(string(raw), state) {
		t.Fatal("provider detail leaked")
	}
	send("submit", object{"home_infos": []any{"private_id"}}, false)
	send("submit", object{"home_infos": []any{"home-0", "home-0"}}, false)
	send("submit", object{"home_infos": []any{"home-0"}}, true)
	waitStep("done")
	gate.Lock()
	gate.Unlock()
	if callbacks.Load() != 1 || refresh.Load() != 1 {
		t.Fatal("expected one callback and one refresh")
	}
	cancel()
	if _, err = call("status", object{}); err == nil {
		t.Fatal("revoked session available")
	}
}
func TestGatewayCredentialsAllowlist(t *testing.T) {
	s := session{schemaExact: true, view: View{Stage: "form", Fields: []Field{{Name: "username", Type: "text"}, {Name: "password", Type: "password", Default: "fixture-private"}}}}
	step := s.remoteStep()
	raw, _ := json.Marshal(step)
	if step["kind"] != "credentials" || strings.Contains(string(raw), "fixture-private") {
		t.Fatal("credential projection")
	}
	for _, d := range []object{{"username": "a"}, {"username": "a", "password": 1}, {"username": "a", "password": "b", "url": "invalid"}} {
		if _, ok := s.remoteInput(step, d); ok {
			t.Fatal("invalid form")
		}
	}
	if _, ok := s.remoteInput(step, object{"username": "a", "password": "b"}); !ok {
		t.Fatal("valid form rejected")
	}
	s.view.Fields = append(s.view.Fields, Field{Name: "url", Type: "text"})
	if s.remoteStep() != nil {
		t.Fatal("unsupported field exposed")
	}
}

func TestRemoteCancelledBeforeTimer(t *testing.T) {
	m := New(t.TempDir(), 1, nil)
	life, cancel := context.WithCancel(t.Context())
	cancel()
	s := &session{ctx: life, cancel: cancel, remote: &remoteSession{}}
	if s.arm(m, time.Now().Add(time.Minute)) || s.timer != nil {
		t.Fatal("timer armed after cancellation")
	}
	m.sessions["cancelled"] = s
	m.Close()
	m.expireRemote(s)
}
func TestRemoteCredentialProgress(t *testing.T) {
	var gate sync.Mutex
	phase := 0
	m := New(t.TempDir(), 1, func(ctx context.Context, g, a string, body object) (any, error) {
		switch a {
		case "list":
			return []object{}, nil
		case "search":
			return []object{{"domain": "fixture", "source": "builtin"}}, nil
		case "connect":
			phase++
			switch phase {
			case 1:
				return object{"type": "form", "step_id": "login", "flow_id": "fixture", "fields": []object{{"name": "token", "type": "password"}}}, nil
			case 2:
				if mapAt(body["data"])["token"] != "fixture-secret" {
					t.Error("missing token")
				}
				return object{"type": "progress", "flow_id": "fixture"}, config.NewError(4, "flow_pending", "pending")
			case 3:
				if body["data"] != nil || body["flow_id"] != "fixture" {
					t.Error("credential replay")
				}
				return object{"state": "loaded", "entry_id": "fixture"}, nil
			}
		}
		return nil, invalid()
	}, &gate)
	defer m.Close()
	call := func(action string, body object) object {
		gate.Lock()
		defer gate.Unlock()
		body["owner"] = "user"
		v, e := m.RemoteAuth(t.Context(), t.Context(), action, "user", body)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	call("start", object{"domain": "fixture"})
	timeout := time.After(8 * time.Second)
	for {
		v := call("status", object{})
		switch mapAt(v["step"])["kind"] {
		case "credentials":
			call("submit", object{"sessionId": v["sessionId"], "revision": float64(v["revision"].(int)), "stepId": v["stepId"], "data": object{"token": "fixture-secret"}})
		case "done":
			return
		case "waiting":
		default:
			t.Fatal("unexpected authorization step")
		}
		select {
		case <-timeout:
			t.Fatal("progress did not resolve")
		case <-m.Changes():
		}
	}
}
