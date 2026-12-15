//go:build !windows

package cli

import (
	"errors"
	"os/exec"
	"testing"
	"time"
)

func TestLauncherReturnsFailureOrPending(t *testing.T) {
	if err := waitForLauncher(exec.Command("sh", "-c", "exit 7"), 2*time.Second); err == nil || errors.Is(err, errLaunchPending) {
		t.Fatal("nonzero desktop launcher exit was reported as a success")
	}
	if err := waitForLauncher(exec.Command("sh", "-c", "exit 0"), 2*time.Second); err != nil {
		t.Fatal("successful launcher rejected")
	}
	if err := waitForLauncher(exec.Command("sh", "-c", "sleep 0.3"), 3*time.Millisecond); !errors.Is(err, errLaunchPending) {
		t.Fatal("still-running launcher was reported as successful")
	}
}
