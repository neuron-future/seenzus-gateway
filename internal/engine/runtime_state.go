package engine

import (
	"context"
	"errors"
	"slices"
)

// RuntimeState records what was actually running, independently of the host
// registration and the gateway's desired startup policy. An external engine
// never participates in host rollback.
type RuntimeState struct {
	Running  bool
	Services []string `json:",omitempty"`
}

func CaptureRuntime(ctx context.Context, r Runtime) (*RuntimeState, error) {
	if !r.Info().Managed {
		return nil, nil
	}
	if d, ok := r.(dockerRuntime); ok {
		// A fresh root has no compose files yet. Inspect the instance's project
		// labels, rejecting ambiguous or unknown containers before changing it.
		names, err := d.RunningServices(ctx)
		if err != nil {
			return nil, err
		}
		return &RuntimeState{Running: slices.Contains(names, "seenzus-gateway-engine"), Services: names}, nil
	}
	running, err := r.Running(ctx)
	if err != nil {
		return nil, err
	}
	return &RuntimeState{Running: running}, nil
}

// RestoreRuntime is idempotent even if the previous attempt died between
// stopping the trial and restarting the old service set.
func (want RuntimeState) RestoreRuntime(ctx context.Context, r Runtime) error {
	current, err := CaptureRuntime(ctx, r)
	if err != nil {
		return err
	}
	if current == nil {
		return errors.New("runtime no longer managed")
	}
	if d, ok := r.(dockerRuntime); ok {
		if want.Running != slices.Contains(want.Services, "seenzus-gateway-engine") {
			return errors.New("inconsistent engine snapshot")
		}
		for i, name := range want.Services {
			if !knownService(name) || slices.Contains(want.Services[:i], name) {
				return errors.New("invalid engine snapshot")
			}
		}
		var extra, missing []string
		for _, name := range current.Services {
			if !slices.Contains(want.Services, name) {
				extra = append(extra, name)
			}
		}
		for _, name := range want.Services {
			if !slices.Contains(current.Services, name) {
				missing = append(missing, name)
			}
		}
		if len(extra) > 0 {
			// Preserve companions that were already running before the repair.
			if _, err = d.Compose(ctx, companions, append([]string{"stop"}, extra...)...); err != nil {
				return err
			}
		}
		if len(missing) > 0 {
			if err = d.StartOnly(ctx, missing); err != nil {
				return err
			}
		}
	} else if want.Running != current.Running || !want.Running && r.Info().Backend == "wsl2" {
		// WSL may have a retry queued even while Running is false.
		if want.Running {
			err = r.Start(ctx)
		} else {
			err = r.Stop(ctx)
		}
		if err != nil {
			return err
		}
	}
	actual, err := CaptureRuntime(ctx, r)
	if err != nil {
		return err
	}
	if actual == nil || want.Running != actual.Running || !slices.Equal(want.Services, actual.Services) {
		return errors.New("runtime rollback incomplete")
	}
	return nil
}
