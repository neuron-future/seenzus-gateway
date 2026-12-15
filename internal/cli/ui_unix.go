//go:build !windows

package cli

import (
	"os/exec"
	"runtime"
	"time"
)

func openResource(link string) error {
	program := "xdg-open"
	if runtime.GOOS == "darwin" {
		program = "/usr/bin/open"
	}
	return waitForLauncher(exec.Command(program, link), 3*time.Second)
}

func waitForLauncher(cmd *exec.Cmd, timeout time.Duration) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	select {
	case err := <-finished:
		return err
	case <-time.After(timeout):
		// xdg-open can stay attached to the browser. Its final outcome is
		// unknown, so leave the expiring handoff available without claiming success.
		return errLaunchPending
	}
}
