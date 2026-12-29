package hostmap

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func reparse(path string) bool {
	value, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return true
	}
	a, err := windows.GetFileAttributes(value)
	return err != nil || a&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func clearName(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	answers, err := net.DefaultResolver.LookupIPAddr(ctx, name+".")
	var dnsErr *net.DNSError
	if err != nil && !(errors.As(err, &dnsErr) && dnsErr.IsNotFound) {
		return false
	}
	for _, a := range answers {
		if conflict(a.IP) {
			return false
		}
	}
	return multicastClear(ctx)
}

// ReplaceFileW preserves the destination's ACL. Never ignore ACL merge failures.
func replaceWindows(tmp, dst string) error {
	target, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	source, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return err
	}
	ok, _, err := windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW").Call(
		uintptr(unsafe.Pointer(target)), uintptr(unsafe.Pointer(source)), 0, 0, 0, 0)
	if ok == 0 {
		return err
	}
	return nil
}
func update(ctx context.Context, remove bool, guard BeforeReplace) (string, error) {
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	return edit(ctx, filepath.Join(sys, "drivers", "etc", "hosts"), remove, clearName, replaceWindows, guard)
}

//go:embed helper.ps1
var helper string

func (l *writeLease) helperCommand(raw, next []byte, remove bool) string {
	return fmt.Sprintf("$lease='%s';", l.id) + fmt.Sprintf("$before='%x';$after='%x';$remove=$%t;\n", sha256.Sum256(raw), sha256.Sum256(next), remove) + helper
}

type shellExecuteInfo struct {
	Size, Mask                        uint32
	Window                            windows.Handle
	Verb, File, Parameters, Directory *uint16
	Show                              int32
	Instance                          windows.Handle
	IDList                            uintptr
	Class                             *uint16
	ClassKey                          windows.Handle
	HotKey                            uint32
	Icon, Process                     windows.Handle
}

func system(ctx context.Context, remove bool, guard BeforeReplace) (string, error) {
	if windows.GetCurrentProcessToken().IsElevated() {
		return update(ctx, remove, guard)
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	path := filepath.Join(sys, "drivers", "etc", "hosts")
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || reparse(path) || !realDirs(filepath.Dir(path)) || fi.Size() > 1<<20 {
		return "", unsafeFile
	}
	raw, err := os.ReadFile(path)
	if err != nil || !validHosts(raw) {
		return "", unsafeFile
	}
	next, status := rewrite(raw, remove)
	if status != "added" && status != "removed" {
		return status, nil
	}
	var check *recheck
	if !remove {
		check, err = newRecheck()
		if err != nil {
			return "skipped: unable to recheck network", nil
		}
		defer check.listener.Close()
	}
	if !remove && !clearName(ctx) {
		return "skipped: name in use or lookup inconclusive", nil
	}
	// Elevate only the system interpreter. Neither the installer nor any
	// user-writable executable, script or data path is run under UAC.
	exe := filepath.Join(sys, "WindowsPowerShell", "v1.0", "powershell.exe")
	if !realDirs(filepath.Dir(exe)) || reparse(exe) {
		return "", unsafeFile
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	dir, _ := windows.UTF16PtrFromString(sys)
	lease, err := newWriteLease()
	if err != nil {
		return "", err
	}
	defer lease.close()
	script := lease.helperCommand(raw, next, remove)
	if check != nil {
		script = check.directive() + script
	}
	args, err := windows.UTF16PtrFromString("-NoLogo -NoProfile -NonInteractive -Command " + syscall.EscapeArg(script))
	if err != nil {
		return "", err
	}
	// SEE_MASK_NOCLOSEPROCESS | SEE_MASK_NOASYNC | SEE_MASK_FLAG_NO_UI.
	info := shellExecuteInfo{Mask: 0x40 | 0x100 | 0x400, Verb: verb, File: file, Parameters: args, Directory: dir}
	info.Size = uint32(unsafe.Sizeof(info))
	if err = guard.check(raw, next, lease.id); err != nil {
		return "", err
	}
	ok, _, err := windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW").Call(uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		if errors.Is(err, windows.ERROR_CANCELLED) && !remove {
			return "skipped: elevation declined", nil
		}
		return "", err
	}
	defer windows.CloseHandle(info.Process)
	if check != nil {
		check.confirm(ctx, interfaces, clearName)
	}
	wait, err := windows.WaitForSingleObject(info.Process, 30000)
	if err != nil || wait != windows.WAIT_OBJECT_0 {
		return "", errors.Join(errors.New("hosts update timed out"), Revoke(lease.id))
	}
	var code uint32
	if err = windows.GetExitCodeProcess(info.Process, &code); err != nil {
		return "", err
	}
	switch code {
	case 0:
		if remove {
			return "removed", nil
		}
		return "added", nil
	case 4:
		if remove {
			return "", unsafeFile
		}
		return "skipped: hosts or network changed, name conflict, or approval expired", nil

	default:
		return "", errors.New("elevated hosts update failed")
	}
}
