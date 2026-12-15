package authsession

import (
	"context"
	"time"
)

// Publish immutable public snapshots while holding s.mu. Waiters never need to
// queue behind an installation, a form submission or a slow engine request.
func (m *Manager) publish(s *session) { m.publishView(s, s.view) }
func (m *Manager) publishView(s *session, v View) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	p := s.public(v)
	if p.Status == "input_required" && s.published.Status == "action_required" {
		deadline := time.Now().Add(m.ttl)
		if deadline.After(s.limit) {
			deadline = s.limit
		}
		if deadline.After(s.expires) {
			s.arm(m, deadline)
		}
		p.ExpiresAt = s.expires
	}
	s.published = p
	s.probeExternal = p.Status == "action_required" && s.oauth && s.window == nil
	if s.changed != nil {
		close(s.changed)
	}
	s.changed = make(chan struct{})
}

func (m *Manager) Wait(ctx context.Context, owner, id string, timeout time.Duration) (Public, error) {
	s, err := m.find(id)
	if err != nil || s.owner != owner {
		return Public{}, missing()
	}
	if timeout <= 0 || timeout > 45*time.Second {
		return Public{}, invalid()
	}
	op, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if v, ok := m.tryWaitProbe(op, s, true); ok {
		return v, nil
	}
	for {
		s.waitMu.Lock()
		p, changed, external := s.published, s.changed, s.probeExternal
		s.waitMu.Unlock()
		if ctx.Err() != nil {
			return Public{}, ctx.Err()
		}
		if s.ctx.Err() != nil {
			return Public{State: "expired", Status: "expired", SessionID: id, ExpiresAt: p.ExpiresAt}, nil
		}
		if p.Status != "action_required" {
			return p, nil
		}
		if op.Err() != nil {
			p.TimedOut = true
			p.Next = "Reply with the link and end the turn if not yet shown; check status or wait again with this session_id after the user finishes authorization."
			return p, nil
		}
		// The local Xiaomi relay has its own delivery worker. Only flows
		// without that signal need periodic reads while the page is hidden.
		var timer *time.Timer
		var tick <-chan time.Time
		if external {
			timer = time.NewTimer(time.Second)
			tick = timer.C
		}
		select {
		case <-changed:
		case <-op.Done():
		case <-s.ctx.Done():
		case <-tick:
			select {
			case <-changed: // Prefer the new snapshot over a redundant engine read.
			default:
				m.tryWaitProbe(op, s, false)
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// Match Poll's lock order without queuing behind a browser or another waiter.
func (m *Manager) tryWaitProbe(op context.Context, s *session, initial bool) (Public, bool) {
	gate, ok := m.backgroundGate.(interface{ TryLock() bool })
	if !ok || !gate.TryLock() {
		return Public{}, false
	}
	defer m.backgroundGate.Unlock()
	if !s.mu.TryLock() {
		return Public{}, false
	}
	defer m.release(s)
	if s.ctx.Err() != nil || op.Err() != nil {
		return Public{}, false
	}
	if initial && s.view.State == "completed" {
		return s.public(m.currentView(op, s)), true
	}
	if initial || s.window == nil {
		m.probeOAuth(op, s)
	}
	if initial {
		m.refreshText(op, s, false)
	}
	return Public{}, false
}
