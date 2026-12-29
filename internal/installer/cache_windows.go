package installer

import (
	"errors"
	"io"
	"os"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/windows"
)

const cacheFlags = 0

func safeCacheHandle(f *os.File, dir bool) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) == nil &&
		(dir || info.NumberOfLinks == 1) && config.UpdateHandleSafe(f, false)
}

// Reopen the verified object, never a second lookup of its path. Windows
// allows FILE_WRITE_ATTRIBUTES on a read-only file but not FILE_WRITE_DATA.
func writableCache(f *os.File) error {
	h, _, err := windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile").Call(f.Fd(),
		windows.FILE_WRITE_ATTRIBUTES|windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, 0)
	if h == uintptr(windows.InvalidHandle) {
		return err
	}
	attr := os.NewFile(h, f.Name())
	defer attr.Close()
	if !safeCacheHandle(attr, false) {
		return ErrIntegrity
	}
	return attr.Chmod(0600)
}

func discardTemp(root *os.Root, name string) {
	f, err := cacheEntry(root, name)
	if err != nil {
		return
	}
	err = writableCache(f)
	f.Close()
	if err == nil {
		_ = root.Remove(name)
	}
}

func (a Artifact) replaceCache(root *os.Root, name string) error {
	old, err := cacheEntry(root, a.SHA256)
	if errors.Is(err, os.ErrNotExist) {
		return root.Rename(name, a.SHA256)
	}
	if err != nil {
		return err
	}
	defer old.Close()
	st, err := old.Stat()
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0200 == 0 {
		if a.copyVerified(io.Discard, old) == nil {
			return nil
		}
		if err = writableCache(old); err != nil {
			return err
		}
	}
	current, err := root.Lstat(a.SHA256)
	if err != nil || isLink(current) || !os.SameFile(current, st) {
		return ErrIntegrity
	}
	old.Close()
	return root.Rename(name, a.SHA256)
}
