package installer

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Set together with engine.ReleaseRuntime and engine.ReleaseEngine by the
// trusted package builder. Ordinary Docker ZIPs have no runtime payload.
var ReleaseRuntimeSize, ReleaseRuntimeURL string

// LinkedArtifact uses the same immutable release fields in the launcher
// and the installed gateway. Offline builds never acquire a network source.
func LinkedArtifact(offlinePath string) (Artifact, error) {
	return linkedArtifact(offlinePath, false)
}

func linkedArtifact(offlinePath string, cacheOnly bool) (Artifact, error) {
	size, err := strconv.ParseInt(ReleaseRuntimeSize, 10, 64)
	if err != nil || !config.ValidEngineImage(engine.ReleaseEngine) || !strings.HasPrefix(engine.ReleaseEngine, config.EngineRepository+"@sha256:") {
		return Artifact{}, bad("Incomplete native runtime release.")
	}
	a := Artifact{SHA256: engine.ReleaseRuntime, Size: size, OfflinePath: offlinePath, cacheOnly: cacheOnly}
	if ReleaseRuntimeURL != "" {
		a.Sources = strings.Split(ReleaseRuntimeURL, ",")
	}
	return a, a.Validate()
}

func (p *plan) selectPackage() error {
	if p.Distribution != nil || p.Uninstall || p.Scope != "user" || engine.ReleaseRuntime == "" {
		return nil
	}
	state, err := p.checkpoint()
	if err != nil {
		return err
	}
	backend := engine.NativeBackend(runtime.GOOS)
	cfg, e := config.Load(p.data)
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if state.Pending != "" {
		if (state.Phase == "reboot" || state.ResumeArmed) && state.DesktopResume != (p.Gateway != nil && p.Gateway.Resume != nil) {
			return bad("Resume with the original installer entry point.")
		}
		if state.Pending != engine.ReleaseRuntime || state.Backend != backend {
			return bad("Resume the original runtime package.")
		}
	} else if e == nil {
		// An empty backend on an existing root is a durable Docker selection.
		if engine.IsDocker(cfg.Backend) {
			if g := p.Gateway; g != nil && !p.DryRun && (p.ResumeOnly || g.ConfirmDocker == nil || !g.ConfirmDocker()) {
				return ErrDockerDeclined
			}
			return nil
		}
		if cfg.Backend != backend || state.Active != engine.ReleaseRuntime {
			return bad("Retain the original runtime package for this installation.")
		}
	} else {
		for _, path := range []string{p.state, p.stamp(), filepath.Join(p.data, "engine"), filepath.Join(p.data, "private", "daemon.json"), filepath.Join(p.data, "deploy", "compose.base.yml")} {
			if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				return bad("Restore the original gateway configuration before installing.")
			}
		}
	}
	if backend == "" || p.Doctor == nil {
		return bad("Incomplete native runtime release.")
	}
	var offline string
	if p.Gateway != nil {
		offline = p.Gateway.OfflinePath
	}
	// An installed offline gateway has neither the GUI sidecar nor URLs.
	// Never infer a source-free first install from a leftover cache file.
	cacheOnly := p.Gateway == nil && ReleaseRuntimeURL == "" && state.Active == engine.ReleaseRuntime &&
		cfg.Backend == backend && cfg.Generation != ""
	a, err := linkedArtifact(offline, cacheOnly)
	if err != nil {
		return err
	}
	p.Distribution = &Distribution{Backend: backend, Artifact: a, Platform: &nativePlatform{plan: *p}}
	if p.Sandbox != "" {
		// The sandbox marker was checked in prepare. Only a verified cached
		// payload may be used here. Never download or start a real guest.
		p.Distribution.transport = offlineCache{}
	}
	return nil
}

type offlineCache struct{}

func (offlineCache) RoundTrip(*http.Request) (*http.Response, error) { return nil, ErrIntegrity }

type nativePlatform struct {
	plan    plan
	waiting bool
	enabled bool
}

func (p *nativePlatform) Verify(root string, source io.Reader, sum string) error {
	if root != p.plan.data || sum != engine.ReleaseRuntime {
		return engine.ErrRuntimeIntegrity
	}
	return engine.VerifyPayload(root, runtime.GOOS, sum, source)
}

