//go:build !linux

package backup

import "archive/tar"

type restoreCache struct{}

func (*restoreCache) prepare(*fileAttrs, *tar.Header, []fileAttrs) error { return nil }
func prepareRestoredLock(string) error                                   { return nil }
