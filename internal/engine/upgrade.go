package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var (
	ErrRolledBack     = errors.New("previous engine restored")
	ErrRollbackFailed = errors.New("engine recovery failed")
)

// EngineMonitor belongs to the current daemon generation under its write gate.
type EngineMonitor interface {
	EngineVersion() string
	VerifyRestart(context.Context, string, func() error) error
}

// UpgradeImage is called under the daemon write gate. Only accept a signed
// immutable reference. The old image stays local throughout the transaction.
func (c *Client) UpgradeImage(ctx context.Context, image, version, previous string, monitor EngineMonitor) error {
	if ReleaseEngine != "" || !config.ValidEngineImage(image) || config.ExternalEngine(c.Root) || !strings.HasPrefix(image, config.EngineRepository+"@sha256:") {
		return errors.New("invalid engine update")
	}
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	if monitor.EngineVersion() != previous {
		return errors.New("engine version changed")
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	return switchImage(ctx, c.Root, image, version, previous, c.operations(monitor))
}

type imageOps struct {
	verify    func(context.Context, string, func() error) error
	journal   func(string, string, any) error
	configure func(string, string) error
	running   func(context.Context) (string, error)
	local     func(context.Context, string) (string, error)
	pull      func(context.Context, string) error
	restart   func(context.Context, string) error
}

func inspect(ctx context.Context, args ...string) (string, error) {
	bin, e := DockerPath()
	if e != nil {
		return "", e
	}
	cmd, e := DockerCommand(ctx, bin, args...)
	if e != nil {
		return "", e
	}
	config.HideWindow(cmd)
	raw, e := cmd.Output()
	return strings.TrimSpace(string(raw)), e
}

func (c *Client) operations(monitor EngineMonitor) imageOps {
	return imageOps{verify: monitor.VerifyRestart, journal: config.WritePrivate, configure: setImage,
		running: func(ctx context.Context) (string, error) {
			container, e := inspect(ctx, "ps", "--quiet", "--no-trunc", "--filter", "label=com.docker.compose.project="+c.Project(), "--filter", "label=com.docker.compose.service=seenzus-gateway-engine")
			if e != nil || !imageID.MatchString("sha256:"+container) {
				return "", errors.New("expected one running engine")
			}
			return inspect(ctx, "container", "inspect", "--format", "{{if .State.Running}}{{.Image}}{{end}}", container)
		},
		local: func(ctx context.Context, ref string) (string, error) {
			raw, e := inspect(ctx, "image", "inspect", "--format", "{{.Id}} {{.Os}}/{{.Architecture}}", ref)
			id, platform, _ := strings.Cut(raw, " ")
			if e != nil || platform != "linux/"+runtime.GOARCH || !imageID.MatchString(id) {
				return "", errors.New("local image unavailable or incompatible")
			}
			if imageID.MatchString(ref) {
				if _, err := c.composeInput(ctx, nil, nil, ref); err != nil {
					return "", err
				}
			}
			return id, nil
		},
		pull: pullImage,
		restart: func(ctx context.Context, _ string) error {
			_, err := c.Compose(ctx, nil, "up", "-d", "--no-deps", "--force-recreate", "--pull", "never", "seenzus-gateway-engine")
			return err
		},
	}
}

// Bracket the new subscription and its complete snapshot with independent
// running-image checks. Use this same sequence for trial and recovery.
func (op imageOps) replaceAndVerify(ctx context.Context, id, version string) error {
	if err := op.restart(ctx, version); err != nil {
		return err
	}
	confirm := func() error { return op.verifyRunning(ctx, id) }
	if err := confirm(); err != nil {
		return err
	}
	return op.verify(ctx, version, confirm)
}

func pullImage(ctx context.Context, image string) error {
	bin, e := DockerPath()
	if e != nil {
		return e
	}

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
	return verifyDigest(image, refs)
}

func verifyDigest(image string, refs []string) error {
	for _, ref := range refs {
		if ref == image && config.ValidEngineImage(ref) && strings.HasPrefix(ref, config.EngineRepository+"@sha256:") {
			return nil
		}
	}
	return errors.New("engine digest verification failed")
}

const trialFile = "engine-update.json"

// A single atomic replacement commits both the end of a trial and its
// operator-visible result. Never store credentials or Docker diagnostics.
type Trial struct {
	Result  string
	Version string
	Failed  []string
	Pending *imageChange
}
type imageChange struct {
	Target, TargetID, Previous, PreviousID, PreviousVersion string
}

func ReadTrial(root string) (Trial, error) {
	var t Trial
	err := config.ReadPrivate(root, trialFile, &t)
	if errors.Is(err, os.ErrNotExist) {
		return Trial{}, nil
	}
	if err != nil {
		return Trial{}, err
	}
	switch t.Result {
	case "success", "update_engine", "update_engine_rolled_back":
		if t.Pending == nil {
			return t, nil
		}
	case "trial", "update_engine_rollback_failed":
		if p := t.Pending; p != nil && imageID.MatchString(p.PreviousID) && imageID.MatchString(p.TargetID) && config.ValidEngineImage(p.Target) && strings.HasPrefix(p.Target, config.EngineRepository+"@sha256:") && config.ReleaseVersion(p.PreviousVersion) {
			return t, nil
		}
	}
	return Trial{}, errors.New("invalid engine trial")
}

func (t Trial) Blocked(image string) bool {
	return t.Pending != nil || slices.Contains(t.Failed, image)
}

func RecordPreflightFailure(root, version string) error {
	t, e := ReadTrial(root)
	if e != nil || t.Pending != nil {
		return ErrRollbackFailed
	}
	t.Result, t.Version = "update_engine", version
	return config.WritePrivate(root, trialFile, t)
}

func (op imageOps) verifyRunning(ctx context.Context, want string) error {
	actual, e := op.running(ctx)
	if e != nil || actual != want {
		return errors.New("running engine identity changed")
	}
	return nil
}

func setImage(root, image string) error {
	return config.Update(root, func(s *config.Settings) { s.EngineImage = image })
}

func switchImage(ctx context.Context, root, image, version, previous string, op imageOps) error {
	t, e := ReadTrial(root)
	if e != nil || t.Blocked(image) || !config.ReleaseVersion(previous) || !config.ReleaseVersion(version) {
		return errors.New("engine trial unavailable")
	}
	old, e := config.Load(root)
	if e != nil {
		return e
	}
	id, e := op.running(ctx)
	if e != nil || !imageID.MatchString(id) {
		return errors.New("cannot identify running engine")
	}
	if local, e := op.local(ctx, id); e != nil || local != id {
		return errors.New("original image unavailable")
	}
	if e = op.pull(ctx, image); e != nil {
		return e
	}
	target, e := op.local(ctx, image)
	if e != nil || !imageID.MatchString(target) || target == id {
		return errors.New("invalid target identity")
	}
	if e = op.verifyRunning(ctx, id); e != nil {
		return e
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	t.Version, t.Result = version, "trial"
	t.Pending = &imageChange{image, target, old.EngineImage, id, previous}
	if e = op.journal(root, trialFile, t); e != nil {
		return e
	}
	if e = op.configure(root, image); e == nil {
		e = op.replaceAndVerify(ctx, target, version)
	}
	if e == nil {
		committed := t
		committed.Pending, committed.Result = nil, "success"
		if e = op.journal(root, trialFile, committed); e == nil {
			return nil
		}
	}
	repair, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if reset := restoreTrial(repair, root, t, op); reset != nil {
		return errors.Join(ErrRollbackFailed, e, reset)
	}
	return errors.Join(ErrRolledBack, e)
}

// Keep Pending until the previous image is synchronized and verified. Always
// persist its local ID, even if the previous setting was empty or a mutable tag.
func restoreTrial(ctx context.Context, root string, t Trial, op imageOps) error {
	p := t.Pending
	if !slices.Contains(t.Failed, p.Target) {
		t.Failed = append(t.Failed, p.Target)
	}
	t.Result = "update_engine_rollback_failed"
	// A failed terminal sync may already have replaced the journal. Restore
	// a durable pending record before changing the image back.
	if err := op.journal(root, trialFile, t); err != nil {
		return err
	}
	if e := op.configure(root, p.PreviousID); e != nil {
		return e
	}
	if local, e := op.local(ctx, p.PreviousID); e != nil || local != p.PreviousID {
		return ErrRollbackFailed
	}
	if e := op.replaceAndVerify(ctx, p.PreviousID, p.PreviousVersion); e != nil {
		return e
	}
	t.Result, t.Pending = "update_engine_rolled_back", nil
	return op.journal(root, trialFile, t)
}

func (c *Client) RecoverTrial(ctx context.Context, monitor EngineMonitor) error {
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	t, e := ReadTrial(c.Root)
	if e != nil || t.Pending == nil {
		return e
	}
	if ReleaseEngine != "" || config.ExternalEngine(c.Root) {
		return ErrRollbackFailed
	}
	return restoreTrial(ctx, c.Root, t, c.operations(monitor))
}
