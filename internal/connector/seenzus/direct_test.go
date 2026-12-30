package seenzus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func TestClaimAcceptsOnlyCanonicalFields(t *testing.T) {
	valid, _ := json.Marshal(testPayload("token"))
	if !decodeClaim(valid, new(claimBody)) {
		t.Fatal("valid canonical claim rejected")
	}
	for _, raw := range [][]byte{
		bytes.Replace(valid, []byte(`"bridgeId"`), []byte(`"BridgeID"`), 1),
		bytes.Replace(valid, []byte(`"name":"Door"`), []byte(`"name":"first","name":"Door"`), 1),
		append(append([]byte(nil), valid...), []byte("{}")...),
	} {
		if decodeClaim(raw, new(claimBody)) {
			t.Fatal("accepted ambiguous field names or a trailing JSON document")
		}
	}
}

func testPairConnector(t *testing.T) *Connector {
	t.Helper()
	root := t.TempDir()
	d, e := config.Defaults()
	if e != nil {
		t.Fatal(e)
	}
	if e = config.Init(root, d); e != nil {
		t.Fatal(e)
	}
	c := New(root, pool.New(nil))
	c.lanAddress = func() (net.IP, error) { return net.IPv4(127, 0, 0, 1), nil }
	ctx, cancel := context.WithCancel(context.Background())
	c.parent = ctx
	t.Cleanup(func() { cancel(); c.life.Lock(); defer c.life.Unlock(); c.clearPair(); c.stop() })
	return c
}
func lanTicket(t *testing.T, c *Connector, ctx context.Context) object {
	t.Helper()
	v, e := c.Do(ctx, "bind", object{"mode": "lan", "kind": "seenzus", "machine_name": "seenzus-gateway Unit"})
	if e != nil {
		t.Fatal(e)
	}
	data := obj(v)
	code := str(data["connection_code"])
	if str(data["qr_text"]) != v2Namespace+"://pair?mode=lan&code="+code {
		t.Fatal("QR payload mismatch")
	}
	raw, e := base64.RawURLEncoding.DecodeString(code)
	if e != nil {
		t.Fatal(e)
	}
	var info object
	if json.Unmarshal(raw, &info) != nil || len(info) != 7 || info["machine_name"] != "seenzus-gateway Unit" {
		t.Fatal("bad invitation")
	}
	return info
}
func submitClaim(t *testing.T, info object, path string, body object) (int, error) {
	return readClaim(t, info, path, body, io.Discard)
}
func readClaim(t *testing.T, info object, path string, body object, dst io.Writer) (int, error) {
	t.Helper()
	raw, _ := json.Marshal(body)
	r, e := http.NewRequest(http.MethodPost, str(info["address"])+path, bytes.NewReader(raw))
	if e != nil {
		return 0, e
	}
	r.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
		if len(s.PeerCertificates) != 1 {
			return errors.New("missing claim certificate")
		}
		pin := sha256.Sum256(s.PeerCertificates[0].Raw)
		if hex.EncodeToString(pin[:]) != str(info["cert_sha256"]) {
			return errors.New("claim certificate mismatch")
		}
		return nil
	}}}
	defer tr.CloseIdleConnections()
	res, e := (&http.Client{Transport: tr, Timeout: 3 * time.Second}).Do(r)
	if e != nil {
		return 0, e
	}
	defer res.Body.Close()
	_, e = io.Copy(dst, res.Body)
	return res.StatusCode, e
}
func testPayload(token any) object {
	return object{"claim_token": token, "environment": "custom", "source": object{"id": "fixture", "name": "Door", "type": "test"}, "mqtt": object{"bridgeId": "one", "host": "127.0.0.1", "port": 1, "scheme": "mqtt", "username": "test", "password": "fixture-only"}}
}
func TestTLSLANInvitations(t *testing.T) {
	c := testPairConnector(t)
	owner := WithPairOwner(t.Context(), "owner")
	another := WithPairOwner(t.Context(), "other")
	first := lanTicket(t, c, owner)
	for _, op := range []string{"start", "poll", "cancel"} {
		if _, e := c.Do(another, "bind", object{"mode": "lan", "operation": op}); e == nil {
			t.Fatal("another issuer used invitation", op)
		}
	}
	p := lanTicket(t, c, owner)
	if p["cert_sha256"] == first["cert_sha256"] || p["claim_token"] == first["claim_token"] {
		t.Fatal("reused credential")
	}
	wrongPin := object{}
	for k, v := range p {
		wrongPin[k] = v
	}
	wrongPin["cert_sha256"] = first["cert_sha256"]
	if _, err := submitClaim(t, wrongPin, "/api/pair/claim", testPayload(p["claim_token"])); err == nil {
		t.Fatal("accepted mismatched TLS pin")
	}
	post := func(info object, path string, body object, want int) {
		t.Helper()
		status, e := submitClaim(t, info, path, body)
		if e != nil || status != want {
			t.Fatalf("unexpected claim status %d, expected %d", status, want)
		}
	}
	post(p, "/api/web/local-bootstrap", object{}, 404)
	post(p, "/api/pair/claim", testPayload(first["claim_token"]), 403)
	bad := testPayload(p["claim_token"])
	bad["extra"] = true
	post(p, "/api/pair/claim", bad, 400)
	bad = testPayload(p["claim_token"])
	obj(bad["mqtt"])["host"] = "192.0.2.1"
	post(p, "/api/pair/claim", bad, 400)
	var wg sync.WaitGroup
	out := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, _ := submitClaim(t, p, "/api/pair/claim", testPayload(p["claim_token"]))
			out <- n
		}()
	}
	wg.Wait()
	close(out)
	count := 0
	for n := range out {
		if n == 200 {
			count++
		}
	}
	if count != 1 {
		t.Fatal("single-use claim succeeded", count, "times")
	}
	b, e := c.load()
	if e != nil || b.Source != "lan_claim" || b.Environment != "custom" || b.SourceID != "fixture" || b.BridgeID != "one" {
		t.Fatal("missing binding identity")
	}
	if _, e := c.Do(owner, "bind", object{"mode": "lan"}); e == nil {
		t.Fatal("replaced an existing binding")
	}
	v, e := c.Do(another, "status", nil)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(v)
	if bytes.Contains(raw, []byte("fixture-only")) || bytes.Contains(raw, []byte(str(p["claim_token"]))) {
		t.Fatal("credential in status")
	}
}
func TestDirectExpiryCancelAndNoInterface(t *testing.T) {
	c := testPairConnector(t)
	ctx := t.Context()
	issued := lanTicket(t, c, ctx)
	c.life.Lock()
	c.pairing.expires = time.Now().Add(-time.Second)
	c.life.Unlock()
	n, e := submitClaim(t, issued, "/api/pair/claim", testPayload(issued["claim_token"]))
	if e != nil || n != 410 {
		t.Fatal("expired token accepted", n)
	}
	issued = lanTicket(t, c, ctx)
	if _, e = c.Do(ctx, "bind", object{"mode": "lan", "operation": "cancel"}); e != nil {
		t.Fatal(e)
	}
	if _, e = submitClaim(t, issued, "/api/pair/claim", testPayload(issued["claim_token"])); e == nil {
		t.Fatal("cancelled listener stayed open")
	}
	issued = lanTicket(t, c, ctx)
	if _, e = c.Do(ctx, "unbind", object{"yes": true}); e != nil {
		t.Fatal(e)
	}
	if _, e = submitClaim(t, issued, "/api/pair/claim", testPayload(issued["claim_token"])); e == nil {
		t.Fatal("unbind kept listener")
	}
	issued = lanTicket(t, c, ctx)
	c.ClosePairing()
	if _, e = submitClaim(t, issued, "/api/pair/claim", testPayload(issued["claim_token"])); e == nil {
		t.Fatal("closed listener stayed open")
	}
	c.lanAddress = func() (net.IP, error) { return nil, lanUnavailable() }
	if _, e = c.Do(ctx, "bind", object{"mode": "lan"}); e == nil {
		t.Fatal("invented LAN address")
	}
}
func TestDirectRelayEnvironmentsAndPaste(t *testing.T) {
	for env, want := range map[string]string{"cn": "https://app.seenzus.cn/api/seenzus", "global": "https://seenzus.ai/api/seenzus"} {
		got, base, e := preset(object{"environment": env})
		if e != nil || got != env || base != want || environmentFor(base) != env {
			t.Fatal("preset", env)
		}
	}
	c := testPairConnector(t)
	var state string
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req object
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch r.URL.Path {
		case "/api/integrations/ha/web-pairing/session":
			state = str(req["state"])
			_ = json.NewEncoder(w).Encode(object{"sessionId": "fixture", "pairingPageUrl": "http://" + r.Host + "/approve"})
		case "/api/integrations/ha/web-pairing/callback/exchange":
			if req["state"] != state || req["sessionId"] != "fixture" || req["code"] != "localcode" {
				t.Error("unrelated exchange")
			}
			_ = json.NewEncoder(w).Encode(object{"sessionId": "fixture", "mqtt": testPayload(nil)["mqtt"]})
		default:
			t.Error("unexpected relay endpoint")
			w.WriteHeader(404)
		}
	}))
	defer relay.Close()
	v, e := c.Do(t.Context(), "bind", object{"mode": "relay", "environment": "custom", "api_base": relay.URL + "/api", "callback_scope": "local"})
	if e != nil || obj(v)["qr_text"] != relay.URL+"/approve" {
		t.Fatal("relay invitation", e)
	}
	paste := object{"mode": "relay", "operation": "paste", "link": v2Namespace + "://pair/callback?code=localcode&state=other"}
	if _, e = c.Do(t.Context(), "bind", paste); e == nil {
		t.Fatal("accepted foreign state")
	}
	paste["link"] = v2Namespace + "://pair/callback?code=localcode&state=" + state
	v, e = c.Do(t.Context(), "bind", paste)
	if e != nil || obj(v)["status"] != "bound" {
		t.Fatal("relay exchange failed", e)
	}
}

