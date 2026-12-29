package installer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func (p *nativePlatform) Preflight(ctx context.Context) (Prerequisite, error) {
	if p.waiting {
		return WaitingForRestart, nil
	}
	if p.plan.Sandbox != "" {
		return Available, ctx.Err()
	}
	bin, err := engine.WSLPath()
	if err != nil {
		return NeedsEnable, err
	}
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, bin, "--status")
	config.HideWindow(cmd)
	if err = cmd.Run(); err == nil {
		return Available, nil
	}
	if probe.Err() != nil {
		return NeedsEnable, probe.Err()
	}
	if p.enabled {
		return WaitingForRestart, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return NeedsEnable, bad("WSL2 is unavailable on this Windows installation.")
	}
	return NeedsEnable, nil
}

// Windows prompts for elevation only for the system WSL installer. The
// gateway and logon continuation remain in the original user's context.
func (p *nativePlatform) Enable(ctx context.Context) error {
	if g := p.plan.Gateway; g != nil && (g.Resume == nil || !g.Resume.ConfirmEnable()) {
		return ErrEnableDeclined
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	script := `$ErrorActionPreference='Stop'; $wsl=[IO.Path]::Combine([Environment]::SystemDirectory,'wsl.exe'); $p=Start-Process -FilePath $wsl -ArgumentList '--install','--no-distribution','--no-launch' -Verb RunAs -WindowStyle Hidden -Wait -PassThru; exit $p.ExitCode`
	cmd := exec.CommandContext(ctx, filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NonInteractive", "-Command", script)
	config.HideWindow(cmd)
	err = cmd.Run()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 3010) {
		failure := bad("WSL2 setup was not approved or could not complete. Resume the original installer.")
		if p.plan.Gateway != nil {
			return failure // Keep the desktop retry after an attempted OS operation.
		}
		return errors.Join(failure, p.DisarmResume(context.WithoutCancel(ctx)))
	}
	p.waiting = exit != nil && exit.ExitCode() == 3010
	p.enabled = true
	return nil
}

const resumeKey = `Software\Microsoft\Windows\CurrentVersion\RunOnce`

func (p *nativePlatform) resumeCommand() (string, string, error) {
	if !validDigest(engine.ReleaseRuntime) || p.plan.Mode != "task" || p.plan.Scope != "user" {
		return "", "", ErrIntegrity
	}
	path := filepath.Join(p.plan.runtimeDir(), "resume-"+engine.ReleaseRuntime[:12]+".exe")
	if err := checkPath(path); err != nil {
		return "", "", err
	}
	args := []string{path, "install", "--mode", "task", "--yes"}
	if p.plan.OpenWeb != nil {
		args = append(args, "--open")
	}
	if p.plan.NoHosts {
		args = append(args, "--no-hosts")
	}
	command := windows.ComposeCommandLine(args)
	if len(command) > 259 || strings.ContainsAny(path, "%\r\n") {
		return "", "", bad("Unsupported WSL installer resume path.")
	}
	return path, command, nil
}

func (p *nativePlatform) resume(arm bool) error {
	if p.plan.Sandbox != "" || p.plan.Gateway != nil {
		return ErrIntegrity
	}
	path, command, err := p.resumeCommand()
	if err != nil {
		return err
	}
	name := "SeenzusGateway-" + engine.ReleaseRuntime[:12]
	key, _, err := registry.CreateKey(registry.CURRENT_USER, resumeKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	old, kind, err := key.GetStringValue(name)
	missing := errors.Is(err, registry.ErrNotExist)
	if !missing && (err != nil || kind != registry.SZ || old != command) {
		return bad("The WSL continuation belongs to another installation.")
	}
	if !arm {
		if missing {
			return nil
		}
		return key.DeleteValue(name)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	body, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	if data, e := os.ReadFile(path); errors.Is(e, os.ErrNotExist) {
		if err = atomicFile(path, body, 0700); err != nil {
			return err
		}
	} else if e != nil || digest(data) != digest(body) {
		return ErrIntegrity
	}
	return key.SetStringValue(name, command)
}

func (p *nativePlatform) ArmResume(ctx context.Context) error {
	if g := p.plan.Gateway; g != nil {
		if g.Resume == nil {
			return ErrIntegrity
		}
		return g.Resume.ArmResume(ctx)
	}
	return p.resume(true)
}

func (p *nativePlatform) DisarmResume(ctx context.Context) error {
	if g := p.plan.Gateway; g != nil {
		if g.Resume == nil {
			return ErrIntegrity
		}
		return g.Resume.DisarmResume(ctx)
	}
	return p.resume(false)
}
