package seenzus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var deviceTestSecret = base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("test", 8)))

func deviceReply(origin, id string) object {
	return object{"ok": true, "flow": "device", "protocolVersion": 2, "environment": "custom", "status": "pending", "interval": 1, "sessionId": id, "deviceSecret": deviceTestSecret, "expiresAt": time.Now().Add(time.Minute), "pairingPageUrl": origin + "/pair?session_id=" + id}
}
func waitDevice(t *testing.T, c *Connector, want string) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for {
		raw, err := c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "inspect"})
		if err != nil {
			t.Fatal(err)
		}
		if obj(raw)["status"] == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("wanted %s, got %s", want, obj(raw)["status"])
		}
		time.Sleep(25 * time.Millisecond)
	}
}
func startDevice(t *testing.T, c *Connector, origin string) object {
	t.Helper()
	c.lanAddress = func() (net.IP, error) { t.Fatal("device flow requested a LAN address"); return nil, invalid() }
	raw, err := c.Do(t.Context(), "bind", object{"mode": "relay", "api_base": origin + "/api/seenzus"})
	if err != nil {
		t.Fatal(err)
	}
	out := obj(raw)
	encoded, _ := json.Marshal(out)
	if strings.Contains(string(encoded), deviceTestSecret) || out["redirect_uri"] != nil || out["callback_scope"] != nil || !strings.HasPrefix(str(out["qr_text"]), origin+"/pair?session_id=wps_") {
		t.Fatal("unsafe device invitation")
	}
	return out
}

func TestDeviceCommit(t *testing.T) {
	for _, mode := range []string{"ok", "immediate", "expired", "reject"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c := testPairConnector(t)
			f := v2Server(t, c, 1)
			f.result.Store(mode)
			startDevice(t, c, f.server.URL)
			c.life.Lock()
			p := c.pairing
			if p == nil || p.listener != nil || p.redirect != "" || p.device == nil {
				c.life.Unlock()
				t.Fatal("expected outbound-only session")
			}
			state := p.cloud.State
			c.life.Unlock()
			if _, err := c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "paste", "link": v2Namespace + "://pair/callback?state=" + state + "&code=fixture-return-code"}); err == nil {
				t.Fatal("callback injected")
			}
			want := "error"
			if mode == "ok" {
				want = "bound"
			}
			waitDevice(t, c, want)
			if f.exchanges.Load() != 1 || (f.commits.Load() == 1) != (mode == "ok" || mode == "reject") {
				t.Fatal("exchange/commit count")
			}
			if mode == "expired" {
				deadline := time.Now().Add(5 * time.Second)
				for f.cancels.Load() == 0 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if f.cancels.Load() != 1 {
					t.Fatal("candidate not cancelled")
				}
			}
		})
	}
}

func TestDevicePoll(t *testing.T) {
	for _, mode := range []string{"wrong-state", "wrong-id", "missing", "retry", "cancel", "expiry", "replace"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c := testPairConnector(t)
			var polls, starts atomic.Int32
			entered, stopped := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body object
				if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Error("unexpected request")
					return
				}
				id := "wps_initial"
				switch r.URL.Path {
				case prefixV2 + "session":
					if starts.Add(1) > 1 {
						id = "wps_replacement"
					}
					result := deviceReply("http://"+r.Host, id)
					if mode == "expiry" {
						result["expiresAt"] = time.Now().Add(200 * time.Millisecond)
					}
					_ = json.NewEncoder(w).Encode(result)
				case prefixV2 + "session/poll":
					if body["sessionId"] != id || body["deviceSecret"] != deviceTestSecret || len(body) != 2 {
						t.Error("unexpected poll")
					}
					n := polls.Add(1)
					reply := object{"ok": true, "sessionId": id, "status": "authorized", "state": "wrong", "code": "fake"}
					switch mode {
					case "cancel", "replace":
						close(entered)
						select {
						case <-r.Context().Done():
						case <-time.After(8 * time.Second):
							t.Error("poll was not interrupted")
						}
						close(stopped)
						return
					case "missing":
						w.WriteHeader(404)
						return
					case "wrong-id":
						reply["sessionId"] = "wps_other"
					case "retry":
						if n == 1 {
							w.WriteHeader(429)
							return
						}
						if n == 2 {
							reply = object{"ok": true, "sessionId": id, "status": "pending"}
						}
					}
					_ = json.NewEncoder(w).Encode(reply)
				default:
					t.Error("unsafe exchange")
				}
			}))
			defer server.Close()
			startDevice(t, c, server.URL)
			switch mode {
			case "cancel", "replace":
				select {
				case <-entered:
				case <-time.After(6 * time.Second):
					t.Fatal("no poll")
				}
				if mode == "replace" {
					startDevice(t, c, server.URL)
				} else if _, err := c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "cancel"}); err != nil {
					t.Fatal(err)
				}
				select {
				case <-stopped:
				case <-time.After(4 * time.Second):
					t.Fatal("cancel did not stop HTTP")
				}
				if mode == "replace" {
					waitDevice(t, c, "waiting")
					c.ClosePairing()
				}
				waitDevice(t, c, "idle")
				if mode == "cancel" {
					if _, err := c.Do(t.Context(), "dismiss", nil); err != nil {
						t.Fatal(err)
					}
					status, err := c.Do(t.Context(), "status", nil)
					if err != nil || obj(status)["pairing_pending"] != false || obj(status)["bound"] != false || obj(status)["setup_choice"] != "independent" {
						t.Fatal("cancel must leave independent setup available", err)
					}
				}
			case "expiry":
				waitDevice(t, c, "idle")
			default:
				waitDevice(t, c, "error")
			}
			want := int32(1)
			if mode == "retry" {
				want = 3
			} else if mode == "expiry" {
				want = 0
			}
			if polls.Load() != want {
				t.Fatal("unexpected retry count", polls.Load())
			}
		})
	}
}

