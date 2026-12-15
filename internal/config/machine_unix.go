//go:build !windows

package config

import "path/filepath"

func MachineGateway(root string) bool { return filepath.Clean(root) == "/var/lib/seenzus-gateway" }
