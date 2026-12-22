//go:build !windows

package config

import (
	"errors"
	"os"
)

func replaceJSON(from, to string) error { return os.Rename(from, to) }

// File.Sync on the temporary file does not persist the renamed directory entry.
func syncDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
