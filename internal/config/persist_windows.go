//go:build windows

package config

import (
	"os"

	"golang.org/x/sys/windows"
)

// Windows does not provide Unix directory fsync on a read-only handle.
// Sync the temporary file before closing it (atomicJSONWithSync), then request
// write-through replacement in the same directory. Never delete the old file
// first or retry with a non-atomic copy. No Unix directory guarantee is implied.
func replaceJSON(from, to string) error {
	// Preserve os.Rename's error contract. The flow registry uses the
	// destination and the underlying sharing error to bound its retries.
	if err := moveWriteThrough(from, to); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

func moveWriteThrough(from, to string) error {
	src, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(src, dst, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func syncDirectory(string) error { return nil }
