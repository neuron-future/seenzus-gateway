package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestStaleFlowWrites(t *testing.T) {
	root := t.TempDir()
	const key = "connect/demo/req"
	if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}
	before := sessions{key: {FlowID: "old", Domain: "demo"}}
	if err := config.WritePrivate(root, "flows.json", before); err != nil {
		t.Fatal(err)
	}
	replacement := session{FlowID: "replacement", Domain: "demo"}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" || r.URL.Path != path+"/old" {
			t.Error("unexpected request")
		}
		_, err := registry(root, func(state sessions) (bool, error) {
			state[key] = replacement
			return true, nil
		})
		if err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()
	c := engine.New(root, "", api.Listener.Addr().(*net.TCPAddr).Port, 0)
	if err := Abort(t.Context(), c, Target{Action: "connect", Domain: "demo", RequestID: "req"}); err != nil {
		t.Fatal(err)
	}
	if err := saveFlow(t.Context(), root, before, key, nil); err == nil {
		t.Fatal("stale request removed the new owner")
	}
	state, err := registry(root, nil)
	if s := state[key]; err != nil || s.FlowID != replacement.FlowID || s.Abandoned {
		t.Fatal("old DELETE rewrote the new owner", err)
	}
}

func TestLateCreateOwnership(t *testing.T) {
	root := t.TempDir()
	const live = "connect/new/newreq"
	const old = "connect/old/oldreq"
	state := sessions{live: {Domain: "new", FlowID: "live"}}
	if err := config.WritePrivate(root, "flows.json", state); err != nil {
		t.Fatal(err)
	}
	if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" || r.URL.Path != path+"/late" {
			t.Error("unexpected cleanup target")
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer api.Close()
	c := engine.New(root, "", api.Listener.Addr().(*net.TCPAddr).Port, 0)
	retireLateCreate(c, old, "old", "live")
	retireLateCreate(c, live, "new", "replacement")
	if attempts.Load() != 0 {
		t.Fatal("conflicting ownership allowed a DELETE")
	}
	retireLateCreate(c, old, "old", "late")
	check := func(pending bool) {
		t.Helper()
		var got sessions
		if err := config.ReadPrivate(root, "flows.json", &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[live].FlowID != "live" || got[live].Abandoned ||
			got[old].FlowID != "late" || !got[old].Abandoned || got[old].AbortPending != pending {
			t.Fatal("lost retry state or modified another request")
		}
	}
	check(true)
	if err := Abort(t.Context(), c, Target{Action: "connect", Domain: "old", RequestID: "oldreq"}); err != nil {
		t.Fatal(err)
	}
	check(false)
	if attempts.Load() != 2 {
		t.Fatal("missing retry")
	}
}

// A durable write may consume the entire shared budget on a slow disk.
// Hold the same root lock until expiry to make this ordering deterministic.
// No remote request is allowed after expiry. Restart must still retry.
func TestAbortPendingRetryAfterRegistryDelay(t *testing.T) {
	root := t.TempDir()
	const key = "connect/demo/old"
	if err := config.WritePrivate(root, "flows.json", sessions{key: {Domain: "demo", FlowID: "stale"}}); err != nil {
		t.Fatal(err)
	}
	if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" || r.URL.Path != path+"/stale" {
			t.Error("unexpected request")
		}
		attempts.Add(1)
		w.WriteHeader(404)
	}))
	defer api.Close()
	port := api.Listener.Addr().(*net.TCPAddr).Port
	unlock := config.LockFlowRegistry(root)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Abort(ctx, engine.New(root, "", port, 0), Target{Action: "connect", Domain: "demo", RequestID: "old", FlowID: "stale"})
	}()
	<-ctx.Done()
	unlock()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) || attempts.Load() != 0 {
		t.Fatalf("late DELETE: %v", err)
	}
	var state sessions
	if err := config.ReadPrivate(root, "flows.json", &state); err != nil || !state[key].Abandoned || !state[key].AbortPending || state[key].AbortAttempts != 0 {
		t.Fatal("not safely pending", err)
	}
	if err := CleanupOrphans(t.Context(), engine.New(root, "", port, 0)); err != nil || attempts.Load() != 1 {
		t.Fatal("restart did not retry", err)
	}
	if err := config.ReadPrivate(root, "flows.json", &state); err != nil || !state[key].Abandoned || state[key].AbortPending {
		t.Fatal("retry not durably cleared", err)
	}
}

