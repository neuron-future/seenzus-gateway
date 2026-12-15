//go:build linux || darwin

package agentcfg

import (
	"os"
	"path/filepath"
)

func createExclusive(root *os.Root, staged, path string) error {
	if filepath.Dir(staged) != filepath.Dir(path) {
		return errPath
	}
	dir, err := root.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return renameExclusive(int(dir.Fd()), filepath.Base(staged), filepath.Base(path))
}

func atomicReplace(root *os.Root, staged, name string) (string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	return staged, exchange(int(dir.Fd()), staged, name)
}
