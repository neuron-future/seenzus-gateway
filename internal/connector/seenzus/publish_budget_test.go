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
			{"small", 65536, 65526, 20 * time.Second, 12 * time.Second, false},
			{"first-wide", 65537, 65537, 45 * time.Second, 20 * time.Second, true},
			{"last-wide", 65546, 65546, 45 * time.Second, 20 * time.Second, true},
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
					next, _ := q.next(time.Now())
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
		j := boundaryStateJob(t, t.Context(), pub, "diff", 65536)
		pub.stateGate <- struct{}{}
		done := make(chan sendDecision, 1)
		go func() { done <- pub.send(t.Context(), j) }()
		time.Sleep(21 * time.Second)
		select {
		case state := <-done:
			if state != stopped || !j.handoff.IsZero() || len(m.take()) != 0 || pub.queue.large || pub.queue.busy || pub.attempt.row.Trigger != "publish:diff:queue_timeout" || pub.attempt.row.Queue != 20000 {
				t.Fatal("wrong small-frame gate deadline", pub.attempt.row)
			}
		default:
			t.Fatal("gate release required to notice queue timeout")
		}
		<-pub.stateGate
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		j = boundaryStateJob(t, ctx, pub, "readback", 65536)
		if pub.send(ctx, j) != admitted || !j.wait(ctx) || j.queueDeadline.Sub(j.queued) != 5*time.Second || j.wireDeadline != j.queueDeadline {
			t.Fatal("reclassification dropped caller deadline")
		}
	})
}

func TestMQTTStateWindowClockWake(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reserved int
		step     time.Duration
	}{
		{"whole-second", 65546, time.Second},
		{"tenth", 65544, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &syncClient{}
				pub := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1)}
				pub.queue.large = true
				time.Sleep(tc.step - time.Nanosecond)
				start := func(id string) (*mqttJob, <-chan sendDecision) {
					j := boundaryStateJob(t, t.Context(), pub, "diff", tc.reserved)
					j.watch.id = id
					done := make(chan sendDecision, 1)
					go func() { done <- pub.send(t.Context(), j) }()
					synctest.Wait()
					return j, done
				}
				first, a := start("head")
				second, b := start("tail")
				if len(m.take()) != 0 {
					t.Fatal("wide frame bypassed large window")
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if len(m.take()) != 0 || !pub.queue.large {
					t.Fatal("narrow clock edge bypassed large slot")
				}
				pub.queue.complete(pub.job(t.Context(), "catalog", "held", true, make([]byte, 70000)))
				if <-a != admitted || <-b != admitted || !first.wait(t.Context()) || !second.wait(t.Context()) {
					t.Fatal("stable frame missed its turn")
				}
				got := m.take()
				if len(got) != 2 || got[0].data["correlationMsgId"] != "head" || got[1].data["correlationMsgId"] != "tail" {
					t.Fatal("simultaneous wake lost FIFO order")
				}
				for _, j := range []*mqttJob{first, second} {
					if j.handoff.Sub(j.queued) != time.Nanosecond || j.stamp != time.Now().UTC() || j.size != tc.reserved || mqttFrameBytes(j.topic, len(j.raw), 1) != j.size || j.queueDeadline.Sub(j.queued) != 45*time.Second || j.wireDeadline.Sub(j.handoff) != 20*time.Second {
						t.Fatal("incorrect send time, size or budgets")
					}
				}
				if pub.queue.large || pub.queue.busy || pub.queue.diffs != 0 || len(pub.queue.waiting) != 0 {
					t.Fatal("incorrect window accounting")
				}
			})
		})
	}
}

func TestMQTTLateWakeBound(t *testing.T) {
	for _, release := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			m := &syncClient{}
			pub := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1), attempt: newAttempt(Binding{Broker: "wss://localhost/mqtt"})}
			pub.queue.large = true
			time.Sleep(time.Second - 2*time.Nanosecond)
			j := boundaryStateJob(t, t.Context(), pub, "diff", 65546)
			// Model descheduling until just after the last usable boundary.
			// No synthetic earlier send stamp can take the occupied large slot.
			time.Sleep(19*time.Second + 123*time.Nanosecond)
			done := make(chan sendDecision, 1)
			go func() { done <- pub.send(t.Context(), j) }()
			synctest.Wait()
			if len(m.take()) != 0 || !j.handoff.IsZero() || j.queueDeadline.Sub(j.queued) != 45*time.Second {
				t.Fatal("large slot bypassed or budget grew")
			}
			if release {
				// Another queued catalog can own the slot after the first ACK.
				// A late wake must not cause a disconnect at the small deadline.
				time.Sleep(2 * time.Second)
				hb := pub.job(t.Context(), "heartbeat", "heartbeat", false, nil)
				if pub.send(t.Context(), hb) != admitted || !hb.wait(t.Context()) || !pub.queue.large || !j.handoff.IsZero() {
					t.Fatal("late state blocked heartbeat or stole large slot")
				}
				pub.queue.complete(pub.job(t.Context(), "catalog", "old", true, make([]byte, 70000)))
				if <-done != admitted || !j.wait(t.Context()) || j.stamp != time.Now().UTC() || j.size <= 65536 || j.wireTimeout != 20*time.Second {
					t.Fatal("late ACK lost actual wire budget")
				}
				return
			}
			if <-done != stopped || time.Since(j.queued) != 45*time.Second || !j.handoff.IsZero() || !pub.queue.large || pub.attempt.row.Trigger != "publish:diff:queue_timeout" {
				t.Fatal("late wake escaped deadline")
			}
		})
	}
}

func TestMQTTStateWidthWaitDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reserved int
		timeout  time.Duration
	}{
		{"busy", 65546, 45 * time.Second},
		{"gate", 65546, 20 * time.Second},
		{"caller", 65546, 2 * time.Second},
		{"always-large", 65547, 45 * time.Second},
		{"always-small", 65536, 20 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &syncClient{}
				pub := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1), attempt: newAttempt(Binding{Broker: "wss://localhost/mqtt"})}
				busy := tc.name == "busy"
				pub.queue.busy = busy
				pub.stateGate <- struct{}{}
				time.Sleep(time.Second - time.Nanosecond)
				ctx := t.Context()
				if tc.name == "caller" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					defer cancel()
				}
				j := boundaryStateJob(t, ctx, pub, "readback", tc.reserved)
				if (tc.reserved == 65546) != (j.fixedPayload > 0) {
					t.Fatal("fixed width should be limited to boundary frames")
				}
				queue := tc.timeout
				if tc.name == "gate" {
					queue = 45 * time.Second
				}
				if pub.send(ctx, j) != stopped || !j.handoff.IsZero() || len(m.take()) != 0 || time.Since(j.queued) != tc.timeout || j.queueDeadline.Sub(j.queued) != queue {
					t.Fatalf("elapsed=%s deadline=%s", time.Since(j.queued), j.queueDeadline.Sub(j.queued))
				}
				if pub.queue.busy != busy || pub.queue.large || len(pub.queue.waiting) != 0 {
					t.Fatal("timeout leaked a turn or released another job")
				}
				<-pub.stateGate
			})
		})
	}
}

func TestMQTTBoundaryGateAfterCatalog(t *testing.T) {
	for _, wait := range []time.Duration{10 * time.Second, 30 * time.Second} {
		t.Run(wait.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &syncClient{}
				pub := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1)}
				pub.queue.large = true
				pub.stateGate <- struct{}{}
				j := boundaryStateJob(t, t.Context(), pub, "diff", 65537)
				done := make(chan sendDecision, 1)
				go func() { done <- pub.send(t.Context(), j) }()
				time.Sleep(wait)
				pub.queue.complete(pub.job(t.Context(), "catalog", "held", true, make([]byte, 70000)))
				want := min(wait+20*time.Second, 45*time.Second)
				if <-done != stopped || time.Since(j.queued) != want || !j.handoff.IsZero() || pub.queue.busy || len(m.take()) != 0 {
					t.Fatalf("gate after catalog took %s total, want %s", time.Since(j.queued), want)
				}
				<-pub.stateGate
			})
		})
	}
}