func TestDeviceCreation(t *testing.T) {
	c := testPairConnector(t)
	hash := strings.Repeat("a", 64)
	for _, mode := range []string{"claim", "legacy", "secret", "url", "interval", "environment", "expired"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body object
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["claimHash"] != hash || body["flow"] != "device" {
					t.Error("claim contract")
				}
				reply := deviceReply("http://"+r.Host, "wps_claim")
				delete(reply, "interval")
				switch mode {
				case "legacy":
					delete(reply, "flow")
				case "secret":
					delete(reply, "deviceSecret")
				case "url":
					reply["pairingPageUrl"] = str(reply["pairingPageUrl"]) + "&state=extra"
				case "environment":
					reply["environment"] = "cn"
				case "interval":
					reply["interval"] = 0
				case "expired":
					reply["expiresAt"] = time.Now().Add(-time.Second)
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer server.Close()
			p := &directPair{environment: "custom"}
			_, poll, err := c.createDevicePair(t.Context(), server.URL+"/api/seenzus", hash, p)
			if mode == "claim" {
				if err != nil || poll.interval != 2*time.Second {
					t.Fatal("claim or default interval")
				}
				if _, _, err := c.createDevicePair(t.Context(), server.URL, strings.ToUpper(hash), p); err == nil {
					t.Fatal("invalid claim")
				}
			} else if err == nil {
				t.Fatal("unsafe invitation")
			}
		})
	}
}

func TestDeviceLink(t *testing.T) {
	if !validDeviceLink("http://localhost/api", "http://LOCALHOST:80/pair?session_id=wps_id", "wps_id", "") ||
		validDeviceLink("http://localhost/api", "http://localhost:443/pair?session_id=wps_id", "wps_id", "") {
		t.Fatal("incorrect default HTTP port")
	}
	const base = "https://Service.Example:443/api"
	for link, want := range map[string]bool{
		"https://service.example/pair?session_id=wps_id":            true,
		"https://service.example:444/pair?session_id=wps_id":        false,
		"https://other.example/pair?session_id=wps_id":              false,
		"https://service.example/pair?session_id=wps_id&state=oops": false,
		"https://service.example/pair?session_id=wps_id#fragment":   false,
		"https://service.example/pair?session_id=wps_other":         false,
	} {
		if validDeviceLink(base, link, "wps_id", "") != want {
			t.Error("device link check", link)
		}
	}
}

func TestDeviceBrowserWindowRevokedDuringCommit(t *testing.T) {
	c := testPairConnector(t)
	f := v2Server(t, c, 1)
	window, revoke := context.WithCancel(t.Context())
	defer revoke()
	ctx := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: "local-admin", Window: window})
	entered, resume := make(chan struct{}), make(chan struct{})
	c.beforeCommit = func() { close(entered); <-resume }
	id := strings.Repeat("b", 64)
	_, err := c.Do(ctx, "bind", object{"request_id": id, "api_base": f.server.URL + "/api/seenzus"})
	if err == nil {
		t.Fatal("expected authorization")
	}
	select {
	case <-entered:
	case <-time.After(6 * time.Second):
		close(resume)
		t.Fatal("commit not reached")
	}
	_, err = c.Do(ctx, "bind", object{"request_id": id})
	var fault *config.Fault
	if !errors.As(err, &fault) || fault.Code != "authorization_required" {
		t.Error("pending browser did not see waiting state")
	}
	revoke()
	close(resume)
	deadline := time.Now().Add(6 * time.Second)
	for f.cancels.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.commits.Load() != 0 || f.cancels.Load() != 1 {
		t.Fatal("browser revocation did not cancel candidate")
	}
	b, err := c.load()
	if err != nil || b.Pending != nil || b.Broker != "" {
		t.Fatal("revoked browser candidate persisted")
	}
}