func TestAbortPendingRetry(t *testing.T) {
	// Abort persists the pending owner before sending DELETE. Allow for slow
	// Windows race builds here; TestAbortPendingRetryAfterRegistryDelay covers
	// expiry before the request reaches the server.
	const abortTimeout = 2 * time.Second
	for _, tc := range []struct {
		name    string
		timeout bool
		retry   string
		code    int
	}{
		{"500-startup", false, "startup", 200}, {"timeout-startup", true, "startup", 404},
		{"500-connect", false, "connect", 404}, {"timeout-connect", true, "connect", 200},
		{"500-reauth", false, "reauth", 200},
		{"timeout-entry-only", true, "reauth", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			key := "connect/demo/old"
			entryOnly := tc.name == "timeout-entry-only"
			if entryOnly {
				key = "reauth/account/old"
			}
			var attempts atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "DELETE" && r.URL.Path == path+"/stale":
					if attempts.Add(1) == 1 {
						if tc.timeout {
							select {
							case <-r.Context().Done():
							case <-time.After(2 * abortTimeout):
								t.Error("DELETE did not time out")
							}
							return
						}
						w.WriteHeader(500)
						return
					}
					w.WriteHeader(tc.code)
				case r.Method == "POST" && r.URL.Path == path:
					if attempts.Load() != 2 {
						t.Error("started before cleanup")
					}
					json.NewEncoder(w).Encode(map[string]any{"flow_id": "new", "type": "form", "step_id": "start"})
				case r.URL.Path == "/api/websocket" && tc.retry == "reauth":
					if attempts.Load() != 2 {
						t.Error("reauth discovery preceded cleanup")
					}
					// Stop at discovery. This fixture has no new pending reauth.
					w.WriteHeader(503)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer api.Close()
			port := api.Listener.Addr().(*net.TCPAddr).Port
			c := engine.New(root, "", port, 0)
			target := Target{Action: "connect", Domain: "demo", RequestID: "old", FlowID: "stale"}
			if entryOnly {
				target.Action = "reauth"
				target.EntryID = "account"
			}
			state := sessions{key: {FlowID: "stale", Domain: "demo", EntryID: target.EntryID}}
			for name, v := range map[string]any{"flows.json": state, "engine.json": map[string]string{"token": "fixture"}, "flow-form-stale.json": struct{}{}, "flow-auth-stale.json": struct{}{}} {
				if err := config.WritePrivate(root, name, v); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), abortTimeout)
			defer cancel()
			err := Abort(ctx, c, target)
			if err == nil || attempts.Load() != 1 || tc.timeout && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected one failed DELETE, got %d attempts, err=%v", attempts.Load(), err)
			}
			check := func(pending bool) {
				t.Helper()
				var saved map[string]map[string]any
				if err := config.ReadPrivate(root, "flows.json", &saved); err != nil || saved[key]["abandoned"] != true || (saved[key]["abort_pending"] == true) != pending {
					t.Fatalf("incorrect durable state: %v %v", saved[key], err)
				}
				for _, name := range []string{"flow-form-stale.json", "flow-auth-stale.json"} {
					var dst any
					err := config.ReadPrivate(root, name, &dst)
					if pending && err != nil || !pending && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("incorrect prompt state: %s %v", name, err)
					}
				}
			}
			check(true)
			if err := config.DiscardPrompts(root); err != nil {
				t.Fatal(err)
			}
			check(true)
			c = engine.New(root, "", port, 0)
			reject := func() {
				_, err := Run(t.Context(), c, target.Action, map[string]any{"domain": "demo", "entry_id": target.EntryID, "request_id": "old", "flow_id": "stale"})
				var fault *config.Fault
				if !errors.As(err, &fault) || fault.Code != "flow_expired" {
					t.Fatalf("expired request reused: %v", err)
				}
			}
			reject()
			if attempts.Load() != 1 {
				t.Fatal("expired request retried")
			}
			if tc.retry == "startup" {
				if err := CleanupOrphans(t.Context(), c); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := config.ReadPrivate(root, "flows.json", &state); err != nil {
					t.Fatal(err)
				}
				state["connect/other/hold"] = session{Domain: "other", FlowID: "foreign", Abandoned: true, AbortPending: true}
				state["connect/demo/live"] = session{Domain: "demo", FlowID: "live"}
				if err := config.WritePrivate(root, "flows.json", state); err != nil {
					t.Fatal(err)
				}
				args := map[string]any{"domain": "demo", "request_id": "fresh"}
				if tc.retry == "reauth" {
					args["entry_id"] = "account"
					if entryOnly {
						delete(args, "domain")
					}
				}
				raw, err := Run(t.Context(), c, tc.retry, args)
				if tc.retry == "connect" && str(obj(raw), "flow_id") != "new" {
					t.Fatalf("fresh flow failed %v", err)
				}
			}
			check(false)
			reject()
			if attempts.Load() != 2 {
				t.Fatalf("DELETE count %d", attempts.Load())
			}
		})
	}
}