func TestMQTTStateGrowthAtGate(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m := &syncClient{}
			pub := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1)}
			q := &pub.queue
			// Model an outstanding catalog and eight consecutive urgent sends.
			catalog := pub.job(t.Context(), "catalog", "held", true, make([]byte, 70000))
			q.large, q.busy, q.urgentRun = true, true, 8
			pub.stateGate <- struct{}{}
			start := func(ctx context.Context, j *mqttJob) <-chan sendDecision {
				done := make(chan sendDecision, 1)
				go func() { done <- pub.send(ctx, j) }()
				synctest.Wait()
				return done
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := boundaryStateJob(t, ctx, pub, "diff", 65546)
			a := start(ctx, first)
			if !q.busy || first.size != 65546 {
				t.Fatal("unstable width at gate")
			}
			second := boundaryStateJob(t, t.Context(), pub, "readback", 65547)
			second.watch.id = "next"
			b := start(t.Context(), second)
			urgent := pub.job(t.Context(), "heartbeat", "urgent", false, nil)
			u := start(t.Context(), urgent)
			normal := pub.job(t.Context(), "catalog", "normal", true, nil)
			n := start(t.Context(), normal)
			time.Sleep(time.Nanosecond)
			<-pub.stateGate
			q.mu.Lock()
			q.busy = false
			q.notify()
			q.mu.Unlock()
			synctest.Wait()
			got := m.take()
			if len(got) != 2 || got[0].topic != "normal" || got[1].topic != "urgent" || <-n != admitted || <-u != admitted || !normal.wait(t.Context()) || !urgent.wait(t.Context()) {
				t.Fatal("growth blocked other traffic or lost fairness", got)
			}
			q.mu.Lock()
			ordered := q.large && !q.busy && q.diffs == 0 && len(q.waiting) == 2 && q.waiting[0] == first && q.waiting[1] == second && first.handoff.IsZero()
			q.mu.Unlock()
			if !ordered {
				t.Fatal("lost queue position or admitted a second large frame")
			}
			if cancelFirst {
				cancel()
				if <-a != stopped || !first.handoff.IsZero() {
					t.Fatal("canceled state was admitted")
				}
			}
			// A whole second no longer changes the frame class.
			time.Sleep(500 * time.Millisecond)
			q.complete(catalog)
			if !cancelFirst {
				if <-a != admitted || !first.wait(ctx) || first.size != 65546 || first.queueDeadline.Sub(first.queued) != 45*time.Second || first.wireDeadline.Sub(first.handoff) != 20*time.Second || first.stamp != time.Now().UTC() {
					t.Fatal("requeued state lost its budget or send timestamp")
				}
			}
			if <-b != admitted || !second.wait(t.Context()) || q.large || q.busy || q.diffs != 0 || len(q.waiting) != 0 {
				t.Fatal("unbalanced queue after growth")
			}
			got = m.take()
			if len(got) == 0 || got[len(got)-1].data["correlationMsgId"] != "next" || cancelFirst && len(got) != 1 || !cancelFirst && len(got) != 2 {
				t.Fatal("wrong publication order or count")
			}
		})
	}
}

func TestMQTTStateShrinkAfterRevokedGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &syncClient{}
		pub := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1)}
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		time.Sleep(time.Nanosecond)
		j := boundaryStateJob(t, ctx, pub, "readback", 65546)
		revision := make(chan struct{})
		j.watch.view.revision = revision
		close(revision)
		pub.queue.mu.Lock()
		state := pub.handoff(ctx, ctx, j)
		pub.queue.mu.Unlock()
		if state != queued || !j.handoff.IsZero() || !j.wireDeadline.IsZero() {
			t.Fatal("revoked attempt took a grant")
		}
		j.watch.view.revision = make(chan struct{})
		pub.queue.large = true
		sent := make(chan sendDecision, 1)
		go func() { sent <- pub.send(ctx, j) }()
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		if !j.handoff.IsZero() {
			t.Fatal("retry bypassed occupied slot")
		}
		pub.queue.complete(pub.job(ctx, "catalog", "held", true, make([]byte, 70000)))
		if <-sent != admitted || !j.wait(ctx) {
			t.Fatal("retry did not resume on ACK")
		}
		pub.handoffs.Wait()
		d, _ := ctx.Deadline()
		if j.handoff.Sub(j.queued) != time.Second-time.Nanosecond || j.size != 65546 || j.wireTimeout != 20*time.Second || j.wireDeadline != d || j.queueDeadline != d || pub.queue.large || len(m.take()) != 1 {
			t.Fatal("retry lost caller deadline, leaked a grant or released another frame")
		}
	})
}

