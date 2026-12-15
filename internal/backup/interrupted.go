package backup

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
)

var unfinishedSnapshot = regexp.MustCompile(`^\.snapshot-[0-9]+$`)

// DiscardUnpublished removes partial files from interrupted creates. The caller
// holds the gateway owner lock, before accepting any new backup requests.
func DiscardUnpublished(root string) error {
	dir := filepath.Join(root, "backups")
	if err := plainDir(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && unfinishedSnapshot.MatchString(entry.Name()) {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
