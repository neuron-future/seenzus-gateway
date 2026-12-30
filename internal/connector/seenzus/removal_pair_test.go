package seenzus

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestCatalogRemovalRFC7636AppendixB(t *testing.T) {
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	if removalChallenge(verifier) != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatal("wrong S256 derivation")
	}
}

func TestCatalogRemovalPairing(t *testing.T) {
	for _, mode := range []string{"desktop", "device", "missing", "wrong bridge", "wrong session", "expired", "malformed", "reused proof", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS", "fixture")
			c := testPairConnector(t)
			broker, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { broker.Close() })
			proof := fixtureProof()
			var mu sync.Mutex
			var state, challenge, verifier string
			var exchanges, commits int
			const id = "wps_catalog"
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var body object
				if r.URL.RawQuery != "" || r.Header.Get("Cache-Control") != "no-store" || json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Error("invalid pairing transport")
					w.WriteHeader(400)
					return
				}
				origin := "https://" + r.Host
				send := func(o object) { _ = json.NewEncoder(w).Encode(o) }
				switch strings.TrimPrefix(r.URL.Path, prefixV2) {
				case "session":
					state = str(body["state"])
					challenge = str(body["catalogRemovalChallenge"])
					if mode == "legacy" {
						if body["catalogRemovalVersion"] != nil || challenge != "" || body["protocolVersion"] != nil {
							t.Error("legacy negotiated removal")
						}
						send(object{"sessionId": id, "pairingPageUrl": origin + "/pair"})
						return
					}
					if body["catalogRemovalVersion"] != float64(1) || !validRemovalSecret(challenge) || body["catalogRemovalVerifier"] != nil {
						t.Error("session challenge missing or verifier disclosed")
					}
					reply := deviceReply(origin, id)
					reply["environment"] = "fixture"
					if mode != "device" {
						delete(reply, "deviceSecret")
						delete(reply, "flow")
					}
					send(reply)
				case "session/poll":
					if mode != "device" || body["deviceSecret"] != deviceTestSecret || len(body) != 2 {
						t.Error("poll identity changed")
					}
					send(object{"ok": true, "sessionId": id, "state": state, "status": "authorized", "code": "fixture-code"})
				case "callback/exchange":
					exchanges++
					verifier = str(body["catalogRemovalVerifier"])
					if !validRemovalSecret(verifier) || removalChallenge(verifier) != challenge || body["catalogRemovalVersion"] != float64(1) ||
						body["state"] != state || body["sessionId"] != id || body["code"] != "fixture-code" || body["commitMode"] != "deferred" ||
						(mode == "device") != (body["deviceSecret"] == deviceTestSecret) || exchanges != 1 {
						t.Error("invalid exchange or replay")
					}
					m := object{"version": 1, "bridgeId": "bridge", "proof": proof}
					commit := object{"token": proofV2, "expiresAt": time.Now().Add(time.Minute)}
					reply := object{"sessionId": id, "ok": true, "catalogRemoval": m, "commit": commit,
						"mqtt": object{"scheme": "mqtt", "host": "127.0.0.1", "port": broker.Addr().(*net.TCPAddr).Port, "username": "user", "password": "fixture", "bridgeId": "bridge"}}
					switch mode {
					case "missing":
						delete(reply, "catalogRemoval")
					case "wrong bridge":
						m["bridgeId"] = "other"
					case "wrong session":
						reply["sessionId"] = "wps_other"
					case "expired":
						commit["expiresAt"] = time.Now().Add(-time.Minute)
					case "malformed":
						m["proof"] = proof + "="
					case "reused proof":
						reply["bindingProof"] = proof
					}
					send(reply)
				case "callback/commit":
					commits++
					rec, err := readRecordFile(c.root)
					if err != nil || rec.Pending == nil || rec.CatalogRemoval.Proof != proof || activeForRemoval(rec.Binding) || body["commitToken"] != proofV2 || len(body) != 2 {
						t.Error("proof not durably staged or live before commit")
					}
					send(object{"ok": true, "sessionId": id, "state": "committed", "sourceId": "source", "appReturnUrl": origin + "/integrations/source?pairedSource=" + proof})
				case "callback/cancel":
					send(object{"ok": true})
				default:
					t.Error("unexpected endpoint")
					w.WriteHeader(400)
				}
			}))
			old := http.DefaultTransport
			http.DefaultTransport = srv.Client().Transport
			t.Cleanup(func() { srv.Close(); http.DefaultTransport = old })
			base := srv.URL + "/api/seenzus"
			if mode == "legacy" {
				p := &directPair{environment: "fixture", redirect: v2Namespace + "://pair" + CallbackPath}
				if _, err := c.createPair(t.Context(), base, "fixture", p); err != nil {
					t.Fatal(err)
				}
				if p.acceptRemoval(object{"catalogRemoval": object{}}, &Binding{}) == nil {
					t.Fatal("legacy accepted proof")
				}
				return
			}
			args := object{"mode": "relay", "environment": "custom", "custom_environment": "fixture", "api_base": base}
			if mode != "device" {
				args["callback_scope"] = "local"
			}
			start, err := c.Do(t.Context(), "bind", args)
			if err != nil {
				t.Fatal(err)
			}
			c.life.Lock()
			p := c.pairing
			link := p.redirect + "?" + url.Values{"code": {"fixture-code"}, "state": {p.cloud.State}, "environment": {"fixture"}, "session_id": {id}}.Encode()
			c.life.Unlock()
			var receipt string
			if mode != "device" {
				if receive(c, link+"&catalogRemovalVerifier=forged").Code < 400 || receive(c, strings.Replace(link, id, "wps_other", 1)).Code < 400 {
					t.Fatal("accepted injected callback")
				}
				res := receive(c, link)
				receipt = res.Body.String()
				if (res.Code == 200) != (mode == "desktop") || receive(c, link).Code < 400 {
					t.Fatal("incorrect callback or replay", res.Code)
				}
			} else {
				deadline := time.Now().Add(8 * time.Second)
				for {
					c.life.Lock()
					done := c.pairing == nil && !c.committing
					c.life.Unlock()
					if done {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("device flow timeout")
					}
					time.Sleep(15 * time.Millisecond)
				}
			}
			status, err := c.Do(t.Context(), "status", nil)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal([]any{start, status})
			rec := removalRecord(t, c)
			mu.Lock()
			defer mu.Unlock()
			ok := mode == "desktop" || mode == "device"
			if exchanges != 1 || (commits == 1) != ok || (rec.CatalogRemoval.Proof == proof) != ok || (rec.Broker != "") != ok || rec.Pending != nil {
				t.Fatal("activation boundary")
			}
			if ok {
				saved, err := os.ReadFile(filepath.Join(c.root, "private", bindingFile))
				if err != nil || strings.Contains(string(saved), verifier) {
					t.Fatal("verifier persisted")
				}
			}
			for _, secret := range []string{proof, verifier, deviceTestSecret} {
				if secret == "" || strings.Contains(string(raw)+receipt+link, secret) {
					t.Fatal("sensitive data disclosed")
				}
			}
		})
	}
}