func TestMQTTStableWidthConsumer(t *testing.T) {
	for _, realClock := range []bool{false, true} {
		exercise := func(t *testing.T) {
			for width := 65537; width <= 65546; width++ {
				m := &syncClient{}
				p := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1)}
				j := boundaryStateJob(t, t.Context(), p, "diff", width)
				if realClock {
					time.Sleep(time.Millisecond)
				}
				if p.send(t.Context(), j) != admitted || !j.wait(t.Context()) {
					t.Fatal("not admitted")
				}
				p.handoffs.Wait()
				m.mu.Lock()
				got := append([]publication(nil), m.events...)
				m.mu.Unlock()
				if len(got) != 1 || got[0].data["ts"] != j.stamp.Format(time.RFC3339Nano) || j.size != width || mqttFrameBytes(j.topic, len(j.raw), 1) != width || j.wireTimeout != 20*time.Second {
					t.Fatal("changed timestamp or frame budget", width)
				}
				ts, err := time.Parse(time.RFC3339Nano, got[0].data["ts"].(string))
				if err != nil || !ts.Equal(j.stamp) {
					t.Fatal("consumer lost precision")
				}
			}
		}
		if realClock {
			exercise(t)
		} else {
			synctest.Test(t, exercise)
		}
	}
}

func TestMQTTSlowBoundaryAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &syncClient{}
		ack := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "held" {
				return ack
			}
			return nil
		})
		ctx := t.Context()
		p := &sessionPublisher{client: m, ws: true, stateGate: make(chan struct{}, 1)}
		held := p.job(ctx, "catalog", "held", true, []byte(`{"padding":"`+strings.Repeat("x", 70000)+`"}`))
		if p.send(ctx, held) != admitted {
			t.Fatal("catalog")
		}
		j := boundaryStateJob(t, ctx, p, "diff", 65546)
		done := make(chan sendDecision, 1)
		go func() { done <- p.send(ctx, j) }()
		time.Sleep(19*time.Second + 999*time.Millisecond)
		hb := p.job(ctx, "heartbeat", "heartbeat", false, nil)
		if p.send(ctx, hb) != admitted || !hb.wait(ctx) || !j.handoff.IsZero() || !p.queue.large {
			t.Fatal("blocked heartbeat or duplicate large grant")
		}
		close(ack.done)
		if !held.wait(ctx) || <-done != admitted || !j.wait(ctx) || j.stamp != time.Now().UTC() || j.size != 65546 || j.wireTimeout != 20*time.Second {
			t.Fatal("lost queued state")
		}
		got := m.take()
		if len(got) != 3 || got[0].topic != "held" || got[1].topic != "heartbeat" || p.queue.large || p.queue.busy {
			t.Fatal("unbalanced slow ACK")
		}
	})
}

// Pause select evaluation after the gate timer is armed. The turn is
// immediately available, so sendTurn is the first caller of Done.
type pausedGateContext struct {
	context.Context
	resume chan struct{}
}

func (c pausedGateContext) Done() <-chan struct{} {
	<-c.resume
	return c.Context.Done()
}