func TestCustomRelayCallbackAndPendingBinding(t *testing.T) {
	c := testPairConnector(t)
	env, base, err := preset(object{"environment": "custom", "api_base": "https://relay.example.invalid/api/seenzus"})
	if err != nil || environmentFor("https://seenzus.ai.invalid/api/seenzus") != "custom" {
		t.Fatal("invalid preset boundary")
	}
	p := directPair{environment: env, wireEnvironment: env, expires: time.Now().Add(time.Minute), cloud: pairingSession{API: base, ID: "fixture", State: "sample"}}
	for _, suffix := range []string{"", "&environment=custom", "&environment=global", "&environment=cn", "&environment=custom&environment=custom"} {
		q, e := p.link(v2Namespace + "://pair/callback?code=fixture&state=sample&session_id=fixture" + suffix)
		if (e == nil && p.matches(q)) != (suffix == "" || suffix == "&environment=custom") {
			t.Fatal("unexpected environment match", suffix)
		}
	}
	payload := object{"sessionId": p.cloud.ID, "mqtt": testPayload(nil)["mqtt"], "commit": object{"token": strings.Repeat("test", 8), "expiresAt": p.expires.Format(time.RFC3339)}}
	b, err := p.exchanged(payload)
	if err != nil || b.Environment != env || b.Pending == nil || b.Pending.API != base {
		t.Fatal("pending exchange lost the custom origin", err)
	}
	if err = config.WritePrivate(c.root, bindingFile, b); err != nil {
		t.Fatal(err)
	}
	stored, err := c.load()
	if err != nil || stored.Environment != "custom" || c.status(stored)["environment"] != "custom" || c.status(stored)["pending_commit"] != true {
		t.Fatal("pending environment did not survive reload", err)
	}
}

