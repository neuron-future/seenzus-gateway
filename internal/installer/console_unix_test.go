//go:build !windows

package installer

import "os/exec"

func windowsNoConsole(*exec.Cmd) bool { return true }
