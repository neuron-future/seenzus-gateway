package authsession

import (
	"context"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

// probeOAuth runs with the daemon gate and session lock already held. Only
// existing OAuth requests can be observed; forms, menus and approvals require
// a new operator submission carrying the displayed revision.
func (m *Manager) probeOAuth(ctx context.Context, s *session) {
	if !s.oauth || s.view.State != "waiting_user" || s.flowID == "" || s.ctx.Err() != nil || ctx.Err() != nil || !s.authorized() {
		return
	}
	now := time.Now()
	freshReceipt := false
	if s.window != nil && s.checkedReceipt != s.oauthEpoch {
		select {
		case <-s.window.Delivered():
			freshReceipt = true
			s.checkedReceipt = s.oauthEpoch
		default:
		}
	}
	if !freshReceipt && now.Before(s.nextProbe) {
		return
	}
	s.nextProbe = now.Add(500 * time.Millisecond)
	op, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	previous := s.view
	err := m.flow(flow.ProgressCheck(op), s, nil)
	if s.ctx.Err() != nil {
		m.expiredView(s)
		return
	}
	if err != nil {
		return
	}
	if previous.Stage != s.view.Stage || previous.AuthorizationURL != s.view.AuthorizationURL || previous.Error != s.view.Error {
		m.finishStep(ctx, s)
	}
}

// The relay handler never acquires the daemon gate. Workers always take that
// gate before the session lock, matching request and reset order. Reset/close
// cancels the session; a worker queued on the gate then leaves without touching
// the new gateway. Workers are not joined under the gate.
func (m *Manager) afterRelay(s *session, w *xiaomi.Window, epoch uint64) {
	receipt := w.Delivered()
	if s.remote != nil {
		receipt = w.Consumed()
	}
	select {
	case <-w.Done():
		return
	case <-receipt:
	}
	delay := 500 * time.Millisecond
	for {
		m.backgroundGate.Lock()
		s.mu.Lock()
		if s.remote != nil && s.ctx.Err() == nil && s.oauthEpoch == epoch && s.window == w {
			select {
			case <-w.Delivered():
				// A local delivery has no RemoteAuth caller to invalidate the
				// OAuth revision or wake long polls while the engine catches up.
				if snap := s.remote.snapshot.Load(); snap != nil && mapAt((*snap)["step"])["kind"] == "oauth" {
					s.view.Revision++
					m.remotePublish(s, object{"kind": "waiting"})
				}
			default:
				s.fail("cannot_connect")
				m.finishStep(s.ctx, s)
			}
		}
		if s.ctx.Err() == nil && s.oauthEpoch == epoch {
			m.probeOAuth(s.ctx, s)
		}
		again := s.ctx.Err() == nil && s.oauth && s.oauthEpoch == epoch && s.view.State == "waiting_user"
		m.release(s)
		m.backgroundGate.Unlock()
		if !again {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(time.Second, delay*2)
	}
}