// Expire the parent budget on demand. A short wall-clock deadline can
// expire during persistence, while a longer one allows a second DELETE.
type orphanBudget struct {
	context.Context
	expired chan struct{}
}

func (b orphanBudget) Done() <-chan struct{} { return b.expired }

func (b orphanBudget) Err() error {
	select {
	case <-b.expired:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestOrphanBudgetExhausted(t *testing.T) {
	for _, retry := range []string{"startup", "connect"} {
		t.Run(retry, func(t *testing.T) {
			root := t.TempDir()
			const first = "connect/alpha/oldA"
			const second = "connect/beta/oldB"
			state := sessions{
				first:               {Domain: "alpha", FlowID: "flowA"},
				second:              {Domain: "beta", FlowID: "flowB"},
				"connect/beta/done": {Domain: "beta", FlowID: "done", Completed: true},
				"connect/beta/":     {Domain: "beta", FlowID: "unkeyed"},
			}
			for name, data := range map[string]any{
				"flows.json": state, "engine.json": map[string]string{"token": "fixture"},
				"flow-auth-flowB.json": struct{}{}, "flow-form-flowB.json": struct{}{},
			} {
				if err := config.WritePrivate(root, name, data); err != nil {
					t.Fatal(err)
				}
			}
			// Observe the disk at the network boundary as well as after the timeout.
			checkState := func(pendingA, pendingB bool) {
				t.Helper()
				var disk sessions
				if err := config.ReadPrivate(root, "flows.json", &disk); err != nil {
					t.Error(err)
					return
				}
				for key, pending := range map[string]bool{first: pendingA, second: pendingB} {
					if s := disk[key]; !s.Abandoned || s.AbortPending != pending {
						t.Errorf("%s: abandoned=%v abort_pending=%v, want true/%v", key, s.Abandoned, s.AbortPending, pending)
					}
				}
				if !disk["connect/beta/done"].Completed {
					t.Error("lost completed flow")
				}
				for _, key := range []string{"connect/beta/done", "connect/beta/"} {
					if s, ok := disk[key]; !ok || s.Abandoned || s.AbortPending {
						t.Errorf("changed excluded flow %s", key)
					}
				}
			}
			var attempts, a, b atomic.Int32
			ctx := orphanBudget{context.WithoutCancel(t.Context()), make(chan struct{})}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "DELETE" {
					if attempts.Add(1) == 1 {
						checkState(true, true)
						if r.URL.Path != path+"/flowA" {
							t.Error("expected flowA first")
						}
						close(ctx.expired)
						select {
						case <-r.Context().Done():
						case <-time.After(5 * time.Second):
							t.Error("DELETE outlived the cleanup budget")
						}
						return
					}
					switch r.URL.Path {
					case path + "/flowA":
						a.Add(1)
						w.WriteHeader(200)
					case path + "/flowB":
						b.Add(1)
						if retry == "startup" {
							w.WriteHeader(404)
						} else {
							w.WriteHeader(200)
						}
					default:
						t.Errorf("unexpected DELETE %s", r.URL.Path)
						w.WriteHeader(400)
					}
					return
				}
				if r.URL.Path == path && r.Method == "POST" && b.Load() == 1 {
					json.NewEncoder(w).Encode(map[string]any{"flow_id": "new", "type": "form", "step_id": "start"})
					return
				}
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(400)
			}))
			defer api.Close()
			port := api.Listener.Addr().(*net.TCPAddr).Port
			c := engine.New(root, "", port, 0)
			if err := CleanupOrphans(ctx, c); !errors.Is(err, context.DeadlineExceeded) || attempts.Load() != 1 {
				t.Fatalf("expected only the first DELETE to exhaust the budget, got %d attempts, %v", attempts.Load(), err)
			}
			checkState(true, true)
			checkPrompts := func(pending bool) {
				t.Helper()
				for _, name := range []string{"flow-auth-flowB.json", "flow-form-flowB.json"} {
					var dst any
					err := config.ReadPrivate(root, name, &dst)
					if pending && err != nil || !pending && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("%s pending=%v: %v", name, pending, err)
					}
				}
			}
			checkPrompts(true)
			c = engine.New(root, "", port, 0)
			_, err := Run(t.Context(), c, "connect", map[string]any{"domain": "beta", "request_id": "oldB"})
			var fault *config.Fault
			if !errors.As(err, &fault) || fault.Code != "flow_expired" || attempts.Load() != 1 {
				t.Fatalf("stale request was not rejected locally: %v", err)
			}
			if retry == "startup" {
				if err := CleanupOrphans(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				checkState(false, false)
				checkPrompts(false)
			}
			raw, err := Run(t.Context(), c, "connect", map[string]any{"domain": "beta", "request_id": "fresh"})
			if str(obj(raw), "flow_id") != "new" || str(obj(raw), "type") != "form" {
				t.Fatalf("new flow failed: %v", err)
			}
			checkState(retry == "connect", false)
			checkPrompts(false)
			if b.Load() != 1 || retry == "startup" && a.Load() != 1 || retry == "connect" && a.Load() != 0 {
				t.Fatalf("wrong retries: A=%d B=%d", a.Load(), b.Load())
			}
		})
	}
}

