package access

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestBindingBarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		binding, stop := WithBindingLifetime(t.Context())
		defer stop()
		ended, end := context.WithCancel(binding)
		var released, late atomic.Int32
		RegisterBindingBarrier(ended, func() { released.Add(1) })
		end()
		synctest.Wait()
		if released.Load() != 1 {
			t.Fatal("ended window retained")
		}
		entered, resume := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(resume) })
		defer unblock()
		window, cancel := context.WithCancel(binding)
		defer cancel()
		RegisterBindingBarrier(window, func() {
			close(entered)
			<-resume
		})
		stopped := make(chan struct{})
		go func() { stop(); close(stopped) }()
		<-entered
		cancel()
		RegisterBindingBarrier(binding, func() { late.Add(1) })
		// The concurrent cancel may be joining stop via sync.Once.
		// Release the writer before waiting for either path to finish.
		if late.Load() != 1 || binding.Err() != nil {
			t.Fatal("registration admitted or binding canceled before writes drained")
		}
		unblock()
		<-stopped
		synctest.Wait()
		if binding.Err() != context.Canceled || released.Load() != 1 {
			t.Fatal("incorrect lifetime cleanup")
		}
	})
}
