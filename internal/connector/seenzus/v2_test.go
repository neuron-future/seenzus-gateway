package seenzus

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

const prefixV2 = "/api/seenzus/integrations/ha/web-pairing/"
const proofV2 = "opaque-synthetic-deferred-proof-123456789"

type fixtureV2 struct {
	server                      *httptest.Server
	exchanges, commits, cancels atomic.Int32
	result                      atomic.Value
	mu                          sync.Mutex
	install, topic              string
	port                        int
	sessions                    map[string]object
	sessionLabels               []string
	firstState                  string
}

func v2Server(t *testing.T, c *Connector, port int) *fixtureV2 {
	t.Helper()
	f := &fixtureV2{sessions: map[string]object{}, port: port, topic: "seenzus-gateway-test/" + uuid()}
	f.result.Store("ok")
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var body object
		if r.Method != "POST" || !strings.HasPrefix(r.URL.Path, prefixV2) || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("bad method or endpoint")
			w.WriteHeader(400)
			return
		}
		id := str(body["sessionId"])
		session := f.sessions[id]
		origin := "http://" + r.Host
		if r.TLS != nil {
			origin = "https://" + r.Host
		}
		reply := func(status int, data object) { w.WriteHeader(status); _ = json.NewEncoder(w).Encode(data) }
		switch strings.TrimPrefix(r.URL.Path, prefixV2) {
		case "session":
			f.sessionLabels = append(f.sessionLabels, str(body["environment"]))
			if f.result.Load() == "fallback" {
				if len(f.sessionLabels) == 1 {
					f.firstState = str(body["state"])
					reply(400, object{"ok": false, "error": "pairing_origin_mismatch"})
					return
				}
				if f.firstState == "" || body["state"] != f.firstState {
					t.Error("session retry changed state")
				}
			}
			if body["flow"] == "device" {
				label := "custom"
				if f.result.Load() == "discovery" {
					label = environmentFor(origin)
				}
				if _, present := body["redirectUri"]; present || body["protocolVersion"] != float64(2) || body["environment"] != label || len(str(body["state"])) != 64 || str(body["haInstanceId"]) == "" || body["claimHash"] != nil || body["bridgeName"] != c.machineName() {
					t.Error("device creation contract")
				}
				f.install = str(body["haInstanceId"])
				id = "wps_" + uuid()
				f.sessions[id] = body
				out := deviceReply(origin, id)
				out["environment"] = label
				reply(200, out)
				return
			}
			redirect, err := url.Parse(str(body["redirectUri"]))
			if err != nil || redirect.User != nil || redirect.Scheme != "http" || redirect.Hostname() != "127.0.0.1" || redirect.Path != "/api/seenzus_bridge/quick_pair/callback" || redirect.RawPath != "" || redirect.RawQuery != "" || redirect.Fragment != "" ||
				body["environment"] != "custom" || body["protocolVersion"] != float64(2) || body["platform"] != "homeassistant" || body["bridgeVersion"] != config.BuildVersion || body["bridgeName"] != c.machineName() || len(str(body["state"])) != 64 {
				t.Error("v2 session contract")
				w.WriteHeader(400)
				return
			}
			install := str(body["haInstanceId"])
			if install == "" || len(install) > 64 || f.install != "" && f.install != install {
				t.Error("source deduplication lost")
				w.WriteHeader(400)
				return
			}
			f.install = install
			id = "wps_" + uuid()
			f.sessions[id] = body
			params := url.Values{"session_id": {id}, "api_base": {origin + "/api/seenzus"}, "redirect_uri": {redirect.String()}, "state": {str(body["state"])}, "bridge_name": {str(body["bridgeName"])}}
			reply(200, object{"ok": true, "sessionId": id, "protocolVersion": 2, "environment": "custom", "status": "pending", "expiresAt": time.Now().Add(10 * time.Minute), "pairingPageUrl": origin + "/pair?" + params.Encode()})
		case "session/poll":
			if session == nil || session["flow"] != "device" || body["deviceSecret"] != deviceTestSecret || len(body) != 2 || session["delivered"] != nil {
				t.Error("poll identity or replay")
				reply(404, object{})
				return
			}
			session["delivered"] = true
			reply(200, object{"ok": true, "sessionId": id, "status": "authorized", "state": session["state"], "code": "fixture-return-code"})
		case "callback/exchange":
			if session == nil || body["state"] != session["state"] || body["code"] != "fixture-return-code" || body["commitMode"] != "deferred" || session["used"] == true {
				t.Error("wrong or duplicated exchange")
				w.WriteHeader(400)
				return
			}
			session["used"] = true
			f.exchanges.Add(1)
			m := object{"host": "127.0.0.1", "scheme": "mqtt", "port": f.port, "username": "fixture-account", "password": "fixture-secret", "topicRoot": f.topic, "bridgeId": "bridge"}
			data := object{"ok": true, "sessionId": id, "worldId": "world", "worldName": "演示世界", "sourceType": "home_assistant", "sourceName": "书房", "bridgeId": "bridge", "mqtt": m, "commit": object{"token": proofV2, "expiresAt": time.Now().Add(24 * time.Hour)}}
			switch f.result.Load() {
			case "fallback", "discovery":
				m["scheme"] = "mqtts"
			case "unsafe":
				m["host"] = "broker.invalid"
			case "mismatch":
				data["sessionId"] = "wps_other"
			case "expired":
				data["commit"] = object{"token": proofV2, "expiresAt": time.Now().Add(-time.Minute)}
			case "immediate":
				delete(data, "commit")
			}
			reply(200, data)
		case "callback/commit", "callback/cancel":
			if session == nil || body["commitToken"] != proofV2 || len(body) != 2 {
				t.Error("bad proof")
				w.WriteHeader(400)
				return
			}
			if strings.HasSuffix(r.URL.Path, "cancel") {
				f.cancels.Add(1)
				reply(200, object{"ok": true})
				return
			}
			n := f.commits.Add(1)
			var saved Binding
			if config.ReadPrivate(c.root, bindingFile, &saved) != nil || saved.SessionID != id || saved.Pending == nil || saved.Pending.Token != proofV2 || c.connected.Load() {
				t.Error("commit before durable preparation or early MQTT")
			}
			switch f.result.Load() {
			case "reject":
				reply(410, object{"ok": false, "error": "pairing_commit_rejected"})
				return
			case "offline":
				w.WriteHeader(503)
				return
			case "retry":
				if n < 3 {
					reply([]int{0, 409, 503}[n], object{"ok": false, "retryable": true})
					return
				}
			}
			reply(200, object{"ok": true, "sessionId": id, "state": "committed", "sourceId": "source-" + f.install, "appReturnUrl": origin + "/integrations/sources/source?justPaired=1&pairedSource=source"})
		default:
			t.Error("unexpected session polling")
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}
func (f *fixtureV2) start(t *testing.T, c *Connector, scope string) string {
	t.Helper()
	raw, e := c.Do(t.Context(), "bind", object{"mode": "relay", "environment": "custom", "api_base": f.server.URL + "/api/seenzus", "callback_scope": scope})
	if e != nil || obj(raw)["callback_scope"] != scope {
		t.Fatal("start", e)
	}
	u, _ := url.Parse(str(obj(raw)["authorization_url"]))
	q := u.Query()
	if q.Get("redirect_uri") != obj(raw)["redirect_uri"] || q.Get("session_id") == "" {
		t.Fatal("redirect not shown")
	}
	return q.Get("redirect_uri") + "?" + url.Values{"code": {"fixture-return-code"}, "state": {q.Get("state")}, "environment": {"custom"}, "session_id": {q.Get("session_id")}, "app": {"1"}}.Encode()
}
func receive(c *Connector, link string) *httptest.ResponseRecorder {
	u, _ := url.Parse(link)
	req := httptest.NewRequest("GET", u.RequestURI(), nil)
	req.Host = u.Host
	rec := httptest.NewRecorder()
	c.Callback(rec, req)
	return rec
}
func checkNoSecrets(t *testing.T, value, state string) {
	t.Helper()
	for _, v := range []string{"fixture-return-code", "fixture-secret", "fixture-account", proofV2, state} {
		if v != "" && strings.Contains(value, v) {
			t.Fatal("secret exposed")
		}
	}
}
func TestV2CallbackContract(t *testing.T) {
	c := testPairConnector(t)
	f := v2Server(t, c, 1)
	f.result.Store("retry")
	link := f.start(t, c, "local")
	u, _ := url.Parse(link)
	for _, bad := range []string{link + "&code=again", link + "&unknown=1", link + "&state=", strings.Replace(link, "custom", "global", 1), strings.Replace(link, "wps_", "wrong", 1), strings.Replace(link, "app=1", "app=0", 1), strings.Replace(link, "state=", "state=x", 1), strings.Replace(link, "fixture-return-code", strings.Repeat("x", 4097), 1), strings.Replace(link, "/quick_pair/", "/%71uick_pair/", 1), strings.Replace(link, "127.0.0.1", "evil.invalid", 1)} {
		if receive(c, bad).Code < 400 {
			t.Fatal("bad callback accepted")
		}
	}
	req := httptest.NewRequest("POST", u.RequestURI(), nil)
	req.Host = u.Host
	w := httptest.NewRecorder()
	c.Callback(w, req)
	if w.Code != 405 || f.exchanges.Load() != 0 {
		t.Fatal("invalid callback consumed")
	}
	results := make(chan *httptest.ResponseRecorder, 8)
	for range 8 {
		go func() { results <- receive(c, link) }()
	}
	success := 0
	for range 8 {
		rec := <-results
		checkNoSecrets(t, rec.Body.String(), u.Query().Get("state"))
		if rec.Code == 200 {
			success++
			if !strings.Contains(rec.Body.String(), "已连接到 seenzus") || !strings.Contains(rec.Body.String(), "返回 seenzus") {
				t.Fatal("missing receipt")
			}
		} else if rec.Code != 410 && rec.Code != 400 {
			t.Fatal(rec.Code)
		}
		for k, v := range map[string]string{"Cache-Control": "no-store", "X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer", "Content-Security-Policy": "default-src 'none'"} {
			if !strings.Contains(rec.Header().Get(k), v) {
				t.Fatal(k)
			}
		}
	}
	if success != 1 || f.exchanges.Load() != 1 || f.commits.Load() != 3 {
		t.Fatal("not exactly once", success, f.exchanges.Load(), f.commits.Load())
	}
	raw, _ := c.Do(t.Context(), "status", nil)
	v := obj(raw)
	if v["bound"] != true || v["pending_commit"] != false || v["world_name"] != "演示世界" || v["source_name"] != "书房" || v["source_id"] != "source-"+str(v["ha_instance_id"]) || v["environment"] != "custom" {
		t.Fatal("metadata missing")
	}
	buf, _ := json.Marshal(v)
	checkNoSecrets(t, string(buf), u.Query().Get("state"))
}
func TestDeferredRejectionAndRecovery(t *testing.T) {
	for _, mode := range []string{"unsafe", "mismatch", "expired", "store", "reject", "offline", "immediate", "expire-pending"} {
		t.Run(mode, func(t *testing.T) {
			c := testPairConnector(t)
			f := v2Server(t, c, 1)
			f.result.Store(mode)
			if mode == "expire-pending" {
				f.result.Store("offline")
			}
			link := f.start(t, c, "local")
			if mode == "store" {
				if err := os.Mkdir(filepath.Join(c.root, "private", bindingFile), 0700); err != nil {
					t.Fatal(err)
				}
			}
			rec := receive(c, link)
			if mode == "store" {
				if rec.Code != 409 || f.cancels.Load() != 1 {
					t.Fatal("storage failure did not cancel")
				}
				return
			}
			b, err := c.load()
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "immediate":
				if b.Broker == "" || b.BindingID == "" || b.Pending != nil || rec.Code != 200 || f.commits.Load() != 0 {
					t.Fatal("immediate pairing")
				}
			case "reject":
				if rec.Code != 409 || b.Broker != "" || c.connected.Load() {
					t.Fatal("did not roll back")
				}
				f.result.Store("ok")
				if receive(c, f.start(t, c, "local")).Code != 200 {
					t.Fatal("second pairing")
				}
			case "offline", "expire-pending":
				if rec.Code != 202 || b.Pending == nil || c.cancel != nil {
					t.Fatal("pending state")
				}
				raw, _ := c.Do(WithLocalBindingID(t.Context()), "status", nil)
				buf, _ := json.Marshal(raw)
				checkNoSecrets(t, string(buf), "")
				if obj(raw)["pending_commit"] != true || obj(raw)["bound"] != false || obj(raw)["binding_id"] != nil {
					t.Fatal("premature status")
				}
				if mode == "expire-pending" {
					b.Pending.Expires = time.Now().Add(-time.Second)
					if config.WritePrivate(c.root, bindingFile, b) != nil {
						t.Fatal("expire")
					}
				}
				f.result.Store("ok")
				restarted := New(c.root, pool.New(nil))
				ctx, stop := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() { defer close(done); restarted.Run(ctx) }()
				defer func() { stop(); <-done }()
				for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
					// Use the same read lock as Do. On Windows a concurrent open
					// can prevent the recovery worker from replacing the private file.
					// TryLock keeps the deadline effective even if recovery stalls.
					if restarted.life.TryLock() {
						b, err = restarted.load()
						restarted.life.Unlock()
						if err == nil && b.Pending == nil {
							break
						}
					}
					if time.Now().After(deadline) {
						t.Fatal("restart did not resolve pending transaction")
					}
				}
				if (mode == "offline") != (b.Broker != "" && b.SourceID != "" && b.BindingID != "") {
					t.Fatal("wrong restart decision")
				}
			default:
				if rec.Code != 409 || f.cancels.Load() != 1 || b.Broker != "" || f.commits.Load() != 0 {
					t.Fatal("invalid exchange not cancelled")
				}
			}
		})
	}
}
func TestRelayScopePasteAndReturn(t *testing.T) {
	c := testPairConnector(t)
	f := v2Server(t, c, 1)
	link := f.start(t, c, "lan")
	u, _ := url.Parse(link)
	res, err := http.Get(link)
	if err != nil {
		t.Fatal("ephemeral callback")
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	if conn, e := net.DialTimeout("tcp", u.Host, time.Second); e == nil {
		conn.Close()
		t.Fatal("listener survived")
	}
	for _, reason := range []string{"cancel", "shutdown", "expiry", "denied", "paste"} {
		t.Run(reason, func(t *testing.T) {
			c := testPairConnector(t)
			f := v2Server(t, c, 1)
			link := f.start(t, c, "lan")
			u, _ := url.Parse(link)
			switch reason {
			case "cancel":
				_, err = c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "cancel"})
			case "shutdown":
				c.ClosePairing()
			case "expiry":
				c.life.Lock()
				c.pairing.timer.Reset(time.Millisecond)
				c.life.Unlock()
				time.Sleep(50 * time.Millisecond)
			case "denied":
				res, e := http.Get(strings.Replace(link, "code=fixture-return-code", "error=untrusted-text", 1))
				if e != nil {
					t.Fatal("error page")
				}
				data, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if strings.Contains(string(data), "untrusted-text") || res.StatusCode != 409 {
					t.Fatal("provider error echoed")
				}
			case "paste":
				_, err = c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "paste", "link": link})
			}
			if err != nil {
				t.Fatal(err)
			}
			if conn, e := net.DialTimeout("tcp", u.Host, time.Second); e == nil {
				conn.Close()
				t.Fatal("listener survived")
			}
		})
	}
	for _, bad := range []string{"https://evil.invalid/integrations/a", "https://a@pair.invalid/integrations/a", "https://pair.invalid/integrations/../out", "https://pair.invalid/integrations/%2e%2e/out", "https://pair.invalid/integrations/a?code=secret", "https://pair.invalid/other", "http://pair.invalid/integrations/a", "https://pair.invalid/integrations/a#fragment"} {
		if safeReturn("https://pair.invalid/api", bad) != "" {
			t.Fatal("unsafe return")
		}
	}
	for _, raw := range []string{"https://a.test", "http://10.0.0.1", "http://127.0.0.1:9", "http://box.local", "http://192.168.1.1", "http://172.31.0.1", "http://localhost"} {
		if !ValidCallbackOrigin(raw) {
			t.Fatal(raw)
		}
	}
	for _, raw := range []string{"http://172.32.0.1", "http://100.64.0.1", "http://box.invalid", "https://u:p@a.test", "https://a.test/?x", "https://a.test#"} {
		if ValidCallbackOrigin(raw) {
			t.Fatal(raw)
		}
	}
}

