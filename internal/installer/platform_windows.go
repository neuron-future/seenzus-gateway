//go:build windows

package installer

import (
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func isLink(info os.FileInfo) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// WScript hides the bootstrap process. The actual daemon and its helpers
// must also be created without a console and report failure to Task Scheduler.
func daemonCommand(exe string) *exec.Cmd {
	cmd := exec.Command(exe, "daemon")
	cmd.Dir = filepath.Dir(exe)
	config.HideWindow(cmd)
	return cmd
}

func LaunchDaemon() int {
	exe, err := os.Executable()
	if err != nil {
		return 4
	}
	if strings.EqualFold(filepath.Base(exe), "seenzus-gateway.exe.prev") {
		root, e := config.Home()
		if e != nil {
			return 4
		}
		exe = strings.TrimSuffix(exe, ".prev")
		if updater.Offline(root, exe, false) != nil {
			return 4
		}
	}
	cmd := daemonCommand(exe)
	if err = cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		return 4
	}
	return 0
}

func removeInstalled(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return err
	}
	source, e := os.Executable()
	if e != nil || !strings.EqualFold(path, source) {
		return err
	}
	// The running image cannot be unlinked on NTFS. Give this exact image a
	// unique sibling name, then let a fixed helper retry deletion after exit.
	// Paths are data. Never pass them through shell expansion or user profiles.
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	system, e := windows.GetSystemDirectory()
	if e != nil {
		return e
	}
	id, e := config.Random()
	if e != nil {
		return e
	}
	tmp := filepath.Join(filepath.Dir(path), ".seenzus-gateway-uninstall-"+id)
	if e = os.Rename(path, tmp); e != nil {
		return e
	}
	const cleanup = `$ErrorActionPreference = 'Stop'
$file = $env:SEENZUS_GATEWAY_OLD_IMAGE
if ([IO.Path]::GetFileName($file) -cnotmatch '^\.seenzus-gateway-uninstall-[0-9a-f]{64}$') {exit 1}
for ($i=0; $i -lt 120; ++$i) {
  try {
    if ([IO.File]::GetAttributes($file) -band [IO.FileAttributes]::ReparsePoint) {exit 1}
    $hash = [Security.Cryptography.SHA256]::Create()
    $sum = [BitConverter]::ToString($hash.ComputeHash([IO.File]::ReadAllBytes($file))).Replace('-','')
    $hash.Dispose()
    if ($sum -ne $env:SEENZUS_GATEWAY_OLD_SHA256) {exit 1}
    [IO.File]::Delete($file)
    exit 0
  } catch [IO.IOException] {} catch [UnauthorizedAccessException] {}
  [Threading.Thread]::Sleep(250)
}
exit 1`
	cmd := exec.Command(filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", cleanup)
	cmd.Dir = system
	cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_OLD_IMAGE="+tmp, "SEENZUS_GATEWAY_OLD_SHA256="+digest(b), "PSModuleAnalysisCachePath=NUL")
	config.HideWindow(cmd)
	if e = cmd.Start(); e != nil {
		return errors.Join(e, os.Rename(tmp, path))
	}
	return cmd.Process.Release()
}

