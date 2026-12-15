package access

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestPairingIssuerChecksScopeExpiryAndRevocation(t *testing.T) {
	store := New(t.TempDir())
	admin, _, e := store.Issue("operator", Admin, nil)
	if e != nil {
		t.Fatal(e)
	}
	reader, _, e := store.Issue("viewer", ReadOnly, nil)
	if e != nil {
		t.Fatal(e)
	}
	calls := 0
	commit := func() error { calls++; return nil }
	if store.WhileAdmin(admin.ID, commit) != nil || store.WhileAdmin(reader.ID, commit) == nil {
		t.Fatal("wrong scope")
	}
	rows, e := store.read()
	if e != nil {
		t.Fatal(e)
	}
	past := time.Now().Add(-time.Minute)
	rows[0].Expires = &past
	if e = config.WritePrivate(store.root, tokenFile, rows); e != nil {
		t.Fatal(e)
	}
	if store.WhileAdmin(admin.ID, commit) == nil {
		t.Fatal("expired issuer admitted")
	}
	if e = store.Revoke(admin.ID); e != nil {
		t.Fatal(e)
	}
	if store.WhileAdmin(admin.ID, commit) == nil || calls != 1 {
		t.Fatal("revoked issuer admitted")
	}
}

func TestAdminContextRevocationAndCleanup(t *testing.T) {
	store := New(t.TempDir())
	issue := func(scope string) string {
		token, _, err := store.Issue("test", scope, nil)
		if err != nil {
			t.Fatal(err)
		}
		return token.ID
	}
	first, other, reader := issue(Admin), issue(Admin), issue(ReadOnly)
	open := func(id string) (context.Context, context.CancelFunc) {
		ctx, cleanup, err := store.AdminContext(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		return ctx, cleanup
	}
	a, endA := open(first)
	b, endB := open(first)
	independent, endOther := open(other)
	if _, _, err := store.AdminContext(t.Context(), reader); err == nil {
		t.Fatal("reader registered")
	}
	if err := store.Revoke(first); err != nil {
		t.Fatal(err)
	}
	if a.Err() != context.Canceled || b.Err() != context.Canceled || independent.Err() != nil || len(store.active) != 1 {
		t.Fatal("Revoke returned before scoped cancellation")
	}
	if _, _, err := store.AdminContext(t.Context(), first); err == nil {
		t.Fatal("registered after revocation")
	}
	endA()
	endB()
	endOther()
	if len(store.active) != 0 || independent.Err() != context.Canceled {
		t.Fatal("leaked registration")
	}
}

func TestAdminContextExpiry(t *testing.T) {
	store := New(t.TempDir())
	expires := time.Now().Add(2 * time.Second)
	token, _, err := store.Issue("short lived", Admin, &expires)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cleanup, err := store.AdminContext(t.Context(), token.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	closed := make(chan struct{})
	if err = RegisterAdminBarrier(ctx, func() { close(closed) }); err != nil {
		t.Fatal(err)
	}
	if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(expires) {
		t.Fatal("missing credential expiry")
	}
	select {
	case <-ctx.Done():
		if ctx.Err() != context.DeadlineExceeded {
			t.Fatal(ctx.Err())
		}
	case <-time.After(4 * time.Second):
		t.Fatal("expired operation still active")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("expiry did not close registered socket")
	}
	cleanup()
	if _, _, err := store.AdminContext(t.Context(), token.ID); err == nil || len(store.active) != 0 {
		t.Fatal("expired issuer or leaked registration")
	}
}

func TestAdminContextJoinAndLateDial(t *testing.T) {
	s := New(t.TempDir())
	token, _, err := s.Issue("test", Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cleanup, err := s.AdminContext(t.Context(), token.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	if err = RegisterAdminBarrier(ctx, func() { close(entered); <-release }); err != nil {
		t.Fatal(err)
	}
	// An operation can finish before revocation starts while its socket
	// still has a writer. It must remain visible until the writer drains.
	go cleanup()
	<-entered
	done := make(chan error, 1)
	go func() { done <- s.Revoke(token.ID) }()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatal("Store lock held across barrier")
		case err := <-done:
			t.Fatalf("unjoined cleanup: %v", err)
		default:
		}
		if s.mu.TryLock() {
			detached := len(s.active) == 0
			s.mu.Unlock()
			if detached {
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	closed := false
	if err := RegisterAdminBarrier(context.WithoutCancel(ctx), func() { closed = true }); err != context.Canceled || !closed {
		t.Fatal("late dial escaped detached lease")
	}
	select {
	case err := <-done:
		t.Fatalf("returned while barrier blocked: %v", err)
	default:
	}
	resume()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-deadline:
		t.Fatal("barrier did not finish")
	}
}
