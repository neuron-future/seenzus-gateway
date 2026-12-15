//go:build !windows

package engine

import (
	"context"
	"os"
	"os/exec"
)

func secureDocker() bool                 { return false }
func trustedDocker(bool) (string, error) { return "", os.ErrInvalid }
func DockerCommand(ctx context.Context, bin string, args ...string) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = os.Environ()
	return cmd, nil
}
