package access

import (
	"context"
	"sync"
)

type bindingKey struct{}
type bindingBarrier struct{ close func() }
type bindingLifetime struct {
	mu     sync.Mutex
	active map[*bindingBarrier]struct{}
}

// WithBindingLifetime makes connector stop a synchronous barrier for outbound
// callback sockets. Stop can hold the daemon gate, so these callbacks must
// never acquire that gate or wait for a session worker.
func WithBindingLifetime(parent context.Context) (context.Context, context.CancelFunc) {
	life, cancel := context.WithCancel(parent)
	b := &bindingLifetime{active: make(map[*bindingBarrier]struct{})}
	stop := sync.OnceFunc(func() {
		b.mu.Lock()
		active := b.active
		b.active = nil
		b.mu.Unlock()
		// Interrupt and drain the registered writers before publishing the
		// binding cancellation. A late registration closes itself.
		for entry := range active {
			entry.close()
		}
		cancel()
	})
	// A nested lifetime belongs to its parent's barrier until its own
	// cleanup finishes. Register before replacing the inherited key, so
	// shutdown drains daemon -> workers -> active connector -> sockets
	// from the inside out. A child racing shutdown is stopped on entry.
	RegisterBindingBarrier(life, stop)
	context.AfterFunc(life, stop)
	return context.WithValue(life, bindingKey{}, b), stop
}

// RegisterBindingBarrier ties a resource to its connector, if any, until
// its context ends. Concurrent cleanup and stop join the same close.
func RegisterBindingBarrier(ctx context.Context, release func()) {
	b, _ := ctx.Value(bindingKey{}).(*bindingLifetime)
	if b == nil {
		return
	}
	entry := &bindingBarrier{close: sync.OnceFunc(release)}
	b.mu.Lock()
	if b.active == nil || ctx.Err() != nil {
		b.mu.Unlock()
		entry.close()
		return
	}
	b.active[entry] = struct{}{}
	b.mu.Unlock()
	context.AfterFunc(ctx, func() {
		entry.close()
		b.mu.Lock()
		delete(b.active, entry)
		b.mu.Unlock()
	})
}
