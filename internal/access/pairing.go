package access

import (
	"context"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// PairingAuthority carries only the issuer's identity and a commit-time check.
// A callback runs under the token store lock so revocation and commit have a
// single order. It must never wait for the gateway or connector lock.
type PairingAuthority struct {
	// Window is set only after the operator chooses a relay in a claimed browser session.
	Window  context.Context
	Owner   string
	MCP     bool
	Browser bool
	// Discovery revalidates the trusted installer or owner for window changes.
	Discovery func(func() error) error
	ReviewURL string
	Commit    func(func() error) error
}

type pairingKey struct{}

func WithPairingAuthority(ctx context.Context, a PairingAuthority) context.Context {
	return context.WithValue(ctx, pairingKey{}, a)
}
func PairingIssuer(ctx context.Context) PairingAuthority {
	a, _ := ctx.Value(pairingKey{}).(PairingAuthority)
	return a
}

func (s *Store) adminLocked(id string) (*time.Time, error) {
	rows, err := s.read()
	if err == nil {
		for _, r := range rows {
			if r.ID == id && r.Scope == Admin && (r.Expires == nil || r.Expires.After(time.Now())) {
				return r.Expires, nil
			}
		}
	}
	return nil, config.NewError(3, "pairing_issuer_invalid", "The pairing administrator credential is no longer valid.")
}

func (s *Store) WhileAdmin(id string, f func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.adminLocked(id); err != nil {
		return err
	}
	return f()
}

type leaseKey struct{}

type adminLease struct {
	store  *Store
	id     string
	cancel context.CancelFunc
	once   sync.Once
	// Both fields are protected by store.mu. A detached lease never reopens.
	revoked  bool
	barriers []func()
}

// RegisterAdminBarrier binds a freshly dialed socket to this operation until
// cleanup. A late dial must close before handing anything back to net/http.
// Local administrators have no revocable agent lease.
func RegisterAdminBarrier(ctx context.Context, revoke func()) error {
	l, _ := ctx.Value(leaseKey{}).(*adminLease)
	if l != nil {
		l.store.mu.Lock()
		if !l.revoked && ctx.Err() == nil {
			l.barriers = append(l.barriers, revoke)
			l.store.mu.Unlock()
			return nil
		}
		l.store.mu.Unlock()
	} else if ctx.Err() == nil {
		return nil
	}
	revoke()
	return context.Canceled
}

// Cleanup, expiry and Revoke must join the same barrier. Keep a closing lease
// discoverable until all writes have drained, unless Revoke already owns it.
func (l *adminLease) close() {
	l.once.Do(func() {
		s := l.store
		s.mu.Lock()
		l.revoked = true
		barriers := l.barriers
		l.barriers = nil
		s.mu.Unlock()

		l.cancel()
		for _, revoke := range barriers {
			revoke()
		}

		s.mu.Lock()
		delete(s.active[l.id], l)
		if len(s.active[l.id]) == 0 {
			delete(s.active, l.id)
		}
		s.mu.Unlock()
	})
}

// AdminContext registers an operation under the same lock as Revoke. The
// caller must run cleanup even on timeout or successful completion.
func (s *Store) AdminContext(parent context.Context, id string) (context.Context, context.CancelFunc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	expires, err := s.adminLocked(id)
	if err != nil {
		return nil, nil, err
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if expires != nil {
		ctx, cancel = context.WithDeadline(parent, *expires)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	if s.active == nil {
		s.active = make(map[string]map[*adminLease]struct{})
	}
	if s.active[id] == nil {
		s.active[id] = make(map[*adminLease]struct{})
	}
	l := &adminLease{store: s, id: id, cancel: cancel}
	s.active[id][l] = struct{}{}
	stop := context.AfterFunc(ctx, l.close)
	return context.WithValue(ctx, leaseKey{}, l), func() {
		stop()
		l.close()
	}, nil
}
