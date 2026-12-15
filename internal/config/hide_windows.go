//go:build windows

package config

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// HideWindow suppresses visible Windows console popups for background helper processes.
func HideWindow(c *exec.Cmd) {
	if c == nil {
		return
	}
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.HideWindow = true
	c.SysProcAttr.CreationFlags |= createNoWindow
}
