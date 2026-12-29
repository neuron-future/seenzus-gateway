//go:build !windows

package installer

import (
	"context"
	"errors"
	"os"
)

func (*nativePlatform) Preflight(ctx context.Context) (Prerequisite, error) {
	if os.Geteuid() == 0 {
		return Available, bad("Run the personal rootless runtime as a regular user.")
	}
	return Available, ctx.Err()
}
func (*nativePlatform) ArmResume(context.Context) error    { return errors.ErrUnsupported }
func (*nativePlatform) Enable(context.Context) error       { return errors.ErrUnsupported }
func (*nativePlatform) DisarmResume(context.Context) error { return errors.ErrUnsupported }
