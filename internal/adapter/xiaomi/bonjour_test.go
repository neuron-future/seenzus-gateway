package xiaomi

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestSyntheticBonjourRegistration(t *testing.T) {
	i := slices.Index(os.Args, "--bonjour-fixture")
	if i < 0 {
		return
	}
	mode := os.Args[i+1]
	if !slices.Equal(os.Args[i+2:], []string{"-i", "7", "-P", "seenzus-gateway", "_seenzus-gateway._tcp", "local.", "8123", localName + ".", "127.0.0.2"}) {
		os.Exit(2)
	}
	const record = "Got a reply for record homeassistant.local.: Name now registered and active"
	const service = "Got a reply for service seenzus-gateway._seenzus-gateway._tcp.local.: Name now registered and active"
	switch mode {
	case "collision":
		fmt.Fprintln(os.Stdout, "Got a reply for record homeassistant.local.: Name in use, please choose another")
		os.Exit(1)
	case "renamed":
		fmt.Fprintln(os.Stdout, record)
		fmt.Fprintln(os.Stdout, "Got a reply for service seenzus-gateway (2)._seenzus-gateway._tcp.local.: Name now registered and active")
	case "service_only":
		fmt.Fprintln(os.Stdout, service)
		os.Exit(0)
	case "registered":
		fmt.Fprintln(os.Stdout, service)
		fmt.Fprintln(os.Stdout, record)
	case "loss":
		fmt.Fprintln(os.Stdout, record)
		fmt.Fprintln(os.Stdout, service)
		time.Sleep(250 * time.Millisecond)
		fmt.Fprintln(os.Stdout, "Got a reply for record homeassistant.local.: Name in use, please choose another")
	}
	time.Sleep(15 * time.Second)
	os.Exit(0)
}

func TestBonjourScopedRecordAndServiceLifecycle(t *testing.T) {
	for _, mode := range []string{"unassigned", "collision", "renamed", "service_only", "registered", "loss"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			var assigned atomic.Bool
			assigned.Store(mode != "unassigned")
			launched := false
			run := func(ctx context.Context, bin string, args ...string) *exec.Cmd {
				launched = true
				argv := append([]string{"-test.run=^TestSyntheticBonjourRegistration$", "--", "--bonjour-fixture", mode}, args...)
				return exec.CommandContext(ctx, os.Args[0], argv...)
			}
			life, fail := context.WithCancelCause(ctx)
			defer fail(nil)
			done, ok := registerBonjour(life, net.IPv4(127, 0, 0, 2), 7, "test-program", run, assigned.Load, fail)
			if mode == "collision" && aliasReason(life) != "lan_conflict" {
				t.Fatal("missing record conflict")
			}
			if ok != (mode == "registered" || mode == "loss") || mode == "unassigned" && launched {
				t.Fatal("accepted an unowned, partial or renamed registration")
			}
			if !ok {
				return
			}
			if mode == "registered" {
				assigned.Store(false)
			}
			select {
			case <-done:
				if mode == "loss" && aliasReason(life) != "lan_conflict" {
					t.Fatal("lost record conflict")
				}
			case <-ctx.Done():
				t.Fatal("lost ownership left registration active")
			}
		})
	}
}
