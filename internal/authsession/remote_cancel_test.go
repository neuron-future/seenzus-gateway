package authsession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func dismissRemote(t *testing.T, m *Manager, s *session, active bool) {
	t.Helper()
	select {
	case <-m.Changes():
	default:
	}
	body := object{"owner": "fixture", "sessionId": s.id}
	got, err := m.RemoteAuth(t.Context(), t.Context(), "cancel", "fixture", body)
	if err != nil || got["cancelled"] != active || len(got) != 1 {
		t.Fatal("incorrect cancel response", err)
	}
	select {
	case <-m.Changes():
	default:
		t.Fatal("missing dismissal notification")
	}
	v, err := m.RemoteAuth(t.Context(), t.Context(), "status", "fixture", object{"owner": "fixture"})
	if err != nil || v != nil || m.remoteFor(t.Context(), "fixture") != nil || s.remote.snapshot.Load() != nil || s.ctx.Err() == nil {
		t.Fatal("dismissed card still visible")
	}
	m.mu.Lock()
	present := m.sessions[s.id] != nil
	m.mu.Unlock()
	s.timerMu.Lock()
	timer := s.timer
	s.timerMu.Unlock()
	s.remote.inputsMu.Lock()
	cleared := s.remote.inputsClosed && s.remote.inputs == nil
	s.remote.inputsMu.Unlock()
	if present || timer != nil || !cleared {
		t.Fatal("session resources retained")
	}
}

func TestRemoteDismissInactive(t *testing.T) {
	for _, mode := range []string{"done", "failed", "expired", "expiry-cleanup-blocked"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := remoteFixture(t, func(object) (any, error) {
					switch mode {
					case "done":
						return object{"entry_id": "fixture", "state": "loaded"}, nil
					case "failed":
						return nil, invalid()
					}
					return object{"type": "form", "flow_id": "fixture", "step_id": "login", "fields": []object{{"name": "password", "type": "password"}}}, nil
				})
				m.backgroundGate = make(remoteGate, 1)
				remoteCall(t, m, "start", nil, nil, true)
				synctest.Wait()
				s := m.remoteFor(t.Context(), "fixture")
				if mode == "done" || mode == "failed" {
					awaitRemote(t, m, mode)
				} else {
					awaitRemote(t, m, "credentials")
					if mode == "expiry-cleanup-blocked" {
						m.backgroundGate.Lock()
					}
					time.Sleep(time.Until(s.limit))
					synctest.Wait()
				}
				dismissRemote(t, m, s, false)
				if mode == "expiry-cleanup-blocked" {
					m.backgroundGate.Unlock()
				}
				synctest.Wait()
				if s.remote.snapshot.Load() != nil {
					t.Fatal("late expiry restored old card")
				}
				select {
				case <-m.Changes():
					t.Fatal("spurious change")
				default:
				}
			})
		})
	}
}