func TestSameDomainBlockedOrphan(t *testing.T) {
	for _, start := range []string{"startup", "connect"} {
		t.Run(start, func(t *testing.T) {
			root := t.TempDir()
			const first = "connect/demo/a"
			const second = "connect/demo/b"
			pending := start == "connect"
			state := sessions{
				first:  {Domain: "demo", FlowID: "flowA", Abandoned: pending, AbortPending: pending},
				second: {Domain: "demo", FlowID: "flowB", Abandoned: pending, AbortPending: pending},
			}
			for name, data := range map[string]any{
				"flows.json": state, "engine.json": map[string]string{"token": "fixture"},
				"flow-auth-flowB.json": struct{}{}, "flow-form-flowB.json": struct{}{},
			} {
				if err := config.WritePrivate(root, name, data); err != nil {
					t.Fatal(err)
				}
			}
			var a, b atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "DELETE" && r.URL.Path == path+"/flowA":
					a.Add(1)
					<-r.Context().Done()
				case r.Method == "DELETE" && r.URL.Path == path+"/flowB":
					if a.Load() != 1 {
						t.Error("expected A before B")
					}
					b.Add(1)
					w.WriteHeader(200)
				case r.Method == "POST" && r.URL.Path == path:
					if b.Load() == 0 {
						json.NewEncoder(w).Encode(map[string]string{"type": "abort", "reason": "already_in_progress"})
						return
					}
					json.NewEncoder(w).Encode(map[string]string{"flow_id": "fresh", "type": "form", "step_id": "start"})
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer api.Close()
			c := engine.New(root, "", api.Listener.Addr().(*net.TCPAddr).Port, 0)
			check := func(want int) {
				t.Helper()
				var disk sessions
				if err := config.ReadPrivate(root, "flows.json", &disk); err != nil {
					t.Fatal(err)
				}
				if s := disk[first]; !s.Abandoned || !s.AbortPending || s.AbortAttempts != want || int(a.Load()) != want {
					t.Errorf("A attempts=%d pending=%v, want %d pending", s.AbortAttempts, s.AbortPending, want)
				}
				if s := disk[second]; !s.Abandoned || s.AbortPending || s.AbortAttempts != 0 || b.Load() != 1 {
					t.Errorf("B starved: DELETE count=%d, pending=%v", b.Load(), s.AbortPending)
				}
				for _, name := range []string{"flow-auth-flowB.json", "flow-form-flowB.json"} {
					var dst any
					if err := config.ReadPrivate(root, name, &dst); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("%s still present", name)
					}
				}
			}
			before := time.Now()
			want := 1
			if start == "startup" {
				if err := CleanupOrphans(t.Context(), c); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected A timeout, got %v", err)
				}
				check(1)
				want++
			}
			raw, err := Run(t.Context(), c, "connect", map[string]any{"domain": "demo", "request_id": "new"})
			if str(obj(raw), "flow_id") != "fresh" || str(obj(raw), "type") != "form" {
				t.Errorf("connect failed: %v %v", raw, err)
			}
			check(want)
			t.Logf("A attempts=%d, B deletes=%d, elapsed=%v", a.Load(), b.Load(), time.Since(before))
		})
	}
}

