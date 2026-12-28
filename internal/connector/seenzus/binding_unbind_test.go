package seenzus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func fixtureProof() string {
	return base64.RawURLEncoding.EncodeToString([]byte(fixtureHex(16)))
}

type unbindFixture struct {
	c           *Connector
	srv         *httptest.Server
	b           Binding
	op, ack     string
	calls, acks atomic.Int32
}

func cloudTest(t *testing.T, serve func(*unbindFixture, string, object) (int, object)) *unbindFixture {
	t.Helper()
	c := testPairConnector(t)
	c.parent = nil
	f := &unbindFixture{c: c, op: uuid(), ack: fixtureProof()}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body object
		if r.Method != "POST" || r.URL.RawQuery != "" || !strings.HasPrefix(r.URL.Path, prefixV2+"callback/") || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("unexpected request")
			w.WriteHeader(400)
			return
		}
		action := strings.TrimPrefix(r.URL.Path, prefixV2+"callback/")
		proof := f.b.Cloud.Proof
		switch action {
		case "commit":
			code, out := serve(f, action, body)
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(out)
			return
		case "unbind":
			f.calls.Add(1)
			saved, err := c.load()
			if err != nil || saved.Cloud == nil || !generationID.MatchString(saved.Cloud.Request) || saved.Cloud.Request != body["operationId"] || body["confirm"] != true || len(body) != 3 {
				t.Error("request sent before durable intent")
			}
		case "binding-status":
			if len(body) != 1 && len(body) != 2 {
				t.Error("bad query")
			}
		case "unbind-ack":
			f.acks.Add(1)
			proof = f.ack
			saved, err := c.load()
			if err != nil || saved.Cloud != nil && saved.Cloud.ID == f.b.Cloud.ID || body["state"] != "cleared" || body["operationId"] != f.op || len(body) != 3 {
				t.Error("early or invalid ACK")
			}
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(400)
			return
		}
		if body["bindingId"] != f.b.Cloud.ID || r.Header.Get("Authorization") != "Bearer "+proof || r.Header.Get("Cache-Control") != "no-store" {
			t.Error("wrong authority or generation")
		}
		code, out := serve(f, action, body)
		if code == 0 {
			panic(http.ErrAbortHandler)
		}
		if code == 307 {
			w.Header().Set("Location", "/unexpected")
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(out)
	}))
	f.srv = srv
	old := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { srv.Close(); http.DefaultTransport = old })
	f.b = Binding{Source: "web_pair", Broker: "mqtt://127.0.0.1:1", Username: "fixture", Password: uuid(), BridgeID: "same-bridge", TopicRoot: "test", SourceID: "shared", WorldID: "first", Environment: "custom", Cloud: &cloudBinding{API: srv.URL + "/api/seenzus", ID: uuid(), Proof: fixtureProof()}}
	if _, err := c.storeBinding(Binding{}, f.b); err != nil {
		t.Fatal(err)
	}
	var err error
	f.b, err = c.load()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *unbindFixture) result(state string) object {
	return object{"ok": true, "bindingId": f.b.Cloud.ID, "operationId": f.op, "state": state, "sourceDetached": true, "credentialsRevoked": true, "ackProof": f.ack, "ackExpiresAt": time.Now().Add(30 * 24 * time.Hour).Format(time.RFC3339Nano)}
}
func (f *unbindFixture) args(force bool) object {
	return object{"binding_id": f.b.BindingID, "bridge_id": f.b.BridgeID, "force": force}
}
func (f *unbindFixture) do(t *testing.T, force bool, want string) object {
	t.Helper()
	res, err := f.c.Do(t.Context(), "unbind", f.args(force))
	var fault *config.Fault
	if want == "" && err != nil || want != "" && (!errors.As(err, &fault) || fault.Code != want) {
		t.Fatalf("expected %q, got %v", want, err)
	}
	return obj(res)
}
func (f *unbindFixture) tick(t *testing.T) {
	f.c.cloud.earliest = time.Time{}
	f.c.cloud.next = time.Time{}
	f.c.reconcile(t.Context(), "")
}

