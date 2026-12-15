//go:build !windows

package config

import "os"

func ReadManagedFile(path string) ([]byte, error) { return os.ReadFile(path) }
