package xiaomi

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

func TestConflictAfterClearProbe(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND", "auto")
	w := statusWindow(t, 18123)
	ip := net.IPv4(127, 0, 0, 2)
	w.address = func() net.IP { return ip }
	probed, resolved := false, false
	w.conflict = func(context.Context) bool { probed = true; return false }
	w.publish = func(ctx context.Context, bound net.IP, fail context.CancelCauseFunc) (<-chan struct{}, bool) {
		return publishAssigned(ctx, bound, fail, func() bool { return true }, func(context.Context) []net.IPAddr {
			if !probed {
				t.Fatal("alias resolution preceded the initial probe")
			}
			resolved = true
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.77")}}
		})
	}
	if w.StartLAN() || !resolved {
		t.Fatal("expected the independent publication check to refuse the listener")
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(ip.String(), "8123"))
	if err != nil {
		t.Fatal("failed publication retained socket", err)
	}
	ln.Close()
	if got := w.CallbackStatus(); got != (CallbackStatus{"manual", "lan_conflict"}) {
		t.Fatalf("clear probe then foreign route: got %+v, want manual/lan_conflict", got)
	}
}

func TestPublisherFailureReason(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{errNoAlias, "no_local_alias"}, {errors.New("private diagnostic 192.0.2.55"), "listener_failed"}, {nil, "listener_failed"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			w := statusWindow(t, 18123)
			listen := func() (net.Listener, error) { return net.Listen("tcp4", "127.0.0.1:0") }
			publish := func(ctx context.Context, ip net.IP, fail context.CancelCauseFunc) (<-chan struct{}, bool) {
				if tc.cause == errNoAlias {
					return publishAssigned(ctx, ip, fail, func() bool { return false }, nil)
				}
				if tc.cause != nil {
					fail(tc.cause)
				}
				return nil, false
			}
			if w.startLAN(net.IPv4(127, 0, 0, 2), listen, publish) || w.CallbackStatus() != (CallbackStatus{"manual", tc.want}) {
				t.Fatal(w.CallbackStatus())
			}
		})
	}
}

func TestRuntimeAliasReason(t *testing.T) {
	for _, tc := range []struct{ backend, reason string }{
		{"avahi", "lan_conflict"}, {"bonjour", "lan_conflict"},
		{"avahi", "no_local_alias"}, {"bonjour", "no_local_alias"},
	} {
		t.Run(tc.backend+"/"+tc.reason, func(t *testing.T) {
			w := statusWindow(t, 18123)
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			var changed atomic.Bool
			var ended <-chan struct{}
			publish := func(ctx context.Context, ip net.IP, fail context.CancelCauseFunc) (<-chan struct{}, bool) {
				check := aliasCheck{ip: ip, fail: fail,
					assigned: func() bool { return !changed.Load() || tc.reason != "no_local_alias" },
					resolve: func(context.Context) []net.IPAddr {
						if changed.Load() {
							return []net.IPAddr{{IP: net.ParseIP("192.0.2.77")}}
						}
						return []net.IPAddr{{IP: ip}}
					},
				}
				if tc.backend == "bonjour" {
					run := func(ctx context.Context, _ string, args ...string) *exec.Cmd {
						argv := append([]string{"-test.run=^TestSyntheticBonjourRegistration$", "--", "--bonjour-fixture", "registered"}, args...)
						return exec.CommandContext(ctx, os.Args[0], argv...)
					}
					var ok bool
					ended, ok = registerBonjour(ctx, ip, 7, "test-program", run, func() bool { _, ok := check.verify(ctx); return ok }, fail)
					return ended, ok
				}
				life, stop := context.WithCancel(ctx)
				ended = life.Done()
				go check.monitor(life, stop, ended)
				return ended, true
			}
			if !w.startLAN(net.IPv4(127, 0, 0, 2), func() (net.Listener, error) { return ln, nil }, publish) || w.CallbackStatus() != (CallbackStatus{Mode: "auto"}) {
				t.Fatal("publisher not ready")
			}
			changed.Store(true)
			select {
			case <-ended:
			case <-time.After(4 * time.Second):
				t.Fatal("publisher survived ownership loss")
			}
			want := CallbackStatus{"manual", tc.reason}
			for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
				if got := w.CallbackStatus(); got == want {
					test, err := net.Listen("tcp4", ln.Addr().String())
					if err == nil {
						test.Close()
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatalf("listener still bound or wrong status: %+v", w.CallbackStatus())
				}
			}
		})
	}
}