func TestCloudUnbindUnknownAndConcurrent(t *testing.T) {
	var n atomic.Int32
	var firstKey atomic.Value
	entered, resume := make(chan struct{}), make(chan struct{})
	f := cloudTest(t, func(f *unbindFixture, action string, body object) (int, object) {
		switch n.Add(1) {
		case 1:
			firstKey.Store(body["operationId"])
			close(entered)
			<-resume
			return 0, nil // request lost before acceptance
		case 2, 3:
			if action != "binding-status" || body["operationId"] != firstKey.Load() {
				t.Error("unknown outcome blindly replayed")
			}
			out := object{"ok": true, "bindingId": f.b.Cloud.ID, "state": "active"}
			if n.Load() == 3 {
				out["operationState"] = "not_accepted"
				out["requestOperationId"] = body["operationId"]
			}
			return 200, out
		case 4:
			if action != "unbind" || body["operationId"] != firstKey.Load() {
				t.Error("idempotency key changed")
			}
			return 202, object{"ok": true, "bindingId": f.b.Cloud.ID, "requestOperationId": body["operationId"], "operationId": f.op, "state": "revoking", "retryAfterSeconds": 3}
		case 5:
			if action != "binding-status" || body["operationId"] != f.op {
				t.Error("did not poll canonical operation")
			}
			out := f.result("unbound")
			out["requestOperationId"] = body["operationId"]
			return 200, out
		case 6:
			return 0, nil // receipt response lost
		case 7:
			return 200, f.result("cleared")
		}
		t.Error("unexpected request")
		return 500, nil
	})
	c := f.c
	done := make(chan error, 1)
	go func() { _, err := c.Do(t.Context(), "unbind", f.args(false)); done <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no request")
	}
	_, second := c.Do(t.Context(), "unbind", f.args(false))
	close(resume)
	if <-done == nil || second == nil || f.calls.Load() != 1 {
		t.Fatal("duplicate or premature success")
	}
	f.tick(t)
	if f.calls.Load() != 1 {
		t.Fatal("active alone retried")
	}
	f.tick(t)
	b, _ := c.load()
	if !b.Retiring || b.Cloud.Operation != f.op || b.Cloud.Request != firstKey.Load() {
		t.Fatal("lost canonical mapping")
	}
	c.reconcile(t.Context(), "")
	if n.Load() != 4 {
		t.Fatal("ignored retryAfterSeconds")
	}
	f.tick(t)
	checkUnbound(t, c)
	c.sendReceipts(t.Context())
	rec, _ := readRecordFile(c.root)
	if len(rec.Receipts) != 1 {
		t.Fatal("lost receipt on transport failure")
	}
	next := f.b
	next.WorldID = "second"
	next.Cloud = &cloudBinding{API: f.b.Cloud.API, ID: uuid(), Proof: fixtureProof()}
	if _, err := c.storeBinding(Binding{}, next); err != nil {
		t.Fatal(err)
	}
	restarted := New(c.root, nil)
	restarted.sendReceipts(t.Context())
	rec, _ = readRecordFile(c.root)
	if len(rec.Receipts) != 0 || rec.Cloud == nil || rec.Cloud.ID != next.Cloud.ID || f.acks.Load() != 2 {
		t.Fatal("late ACK interfered with rebind")
	}
	f.do(t, false, "binding_changed")
	f.do(t, true, "binding_changed")
}

