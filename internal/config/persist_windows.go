//go:build windows

package config

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// A concurrent lan-ca reader can briefly prevent MoveFileEx from replacing
// the record. Retry only that operation with the same synced temporary file.
func replaceLANJSON(from, to string) error {
	for delay := 5 * time.Millisecond; ; delay *= 2 {
		err := replaceJSON(from, to)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}
		if delay > 40*time.Millisecond {
			return ErrLANIdentityBusy
		}
		time.Sleep(delay)
	}
}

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
