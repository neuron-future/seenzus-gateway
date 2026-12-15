package updater

import (
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func link(s os.FileInfo) bool {
	attr, ok := s.Sys().(*syscall.Win32FileAttributeData)
	return !ok || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
func safeDirectory(d *os.Root, _ os.FileInfo, private bool) bool {
	return protected(d, private)
}
func protected(d *os.Root, private bool) bool {
	f, e := d.Open(".")
	if e != nil {
		return false
	}
	defer f.Close()
	return config.UpdateHandleSafe(f, private)
}
func safeFile(f *os.File, _ os.FileInfo) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) == nil && info.NumberOfLinks == 1 && config.UpdateHandleSafe(f, false)
}
func writable(d *os.Root) bool {
	if !protected(d, false) {
		return false
	}
	path, e := windows.UTF16PtrFromString(d.Name())
	if e != nil {
		return false
	}
	h, e := windows.CreateFile(path, 0x0002|0x0040, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if e != nil {
		return false
	}
	windows.CloseHandle(h)
	return true
}
func syncDir(*os.Root) error { return nil }

func serviceIdentity(root, exe string) bool {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	return config.ServiceInstallation(root, exe) || err == nil && user.User.Sid.String() == config.GatewayServiceSID
}

func replaceStopped(d *os.Root, src, dst string) error {
	from, e := windows.UTF16PtrFromString(filepath.Join(d.Name(), src))
	if e != nil {
		return e
	}
	to, e := windows.UTF16PtrFromString(filepath.Join(d.Name(), dst))
	if e != nil {
		return e
	}
	// A recently exited image may still be mapped briefly. Retry only the
	// single-step replacement, checking both names again before each attempt.
	for attempt := 0; ; attempt++ {
		if safeTarget(d, src) != nil || safeTarget(d, dst) != nil {
			return unsafe
		}
		e = windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
		if attempt >= 15 || (e != windows.ERROR_SHARING_VIOLATION && e != windows.ERROR_ACCESS_DENIED && e != windows.ERROR_USER_MAPPED_FILE) {
			return e
		}
		time.Sleep(100 * time.Millisecond)
	}
}
func runningImage(i *install) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	current, err := os.Stat(exe)
	if err != nil {
		return false
	}
	target, err := i.Stat(i.name)
	return err == nil && os.SameFile(current, target)
}