// Exercise the real URLs without dialing a relay.
type customRelayTransport func(*http.Request) object

func (respond customRelayTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	body, err := json.Marshal(respond(r))
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func TestCustomRelayStart(t *testing.T) {
	const base = "https://relay.example.invalid/api/seenzus"
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	calls := 0
	http.DefaultTransport = customRelayTransport(func(r *http.Request) object {
		calls++
		var body object
		if r.Method != "POST" || r.URL.String() != base+"/integrations/ha/web-pairing/session" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body["environment"] != "custom" {
			t.Error("incorrect relay session request")
		}
		return object{"protocolVersion": 2, "sessionId": "fixture", "environment": "custom", "pairingPageUrl": "https://relay.example.invalid/approve"}
	})
	for i, args := range []object{
		{"mode": "relay", "environment": "custom", "api_base": base, "callback_scope": "local"},
		{"mode": "relay", "api_base": base + "/", "callback_scope": "local"},
	} {
		c := testPairConnector(t)
		mcp := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: "mcp/local-admin", MCP: true})
		if _, err := c.Do(mcp, "bind", args); err == nil || calls != i {
			t.Fatal("MCP bypassed the custom address guard")
		}
		if env, api, err := preset(args); err != nil || env != "custom" || api != base {
			t.Fatal("custom relay not normalized before request", err)
		}
		result, err := c.Do(t.Context(), "bind", args)
		if err != nil || calls != i+1 || obj(result)["environment"] != "custom" || obj(result)["status"] != "waiting" {
			t.Fatal("custom relay start failed", err)
		}
	}
}

