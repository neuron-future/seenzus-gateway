package authsession

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func TestWaitBroadcastOwnerRenewAndLimit(t *testing.T) {
	m := New(t.TempDir(), 1, nil)
	defer m.Close()
	p := start(t, m, Request{Kind: "connector", Agent: true})
	s, _ := m.find(p.SessionID)
	if _, err := m.Wait(t.Context(), "foreign", p.SessionID, time.Second); err == nil {
		t.Fatal("foreign wait")
	}
	v, err := m.Wait(t.Context(), "owner", p.SessionID, 10*time.Millisecond)
	if err != nil || !v.TimedOut || v.Next == "" || v.Status != "action_required" {
		t.Fatal("missing retry advice")
	}
	results := make(chan Public, 8)
	for range 8 {
		go func() { v, _ := m.Wait(t.Context(), "owner", p.SessionID, 2*time.Second); results <- v }()
	}
	time.Sleep(20 * time.Millisecond)
	s.mu.Lock()
	s.view.Stage = "form"
	s.step = "homes_select"
	s.proposal = &agentStep{fields: []Field{{Name: "homes"}}}
	now := time.Now()
	m.finishStep(t.Context(), s)
	s.mu.Unlock()
	deadline := time.After(500 * time.Millisecond)
	for range 8 {
		select {
		case got := <-results:
			if !got.ExpiresAt.After(p.ExpiresAt) || got.ExpiresAt.Before(now.Add(m.ttl)) || got.Status != "input_required" || got.StepID != "homes_select" || len(got.Fields) != 1 || got.TimedOut {
				t.Fatal("handoff not renewed")
			}
		case <-deadline:
			t.Fatal("wait notification delayed")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limit.Sub(p.ExpiresAt) != 20*time.Minute {
		t.Fatal("unexpected maximum lifetime")
	}
	s.proposal = nil
	s.view.Stage = "oauth"
	m.finishStep(t.Context(), s)
	s.arm(m, time.Now().Add(50*time.Millisecond))
	s.limit = time.Now().Add(2 * time.Second)
	s.view.Stage = "form"
	s.proposal = &agentStep{}
	m.finishStep(t.Context(), s)
	if !s.expires.Equal(s.limit) {
		t.Fatal("exceeded hard cap")
	}
	time.Sleep(80 * time.Millisecond)
	if s.ctx.Err() != nil {
		t.Fatal("stale timer cancelled renewed session")
	}
}

func TestWaitStopsOnCancellationOrClose(t *testing.T) {
	for _, action := range []string{"cancel", "close", "context"} {
		m := New(t.TempDir(), 1, nil)
		p := start(t, m, Request{Kind: "connector"})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan string, 1)
		go func() {
			v, err := m.Wait(ctx, "owner", p.SessionID, 45*time.Second)
			if err == context.Canceled {
				done <- "context"
			} else {
				done <- v.Status
			}
		}()
		time.Sleep(20 * time.Millisecond)
		want := "expired"
		switch action {
		case "cancel":
			submit(t, m, p.SessionID, 1, "cancel", nil)
			want = "failed"
		case "close":
			m.Close()
		case "context":
			cancel()
			want = "context"
		}
		select {
		case got := <-done:
			if got != want {
				t.Errorf("%s: %s", action, got)
			}
		case <-time.After(500 * time.Millisecond):
			t.Error("waiter leaked")
		}
		cancel()
		m.Close()
	}
}

func TestWaitOrdinaryOAuthWithoutBrowser(t *testing.T) {
	for _, mode := range []string{"complete", "cancel", "close", "busy-gate"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			if err := config.WritePrivate(root, "flow-auth-ordinary.json", object{"url": "https://example.invalid/oauth"}); err != nil {
				t.Fatal(err)
			}
			var ready atomic.Bool
			var probes atomic.Int32
			m := New(root, 1, func(ctx context.Context, g, a string, data object) (any, error) {
				if a != "connect" {
					return []object{}, nil
				}
				if data["flow_id"] != nil {
					if !flow.IsProgressCheck(ctx) || data["data"] != nil {
						t.Error("unexpected write")
					}
					probes.Add(1)
					if ready.Load() {
						return object{"state": "loaded", "entry_id": "account"}, nil
					}
				}
				return object{"flow_id": "ordinary", "type": "external"}, config.NewError(3, "flow_input_required", "open provider")
			})
			defer m.Close()
			p := start(t, m, Request{Kind: "integration", Agent: true, Domain: "demo"})
			s, _ := m.find(p.SessionID)
			if s.window != nil || s.view.Stage != "oauth" {
				t.Fatal("expected ordinary OAuth")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			results := make(chan Public, 1)
			if mode == "busy-gate" {
				m.backgroundGate.Lock()
			}
			start := time.Now()
			go func() {
				v, err := m.Wait(ctx, "owner", p.SessionID, 10*time.Second)
				if err == context.Canceled {
					v.Status = "cancelled"
				}
				results <- v
			}()
			time.Sleep(150 * time.Millisecond)
			want := "completed"
			switch mode {
			case "cancel":
				cancel()
				want = "cancelled"
			case "close":
				m.Close()
				want = "expired"
			case "busy-gate":
				ready.Store(true)
				m.backgroundGate.Unlock()
			default:
				ready.Store(true)
			}
			deadline := start.Add(2500 * time.Millisecond)
			if mode == "cancel" || mode == "close" {
				deadline = time.Now().Add(500 * time.Millisecond)
			}
			select {
			case v := <-results:
				if v.Status != want || v.TimedOut || want == "completed" && (v.Summary == nil || v.Summary.EntryID != "account") {
					t.Fatalf("wait result %s", v.Status)
				}
				if mode == "complete" && probes.Load() < 2 {
					t.Fatal("missing repeat OAuth probe")
				}
			case <-time.After(time.Until(deadline)):
				t.Fatal("wait did not observe OAuth change or cancellation")
			}
		})
	}
}