func TestCloudUnbindFailuresAndForce(t *testing.T) {
	t.Run("force preflight denied", func(t *testing.T) {
		f := cloudTest(t, func(*unbindFixture, string, object) (int, object) {
			return 403, object{"error": "insufficient_permission"}
		})
		f.do(t, true, "insufficient_permission")
		b, err := f.c.load()
		if err != nil || b.Cloud == nil || !b.Cloud.Denied || b.Retiring || f.calls.Load() != 0 {
			t.Fatal("forced deletion despite revoked delegation")
		}
	})
	for _, code := range []int{401, 403, 404, 409, 410, 429, 500, 307, 200, 202} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f := cloudTest(t, func(f *unbindFixture, _ string, _ object) (int, object) {
				data := f.result("unbound")
				if code == 403 {
					data = object{"error": "insufficient_permission"}
				}
				if code == 200 {
					data["bindingId"] = uuid()
				}
				return code, data
			})
			want := "unbind_unverified"
			if code == 403 {
				want = "insufficient_permission"
			}
			f.do(t, false, want)
			f.tick(t)
			if code == 403 {
				f.do(t, true, want)
			} else {
				f.do(t, true, "force_not_allowed")
			}
			b, _ := f.c.load()
			if b.Cloud == nil || b.Cloud.ID != f.b.Cloud.ID || b.Retiring || f.calls.Load() != 1 || f.acks.Load() != 0 {
				t.Fatal("cleared or retried without authority")
			}
			if code == 403 && (b.Cloud.Request != "" || f.c.status(b)["unbind_state"] != "insufficient_permission") {
				t.Fatal("delegation denial not retained")
			}
		})
	}
	f := cloudTest(t, func(*unbindFixture, string, object) (int, object) { t.Error("unexpected call"); return 500, nil })
	f.srv.Close()
	f.do(t, false, "unbind_offline")
	b, _ := f.c.load()
	if b.Cloud == nil || b.Cloud.Request == "" || f.c.status(b)["force_allowed"] != true {
		t.Fatal("lost offline intent")
	}
	result := f.do(t, true, "")
	if result["local_only"] != true || result["cloud_synced"] != false {
		t.Fatal("misleading force success")
	}
	checkUnbound(t, f.c)
	rec, _ := readRecordFile(f.c.root)
	if len(rec.Receipts) != 0 || rec.Cloud != nil || rec.Password != "" {
		t.Fatal("force kept secrets or deferred work")
	}
	New(f.c.root, nil).reconcile(t.Context(), "")
}

func TestCloudImmediateAndRestartRevoking(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprint(delayed), func(t *testing.T) {
			f := cloudTest(t, func(f *unbindFixture, action string, body object) (int, object) {
				if action == "unbind-ack" {
					return 200, f.result("cleared")
				}
				if delayed && action == "unbind" {
					return 202, object{"ok": true, "bindingId": f.b.Cloud.ID, "state": "revoking", "operationId": f.op, "requestOperationId": body["operationId"], "retryAfterSeconds": 1}
				}
				out := f.result("unbound")
				out["requestOperationId"] = body["operationId"]
				return 200, out
			})
			if _, err := f.c.Do(t.Context(), "unbind", object{}); err == nil || f.calls.Load() != 0 {
				t.Fatal("missing local confirmation accepted")
			}
			if delayed {
				f.do(t, false, "unbind_revoking")
				b, err := f.c.load()
				if err != nil || !b.Retiring || b.Password == "" {
					t.Fatal("cleared at revoking")
				}
				f.c = New(f.c.root, nil)
				f.tick(t)
			} else if result := f.do(t, false, ""); result["cloud_synced"] != true || result["bound"] != false {
				t.Fatal("wrong success result")
			}
			checkUnbound(t, f.c)
			f.c.sendReceipts(t.Context())
			if f.calls.Load() != 1 || f.acks.Load() != 1 {
				t.Fatal("duplicate mutation or missing receipt")
			}
		})
	}
}

func TestCloudRefusedBrokerRecovery(t *testing.T) {
	for _, refusal := range []byte{4, 5} {
		t.Run(fmt.Sprint(refusal), func(t *testing.T) {
			broker, connects := unbindBroker(t, func(conn net.Conn) {
				packet, err := packets.ReadPacket(conn)
				if _, ok := packet.(*packets.ConnectPacket); !ok || err != nil {
					t.Error("missing CONNECT")
					return
				}
				_, _ = conn.Write([]byte{0x20, 2, 0, refusal})
			})
			var polls atomic.Int32
			f := cloudTest(t, func(f *unbindFixture, action string, _ object) (int, object) {
				if action == "unbind-ack" {
					return 200, f.result("cleared")
				}
				if action != "binding-status" {
					t.Error("unexpected mutation")
				}
				switch polls.Add(1) {
				case 1:
					return 200, object{"ok": true, "state": "active", "bindingId": f.b.Cloud.ID}
				case 2:
					if connects.Load() == 0 {
						t.Error("expected MQTT refusal")
					}
					return 401, object{"error": "invalid_proof"}
				default:
					return 200, f.result("unbound")
				}
			})
			f.b.Broker = broker.Broker
			if err := f.c.writeBinding(f.b); err != nil {
				t.Fatal(err)
			}
			c := New(f.c.root, pool.New(nil))
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); c.Run(ctx) }()
			until := time.Now().Add(8 * time.Second)
			for time.Now().Before(until) && f.acks.Load() == 0 {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			<-done
			if f.acks.Load() != 1 || f.calls.Load() != 0 || polls.Load() < 3 {
				t.Fatal("MQTT refusal alone removed the binding or failed to trigger HTTPS recovery")
			}
			checkUnbound(t, c)
		})
	}
}

