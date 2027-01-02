package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func runtimeLink(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
func validPayloadMode(os.FileInfo, bool) bool { return true }
func runtimeCache() (string, error) {
	base, e := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	return filepath.Join(base, "Programs", "seenzus-gateway", "bin", "seenzus-gateway.exe.install.json.runtime"), e
}

func ownedLimaFile(os.FileInfo) bool { return true }
func ownedLimaDir(os.FileInfo) bool  { return true }
func bridgeAuthorized() bool         { return false }
func WSLPath() (string, error) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "wsl.exe"), nil
}

func checkWSL(name, root string) error {
	return withWSLRegistration(name, root, nil)
}

func withWSLRegistration(name, root string, probe func(registry.Key) error) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Lxss`, registry.ENUMERATE_SUB_KEYS)
	if errors.Is(err, registry.ErrNotExist) {
		return os.ErrNotExist
	}
	if err != nil {
		return err
	}
	defer key.Close()
	names, err := key.ReadSubKeyNames(-1)
	if err != nil {
		return err
	}
	for _, id := range names {
		k, e := registry.OpenKey(key, id, registry.QUERY_VALUE)
		if e != nil {
			return e
		}
		distro, _, e := k.GetStringValue("DistributionName")
		if e != nil || !strings.EqualFold(distro, name) {
			k.Close()
			continue
		}
		defer k.Close()
		version, _, e := k.GetIntegerValue("Version")
		location, _, pathErr := k.GetStringValue("BasePath")
		if !safeRuntimePath(filepath.Join(root, "guest"), true) {
			return ErrRuntimeIntegrity
		}
		if e != nil || version != 2 || pathErr != nil || !strings.EqualFold(filepath.Clean(strings.TrimPrefix(location, `\\?\`)), filepath.Join(root, "guest")) {
			return errors.New("unexpected WSL guest version or installation path")
		}
		if probe != nil {
			observable, err := registry.OpenKey(k, "", registry.QUERY_VALUE|registry.NOTIFY)
			if err != nil {
				return errWSLProbe
			}
			defer observable.Close()
			return probe(observable)
		}
		return nil
	}
	return os.ErrNotExist
}

// WSL 2.7.11 s_GetCreateProcessContext reads this registration for each
// launch. ApplyGlobalFlagsOverride masks its Flags with DistributionFlags.
// Watch the inputs across --exec, including a change followed by a restore.
func guardWSLProbe(name, root string, probe func(uint64, uint64) error) error {
	return withWSLRegistration(name, root, func(distro registry.Key) error {
		services, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services`, registry.NOTIFY|registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			return errWSLProbe
		}
		defer services.Close()
		return observeWSLFlags(distro, services, probe)
	})
}

type wslFlagWatches []windows.Handle

func (w *wslFlagWatches) watch(key registry.Key, filter uint32) error {
	// A new registration can reset its event. Never reuse an earlier
	// one-shot watch's event, even when that watch has already fired.
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	*w = append(*w, event) // owned by close even if registration fails
	return windows.RegNotifyChangeKeyValue(windows.Handle(key), false, filter|windows.REG_NOTIFY_THREAD_AGNOSTIC, event, true)
}

func (w *wslFlagWatches) close() {
	for _, event := range *w {
		windows.CloseHandle(event)
	}
}

func (w wslFlagWatches) check() error {
	state, err := windows.WaitForMultipleObjects(w, false, 0)
	if err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		return errWSLFlagsChanged
	}
	return nil
}

func observeWSLFlags(distro, services registry.Key, probe func(uint64, uint64) error) error {
	var watches wslFlagWatches
	defer watches.close()
	// LxssManager can be absent. Observe creation before relying on the
	// upstream default of all flags allowed when the override is missing.
	if watches.watch(distro, windows.REG_NOTIFY_CHANGE_LAST_SET) != nil || watches.watch(services, windows.REG_NOTIFY_CHANGE_NAME) != nil {
		return errWSLProbe
	}
	manager, err := registry.OpenKey(services, "LxssManager", registry.QUERY_VALUE|registry.NOTIFY)
	if err == nil {
		defer manager.Close()
		if watches.watch(manager, windows.REG_NOTIFY_CHANGE_LAST_SET) != nil {
			return errWSLProbe
		}
	} else if !errors.Is(err, registry.ErrNotExist) {
		return errWSLProbe
	}
	user, typ, err := distro.GetIntegerValue("Flags")
	if err != nil || typ != registry.DWORD {
		return errWSLProbe
	}
	machine := uint64(0xffffffff)
	if manager != 0 {
		flags, typ, err := manager.GetIntegerValue("DistributionFlags")
		if err == nil && typ == registry.DWORD {
			machine = flags
		} else if !errors.Is(err, registry.ErrNotExist) {
			return errWSLProbe
		}
	}
	if err := probe(user, machine); err != nil {
		return err
	}
	return watches.check()
}

func installWSL(ctx context.Context, name, root string) error {
	if e := verifyRootFS(root); e != nil {
		return e
	}
	if err := checkWSL(name, root); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	bin, err := WSLPath()
	if err != nil {
		return err
	}
	if _, e := os.Lstat(filepath.Join(root, "guest")); !errors.Is(e, os.ErrNotExist) {
		return ErrRuntimeIntegrity
	}
	if _, err = runLocal(ctx, bin, "--import", name, filepath.Join(root, "guest"), filepath.Join(root, "rootfs.tar"), "--version", "2"); err != nil {
		return err
	}
	return checkWSL(name, root)
}
