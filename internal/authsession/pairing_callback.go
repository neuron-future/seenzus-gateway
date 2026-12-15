package authsession

import (
	"context"
	"crypto/subtle"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// PairingCallback accepts only a provider return on an authenticated administrator
// web request. The browser that owns the interactive session keeps its claim.
func (m *Manager) PairingCallback(ctx context.Context, origin, id, code, state string) (View, error) {
	if code == "" || len(code) > 4096 || len(state) != 64 {
		return View{}, missing()
	}
	s, err := m.find(id)
	if err != nil {
		return View{}, err
	}
	s.mu.Lock()
	defer m.release(s)
	if s.ctx.Err() != nil || s.browser == "" || s.base != origin || s.req.Kind != "connector" || s.view.State != "waiting_user" || s.view.Stage != "pairing" {
		return View{}, missing()
	}
	var expected struct{ State string }
	if config.ReadPrivate(m.root, "seenzus-pairing-"+s.id+".json", &expected) != nil || subtle.ConstantTimeCompare([]byte(expected.State), []byte(state)) != 1 {
		return View{}, missing()
	}
	view, err := m.submitLocked(ctx, s, Input{Action: "exchange", Data: object{"code": code, "state": state}})
	if err == nil && view.State == "completed" {
		return view, nil
	}
	// An authenticated provider return consumes this attempt even when the upstream
	// exchange fails. A fresh pairing will generate a fresh state and code.
	if s.ctx.Err() != nil {
		m.expiredView(s)
		return View{}, missing()
	}
	s.failed()
	s.view.State = "failed"
	m.cleanup(s)
	m.publish(s)
	return View{}, config.NewError(2, "pairing_exchange_failed", "Pairing could not be completed. Start a new pairing.")
}