func TestCloudRejectedKeyDoesNotBlockApp(t *testing.T) {
	var polls atomic.Int32
	f := cloudTest(t, func(f *unbindFixture, action string, body object) (int, object) {
		if action == "unbind" {
			return 0, nil
		}
		if body["operationId"] != nil {
			return 409, object{"error": "operation_conflict"}
		}
		if polls.Add(1) == 1 {
			return 200, object{"ok": true, "state": "active", "bindingId": f.b.Cloud.ID, "operationState": "not_accepted"}
		}
		return 200, f.result("unbound")
	})
	f.do(t, false, "unbind_unverified")
	f.tick(t)
	if b, _ := f.c.load(); b.Cloud == nil || f.calls.Load() != 1 {
		t.Fatal("conflict triggered deletion")
	}
	f.tick(t)
	checkUnbound(t, f.c)
}

func TestCloudExpiredCommitReplayAfterProof(t *testing.T) {
	var checks, replay atomic.Int32
	token := uuid()
	f := cloudTest(t, func(f *unbindFixture, action string, body object) (int, object) {
		if action == "commit" {
			if checks.Load() != 1 || body["commitToken"] != token || body["sessionId"] != "wps_expired" {
				t.Error("blind or changed commit")
			}
			replay.Add(1)
			return 200, object{"ok": true, "state": "committed", "sessionId": "wps_expired", "bindingId": f.b.Cloud.ID, "sourceId": "source"}
		}
		if action != "binding-status" {
			t.Error("expected status")
		}
		checks.Add(1)
		return 200, object{"ok": true, "state": "active", "bindingId": f.b.Cloud.ID}
	})
	c := f.c
	b := f.b
	b.SourceID = ""
	b.PairOwner = "local-admin"
	b.SessionID = "wps_expired"
	b.Pending = &pendingCommit{Owner: b.PairOwner, API: b.Cloud.API, Expires: time.Now().Add(-time.Minute), Token: token}
	if err := c.writeBinding(b); err != nil {
		t.Fatal(err)
	}
	b, err := c.load()
	if err != nil {
		t.Fatal("cannot reload candidate")
	}
	c.parent = t.Context()
	c.life.Lock()
	out, _, err := c.resumeCommit(t.Context(), b)
	c.stop()
	c.life.Unlock()
	if err != nil || obj(out)["bound"] != true || replay.Load() != 1 {
		t.Fatal("lost commit recovery", err)
	}
}

func TestCloudDeletionRecovery(t *testing.T) {
	for _, mode := range []string{"startup", "staged", "expired", "superseded", "lost-response"} {
		t.Run(mode, func(t *testing.T) {
			f := cloudTest(t, func(f *unbindFixture, action string, body object) (int, object) {
				if action == "unbind" && mode == "lost-response" {
					return 0, nil
				}
				if action == "binding-status" && mode != "staged" {
					if mode == "superseded" {
						return 200, f.result("superseded")
					}
					return 200, f.result("unbound")
				}
				if action != "unbind-ack" {
					t.Error("unexpected recovery request")
				}
				if mode == "expired" {
					return 410, object{"error": "ack_expired"}
				}
				return 200, f.result("cleared")
			})
			if mode == "lost-response" {
				f.do(t, false, "unbind_unverified")
			}
			if mode == "staged" {
				r := bindingAnswer{code: 200, body: f.result("unbound")}
				ack, valid := r.terminal(*f.b.Cloud)
				if !valid {
					t.Fatal("invalid synthesized terminal")
				}
				b, _ := f.c.load()
				if f.c.stageReceipt(b, ack) != nil {
					t.Fatal("stage")
				}
				f.c.sendReceipts(t.Context())
				if f.acks.Load() != 0 {
					t.Fatal("acked before clear")
				}
			}
			c := New(f.c.root, pool.New(nil))
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); c.Run(ctx) }()
			until := time.Now().Add(4 * time.Second)
			for time.Now().Before(until) {
				c.life.Lock()
				rec, err := readRecordFile(c.root)
				c.life.Unlock()
				if err == nil && rec.Cloud == nil && len(rec.Receipts) == 0 && f.acks.Load() == 1 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			<-done
			checkUnbound(t, c)
			rec, _ := readRecordFile(c.root)
			if len(rec.Receipts) != 0 || f.acks.Load() != 1 || mode == "lost-response" && f.calls.Load() != 1 {
				t.Fatalf("recovery failed requests=%d ACKs=%d pending=%d", f.calls.Load(), f.acks.Load(), len(rec.Receipts))
			}
		})
	}
}