func TestRemoteMideaAutoCloud(t *testing.T) {
	for _, mode := range []string{"complete", "cancel-form", "cancel-submit"} {
		t.Run(mode, func(t *testing.T) {
			const domain = "midea_auto_cloud"
			const path = "/api/config/config_entries/flow"
			deleted, submitting := make(chan struct{}, 1), make(chan struct{}, 1)
			var up websocket.Upgrader
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST " + path, "GET " + path + "/owned":
					json.NewEncoder(w).Encode(object{"type": "form", "flow_id": "owned", "step_id": "user", "data_schema": []object{
						{"name": "username", "type": "string", "required": true},
						{"name": "password", "selector": object{"text": object{"type": "password"}}, "required": true},
					}})
				case "POST " + path + "/owned":
					var input object
					if json.NewDecoder(r.Body).Decode(&input) != nil || input["username"] != "tester" || input["password"] != "synthetic" {
						t.Error("incorrect submission")
					}
					if mode == "cancel-submit" {
						submitting <- struct{}{}
						select {
						case <-r.Context().Done():
						case <-time.After(5 * time.Second):
							t.Error("submit was not interrupted")
						}
						return
					}
					json.NewEncoder(w).Encode(object{"type": "create_entry", "flow_id": "owned", "result": object{"entry_id": "fixture"}})
				case "DELETE " + path + "/owned":
					deleted <- struct{}{}
					w.WriteHeader(http.StatusNoContent)
				case "GET /api/websocket":
					conn, err := up.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					var msg object
					conn.WriteJSON(object{"type": "auth_required"})
					if conn.ReadJSON(&msg) != nil {
						t.Error("missing authentication")
						return
					}
					conn.WriteJSON(object{"type": "auth_ok"})
					if conn.ReadJSON(&msg) != nil || msg["type"] != "config_entries/get" {
						t.Error("unexpected registry query")
						return
					}
					conn.WriteJSON(object{"type": "result", "id": msg["id"], "success": true, "result": []object{{"entry_id": "fixture", "domain": domain, "state": "loaded"}}})
				default:
					t.Error("unexpected engine call", r.Method, r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer api.Close()
			root := t.TempDir()
			if err := config.WritePrivate(root, "engine.json", object{"token": "fixture"}); err != nil {
				t.Fatal(err)
			}
			port := api.Listener.Addr().(*net.TCPAddr).Port
			client := engine.New(root, "", port, 0)
			index := catalog.New(root)
			commit := strings.Repeat("a", 40)
			const header = "Apache License, Version 2.0\n"
			license := header + strings.Repeat("x", 11324-len(header))
			hash := sha256.Sum256([]byte(license))
			digest := hex.EncodeToString(hash[:])
			installed := false
			m := New(root, port, func(ctx context.Context, group, action string, args object) (any, error) {
				switch group + "/" + action {
				case "device/list":
					return []object{}, nil
				case "integration/search":
					return index.Do(ctx, action, args)
				case "integration/install":
					if args["domain"] != domain {
						t.Error("wrong installation domain")
					}
					if args["dry_run"] == true {
						return catalog.Plan{Integration: catalog.Integration{Domain: domain, License: "Apache-2.0"}, Commit: commit, LicenseURL: "https://example.invalid/LICENSE", LicenseText: license, LicenseSHA256: digest, DryRun: true}, nil
					}
					if args["approved_commit"] != commit || args["ref"] != commit || args["approved_license_sha256"] != digest || args["yes"] != true || installed {
						t.Error("unapproved installation")
					}
					installed = true
					return catalog.Plan{Installed: true}, nil
				case "integration/connect":
					if !installed {
						t.Error("flow before activation")
					}
					return flow.Run(ctx, client, action, args)
				}
				return nil, invalid()
			})
			m.Engine = client
			defer m.Close()
			if _, err := startRemote(t, m, object{"owner": "fixture", "domain": domain, "language": "zh-Hans"}); err != nil {
				t.Fatal(err)
			}
			s := m.remoteFor(t.Context(), "fixture")
			v := awaitRemote(t, m, "license")
			if mapAt(v["step"])["text"] != "安装前请先阅读下方原始上游许可条款。\n"+license {
				t.Fatal("lost license text or wrong notice")
			}
			remoteCall(t, m, "submit", v, object{"accepted": false}, false)
			remoteCall(t, m, "submit", v, object{"accepted": true}, true)
			v = awaitRemote(t, m, "credentials")
			if mode != "cancel-form" {
				remoteCall(t, m, "submit", v, object{"username": "tester", "password": "synthetic"}, true)
			}
			if mode == "complete" {
				awaitRemote(t, m, "done")
				dismissRemote(t, m, s, false)
				return
			}
			if mode == "cancel-submit" {
				select {
				case <-submitting:
				case <-time.After(5 * time.Second):
					t.Fatal("no submission")
				}
			}
			dismissRemote(t, m, s, true)
			select {
			case <-deleted:
			case <-time.After(5 * time.Second):
				t.Fatal("owned HA flow not aborted")
			}
			m.backgroundGate.Lock()
			m.backgroundGate.Unlock()
		})
	}
}
