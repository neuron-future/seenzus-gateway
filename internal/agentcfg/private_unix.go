//go:build !windows

package agentcfg

import (
	"os"
	"path/filepath"
	"syscall"
)

func userPaths() (string, []string, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || filepath.Dir(home) == home {
		return "", nil, errPath
	}
	return home, []string{filepath.Join(home, ".local", "bin", "seenzus-gateway"), "/usr/local/bin/seenzus-gateway"}, nil
}

func multipleLinks(f *os.File) bool {
	var info syscall.Stat_t
	return syscall.Fstat(int(f.Fd()), &info) != nil || info.Nlink != 1
}

func protect(f *os.File) error     { return f.Chmod(0600) }
func linked(info os.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }
