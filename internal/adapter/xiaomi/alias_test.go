package xiaomi

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSyntheticAvahiProcess(t *testing.T) {
	i := slices.Index(os.Args, "--avahi-fixture")
	if i < 0 {
		return
	}
	mode, bin := os.Args[i+1], os.Args[i+2]
	args := os.Args[i+3:]
	switch bin {
	case "avahi-resolve-host-name":
		if len(args) != 2 || (args[0] != "-4" && args[0] != "-6") || args[1] != "homeassistant.local" {
			os.Exit(3)
		}
		if mode == "foreign" || mode == "foreign6" && args[0] == "-6" || mode == "fake" || mode == "same" {
			fmt.Fprintln(os.Stdout, "homeassistant.local\t"+map[string]string{"foreign": "192.0.2.77", "foreign6": "fe80::1234%eth0", "fake": "198.18.0.7", "same": "127.0.0.1"}[mode])
			os.Exit(0)
		}
		if mode == "occupied" || mode == "ipv6" && args[0] == "-6" {
			os.Exit(0)
		}
		if mode == "unavailable" {
			fmt.Fprintln(os.Stderr, "Failed to create client object")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "Failed to resolve host name 'homeassistant.local': Timeout reached")
		os.Exit(1)
	case "avahi-publish-address":
		if !slices.Equal(args, []string{"--no-reverse", "homeassistant.local", "127.0.0.1"}) {
			os.Exit(3)
		}
		if strings.HasPrefix(mode, "after-") {
			fmt.Fprintln(os.Stderr, "Established under name 'homeassistant.local'")
			// The parent releases us only after StartLAN has returned auto.
			var signal [1]byte
			if _, err := os.Stdin.Read(signal[:]); err != nil {
				os.Exit(3)
			}
		}
		switch mode {
		case "before-conflict":
			fmt.Fprintln(os.Stderr, "Host name conflict")
			os.Exit(1)
		case "before-local":
			fmt.Fprintln(os.Stderr, "Failed to add address: Local name collision")
			os.Exit(1)
		case "after-conflict":
			fmt.Fprintln(os.Stderr, "Name collision, picking new name 'homeassistant-2.local'.")
			os.Exit(1)
		case "before-failure", "after-failure":
			fmt.Fprintln(os.Stderr, "Failed to create client object: Daemon not running")
			os.Exit(1)
		case "after-eof":
			os.Exit(0)
		}
		if mode == "renamed" {
			fmt.Fprintln(os.Stderr, "Established under name 'homeassistant-2.local'")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "Established under name 'homeassistant.local'")
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}
func TestUniqueRegistrationLifecycle(t *testing.T) {
	for _, mode := range []string{"occupied", "ipv6", "unavailable", "renamed", "owned", "foreign", "foreign6", "fake", "same"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			requests := 0
			launch := func(ctx context.Context, bin string, args ...string) *exec.Cmd {
				requests++
				argv := append([]string{"-test.run=^TestSyntheticAvahiProcess$", "--", "--avahi-fixture", mode, bin}, args...)
				return exec.CommandContext(ctx, os.Args[0], argv...)
			}
			life, fail := context.WithCancelCause(ctx)
			defer fail(nil)
			ended, ok := publishWith(life, net.IPv4(127, 0, 0, 1), launch, fail)
			if !ok {
				want := "listener_failed"
				if mode == "foreign" || mode == "foreign6" {
					want = "lan_conflict"
				}
				if got := aliasReason(life); got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			}
			if ok != (mode == "owned") {
				t.Fatal("incorrect alias ownership")
			}
			if (mode == "occupied" || mode == "unavailable") && requests != 1 {
				t.Fatal("published without a verified free name")
			}
			if mode == "ipv6" && requests != 2 {
				t.Fatal("published despite existing IPv6 name")
			}
			if ok {
				cancel()
				select {
				case <-ended:
				case <-time.After(3 * time.Second):
					t.Fatal("registration process survived cancellation")
				}
			}
		})
	}
}

func TestAvahiPublisherExit(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND", "auto")
	for _, tc := range []struct{ mode, reason string }{
		{"before-conflict", "lan_conflict"},
		{"before-local", "lan_conflict"},
		{"after-conflict", "lan_conflict"},
		{"before-failure", "listener_failed"},
		{"after-failure", "listener_failed"},
		{"after-eof", "listener_failed"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			w := statusWindow(t, 18123)
			w.conflict = func(context.Context) bool { return false }
			w.address = func() net.IP { return net.IPv4(127, 0, 0, 1) }
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			var life context.Context
			var ended <-chan struct{}
			published := false
			w.publish = func(ctx context.Context, ip net.IP, fail context.CancelCauseFunc) (<-chan struct{}, bool) {
				life = ctx
				launch := func(ctx context.Context, bin string, args ...string) *exec.Cmd {
					argv := append([]string{"-test.run=^TestSyntheticAvahiProcess$", "--", "--avahi-fixture", tc.mode, bin}, args...)
					cmd := exec.CommandContext(ctx, os.Args[0], argv...)
					if bin == "avahi-publish-address" {
						published = true
						cmd.Stdin = reader
					}
					return cmd
				}
				var ok bool
				ended, ok = publishWith(ctx, ip, launch, fail)
				return ended, ok
			}
			after := strings.HasPrefix(tc.mode, "after-")
			if started := w.StartLAN(); !published || started != after {
				t.Fatalf("published=%t started=%t", published, started)
			}
			if after {
				if got := w.CallbackStatus(); got != (CallbackStatus{Mode: "auto"}) {
					t.Fatal(got)
				}
				if _, err := writer.Write([]byte{1}); err != nil {
					t.Fatal(err)
				}
				select {
				case <-ended:
				case <-time.After(3 * time.Second):
					t.Fatal("publisher did not exit")
				}
			}
			for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
				if w.CallbackStatus().Mode == "manual" {
					ln, err := net.Listen("tcp4", "127.0.0.1:8123")
					if err == nil {
						ln.Close()
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatalf("listener did not shut down: %+v", w.CallbackStatus())
				}
			}
			if got := w.CallbackStatus(); got != (CallbackStatus{"manual", tc.reason}) || aliasReason(life) != tc.reason {
				t.Fatalf("status=%+v cause=%q, want manual/%s", got, aliasReason(life), tc.reason)
			}
		})
	}
}

func TestAvahiNameConflictPhrases(t *testing.T) {
	for _, line := range []string{"HOST NAME CONFLICT", "Failed to register: local NAME collision", "Name collision, picking new name 'homeassistant-2.local'.", "Name collision"} {
		if !avahiNameConflict.MatchString(line) {
			t.Errorf("missed %q", line)
		}
	}
	for _, line := range []string{"Daemon not running", "Local name collisionless", "Host name conflicts", "No name collision", "Failed to check for name collision", "Established under name 'homeassistant-2.local'", ""} {
		if avahiNameConflict.MatchString(line) {
			t.Errorf("incorrect conflict for %q", line)
		}
	}
}