func TestCustomRelayRecovery(t *testing.T) {
	const base = "https://relay.example.invalid/api/seenzus"
	for _, expired := range []bool{false, true} {
		t.Run(map[bool]string{false: "commit", true: "expired"}[expired], func(t *testing.T) {
			c := testPairConnector(t)
			p := directPair{environment: "staging-lab", issuer: access.PairingAuthority{Owner: "local-admin"}, cloud: pairingSession{ID: "fixture", API: base}}
			b, err := p.exchanged(object{"sessionId": p.cloud.ID, "mqtt": testPayload(nil)["mqtt"], "commit": object{
				"token": strings.Repeat("test", 8), "expiresAt": time.Now().Add(time.Minute).Format(time.RFC3339),
			}})
			if err != nil || b.Environment != "staging-lab" || b.Pending == nil {
				t.Fatal("invalid custom fixture", err)
			}
			if expired {
				b.Pending.Expires = time.Now().Add(-time.Minute)
			}
			save := func(record Binding) {
				t.Helper()
				if err := config.WritePrivate(c.root, bindingFile, record); err != nil {
					t.Fatal(err)
				}
			}
			for _, corrupt := range []func(*Binding){
				func(v *Binding) { v.Environment = "bad label" },
				func(v *Binding) { v.Pending.API = environments["global"] },
				func(v *Binding) { v.Pending.API = base + "/" },
				func(v *Binding) { v.Environment = "cn" },
				func(v *Binding) { v.Pending.Token = "short" },
				func(v *Binding) { v.Retiring = true },
			} {
				bad, pending := b, *b.Pending
				bad.Pending = &pending
				corrupt(&bad)
				save(bad)
				if _, err := c.load(); err == nil {
					t.Fatal("invalid pending record accepted")
				}
			}
			save(b)
			restarted := New(c.root, pool.New(nil))
			status, err := restarted.Do(t.Context(), "status", nil)
			if err != nil || obj(status)["pending_commit"] != true || obj(status)["bound"] != false || obj(status)["environment"] != "staging-lab" {
				t.Fatal("custom status unavailable", err)
			}
			previous := http.DefaultTransport
			defer func() { http.DefaultTransport = previous }()
			calls := 0
			http.DefaultTransport = customRelayTransport(func(r *http.Request) object {
				calls++
				var body object
				if r.Method != "POST" || r.URL.String() != base+"/integrations/ha/web-pairing/callback/commit" ||
					json.NewDecoder(r.Body).Decode(&body) != nil || body["sessionId"] != b.SessionID || body["commitToken"] != b.Pending.Token {
					t.Error("unexpected recovery request")
				}
				return object{"ok": true, "sessionId": b.SessionID, "state": "committed", "sourceId": "recovered"}
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); restarted.Run(ctx) }()
			defer func() { cancel(); <-done }()
			var stored Binding
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				// Match Do's locking. An unsynchronized open can block the
				// recovery worker's atomic file replacement on Windows.
				if restarted.life.TryLock() {
					stored, err = restarted.load()
					restarted.life.Unlock()
					if err == nil && stored.Pending == nil {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("custom recovery did not finish", err)
				}
			}
			cancel()
			<-done
			if expired {
				if calls != 0 || stored.Broker != "" || stored.SessionID != "" {
					t.Fatal("expired candidate was not discarded locally")
				}
			} else if calls != 1 || stored.Environment != "staging-lab" || stored.SourceID != "recovered" || stored.Broker != b.Broker || stored.BindingID == "" {
				t.Fatal("custom binding did not commit")
			}
		})
	}
}

func TestOperatorRelayLabel(t *testing.T) {
	const label = "staging-lab"
	for _, legacy := range []bool{false, true} {
		c := testPairConnector(t)
		var origin string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in object
			if json.NewDecoder(r.Body).Decode(&in) != nil || in["environment"] != label {
				t.Error("wrong request environment")
			}
			reply := deviceReply(origin, "wps_fixture")
			if legacy {
				reply = object{"protocolVersion": 2, "sessionId": "fixture", "pairingPageUrl": origin + "/approve"}
			}
			reply["environment"] = label
			json.NewEncoder(w).Encode(reply)
		}))
		origin = srv.URL
		args := object{"mode": "relay", "environment": "custom", "api_base": origin + "/api/seenzus", "custom_environment": label}
		if legacy {
			args["callback_scope"] = "local"
		}
		for _, authority := range []access.PairingAuthority{{Owner: "local-admin", MCP: true}, {Owner: "local-admin", Browser: true}, {Owner: "agent/test"}} {
			if _, err := c.Do(access.WithPairingAuthority(t.Context(), authority), "bind", args); err == nil {
				t.Fatal("untrusted label")
			}
		}
		for _, bad := range []string{"", "-bad ", "a/b", "Upper", "中文", "cn", "global", "123456789012345678901234567890123"} {
			args["custom_environment"] = bad
			if _, _, err := preset(args); err == nil {
				t.Fatal("accepted invalid label", bad)
			}
		}
		args["custom_environment"] = label
		out, err := c.Do(t.Context(), "bind", args)
		if err != nil || obj(out)["environment"] != label {
			t.Fatal("custom label", err)
		}
		if legacy {
			p := c.pairing
			q := url.Values{"state": {p.cloud.State}, "environment": {label}}
			if !p.matches(q) {
				t.Fatal("server-recognized label rejected")
			}
			q.Set("environment", "custom")
			if p.matches(q) {
				t.Fatal("unsolicited fallback accepted")
			}
		}
		c.ClosePairing()
		srv.Close()
	}
}
