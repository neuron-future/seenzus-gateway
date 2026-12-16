package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func TestResetDuringFlowDelete(t *testing.T) {
	for _, mode := range []string{"late", "abort", "orphans"} {
		t.Run(mode, func(t *testing.T) {
			const path = "/api/config/config_entries/flow"
			root := t.TempDir()
			posted, reply := make(chan struct{}), make(chan struct{})
			deleting, release := make(chan struct{}), make(chan struct{})
			respond := sync.OnceFunc(func() { close(reply) })
			ack := sync.OnceFunc(func() { close(release) })
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := "new-flow"
				switch r.Method + " " + r.URL.Path {
				case "POST " + path:
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						return
					}
					if body["handler"] == "old" {
						close(posted)
						<-reply
						id = "old-flow"
					}
				case "DELETE " + path + "/old-flow":
					close(deleting)
					<-release
					w.WriteHeader(http.StatusNoContent)
					return
				case "GET " + path + "/new-flow":
				default:
					t.Error("unexpected engine call")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"type": "form", "flow_id": id, "step_id": "login"})
			}))
			defer api.Close()
			defer respond()
			defer ack()
			port := api.Listener.Addr().(*net.TCPAddr).Port
			if err := config.Init(root, config.Settings{Listen: "127.0.0.1:0", Language: "en", EnginePort: port, BrokerPort: 3}); err != nil {
				t.Fatal(err)
			}
			if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
				t.Fatal(err)
			}
			s := &Server{root: root}
			if err := s.reset(); err != nil {
				t.Fatal(err)
			}
			defer func() { s.sessions.Close() }()
			old := s.client
			wait := func(ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(time.Second):
					t.Fatal("engine request stalled")
				}
			}
			form := func(err error) {
				t.Helper()
				var fault *config.Fault
				if !errors.As(err, &fault) || fault.Code != "flow_input_required" {
					t.Fatal("flow did not reach form", err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := flow.Run(flow.WithRemoteCreate(ctx, func() {}), old, "connect", map[string]any{"domain": "old", "request_id": "first"})
				result <- err
			}()
			wait(posted)
			if mode == "late" {
				cancel()
				if !errors.Is(<-result, context.Canceled) {
					t.Fatal("initial request did not detach")
				}
				respond()
			} else {
				respond()
				form(<-result)
				go func() {
					if mode == "abort" {
						result <- flow.Abort(ctx, old, flow.Target{Action: "connect", Domain: "old", RequestID: "first"})
					} else {
						result <- flow.CleanupOrphans(ctx, old)
					}
				}()
			}
			wait(deleting)
			if err := s.reset(); err != nil || s.client == old {
				t.Fatal("client was not replaced", err)
			}
			args := map[string]any{"domain": "fresh", "request_id": "second"}
			_, err := s.coreCall(t.Context(), "integration", "connect", args)
			form(err)
			ack()
			if mode != "late" {
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			}
			old.FlowMu.Lock()
			old.FlowMu.Unlock()
			var state map[string]map[string]any
			if err := config.ReadPrivate(root, "flows.json", &state); err != nil {
				t.Fatal(err)
			}
			first := state["connect/old/first"]
			if mode == "late" && first != nil || mode != "late" && (first["abandoned"] != true || first["abort_pending"] == true) {
				t.Fatal("old DELETE was not settled")
			}
			// An explicit ID requires the new owner's durable registration.
			args["flow_id"] = "new-flow"
			_, err = s.coreCall(t.Context(), "integration", "connect", args)
			form(err)
		})
	}
}
