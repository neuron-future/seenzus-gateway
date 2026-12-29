//go:build !windows

package engine

import (
	"context"
	"os"
	"os/exec"
	"runtime"
)

func secureDocker() bool                 { return false }
func trustedDocker(bool) (string, error) { return "", os.ErrInvalid }
func DockerCommand(ctx context.Context, bin string, args ...string) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = os.Environ()
	if runtime.GOOS == "darwin" {
		cmd.Env = append(cmd.Env, "PATH="+MacDockerPathEnv())
	}
	return cmd, nil
}
