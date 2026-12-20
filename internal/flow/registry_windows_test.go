package flow

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"golang.org/x/sys/windows"
)

func TestWindowsRegistryRecovery(t *testing.T) {
	for _, mode := range []string{"register", "claimed-id", "ack", "replaced", "failed-delete", "retry-404"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			const key = "connect/demo/first"
			const fresh = "connect/demo/second"
			const reserved = "connect/mqtt/service-mosquitto"
			pending := session{Domain: "demo", FlowID: "late", Abandoned: true, AbortPending: true}
			live := session{Domain: "demo", FlowID: "live"}
			before := sessions{reserved: {Domain: "mqtt", FlowID: "keep"}}
			register := mode == "register" || mode == "claimed-id"
			if !register {
				before[key] = pending
			}
			if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
				t.Fatal(err)
			}
			if err := config.WritePrivate(root, "flows.json", before); err != nil {
				t.Fatal(err)
			}
			// The per-user Windows read mode denies replacement. Verify the
			// real error here so the test cannot pass without contention.
			handle, err := os.Open(filepath.Join(root, "private", "flows.json"))
			if err != nil {
				t.Fatal(err)
			}
			defer handle.Close()
			if err := config.WritePrivate(root, "flows.json", before); !registryBusy(root, err) {
				t.Fatal("reader failed to block rename", err)
			}

			var calls atomic.Int32
			received := make(chan struct{})
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "DELETE" || r.URL.Path != path+"/late" {
					t.Error("wrong cleanup target")
				}
				state, err := registry(root, nil)
				if err != nil || !reflect.DeepEqual(state[key], pending) {
					t.Error("missing exact pending owner before DELETE", err)
				}
				if calls.Add(1) > 1 {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				close(received)
				if mode == "failed-delete" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer api.Close()
			c := engine.New(root, "", api.Listener.Addr().(*net.TCPAddr).Port, 0)
			done := make(chan error, 1)
			go func() {
				if register {
					retireLateCreate(c, key, "demo", "late")
					done <- nil
				} else {
					done <- deletePending(t.Context(), c, key, pending, true)
				}
			}()
			if !register {
				select {
				case <-received:
				case <-time.After(time.Second):
					t.Fatal("missing DELETE")
				}
			}

			if mode == "retry-404" {
				// Exhaust the local budget. The next call must find the
				// same owner, and a 404 must settle that record only.
				select {
				case err := <-done:
					if !registryBusy(root, err) || calls.Load() != 1 {
						t.Fatal("lost commit error or repeated DELETE", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("unbounded local retries")
				}
			} else {
				select {
				case err := <-done:
					t.Fatal("gave up while reader was transient", err)
				case <-time.After(75 * time.Millisecond):
				}
			}

			// Take the root lock between attempts, release the handle and
			// publish another client's change before the retry can proceed.
			unlock := config.LockFlowRegistry(root)
			err = handle.Close()
			var disk sessions
			if err == nil {
				err = config.ReadPrivate(root, "flows.json", &disk)
			}
			if err == nil && !reflect.DeepEqual(disk, before) {
				err = errors.New("registry changed despite blocked commit")
			}
			if mode == "claimed-id" {
				live.FlowID = pending.FlowID
			}
			before[fresh] = live
			if mode == "replaced" {
				before[key] = session{Domain: "demo", FlowID: "replacement"}
			}
			if err == nil {
				err = config.WritePrivate(root, "flows.json", before)
			}
			unlock()
			if err != nil {
				t.Fatal(err)
			}
			if mode == "retry-404" {
				done <- deletePending(t.Context(), c, key, pending, true)
			}
			select {
			case err = <-done:
			case <-time.After(time.Second):
				t.Fatal("did not recover after reader closed")
			}
			wantCalls := int32(1)
			switch mode {
			case "failed-delete":
				if !engine.StatusIs(err, http.StatusServiceUnavailable) {
					t.Fatal("lost engine failure", err)
				}
				pending.AbortAttempts = 1
				before[key] = pending
			case "claimed-id":
				wantCalls = 0
			case "replaced":
			default:
				delete(before, key)
				if mode == "retry-404" {
					wantCalls = 2
				}
			}
			if mode != "failed-delete" && err != nil {
				t.Fatal(err)
			}
			state, err := registry(root, nil)
			if err != nil || !reflect.DeepEqual(state, before) || calls.Load() != wantCalls {
				t.Fatalf("incorrect registry or cleanup count: calls=%d want=%d err=%v", calls.Load(), wantCalls, err)
			}
		})
	}
}

func TestWindowsRegistryRetryScope(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, "private", "flows.json")
	rename := &os.LinkError{Op: "rename", New: name, Err: windows.ERROR_SHARING_VIOLATION}
	if !registryBusy(root, rename) || registryBusy(root, windows.ERROR_ACCESS_DENIED) {
		t.Fatal("wrong retry scope")
	}
	rename.New = filepath.Join(root, "private", "other.json")
	if registryBusy(root, rename) {
		t.Fatal("unrelated file retried")
	}
	rename.New = name
	rename.Err = windows.ERROR_DISK_FULL
	if registryBusy(root, rename) {
		t.Fatal("permanent error retried")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rename.Err = windows.ERROR_ACCESS_DENIED
	attempts := 0
	_, err := registryContext(ctx, root, func(s sessions) (bool, error) {
		attempts++
		return false, rename
	})
	if attempts != 1 || !errors.Is(err, context.Canceled) || !errors.Is(err, rename) {
		t.Fatal("cancelled retry lost the error or repeated the edit")
	}
}

func TestWindowsRegistryCancelledReceipt(t *testing.T) {
	// A response received just before cancellation uses saveFlow rather
	// than the detached reader. Abort still needs the returned ID.
	root := t.TempDir()
	const key = "connect/demo/request"
	if err := config.WritePrivate(root, "flows.json", sessions{}); err != nil {
		t.Fatal(err)
	}
	handle, err := os.Open(filepath.Join(root, "private", "flows.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- saveFlow(ctx, root, sessions{}, key, &session{Domain: "demo", FlowID: "received"})
	}()
	select {
	case err := <-done:
		t.Fatal("lost receipt on cancellation", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	state, err := registry(root, nil)
	if err != nil || state[key].FlowID != "received" {
		t.Fatal("missing owner for Abort", err)
	}
}
