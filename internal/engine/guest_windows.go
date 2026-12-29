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
		version, _, e := k.GetIntegerValue("Version")
		location, _, pathErr := k.GetStringValue("BasePath")
		k.Close()
		if !safeRuntimePath(filepath.Join(root, "guest"), true) {
			return ErrRuntimeIntegrity
		}
		if e != nil || version != 2 || pathErr != nil || !strings.EqualFold(filepath.Clean(strings.TrimPrefix(location, `\\?\`)), filepath.Join(root, "guest")) {
			return errors.New("unexpected WSL guest version or installation path")
		}
		return nil
	}
	return os.ErrNotExist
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
