package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Set by the hosted builder, independently of flags, environment and mutable settings.
var ReleaseEngine string

type imageProbe func(...string) (string, error)

func verifyPinnedImage(run imageProbe, pin, selected, configured, arch string) error {
	if !config.ValidEngineImage(pin) || !strings.HasPrefix(pin, config.EngineRepository+"@sha256:") || selected != pin ||
		configured != "" && configured != pin {
		return errors.New("engine reference conflict: retain the existing installation and restore its verified configuration or use its matching release")
	}
	existing, err := run("image", "ls", "--quiet", "--no-trunc", config.BuiltinEngine)
	if err != nil {
		return errors.New("cannot check the local engine tag")
	}
	var id string
	for _, ref := range []string{config.BuiltinEngine, pin} {
		if ref == config.BuiltinEngine && strings.TrimSpace(existing) == "" {
			continue
		}
		raw, err := run("image", "inspect", "--format", "{{json .}}", ref)
		if err != nil {
			return fmt.Errorf("cannot verify engine: prefetch docker pull --platform linux/%s %s and retry without changing existing tags", arch, pin)
		}
		var image struct {
			ID               string
			RepoDigests      []string
			Os, Architecture string
		}
		if json.Unmarshal([]byte(raw), &image) != nil || image.ID == "" || image.Os != "linux" || image.Architecture != arch ||
			!slices.Contains(image.RepoDigests, pin) || id != "" && image.ID != id {
			return errors.New("engine digest or platform conflict: keep the existing image and installation, verify the matching ZIP or use a clean Docker environment")
		}
		id = image.ID
	}
	return nil
}

func VerifyReleaseEngine(ctx context.Context, root, selected string, machine bool) error {
	if ReleaseEngine == "" {
		return nil
	}
	settings, err := config.Load(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = deploy.CheckReleaseTemplates(filepath.Join(root, "deploy")); err != nil {
		return err
	}
	docker, err := DockerPath()
	if err != nil {
		return err
	}
	run := func(args ...string) (string, error) {
		cmd, err := DockerCommand(ctx, docker, args...)
		if err != nil {
			return "", err
		}
		config.HideWindow(cmd)
		out, err := cmd.Output()
		return string(out), err
	}
	if err = verifyPinnedImage(run, ReleaseEngine, selected, settings.EngineImage, runtime.GOARCH); err != nil {
		return err
	}
	// Resolve the exact embedded templates without writing to the installation.
	dir, err := os.MkdirTemp("", "gateway-preview-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err = deploy.Materialize(dir); err != nil {
		return err
	}
	base := "compose.base.yml"
	if machine {
		base = "compose.machine.yml"
	}
	args := []string{"compose", "--project-name", "gateway-preview", "-f", filepath.Join(dir, base)}
	env := []string{"SEENZUS_GATEWAY_MANAGED_ENGINE=" + ReleaseEngine, "SEENZUS_GATEWAY_DATA_DIR=" + filepath.ToSlash(root), platformEnv()}
	return verifyResolved(ctx, docker, pinnedArgs(args, dir, machine), env, dir, machine)
}

func platformEnv() string {
	return "SEENZUS_GATEWAY_ENGINE_PLATFORM=linux/" + runtime.GOARCH
}

func pinnedArgs(args []string, dir string, machine bool) []string {
	args = append(args, "-f", filepath.Join(dir, "compose.pinned.yml"))
	if machine {
		args = append(args, "-f", filepath.Join(dir, "compose.pinned-init.yml"))
	}
	return args
}

func verifyResolved(ctx context.Context, docker string, args, env []string, dir string, machine bool) error {
	cmd, err := DockerCommand(ctx, docker, append(slices.Clone(args), "--profile", "*", "config", "--format", "json")...)
	if err != nil {
		return err
	}
	cmd.Env = append(cmd.Env, env...)
	if cmd.Dir == "" {
		cmd.Dir = dir
	}
	config.HideWindow(cmd)
	raw, err := cmd.Output()
	if err != nil {
		return errors.New("cannot verify final Compose engine configuration")
	}
	return checkResolution(raw, ReleaseEngine, runtime.GOARCH, machine)
}

func checkResolution(raw []byte, pin, arch string, machine bool) error {
	var doc struct {
		Services map[string]struct {
			Image, Platform string
			PullPolicy      string `json:"pull_policy"`
			Build           any
		}
	}
	if json.Unmarshal(raw, &doc) != nil {
		return errors.New("invalid Compose result")
	}
	for _, name := range []string{"seenzus-gateway-engine", "seenzus-gateway-init"} {
		if !machine && name == "seenzus-gateway-init" {
			continue
		}
		item := doc.Services[name]
		if item.Image != pin || item.Build != nil || item.Platform != "linux/"+arch || item.PullPolicy != "never" {
			return errors.New("Compose resolved an unverified engine or platform")
		}
	}
	return nil
}
