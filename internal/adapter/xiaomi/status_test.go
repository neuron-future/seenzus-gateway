package xiaomi

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func statusWindow(t *testing.T, port int) *Window {
	t.Helper()
	w, err := New(t.Context(), "https://account.xiaomi.com/oauth2/authorize?response_type=code&state=synthetic-status-window&redirect_uri=http://homeassistant.local:8123/api/webhook/fixture", port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	if got := w.CallbackStatus(); got != (CallbackStatus{Mode: "probing"}) {
		t.Fatal(got)
	}
	return w
}

func TestCallbackStatusManual(t *testing.T) {
	for _, tc := range []struct {
		bind, reason string
		port         int
	}{
		{"off", "disabled", 18123}, {"loopback", "port_busy", 8123},
		{"auto", "no_local_alias", 18123}, {"", "lan_conflict", 18123},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			t.Setenv("SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND", tc.bind)
			w := statusWindow(t, tc.port)
			w.address = func() net.IP { return nil }
			probed := false
			w.conflict = func(ctx context.Context) bool {
				probed = true
				if d, ok := ctx.Deadline(); !ok || time.Until(d) > 2*time.Second {
					t.Fatal("unbounded probe")
				}
				return probeConflict(ctx, []net.Addr{&net.IPNet{IP: net.ParseIP("192.0.2.1")}},
					func(context.Context) []net.IPAddr { return []net.IPAddr{{IP: net.ParseIP("198.18.0.7")}} },
					func(_ context.Context, foreign func(net.IP) bool) bool {
						if foreign(net.ParseIP("192.0.2.1")) || foreign(net.ParseIP("::1")) {
							t.Error("local answer classified as foreign")
						}
						return tc.reason == "lan_conflict" && foreign(net.ParseIP("192.0.2.2"))
					})
			}
			if w.StartLAN() || w.CallbackStatus() != (CallbackStatus{"manual", tc.reason}) || probed != (tc.bind == "" || tc.bind == "auto") {
				t.Fatal(w.CallbackStatus(), probed)
			}
		})
	}
	w := statusWindow(t, 18123)
	if w.startLAN(net.IPv4(127, 0, 0, 1), func() (net.Listener, error) { return nil, errors.New("private network details") }, nil) || w.CallbackStatus() != (CallbackStatus{"manual", "listener_failed"}) {
		t.Fatal(w.CallbackStatus())
	}
}

func TestProbeConflictBounded(t *testing.T) {
	// The resolver must not consume the multicast deadline, or vice versa.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	blocked := func(ctx context.Context, _ func(net.IP) bool) bool { <-ctx.Done(); return false }
	if !probeConflict(ctx, nil, func(context.Context) []net.IPAddr { return []net.IPAddr{{IP: net.ParseIP("192.0.2.3")}} }, blocked) {
		t.Fatal("missed external resolver answer")
	}
	cancel()
	if probeConflict(ctx, nil, func(ctx context.Context) []net.IPAddr { <-ctx.Done(); return nil }, blocked) {
		t.Fatal("probe failure is not a conflict")
	}
}

func TestCallbackListenerStatus(t *testing.T) {
	for _, cause := range []string{"lost-alias", "lost-socket", "cancelled", "consumed"} {
		t.Run(cause, func(t *testing.T) {
			w := statusWindow(t, 18123)
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			ended := make(chan struct{})
			done := make(chan struct{})
			stop := make(chan struct{})
			go func() {
				defer close(done)
				for {
					select {
					case <-stop:
						return
					default:
					}
					switch w.CallbackStatus() {
					case CallbackStatus{Mode: "probing"}, CallbackStatus{Mode: "auto"}, CallbackStatus{"manual", "listener_failed"}:
					default:
						t.Error("torn callback status")
						return
					}
				}
			}()
			defer func() { close(stop); <-done }()
			var stopped <-chan struct{}
			if !w.startLAN(net.IPv4(127, 0, 0, 1), func() (net.Listener, error) { return ln, nil }, func(ctx context.Context, _ net.IP, _ context.CancelCauseFunc) (<-chan struct{}, bool) {
				stopped = ctx.Done()
				return ended, true
			}) || w.CallbackStatus() != (CallbackStatus{Mode: "auto"}) {
				t.Fatal(w.CallbackStatus())
			}
			switch cause {
			case "lost-alias":
				close(ended)
			case "cancelled":
				w.Close()
			case "lost-socket":
				ln.Close()
			case "consumed":
				close(w.consumed)
			}
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("listener did not shut down")
			}
			want := CallbackStatus{"manual", "listener_failed"}
			if cause == "consumed" {
				want = CallbackStatus{Mode: "auto"}
			}
			for until := time.Now().Add(time.Second); w.CallbackStatus() != want; {
				if time.Now().After(until) {
					t.Fatal(w.CallbackStatus())
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestReceiptOnlyAcknowledgesDelivery(t *testing.T) {
	for _, s := range []string{"<title>已收到小米登录结果 · seenzus-gateway</title>", "<h1>已收到小米登录结果</h1>", "<p>网关正在核验登录并读取家庭列表，请回到原授权页或 Agent 查看最终结果。</p>"} {
		if !strings.Contains(successHTML, s) || strings.Contains(successEnglish, s) {
			t.Fatal("incorrect receipt")
		}
	}
	if !strings.Contains(successEnglish, "Xiaomi sign-in result received") || strings.Contains(successHTML, "授权成功") {
		t.Fatal("premature success")
	}
}