func (p *nativePlatform) Trial(ctx context.Context, root string, source io.Reader, sum string) error {
	if root != p.plan.data || sum != engine.ReleaseRuntime || !validDigest(sum) {
		return ErrIntegrity
	}
	cfg, err := config.Load(root)
	if err != nil {
		return err
	}
	if !engine.IsDocker(cfg.Backend) || cfg.Generation != "" {
		return bad("Refusing an in-place engine migration.")
	}
	if err = publishRuntime(ctx, root, runtime.GOOS, source, sum); err != nil {
		return err
	}
	if p.plan.Sandbox != "" {
		return nil
	}
	return engine.InstallGuest(ctx, engine.New(root, filepath.Join(root, "deploy"), cfg.EnginePort, cfg.BrokerPort))
}

// Only a first deployment can enter Trial. Same-package repairs use the
// common engine snapshot. No existing deployment or user data is removed.
func (p *nativePlatform) Restore(ctx context.Context, root, previous string) error {
	if root != p.plan.data || previous != "" {
		return bad("Unexpected previous runtime.")
	}
	cfg, err := config.Load(root)
	if err != nil {
		return err
	}
	if p.plan.Sandbox != "" || engine.IsDocker(cfg.Backend) {
		return nil
	} // died before publishing the trial
	if cfg.Backend != engine.NativeBackend(runtime.GOOS) {
		return bad("Runtime identity changed.")
	}
	r, err := engine.ResolveRuntime(engine.New(root, filepath.Join(root, "deploy"), cfg.EnginePort, cfg.BrokerPort), cfg.Backend)
	if err != nil {
		return err
	}
	return (engine.RuntimeState{}).RestoreRuntime(ctx, r)
}

// Publish only regular files from the verified release, in a sibling tree.
// The WSL rootfs is kept opaque for wsl --import. No archive paths are
// interpreted by a shell, and no existing version is modified on failure.
func publishRuntime(ctx context.Context, root, platform string, source io.Reader, sum string) error {
	if !validDigest(sum) {
		return ErrIntegrity
	}
	target := engine.RuntimeDir(root, sum)
	if err := checkPath(target); err != nil {
		return err
	}
	parent := filepath.Dir(target)
	if err := config.RestrictDir(parent); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(parent, ".stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	hash := sha256.New()
	stream := io.TeeReader(source, hash)
	if platform == "windows" {
		err = runtimeFile(ctx, temp, "rootfs.tar", stream, false)
	} else {
		err = unpackRuntime(ctx, temp, platform, stream)
	}
	if err != nil {
		return err
	}
	if _, err = io.Copy(io.Discard, stream); err != nil || hex.EncodeToString(hash.Sum(nil)) != sum {
		return ErrIntegrity
	}
	if _, err = os.Lstat(target); err == nil {
		// Replay after a crash only if every payload byte remains identical.
		return filepath.WalkDir(temp, func(path string, d fs.DirEntry, e error) error {
			if e != nil || d.IsDir() {
				return e
			}
			rel, e := filepath.Rel(temp, path)
			if e != nil {
				return e
			}
			dst := filepath.Join(target, rel)
			if checkPath(dst) != nil {
				return ErrIntegrity
			}
			var hashes [2]string
			for i, file := range []string{path, dst} {
				f, e := os.Open(file)
				if e != nil {
					return e
				}
				h := sha256.New()
				_, e = io.Copy(h, f)
				f.Close()
				if e != nil {
					return e
				}
				hashes[i] = hex.EncodeToString(h.Sum(nil))
			}
			if hashes[0] != hashes[1] {
				return ErrIntegrity
			}
			return nil
		})
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(temp, target)
}

func unpackRuntime(ctx context.Context, dir, platform string, src io.Reader) error {
	tr := tar.NewReader(src)
	required := map[string]bool{"bin/podman": true}
	if platform == "darwin" {
		required = map[string]bool{"bin/limactl": true, "base.img": true}
	}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return ErrIntegrity
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg || !fs.ValidPath(h.Name) || !filepath.IsLocal(h.Name) || strings.ContainsAny(h.Name, "\\:\x00\r\n") || h.Size <= 0 || h.Size > 32<<30 ||
			!(strings.HasPrefix(h.Name, "bin/") || strings.HasPrefix(h.Name, "lib/") || strings.HasPrefix(h.Name, "share/") || platform == "darwin" && h.Name == "base.img") {
			return ErrIntegrity
		}
		if err = runtimeFile(ctx, dir, h.Name, tr, h.Mode&0111 != 0 || strings.HasPrefix(h.Name, "bin/")); err != nil {
			return err
		}
		delete(required, h.Name)
	}
	if len(required) != 0 {
		return ErrIntegrity
	}
	return nil
}

func runtimeFile(ctx context.Context, dir, name string, src io.Reader, executable bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	mode := os.FileMode(0600)
	if executable {
		mode = 0700
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, src)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && n == 0 {
		return ErrIntegrity
	}
	return err
}
