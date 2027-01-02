package installer

import (
	"context"
	"errors"
	"os"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

var ErrDockerDeclined = errors.New("existing Docker installation declined")

// StepError retains the underlying fault for programmatic callers. Desktop
// messages must select trusted translations and never render the cause.
type StepError struct {
	Step, Reason string
	Err          error
}

func (e *StepError) Error() string { return e.Step + ": " + e.Reason }
func (e *StepError) Unwrap() error { return e.Err }

func StepFailure(step string, err error) error {
	var prior *StepError
	if err == nil || errors.As(err, &prior) {
		return err
	}
	reason := "failed"
	var fault *config.Fault
	var pull *engine.InstallPullError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timeout"
	case errors.Is(err, os.ErrPermission):
		reason = "permission"
	case errors.Is(err, os.ErrNotExist):
		reason = "missing_file"
	case errors.Is(err, ErrIntegrity), errors.Is(err, engine.ErrRuntimeIntegrity):
		reason = "integrity"
	case errors.As(err, &pull):
		reason = "download"
		if pull.Verification {
			reason = "integrity"
		}
	case errors.As(err, &fault):
		switch fault.Code {
		case "installer_options", "install_busy", "startup_pending", "docker_unavailable",
			"runtime_wsl_policy", "runtime_wsl_probe", "runtime_wsl_mount_cancelled":
			reason = fault.Code
		}
	}
	return &StepError{step, reason, err}
}

func (p plan) failure(step string, err error) error {
	if p.Gateway == nil {
		return err
	}
	return StepFailure(step, err)
}
