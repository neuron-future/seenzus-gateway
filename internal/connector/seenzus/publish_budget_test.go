package seenzus

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

func TestMQTTBudgetAtAtomicGrant(t *testing.T) {
	pub := &sessionPublisher{client: &syncClient{}, ws: true, attempt: newAttempt(Binding{Broker: "wss://localhost/mqtt"})}
	raw, err := json.Marshal(object{"padding": strings.Repeat("x", 162000)})
	if err != nil {
		t.Fatal(err)
	}
	j := pub.job(t.Context(), "catalog", "fixture/catalog", true, raw)
	done := make(chan sendDecision, 1)
	started := make(chan struct{})
	// Mutex contention is not a durable block under synctest.
	pub.queue.mu.Lock()
	go func() {
		close(started)
		done <- pub.handoff(t.Context(), t.Context(), j)
	}()
	<-started
	time.Sleep(200 * time.Millisecond)
	released := time.Now()
	pub.queue.mu.Unlock()
	if <-done != admitted {
		t.Fatal("handoff failed")
	}
	pub.handoffs.Wait()
	pub.attempt.trigger("abandon:publish_deadline:write_pending", "qos1_unconfirmed", j.op, nil, j)
	row := pub.attempt.row
	t.Logf("queue_ms=%d admit_ms=%d token_wait_ms=%d wire=%s", row.Queue, row.Admit, row.Token, j.wireDeadline.Sub(j.handoff))
	if j.handoff.Before(released) || row.Queue < 100 || row.Admit >= 100 || j.wireDeadline.Sub(j.handoff) != 20*time.Second {
		t.Fatal("waiting for the grant consumed wire budget")
	}
}

func TestMQTTGrantAbsoluteDeadlines(t *testing.T) {
	for _, op := range []string{"offline", "catalog"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pub := &sessionPublisher{client: &syncClient{}, ws: true}
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				j := pub.job(ctx, op, "fixture", true, []byte("{}"))
				time.Sleep(700 * time.Millisecond)
				if pub.send(ctx, j) != admitted || !j.wait(ctx) {
					t.Fatal("handoff failed")
				}
				want := 3 * time.Second
				if op == "offline" {
					want = time.Second
				}
				if j.queueDeadline.Sub(j.queued) != want || j.wireDeadline.Sub(j.queued) != want {
					t.Fatal("absolute deadline extended")
				}
			})
		})
	}
}

func TestMQTTRevokedGrantRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &syncClient{}
		pub := &sessionPublisher{client: m, ws: true}
		j := pub.job(t.Context(), "catalog", "fixture", true, []byte("{}"))
		revision := make(chan struct{})
		j.watch = &stateWatch{view: stateSnapshot{revision: revision}}
		pub.queue.mu.Lock()
		close(revision)
		state := pub.handoff(t.Context(), t.Context(), j)
		pub.queue.mu.Unlock()
		if state != queued || !j.handoff.IsZero() || !j.wireDeadline.IsZero() {
			t.Fatal("revoked grant started the wire clock")
		}
		j.watch.view.revision = make(chan struct{})
		time.Sleep(time.Second)
		if pub.send(t.Context(), j) != admitted || !j.wait(t.Context()) {
			t.Fatal("retry failed")
		}
		pub.handoffs.Wait()
		if len(m.take()) != 1 || j.handoff.Sub(j.queued) != time.Second || j.wireDeadline.Sub(j.handoff) != 12*time.Second {
			t.Fatal("revoked attempt leaked into retry")
		}
	})
}

func boundaryStateJob(t *testing.T, ctx context.Context, p *sessionPublisher, op string, reserved int) *mqttJob {
	t.Helper()
	e := fixtureSnapshot(1).Devices[0].Entities[0]
	build := func(n int) *mqttJob {
		e.Attributes["padding"] = strings.Repeat("x", n)
		return p.stateJob(ctx, op, stateSnapshot{}, stateDiff{entity: e}, "command", "test")
	}
	const padding = 60 << 10
	j := build(padding + reserved - build(padding).size)
	if j.size != reserved {
		t.Fatal("unexpected placeholder size", j.size)
	}
	return j
}

func TestMQTTStateFrameBudget(t *testing.T) {
	for _, op := range []string{"diff", "readback"} {
		for _, tc := range []struct {
			name             string
			reserved, actual int
			queue, wire      time.Duration
			large            bool
		}{
			{"shrunk", 65537, 65527, 20 * time.Second, 12 * time.Second, false},
			{"exact", 65546, 65536, 20 * time.Second, 12 * time.Second, false},
			{"large", 65547, 65537, 45 * time.Second, 20 * time.Second, true},
		} {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m := &syncClient{}
					pub := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1)}
					hold := &syncToken{done: make(chan struct{})}
					m.setHook(func(publication) mqtt.Token { return hold })
					j := boundaryStateJob(t, t.Context(), pub, op, tc.reserved)
					if pub.send(t.Context(), j) != admitted {
						t.Fatal("state rejected")
					}
					if j.size != tc.actual || mqttFrameBytes(j.topic, len(j.raw), j.qos) != tc.actual || j.queueDeadline.Sub(j.queued) != tc.queue || j.wireTimeout != tc.wire || j.wireDeadline.Sub(j.handoff) != tc.wire {
						t.Fatalf("size=%d queue=%s wire=%s", j.size, j.queueDeadline.Sub(j.queued), j.wireDeadline.Sub(j.handoff))
					}
					second := pub.job(t.Context(), "catalog", "fixture", true, make([]byte, 70000))
					q := &pub.queue
					q.mu.Lock()
					q.waiting = append(q.waiting, second)
					next, _ := q.next()
					large := q.large
					q.remove(second)
					q.mu.Unlock()
					if large != tc.large || (next == nil) != tc.large {
						t.Fatal("wrong large-frame exclusion")
					}
					close(hold.done)
					if !j.wait(t.Context()) || q.large || q.busy || q.diffs != 0 {
						t.Fatal("unbalanced queue after confirmation")
					}
				})
			})
		}
	}
}

func TestMQTTStateFrameQueueExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &syncClient{}
		pub := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1), attempt: newAttempt(Binding{Broker: "wss://localhost/mqtt"})}
		j := boundaryStateJob(t, t.Context(), pub, "diff", 65537)
		pub.stateGate <- struct{}{}
		done := make(chan sendDecision, 1)
		go func() { done <- pub.send(t.Context(), j) }()
		time.Sleep(20 * time.Second)
		<-pub.stateGate
		if <-done != stopped || !j.handoff.IsZero() || len(m.take()) != 0 || pub.queue.large || pub.queue.busy || pub.attempt.row.Trigger != "publish:diff:queue_timeout" {
			t.Fatal("shorter queue deadline ignored after re-encoding")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		j = boundaryStateJob(t, ctx, pub, "readback", 65537)
		if pub.send(ctx, j) != admitted || !j.wait(ctx) || j.queueDeadline.Sub(j.queued) != 5*time.Second || j.wireDeadline != j.queueDeadline {
			t.Fatal("reclassification dropped caller deadline")
		}
	})
}