func detectMode(uninstall bool) string {
	local, _ := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if _, e := os.Stat(filepath.Join(local, "Programs", "seenzus-gateway", "bin", "seenzus-gateway.exe.install.json")); e == nil {
		return "task"
	}
	if uninstall {
		base, _ := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
		if _, e := os.Stat(filepath.Join(base, "seenzus-gateway", "bin", "seenzus-gateway.exe.install.json")); e == nil {
			return "service"
		}
		return "task"
	}
	for _, dir := range []*windows.KNOWNFOLDERID{windows.FOLDERID_ProgramFiles, windows.FOLDERID_LocalAppData} {
		root, err := windows.KnownFolderPath(dir, 0)
		if err != nil {
			continue
		}
		for _, name := range []string{`Docker\Docker\Docker Desktop.exe`, `Programs\DockerDesktop\Docker Desktop.exe`} {
			if _, err = os.Stat(filepath.Join(root, name)); err == nil {
				return "task"
			}
		}
	}
	if key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\docker`, registry.QUERY_VALUE); err == nil {
		defer key.Close()
		return "service"
	}
	return "task"
}

func systemPlan(p *plan) error {
	if p.Mode == "" || p.Mode == "auto" {
		if p.Scope == "system" {
			p.Mode = "service"
		} else {
			if p.Distribution != nil && !engine.IsDocker(p.Distribution.Backend) {
				p.Mode = "task"
			} else {
				// Native packages honor existing receipts without using an
				// unrelated system Docker installation as a scope hint.
				p.Mode = detectMode(p.Uninstall || engine.ReleaseRuntime != "")
			}
		}
	}
	switch p.Mode {
	case "service":
		p.Scope = "system"
		if !windows.GetCurrentProcessToken().IsElevated() && !p.DryRun {
			return bad("System service management requires an elevated shell.")
		}
		if !p.DryRun {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			if err = engine.CheckAdminExecutable(exe); err != nil {
				return err
			}
		}
		root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
		if err != nil {
			return err
		}
		p.binary = filepath.Join(root, "seenzus-gateway", "bin", "seenzus-gateway.exe")
		p.data = filepath.Join(root, "seenzus-gateway", "data")
	case "task":
		if windows.GetCurrentProcessToken().IsElevated() && !p.DryRun {
			return bad("Manage personal logon tasks from a non-elevated shell.")
		}
		if p.Scope != "user" {
			return bad("The logon task requires user scope.")
		}
		local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
		if err != nil {
			return err
		}
		roaming, err := windows.KnownFolderPath(windows.FOLDERID_RoamingAppData, 0)
		if err != nil {
			return err
		}
		uid, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			return err
		}
		p.sid = uid.User.Sid.String()
		system, err := windows.GetSystemDirectory()
		if err != nil {
			return err
		}
		p.wscript = filepath.Join(system, "wscript.exe")
		base := filepath.Join(local, "Programs", "seenzus-gateway")
		p.binary = filepath.Join(base, "bin", "seenzus-gateway.exe")
		p.launcher = filepath.Join(base, "bin", "launch.vbs")
		p.unit = filepath.Join(base, "task.xml")
		p.data = filepath.Join(roaming, "seenzus-gateway")
		if strings.ContainsAny(base, "%;\r\n\"") || strings.HasPrefix(base, `\\`) {
			return bad("The local installation path is unsuitable for Task Scheduler.")
		}
	default:
		return bad("Choose --mode task or --mode service.")
	}
	if value := os.Getenv("SEENZUS_GATEWAY_HOME"); value != "" && !strings.EqualFold(filepath.Clean(value), p.data) {
		return bad("Use this installation's standard SEENZUS_GATEWAY_HOME.")
	}
	return nil
}

func systemPath() (pathValue, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE)
	if err != nil {
		return pathValue{}, err
	}
	defer key.Close()
	value, kind, err := key.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return pathValue{missing: true, kind: registry.EXPAND_SZ}, nil
	}
	if err != nil || kind != registry.SZ && kind != registry.EXPAND_SZ {
		return pathValue{}, errors.New("unsupported user Path value")
	}
	return pathValue{text: value, kind: kind}, nil
}
func setSystemPath(v pathValue) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	if v.missing {
		err = key.DeleteValue("Path")
	} else if v.kind == registry.SZ {
		err = key.SetStringValue("Path", v.text)
	} else {
		err = key.SetExpandStringValue("Path", v.text)
	}
	if err != nil {
		return err
	}
	message, _ := windows.UTF16PtrFromString("Environment")
	// Notify Explorer to supply the updated environment to new terminals.
	windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW").Call(0xffff, 0x1a, 0, uintptr(unsafe.Pointer(message)), 2, 1000, 0)
	return nil
}

func (p plan) taskCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, filepath.Join(filepath.Dir(p.wscript), "schtasks.exe"), args...)
	config.HideWindow(cmd)
	return cmd
}

var errTaskMissing = errors.New("the seenzus-gateway logon task is absent")

func (p plan) checkTask(ctx context.Context) error {
	data, err := p.taskCommand(ctx, "/Query", "/TN", p.taskName(), "/XML").Output()
	if err != nil {
		// schtasks reports the same exit code for missing and inaccessible
		// tasks, with localized stderr. Confirm only ERROR_FILE_NOT_FOUND.
		const lookup = `$ErrorActionPreference = 'Stop'
$scheduler = New-Object -ComObject Schedule.Service
$scheduler.Connect()
$folder = $scheduler.GetFolder('\')
try { $null = $folder.GetTask($env:SEENZUS_GATEWAY_TASK_NAME) }
catch {
  $errorObject = $_.Exception.GetBaseException()
  if ($errorObject.HResult -eq -2147024894) { exit 42 }
}
exit 1`
		probe := exec.CommandContext(ctx, filepath.Join(filepath.Dir(p.wscript), "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NoLogo", "-NonInteractive", "-Command", lookup)
		probe.Env = append(os.Environ(), "SEENZUS_GATEWAY_TASK_NAME="+strings.TrimPrefix(p.taskName(), `\`), "PSModuleAnalysisCachePath=NUL")
		config.HideWindow(probe)
		var exit *exec.ExitError
		if err := probe.Run(); errors.As(err, &exit) && exit.ExitCode() == 42 {
			return errTaskMissing
		}
		return errors.New("cannot verify the registered seenzus-gateway logon task")
	}
	return p.verifyTask(data)
}

func (p plan) verifyTask(data []byte) error {
	if len(data) >= 2 && (data[1] == 0 || data[0] == 0xff && data[1] == 0xfe) {
		chars := make([]uint16, len(data)/2)
		for i := range chars {
			chars[i] = binary.LittleEndian.Uint16(data[2*i:])
		}
		data = []byte(string(utf16.Decode(chars)))
	}
	var def struct {
		Principal struct {
			User      string `xml:"UserId"`
			LogonType string
			RunLevel  string
		} `xml:"Principals>Principal"`
		Actions []struct {
			Command   string
			Arguments string
		} `xml:"Actions>Exec"`
	}
	start := strings.Index(string(data), "<Task ")
	if start < 0 || xml.Unmarshal(data[start:], &def) != nil || len(def.Actions) != 1 || !strings.EqualFold(def.Actions[0].Command, p.wscript) || def.Actions[0].Arguments != p.taskArguments() {
		return errors.New("the registered logon task differs from this installation")
	}
	if def.Principal.LogonType != "InteractiveToken" || (def.Principal.RunLevel != "" && def.Principal.RunLevel != "LeastPrivilege") {
		return errors.New("the registered task security context changed")
	}
	if def.Principal.User != p.sid {
		sid, _, _, err := windows.LookupSID("", def.Principal.User)
		if err != nil || sid.String() != p.sid {
			return errors.New("the registered task belongs to another account")
		}
	}
	return nil
}

func (p plan) activate(ctx context.Context, installed bool) error {
	if p.Mode == "service" {
		return p.startService(installed)
	}
	if _, err := os.Stat(p.wscript); err != nil {
		return errors.New("Windows Script Host is required to launch the logon task")
	}
	if installed {
		if err := p.checkTask(ctx); errors.Is(err, errTaskMissing) {
			installed = false
		} else if err != nil {
			return err
		}
	}
	if !installed {
		// No /F: never replace an existing task with the same name.
		if err := p.taskCommand(ctx, "/Create", "/TN", p.taskName(), "/XML", p.unit).Run(); err != nil {
			return fmt.Errorf("registering the seenzus-gateway logon task: %w", err)
		}
	}
	if err := p.taskCommand(ctx, "/Run", "/TN", p.taskName()).Run(); err != nil {
		if !installed {
			_ = p.deactivate(context.Background())
		}
		return fmt.Errorf("starting the seenzus-gateway logon task: %w", err)
	}
	return nil
}

func (p plan) deactivate(ctx context.Context) error {
	if p.Mode == "service" {
		return p.removeService(ctx)
	}
	if err := p.checkTask(ctx); errors.Is(err, errTaskMissing) {
		return nil
	} else if err != nil {
		return err
	}
	timeout, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	return p.taskCommand(timeout, "/Delete", "/TN", p.taskName(), "/F").Run()
}
