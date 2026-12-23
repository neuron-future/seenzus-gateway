//go:build !linux

package mountguard

import (
	"os"
	"path/filepath"
)

func Check(string, ...string) error { return nil }

func Remove(base, name string) error {
	return os.RemoveAll(filepath.Join(base, name))
}