func TestCloudHintAndStaleTerminal(t *testing.T) {
	f := cloudTest(t, func(f *unbindFixture, action string, _ object) (int, object) {
		if action != "binding-status" {
			t.Error("hint performed a mutation")
		}
		return 200, f.result("unbound")
	})
	c := f.c
	for len(c.cloud.wake) > 0 {
		<-c.cloud.wake
	}
	for _, tc := range []struct {
		stale, retained bool
		want            int
	}{{true, false, 409}, {false, true, 403}, {false, false, 202}} {
		id := f.b.Cloud.ID
		if tc.stale {
			id = uuid()
		}
		raw, _ := json.Marshal(object{"msgId": "hint", "method": "POST", "path": bindingChangedPath, "body": object{"type": "binding_changed", "bindingId": id, "operationId": f.op}})
		_, got := c.handleCommand(t.Context(), f.b, incoming{id: "hint", payload: raw, retained: tc.retained})
		if got.Status != tc.want || len(c.cloud.wake) != map[bool]int{true: 1}[tc.want == 202] {
			t.Fatal("unexpected wake result", got.Status)
		}
	}
	if b, _ := c.load(); b.Cloud == nil {
		t.Fatal("hint alone removed binding")
	}
	c.reconcile(t.Context(), <-c.cloud.wake)
	checkUnbound(t, c)
	for _, key := range []string{"ok", "bindingId", "operationId", "sourceDetached", "credentialsRevoked", "ackExpiresAt", "ackProof"} {
		out := f.result("unbound")
		delete(out, key)
		if _, ok := (bindingAnswer{code: 200, body: out}).terminal(*f.b.Cloud); ok {
			t.Fatal("missing", key)
		}
	}
}

func TestCloudDeferredCommitAndNegotiation(t *testing.T) {
	for _, mode := range []string{"replay", "status", "exchange-lost", "legacy", "wrong-generation", "immediate"} {
		t.Run(mode, func(t *testing.T) {
			c := testPairConnector(t)
			id, proof, commit := uuid(), fixtureProof(), uuid()
			var commits, queries atomic.Int32
			var base string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body object
				if json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Error("invalid body")
					return
				}
				send := func(m object) { _ = json.NewEncoder(w).Encode(m) }
				switch strings.TrimPrefix(r.URL.Path, prefixV2) {
				case "session":
					if obj(body["capabilities"])[unbindCapability] != true {
						t.Error("capability not offered")
					}
					m := deviceReply("https://"+r.Host, "wps_test")
					if mode != "legacy" {
						m["capabilities"] = object{unbindCapability: true}
					}
					send(m)
				case "callback/exchange":
					if mode == "exchange-lost" {
						panic(http.ErrAbortHandler)
					}
					m := object{"ok": true, "sessionId": "wps_test", "worldId": "world", "sourceId": "source", "bindingId": id, "bindingProof": proof,
						"mqtt":   object{"host": "127.0.0.1", "scheme": "mqtt", "port": 1, "username": "fixture", "password": "fixture", "bridgeId": "same-bridge"},
						"commit": object{"token": commit, "expiresAt": time.Now().Add(time.Minute)}}
					if mode == "wrong-generation" {
						m["bindingId"] = strings.ToUpper(id)
					}
					if mode == "immediate" {
						delete(m, "commit")
					}
					send(m)
				case "callback/cancel":
					send(object{"ok": true})
				case "callback/commit":
					rec, err := readRecordFile(c.root)
					if err != nil || rec.Pending == nil || rec.Pending.Token != commit || body["commitToken"] != commit ||
						mode != "legacy" && (rec.Cloud == nil || rec.Cloud.ID != id || rec.Cloud.Proof != proof || rec.Cloud.API != base) {
						t.Error("not durably prepared")
					}
					st, e := os.Stat(filepath.Join(c.root, "private", bindingFile))
					if e != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0600 {
						t.Error("binding permissions")
					}
					n := commits.Add(1)
					if mode == "status" || mode == "replay" && n == 1 {
						panic(http.ErrAbortHandler)
					}
					send(object{"ok": true, "state": "committed", "sessionId": "wps_test", "sourceId": "source", "bindingId": id})
				case "callback/binding-status":
					queries.Add(1)
					if body["bindingId"] != id || r.Header.Get("Authorization") != "Bearer "+proof {
						t.Error("status proof mismatch")
					}
					send(object{"ok": true, "bindingId": id, "state": "active", "sourceId": "source"})
				default:
					t.Error("unknown path")
				}
			}))
			old := http.DefaultTransport
			http.DefaultTransport = srv.Client().Transport
			defer func() { c.life.Lock(); c.stop(); c.life.Unlock(); srv.Close(); http.DefaultTransport = old }()
			base = srv.URL + "/api/seenzus"
			p := &directPair{environment: "custom", expires: time.Now().Add(time.Minute)}
			p.issuer.Owner = "local-admin"
			var err error
			p.cloud, p.device, err = c.createDevicePair(t.Context(), base, "", p)
			if err != nil {
				t.Fatal(err)
			}
			c.life.Lock()
			c.pairing = p
			out, _, err := c.exchangePair(p, "synthetic", false)
			c.life.Unlock()
			if mode == "exchange-lost" || mode == "wrong-generation" || mode == "immediate" {
				if err == nil || commits.Load() != 0 {
					t.Fatal("blind commit")
				}
				return
			}
			if err != nil || obj(out)["bound"] != true {
				t.Fatal("commit failed", err)
			}
			saved, err := c.load()
			if err != nil || saved.Pending != nil || saved.BindingID == id || (saved.Cloud == nil) != (mode == "legacy") {
				t.Fatal("activation mismatch")
			}
			if mode == "status" && queries.Load() != 1 || mode == "replay" && commits.Load() != 2 {
				t.Fatal("recovery not exercised")
			}
			status, _ := c.Do(WithLocalBindingID(t.Context()), "status", nil)
			raw, _ := json.Marshal([]any{out, status, c.presence(saved, "online")})
			for _, secret := range []string{id, proof, commit} {
				if strings.Contains(string(raw), secret) {
					t.Fatal("private material exposed")
				}
			}
		})
	}
}

func TestCloudStaleResponseAndRestore(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	f := cloudTest(t, func(f *unbindFixture, _ string, _ object) (int, object) {
		close(entered)
		<-release
		return 200, f.result("superseded")
	})
	c := f.c
	next := f.b
	next.Cloud = &cloudBinding{API: f.b.Cloud.API, ID: uuid(), Proof: fixtureProof()}
	done := make(chan struct{})
	go func() { defer close(done); c.reconcile(t.Context(), "") }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("status unavailable")
	}
	c.life.Lock()
	_, err := c.storeBinding(f.b, next)
	c.life.Unlock()
	close(release)
	<-done
	b, _ := c.load()
	if err != nil || b.Cloud == nil || b.Cloud.ID != next.Cloud.ID {
		t.Fatal("late response cleared replacement")
	}
	staging := testPairConnector(t)
	if staging.writeBinding(f.b) != nil || PreserveCloudBinding(c.root, staging.root) != nil {
		t.Fatal("restore preparation")
	}
	restored, _ := staging.load()
	if restored.Cloud == nil || restored.Cloud.ID != next.Cloud.ID {
		t.Fatal("restored an obsolete generation")
	}
}
