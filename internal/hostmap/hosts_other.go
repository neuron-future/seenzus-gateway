//go:build !windows

package hostmap

import "context"

func reparse(string) bool                          { return false }
func system(context.Context, bool) (string, error) { return "not applicable", nil }