func TestCatalogRemovalSessionIsolation(t *testing.T) {
	c := testPairConnector(t)
	a, b := &directPair{environment: "cn"}, &directPair{environment: "cn"}
	for _, p := range []*directPair{a, b} {
		c.offerRemoval(p, environments["cn"], object{"protocolVersion": 2})
	}
	if !validRemovalSecret(a.removalVerifier) || removalChallenge(a.removalVerifier) == removalChallenge(b.removalVerifier) {
		t.Fatal("sessions shared verifier")
	}
	for _, api := range []string{"http://localhost/api/seenzus", "https://other.invalid/api/seenzus", environments["cn"] + "/other"} {
		p := &directPair{environment: "cn"}
		c.offerRemoval(p, api, object{"protocolVersion": 2})
		if p.removalVerifier != "" {
			t.Fatal("untrusted origin offered removal")
		}
	}
}

func TestCatalogRemovalExistingBindingReauthorization(t *testing.T) {
	for _, kind := range []string{"A", "B"} {
		t.Run(kind, func(t *testing.T) {
			c := testPairConnector(t)
			c.parent = nil
			b := Binding{Source: "web_pair", Environment: "cn", Broker: "mqtts://fixture.invalid", BridgeID: "same", TopicRoot: "test", SourceID: "original", WorldID: "world"}
			if kind == "B" {
				b.Cloud = &cloudBinding{API: environments["cn"], ID: uuid(), Proof: fixtureProof()}
			}
			if _, err := c.storeBinding(Binding{}, b); err != nil {
				t.Fatal(err)
			}
			b = removalRecord(t, c).Binding
			c.parent = t.Context()
			c.connected.Store(true)
			c.cancel = func() { c.connected.Store(false) }
			c.done = make(chan struct{})
			close(c.done)
			old := http.DefaultTransport
			http.DefaultTransport = customRelayTransport(func(*http.Request) object {
				t.Error("network used while bound")
				return object{}
			})
			defer func() { http.DefaultTransport = old }()
			before, _ := config.Load(c.root)
			c.pool = &syncFixturePool{view: removalSnapshot("d1")}
			for _, args := range []object{{"mode": "relay", "environment": "cn"}, {"mode": "relay", "environment": "cn", "callback_scope": "local"}, {"api_base": environments["cn"]}} {
				_, err := c.Do(t.Context(), "bind", args)
				var fault *config.Fault
				if !errors.As(err, &fault) || fault.Code != "already_bound" {
					t.Fatal("unexpected reauthorization result", err)
				}
			}
			browser := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: "local-admin", Window: t.Context(), Browser: true})
			_, err := c.Do(browser, "bind", object{"request_id": strings.Repeat("a", 64), "api_base": environments["cn"]})
			var fault *config.Fault
			if !errors.As(err, &fault) || fault.Code != "invalid_binding" {
				t.Fatal("browser relay replaced live pairing")
			}
			if plan, err := c.PrepareRemoval("entry"); err != nil || plan.Confirm != nil {
				t.Fatal("legacy collected deletion")
			}
			if again, retry := c.catalogRound(t.Context()); again || retry {
				t.Fatal("attempted exchange with legacy credential")
			}
			s, err := c.Do(t.Context(), "status", nil)
			rec := removalRecord(t, c)
			after, _ := config.Load(c.root)
			if err != nil || obj(s)["bound"] != true || obj(s)["connected"] != true || obj(s)["catalog_removal_enabled"] != false || obj(s)["catalog_removal_reason"] != "pairing_missing_catalog_removal_proof" ||
				rec.SourceID != b.SourceID || rec.BindingID != b.BindingID || !sameCloud(rec.Cloud, b.Cloud) || rec.Retiring || rec.RemovalSeq != 0 ||
				before.InstallID != after.InstallID || len(after.Connectors) != 1 || after.Connectors[0] != "seenzus" {
				t.Fatal("existing source or association changed")
			}
			view, _ := c.mqttPool(b).View()
			if len(view.Devices) != 1 || catalog(b, view, "command", "")["deviceCount"] != 1 {
				t.Fatal("legacy catalog unavailable")
			}
		})
	}
}
