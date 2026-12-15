//go:build !windows

package config

import "os"

func protect(path string) error { return os.Chmod(path, 0700) }