func TestMQTTBoundaryGateLateSelect(t *testing.T) {
	for _, cause := range []string{"generation", "caller", "session", "timeout"} {
		for _, available := range []bool{false, true} {
			name := "timer"
			if available {
				name = "timer-and-gate"
			}
			t.Run(cause+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const rounds = 48
					acquired, wrong, wrongAcquired := 0, 0, 0
					for range rounds {
						took, ok := runLateGateSelect(t, cause, available)
						if took {
							acquired++
						}
						if !ok {
							wrong++
							if took {
								wrongAcquired++
							}
						}
					}
					t.Logf("rounds=%d acquired=%d wrong=%d wrongAfterAcquire=%d", rounds, acquired, wrong, wrongAcquired)
					if wrong != 0 || available && acquired == 0 {
						t.Fatal("wrong timeout outcome or missing gate coverage")
					}
				})
			})
		}
	}
}

func runLateGateSelect(t *testing.T, cause string, available bool) (acquired, correct bool) {
	t.Helper()
	caller, cancelCaller := context.WithCancel(t.Context())
	session, cancelSession := context.WithCancel(t.Context())
	defer cancelCaller()
	defer cancelSession()
	ctx := pausedGateContext{caller, make(chan struct{})}
	m := &syncClient{}
	pool := &syncFixturePool{view: fixtureSnapshot(1), changed: make(chan struct{})}
	pub := &sessionPublisher{
		connector: &Connector{pool: pool}, client: m, ws: true,
		stateGate: make(chan struct{}), sessionCtx: session, sessionCancel: cancelSession,
		attempt: newAttempt(Binding{Broker: "wss://localhost/mqtt"}),
	}
	j := boundaryStateJob(t, ctx, pub, "readback", 65546)
	j.watch.view.revision = pool.changed
	done := make(chan sendDecision, 1)
	go func() { done <- pub.send(ctx, j) }()
	synctest.Wait()
	time.Sleep(19 * time.Second)
	if !pub.queue.busy {
		t.Fatal("missing gate waiter")
	}
	want := stopped
	switch cause {
	case "generation":
		next := fixtureSnapshot(1)
		next.Generation++
		pool.replace(next)
		want = invalidated
	case "caller":
		cancelCaller()
	case "session":
		cancelSession()
	}
	time.Sleep(2 * time.Second)
	finish := observeGate(t, pub, available)
	close(ctx.resume)
	got := <-done
	took := finish()
	trigger := ""
	if cause == "timeout" {
		trigger = "publish:readback:queue_timeout"
	}
	canceled := cause == "timeout" || cause == "session"
	if pub.queue.busy || pub.queue.large || len(pub.queue.waiting) != 0 || !j.handoff.IsZero() || len(m.take()) != 0 || len(pub.committed) != 0 {
		t.Fatal("leaked turn or admitted stale state")
	}
	return took, got == want && pub.attempt.row.Trigger == trigger && (session.Err() != nil) == canceled
}

// A rendezvous makes the gate selectable and records whether it won,
// including the matching release on the expired path.
func observeGate(t *testing.T, pub *sessionPublisher, available bool) func() bool {
	t.Helper()
	if !available {
		return func() bool { return false }
	}
	stop := make(chan struct{})
	took := make(chan bool, 1)
	go func() {
		select {
		case <-pub.stateGate:
			pub.stateGate <- struct{}{}
			took <- true
		case <-stop:
			took <- false
		}
	}()
	synctest.Wait()
	return func() bool { close(stop); return <-took }
}

func TestMQTTBoundaryContextDeadline(t *testing.T) {
	for _, stage := range []string{"queue", "gate", "gate-ready", "before-grant"} {
		budget := 45 * time.Second
		if stage == "gate" {
			budget = 20 * time.Second
		}
		const later = time.Minute
		for _, tc := range []struct {
			name                  string
			caller, session, want time.Duration
			internal              bool
		}{
			{"caller", time.Second, later, time.Second, false},
			{"session", later, time.Second, time.Second, false},
			{"caller-equal", budget, later, budget, false},
			{"session-equal", later, budget, budget, false},
			{"internal", later, later, budget, true},
		} {
			if (stage == "gate-ready" || stage == "before-grant") && tc.want != time.Second {
				continue
			}
			t.Run(stage+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const rounds = 48
					wrong, acquired := 0, 0
					for range rounds {
						took, ok := runBoundaryDeadline(t, stage, tc.caller, tc.session, tc.want, tc.internal)
						if took {
							acquired++
						}
						if !ok {
							wrong++
						}
					}
					t.Logf("rounds=%d acquired=%d wrong=%d", rounds, acquired, wrong)
					if wrong != 0 || stage == "gate-ready" && acquired == 0 {
						t.Fatal("incorrect deadline attribution or no gate acquisition")
					}
				})
			})
		}
	}
}

