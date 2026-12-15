package agentcfg

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

var replaceFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")

// ReplaceFileW has no directory-relative variant. Resolve the final path
// from the open directory and pin it without FILE_SHARE_DELETE for the call.
func winNames(dir *os.File, names ...string) ([]*uint16, error) {
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(dir.Fd()), &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || int(n) >= len(buf) {
		return nil, errPath
	}
	parent := windows.UTF16ToString(buf[:n])
	out := make([]*uint16, len(names))
	for i, name := range names {
		if !filepath.IsLocal(name) || name != filepath.Base(name) {
			return nil, errPath
		}
		out[i], err = windows.UTF16PtrFromString(filepath.Join(parent, name))
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func createExclusive(root *os.Root, staged, path string) error {
	if filepath.Dir(staged) != filepath.Dir(path) {
		return errPath
	}
	dir, err := root.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	names, err := winNames(dir, filepath.Base(staged), filepath.Base(path))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(names[0], names[1], windows.MOVEFILE_WRITE_THROUGH)
}

func atomicReplace(root *os.Root, staged, name string) (string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	saved := name + ".seenzus-gateway-recovery-" + rand.Text()
	names, err := winNames(dir, name, staged, saved)
	if err != nil {
		return "", err
	}
	ok, _, err := replaceFile.Call(uintptr(unsafe.Pointer(names[0])), uintptr(unsafe.Pointer(names[1])), uintptr(unsafe.Pointer(names[2])), 0, 0, 0)
	if ok == 0 {
		// ERROR_UNABLE_TO_MOVE_REPLACEMENT_2 can leave only the backup.
		// Restore it without clobbering any newly created client file.
		if _, e := root.Lstat(name); errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, createExclusive(root, saved, name))
		}
		return "", err
	}
	return saved, nil
}
