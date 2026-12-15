package engine

import (
	"context"
	"maps"
	"testing"
	"testing/synctest"
	"time"
)

func TestCompanionSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		results := make(chan []string)
		calls := 0
		v := newCompanionView(t.Context(), func(ctx context.Context) (map[string]bool, error) {
			calls++
			select {
			case names := <-results:
				return companionSet(names), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		defer v.Close()
		check := func(want map[string]bool, count int) {
			t.Helper()
			for range 64 {
				go func() {
					got, stale := v.Snapshot()
					if stale || !maps.Equal(got, want) {
						t.Errorf("snapshot %v stale=%v, want %v", got, stale, want)
					}
					if got != nil {
						got["mutated"] = true
					}
				}()
			}
			synctest.Wait()
			if calls != count {
				t.Fatalf("got %d observations, want %d", calls, count)
			}
		}
		check(nil, 1) // cold reads don't wait on the worker
		results <- []string{"mosquitto\r", "unknown", "seenzus-gateway-engine"}
		v.WaitFirst(t.Context())
		running := map[string]bool{"mosquitto": true, "zigbee2mqtt": false, "matter-server": false}
		time.Sleep(9 * time.Second)
		check(running, 1)
		time.Sleep(2 * time.Second)
		check(running, 2) // one refresh, previous snapshot still readable
		v.Changed(map[string]bool{"mosquitto": false})
		running["mosquitto"] = false
		check(running, 2)
		results <- []string{"mosquitto"} // old generation cannot undo a write
		synctest.Wait()
		check(running, 3)
		results <- []string{"matter-server"}
		synctest.Wait()
		running["matter-server"] = true
		check(running, 3)
		v.Changed(nil)
		check(nil, 4)
		before := time.Now()
		v.Close() // blocked worker must cancel and join, not run to timeout
		if calls != 4 || time.Since(before) != 0 {
			t.Fatal("refresh survived shutdown")
		}
	})
}

func TestColdCLICompanions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		results := make(chan bool)
		calls := 0
		v := newCompanionView(t.Context(), func(ctx context.Context) (map[string]bool, error) {
			calls++
			select {
			case ok := <-results:
				if ok {
					return companionSet([]string{"mosquitto"}), nil
				}
				return nil, context.DeadlineExceeded
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		defer v.Close()
		results <- false
		synctest.Wait()
		if got, stale := v.Snapshot(); got != nil || !stale {
			t.Fatal("expected failed warm-up")
		}
		errs := make(chan error, 8)
		for range 8 {
			go func() { errs <- v.WaitCLI(t.Context()) }()
		}
		synctest.Wait()
		if calls != 2 || len(errs) != 0 {
			t.Fatal("cold readers did not share a retry", calls)
		}
		if got, stale := v.Snapshot(); got != nil || !stale {
			t.Fatal("unexpected snapshot")
		}
		results <- false
		for range 8 {
			if <-errs == nil {
				t.Fatal("silent retry failure")
			}
		}
		time.Sleep(3 * time.Second)
		v.Snapshot() // join a retry already scheduled by the dashboard
		go func() { errs <- v.WaitCLI(t.Context()) }()
		synctest.Wait()
		results <- true
		if <-errs != nil || calls != 3 {
			t.Fatal("retry not shared", calls)
		}
		if got, stale := v.Snapshot(); stale || !got["mosquitto"] {
			t.Fatal("missing recovered snapshot")
		}
		v.Changed(nil)
		start := time.Now()
		if v.WaitCLI(t.Context()) != nil || time.Since(start) != 0 {
			t.Fatal("post-Up read waited")
		}
		results <- false
		synctest.Wait()
		if v.WaitCLI(t.Context()) != nil || calls != 4 {
			t.Fatal("invalidated view treated as cold")
		}
	})
}

func TestColdCLIWakesOnFirstChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		release := make(chan struct{})
		v := newCompanionView(t.Context(), func(ctx context.Context) (map[string]bool, error) {
			calls++
			select {
			case <-release:
				return companionSet([]string{"mosquitto"}), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		defer v.Close()
		done := make(chan error, 1)
		go func() { done <- v.WaitCLI(t.Context()) }()
		synctest.Wait()
		if calls != 1 || len(done) != 0 {
			t.Fatal("expected a blocked first observation")
		}
		v.Changed(nil)
		synctest.Wait()
		if len(done) != 1 || <-done != nil {
			t.Fatal("invalidation did not release cold reader")
		}
		release <- struct{}{}
		synctest.Wait()
		if got, stale := v.Snapshot(); got == nil || len(got) != 0 || stale || calls != 2 {
			t.Fatal("old sample replaced the invalidation", got, stale, calls)
		}
		release <- struct{}{}
		synctest.Wait()
		if got, stale := v.Snapshot(); !got["mosquitto"] || stale {
			t.Fatal("fresh sample not published")
		}
	})
}
