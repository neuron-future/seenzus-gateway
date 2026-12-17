package engine

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"strings"
	"time"
)

// Resolve a signed, explicitly selected engine tag to the immutable repository
// digest returned by the local Docker daemon. Never persist a floating tag.
func (c *Client) UpgradeImage(ctx context.Context, image string) error {
	if ReleaseEngine != "" && image != ReleaseEngine {
		return errors.New("switch to the matching signed gateway before changing engine")
	}
	if !config.ValidEngineImage(image) || config.ExternalEngine(c.Root) || !strings.HasPrefix(image, config.EngineRepository) {
		return errors.New("invalid engine update")
	}
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	running, e := c.Running(ctx)
	if e != nil || !running {
		return errors.New("managed engine must be running")
	}
	if ReleaseEngine != "" {
		// A hosted engine cannot change independently. Recheck it without
		// pulling or replacing any image, tag or operator configuration.
		return VerifyReleaseEngine(ctx, c.Root, image, config.MachineGateway(c.Root))
	}
	bin, e := DockerPath()
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	pull, e := DockerCommand(ctx, bin, "pull", image)
	if e != nil {
		return e
	}
	config.HideWindow(pull)
	if e = pull.Run(); e != nil {
		return e
	}
	inspect, e := DockerCommand(ctx, bin, "image", "inspect", image, "--format", "{{json .RepoDigests}}")
	if e != nil {
		return e
	}
	config.HideWindow(inspect)
	raw, e := inspect.Output()
	if e != nil {
		return e
	}
	var refs []string
	if json.Unmarshal(raw, &refs) != nil {
		return errors.New("engine image metadata unavailable")
	}
	pinned := ""
	for _, ref := range refs {
		if config.ValidEngineImage(ref) && strings.Contains(ref, "@sha256:") && (!strings.Contains(image, "@") || ref == image) {
			pinned = ref
			break
		}
	}
	if pinned == "" {
		return errors.New("engine digest verification failed")
	}
	old, e := config.Load(c.Root)
	if e != nil {
		return e
	}
	set := func(v string) error { return config.Update(c.Root, func(s *config.Settings) { s.EngineImage = v }) }
	if e = set(pinned); e != nil {
		return e
	}
	restart := func(ctx context.Context) error {
		if _, err := c.Compose(ctx, nil, "up", "-d", "--no-deps", "--pull", "never", "seenzus-gateway-engine"); err != nil {
			return err
		}
		return c.Onboard(ctx)
	}
	if e = restart(ctx); e != nil {
		if reset := set(old.EngineImage); reset != nil {
			return errors.Join(e, reset)
		}
		repair, stop := context.WithTimeout(context.Background(), 2*time.Minute)
		defer stop()
		return errors.Join(e, restart(repair))
	}
	return nil
}
