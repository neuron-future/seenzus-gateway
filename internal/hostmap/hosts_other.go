//go:build !windows

package hostmap

import "context"

func reparse(string) bool                                         { return false }
func system(context.Context, bool, BeforeReplace) (string, error) { return "not applicable", nil }

// Non-Windows edits are synchronous and cannot outlive the installer.
func Revoke(string) error { return nil }