func TestV2RealBroker(t *testing.T) {
	raw := os.Getenv("SEENZUS_GATEWAY_TEST_BROKER")
	if raw == "" {
		t.Skip("requires isolated broker")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "mqtt" || u.Hostname() != "127.0.0.1" {
		t.Fatal("isolated loopback broker required")
	}
	port, _ := strconv.Atoi(u.Port())
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	c := testPairConnector(t)
	p := &pausedPool{ready: true, changed: make(chan struct{}), entity: pool.Entity{ID: "sensor.fixture", Domain: "sensor", DeviceID: "fixture", State: "21", Available: true, Attributes: object{}}}
	c.pool = p
	f := v2Server(t, c, port)
	b := Binding{Broker: raw, BridgeID: "bridge", TopicRoot: f.topic}
	client := mqtt.NewClient(clientOptions(b).SetClientID("observe-" + uuid()))
	if !wait(ctx, client.Connect()) {
		t.Fatal("test broker")
	}
	defer client.Disconnect(100)
	type event struct {
		topic string
		data  object
	}
	events := make(chan event, 64)
	route := routes(b)
	if !wait(ctx, client.Subscribe(route.path("#"), 1, func(_ mqtt.Client, m mqtt.Message) {
		var data object
		if len(m.Payload()) > 0 {
			_ = json.Unmarshal(m.Payload(), &data)
		}
		select {
		case events <- event{strings.TrimPrefix(m.Topic(), route.path("")), data}:
		case <-ctx.Done():
		}
	})) {
		t.Fatal("subscribe")
	}
	next := func(topic string, field string, want any) object {
		t.Helper()
		for {
			select {
			case <-ctx.Done():
				t.Fatal("missing " + topic + " " + field)
			case e := <-events:
				if e.topic == topic && e.data[field] == want {
					return e.data
				}
			}
		}
	}
	for round := 0; round < 2; round++ {
		if receive(c, f.start(t, c, "local")).Code != 200 {
			t.Fatal("pair")
		}
		presence := next("presence", "status", "online")
		if presence["version"] != config.BuildVersion || presence["sourceId"] != "source-"+f.install {
			t.Fatal("wrong presence")
		}
		next("catalog", "deviceCount", float64(1))
		p.mu.Lock()
		value := strconv.Itoa(22 + round)
		p.entity.State = value
		close(p.changed)
		p.changed = make(chan struct{})
		p.mu.Unlock()
		next("state/sensor.fixture", "state", value)
		if !publish(ctx, client, route.path("command/read"), false, object{"method": "GET", "path": "/api/states", "msgId": "read"}) {
			t.Fatal("command")
		}
		response := next("result/read", "status", float64(200))
		rows, ok := response["data"].([]any)
		if !ok || len(rows) != 1 || obj(rows[0])["state"] != value {
			t.Fatal("readback")
		}
		if _, err = c.Do(ctx, "unbind", object{"yes": true}); err != nil {
			t.Fatal(err)
		}
		next("catalog", "deviceCount", nil)
		next("presence", "status", nil)
	}
	t.Log("v2 pair and re-pair, stable source, presence, catalog, state change, GET readback and both retained tombstones")
}

func TestBrowserRelay(t *testing.T) {
	c := testPairConnector(t)
	f := v2Server(t, c, 1)
	agent, _, issueErr := c.agents.Issue("browser", access.Admin, nil)
	if issueErr != nil {
		t.Fatal(issueErr)
	}
	issuer := access.PairingAuthority{Owner: "mcp/agent/" + agent.ID, MCP: true, Commit: func(f func() error) error { return c.agents.WhileAdmin(agent.ID, f) }}
	ctx := access.WithPairingAuthority(t.Context(), issuer)
	base := f.server.URL + "/api/seenzus"
	if _, e := c.Do(ctx, "bind", object{"mode": "relay", "api_base": base}); e == nil {
		t.Fatal("agent selected custom server")
	}
	window, closeWindow := context.WithCancel(t.Context())
	defer closeWindow()
	issuer.Window = window
	ctx = access.WithPairingAuthority(t.Context(), issuer)
	id := strings.Repeat("1", 64)
	_, err := c.Do(ctx, "bind", object{"request_id": id, "api_base": base, "redirect_uri": "http://127.0.0.1/auth/" + id})
	if err == nil {
		t.Fatal("expected browser authorization request")
	}
	var saved pairingSession
	if config.ReadPrivate(c.root, "seenzus-pairing-"+id+".json", &saved) != nil || saved.State != "" || saved.ID == "" || saved.AuthorizationURL != f.server.URL+"/pair?session_id="+saved.ID {
		t.Fatal("unsafe browser ticket")
	}
	if _, err = c.Do(ctx, "bind", object{"request_id": id, "code": "forged", "state": "bad"}); err == nil {
		t.Fatal("accepted browser callback for device session")
	}
	waitDevice(t, c, "bound")
	out, e := c.Do(ctx, "bind", object{"request_id": id})
	if e != nil || obj(out)["bound"] != true {
		t.Fatal("browser did not observe completed pairing", e)
	}
}
func TestPairWaitCancellation(t *testing.T) {
	c := testPairConnector(t)
	f := v2Server(t, c, 1)
	c.lanAddress = func() (net.IP, error) { return nil, lanUnavailable() }
	_ = f.start(t, c, "local")
	for _, bad := range []any{0, 46, 1.5, "1"} {
		if _, err := c.Do(t.Context(), "bind", object{"operation": "wait", "mode": "relay", "timeout_seconds": bad}); err == nil {
			t.Fatal("timeout range")
		}
	}
	done := make(chan any, 1)
	go func() { out, _ := c.Do(t.Context(), "bind", object{"operation": "wait", "mode": "relay"}); done <- out }()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		c.life.Lock()
		subscribed := c.changed != nil
		c.life.Unlock()
		if subscribed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no subscription")
		}
	}
	if _, e := c.Do(t.Context(), "bind", object{"operation": "cancel", "mode": "relay"}); e != nil {
		t.Fatal(e)
	}
	select {
	case out := <-done:
		if obj(out)["status"] != "idle" {
			t.Fatal("no idle event")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("missed cancel")
	}
}