func TestLargeOrphanBatchPrioritizesUntriedAfterRestart(t *testing.T) {
	root := t.TempDir()
	const total = 20
	const prefix = "connect/demo/"
	state := sessions{}
	for i := range total {
		id := fmt.Sprintf("flow%02d", i)
		state[prefix+id] = session{Domain: "demo", FlowID: id}
	}
	if err := config.WritePrivate(root, "flows.json", state); err != nil {
		t.Fatal(err)
	}
	if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}

	var restarted atomic.Bool
	order := make(chan string, total)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, path+"/")
		if r.Method != "DELETE" || state[prefix+id].FlowID != id || id == "" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		if !restarted.Load() {
			if id < "flow16" {
				<-r.Context().Done()
				return
			}
			t.Errorf("minimum time slice not respected: reached %s", id)
		}
		select {
		case order <- id:
		default:
			t.Error("duplicate DELETE")
		}
		w.WriteHeader(404)
	}))
	defer api.Close()
	port := api.Listener.Addr().(*net.TCPAddr).Port
	if err := CleanupOrphans(t.Context(), engine.New(root, "", port, 0)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected first batch timeout: %v", err)
	}
	var disk sessions
	if err := config.ReadPrivate(root, "flows.json", &disk); err != nil {
		t.Fatal(err)
	}
	var attempted, untried []string
	for i := range total {
		id := fmt.Sprintf("flow%02d", i)
		s := disk[prefix+id]
		if !s.Abandoned || !s.AbortPending {
			t.Fatalf("lost pending record %s", id)
		}
		switch s.AbortAttempts {
		case 0:
			untried = append(untried, id)
		case 1:
			attempted = append(attempted, id)
		default:
			t.Fatalf("unexpected persisted attempts for %s: %d", id, s.AbortAttempts)
		}
	}
	if len(attempted) == 0 || len(attempted) > 16 || len(untried) < 4 || attempted[0] != "flow00" {
		t.Fatalf("unexpected split: tried %v, untried %v", attempted, untried)
	}
	t.Logf("persisted %d attempts; next batch must start with %v", len(attempted), untried)
	restarted.Store(true)
	if err := CleanupOrphans(t.Context(), engine.New(root, "", port, 0)); err != nil {
		t.Fatal(err)
	}
	if len(order) != total {
		t.Fatalf("retried %d of %d", len(order), total)
	}
	var final sessions
	if err := config.ReadPrivate(root, "flows.json", &final); err != nil {
		t.Fatal(err)
	}
	for _, want := range append(untried, attempted...) {
		if got := <-order; got != want {
			t.Fatalf("DELETE %s before %s", got, want)
		}
		if s := final[prefix+want]; !s.Abandoned || s.AbortPending || s.AbortAttempts != 0 {
			t.Fatalf("retry not cleared for %s", want)
		}
	}
}