func runBoundaryDeadline(t *testing.T, stage string, callerLimit, sessionLimit, want time.Duration, internal bool) (acquired, correct bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), callerLimit)
	defer cancel()
	session, end := context.WithTimeout(t.Context(), sessionLimit)
	defer end()
	canceled := false
	m := &syncClient{}
	pub := &sessionPublisher{
		client: m, ws: true, stateGate: make(chan struct{}, 1), sessionCtx: session,
		sessionCancel: func() { canceled = true; end() }, attempt: newAttempt(Binding{Broker: "wss://localhost/mqtt"}),
	}
	j := boundaryStateJob(t, ctx, pub, "readback", 65546)
	var got sendDecision
	switch stage {
	case "queue":
		pub.queue.large = true
		got = pub.send(ctx, j)
	case "gate":
		pub.stateGate <- struct{}{}
		got = pub.send(ctx, j)
		<-pub.stateGate
	case "gate-ready", "before-grant":
		// Deschedule a turn owner until the deadline. A catalog goes
		// directly to the pre-handoff loop without selecting on stateGate.
		if stage == "before-grant" {
			j = pub.job(ctx, "catalog", "catalog", true, []byte("{}"))
		}
		pub.queue.waiting = []*mqttJob{j}
		if pub.turn(ctx, j) != queued {
			t.Fatal("turn denied")
		}
		pub.stateGate = make(chan struct{})
		finish := observeGate(t, pub, stage == "gate-ready")
		time.Sleep(want)
		got = pub.sendTurn(ctx, j)
		pub.queue.release(j, got == admitted)
		acquired = finish()
	}
	if got != stopped || time.Since(j.queued) != want || pub.queue.busy || pub.queue.large != (stage == "queue") || len(pub.queue.waiting) != 0 || len(pub.stateGate) != 0 || !j.handoff.IsZero() || len(m.take()) != 0 || len(pub.committed) != 0 {
		t.Fatal("incorrect stop time, leaked turn or unexpected publish")
	}
	trigger := ""
	if internal {
		trigger = "publish:readback:queue_timeout"
	}
	return acquired, canceled == internal && pub.attempt.row.Trigger == trigger && (sessionLimit <= want || (session.Err() != nil) == internal)
}

// Once a QoS 1 publication is in Paho, an expired caller still requires
// fencing an unresolved write. It must not be counted as a wire timeout.
func TestMQTTBoundaryPendingDeadline(t *testing.T) {
	for _, phase := range []string{"admit", "write_pending"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				session, end := context.WithCancel(t.Context())
				defer end()
				m := &syncClient{}
				release := make(chan struct{})
				m.setHook(func(publication) mqtt.Token {
					if phase == "admit" {
						<-release
					}
					return &syncToken{done: make(chan struct{})}
				})
				pub := &sessionPublisher{client: m, ws: true, sessionCtx: session, sessionCancel: end, attempt: newAttempt(Binding{Broker: "wss://localhost/mqtt"})}
				j := pub.job(ctx, "catalog", "catalog", true, []byte("{}"))
				pub.fenceTransport = func() { close(release) }
				got := pub.send(ctx, j)
				pub.handoffs.Wait()
				if phase == "admit" && got != stopped || phase == "write_pending" && (got != admitted || j.wait(ctx)) {
					t.Fatal("unexpected Paho admission result")
				}
				if !pub.abandoned.Load() || pub.attempt.row.Trigger != "abandon:shutdown:"+phase || len(m.take()) != 1 || time.Since(j.queued) != time.Second {
					t.Fatal("unresolved publish was not fenced as shutdown")
				}
			})
		})
	}
}
