//go:build !darwin

package engine

import "os"

// Only used by the cross-platform Lima simulation.
func publishHomeExclusive(stage, home string) error { return os.Rename(stage, home) }
func syncLimaDir(string) error                      { return nil }
