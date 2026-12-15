//go:build !windows

package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
)

func isLink(info os.FileInfo) bool      { return info.Mode()&os.ModeSymlink != 0 }
func removeInstalled(path string) error { return os.Remove(path) }
func systemPath() (pathValue, error)    { return pathValue{}, errors.ErrUnsupported }
func setSystemPath(pathValue) error     { return errors.ErrUnsupported }
func ServiceMain() (bool, error)        { return false, nil }
func LaunchDaemon() int                 { return 2 }

func systemPlan(p *plan) error {
	if p.Mode != "" && p.Mode != "auto" {
		return bad("Use --scope user or --scope system on Unix.")
	}
	p.Mode = "systemd"
	if p.Scope == "system" {
		if runtime.GOOS != "linux" {
			return bad("This platform supports user scope only.")
		}
		if !p.DryRun && os.Geteuid() != 0 {
			return bad("System scope requires a root shell.")
		}
		p.binary = "/usr/local/bin/seenzus-gateway"
		p.unit = "/etc/systemd/system/seenzus-gateway.service"
		p.data = "/var/lib/seenzus-gateway"
		if os.Getenv("SEENZUS_GATEWAY_EXTERNAL_ENGINE") != "" {
			return bad("System installation cannot use an external container environment.")
		}
	} else {
		current, err := user.Current()
		if err != nil {
			return err
		}
		home := current.HomeDir
		if !filepath.IsAbs(home) || home == "/" || strings.ContainsAny(home, "\n\r\x00$") {
			return bad("A regular user home directory is required.")
		}
		p.binary = filepath.Join(home, ".local", "bin", "seenzus-gateway")
		switch runtime.GOOS {
		case "linux":
			p.unit = filepath.Join(home, ".config", "systemd", "user", "seenzus-gateway.service")
			p.data = filepath.Join(home, ".config", "seenzus-gateway")
		case "darwin":
			p.Mode = "launchd"
			p.unit = filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist")
			p.data = filepath.Join(home, "Library", "Application Support", "seenzus-gateway")
		default:
			return errors.ErrUnsupported
		}
		configDir, err := os.UserConfigDir()
		if err != nil || filepath.Join(configDir, "seenzus-gateway") != p.data {
			return bad("Use the default user configuration directory for a managed installation.")
		}
	}
	if custom := os.Getenv("SEENZUS_GATEWAY_HOME"); custom != "" && filepath.Clean(custom) != p.data {
		return bad("Use the selected scope's standard SEENZUS_GATEWAY_HOME for a managed installation.")
	}
	return nil
}

func (p plan) systemctl(ctx context.Context, args ...string) error {
	if p.Scope == "user" {
		args = append([]string{"--user"}, args...)
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", args...)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func (p plan) checkUnit(ctx context.Context) (bool, error) {
	args := []string{"show", "--property=FragmentPath,DropInPaths,LoadState", "seenzus-gateway.service"}
	if p.Scope == "user" {
		args = append([]string{"--user"}, args...)
	}
	data, err := exec.CommandContext(ctx, "/usr/bin/systemctl", args...).Output()
	if err != nil {
		return false, fmt.Errorf("checking the active systemd unit: %w", err)
	}
	return p.verifyUnit(string(data))
}
func launchctl(ctx context.Context, action string, service bool, unit string) error {
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	args := []string{action, domain, unit}
	if service {
		args = []string{action, domain + "/" + launchLabel}
	}
	return exec.CommandContext(ctx, "/bin/launchctl", args...).Run()
}

func (p plan) loadedAgent(ctx context.Context) (bool, error) {
	cmd := exec.CommandContext(ctx, "/bin/launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), launchLabel))
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 113 {
			return false, nil
		}
		return false, err
	}
	return true, p.verifyAgent(string(out))
}
func (p plan) activate(ctx context.Context, installed bool) error {
	if p.Mode == "launchd" {
		for _, name := range []string{"gateway.log", "gateway-error.log"} {
			path := filepath.Join(p.data, name)
			if err := checkPath(path); err != nil {
				return err
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			if err = f.Close(); err != nil {
				return err
			}
		}
		if loaded, err := p.loadedAgent(ctx); err != nil {
			return err
		} else if loaded {
			if !installed {
				return errors.New("a different LaunchAgent owns the seenzus-gateway label")
			}
			return launchctl(ctx, "kickstart", true, p.unit)
		}
		return launchctl(ctx, "bootstrap", false, p.unit)
	}
	if err := p.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if exists, err := p.checkUnit(ctx); err != nil {
		return err
	} else if !exists {
		return errors.New("systemd could not load the installed unit")
	}
	if err := p.systemctl(ctx, "enable", "--now", "seenzus-gateway.service"); err != nil {
		if !installed {
			_ = p.deactivate(context.Background())
		}
		return err
	}
	return nil
}

func (p plan) deactivate(ctx context.Context) error {
	if p.Mode == "launchd" {
		if loaded, err := p.loadedAgent(ctx); err != nil || !loaded {
			return err
		}
		return launchctl(ctx, "bootout", false, p.unit)
	}
	if exists, err := p.checkUnit(ctx); err != nil || !exists {
		return err
	}
	return p.systemctl(ctx, "disable", "--now", "seenzus-gateway.service")
}

func LocalUpdate(string, string, map[string]any) (any, bool, error) {
	return nil, false, nil
}
