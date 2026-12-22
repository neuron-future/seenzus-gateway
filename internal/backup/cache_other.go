//go:build !linux

package backup

import (
	"archive/tar"
	"io/fs"
)

type restoreCache struct{}

func snapshotMode(_ string, st fs.FileInfo) int64                                { return int64(st.Mode().Perm()) }
func (*restoreCache) prepare(*fileAttrs, *tar.Header, []fileAttrs) (bool, error) { return false, nil }
func prepareRestoredLock(string) error                                           { return nil }
func validateRestore(string, string) error                                       { return nil }
