package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Opt in separately: this downloads and runs a pinned MIT-licensed component.
// Only open its initial form. Never submit credentials or contact the provider.
func TestCommunityInstallActivation(t *testing.T) {
	if os.Getenv("SEENZUS_GATEWAY_TEST_COMMUNITY") != "1" {
		t.Skip("requires Docker and public GitHub access")
	}
	const domain = "integration_blueprint"
	const commit = "cd399dac2a7e88d899dd62b3f5d8bbf91f1adadd"
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	port := func() int {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	settings := config.Settings{Listen: fmt.Sprintf("127.0.0.1:%d", port()), EnginePort: port(), BrokerPort: port(), Desired: true}
	if err := config.Init(root, settings); err != nil {
		t.Fatal(err)
	}
	s := &Server{root: root, templates: filepath.Join(root, "deploy"), ctx: ctx}
	if err := deploy.Materialize(s.templates); err != nil {
		t.Fatal(err)
	}
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()
		if err := s.stop(cleanup); err != nil {
			t.Error(err)
		}
	}()
	docker, err := engine.DockerPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("isolated project %s engine port %d", s.client.Project(), settings.EnginePort)
	manifest := filepath.Join(root, "engine", "custom_components", domain, "manifest.json")
	if _, err := os.Stat(manifest); !os.IsNotExist(err) {
		t.Fatal("component already present")
	}
	if err := s.start(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		view, ch := s.pool.View()
		if view.Ready {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ch:
		}
	}
	id, err := s.client.Compose(ctx, nil, "ps", "--status", "running", "-q", "seenzus-gateway-engine")
	if err != nil || id == "" {
		t.Fatal("missing isolated engine", err)
	}
	started := func() string {
		b, err := exec.CommandContext(ctx, docker, "inspect", "--format", "{{.State.StartedAt}}", id).Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(bytes.TrimSpace(b))
	}
	before := started()
	t.Log("initial pool ready without component", before)
	s.gate.Lock()
	defer s.gate.Unlock()
	args := map[string]any{"domain": domain, "repository": "https://github.com/custom-components/integration_blueprint", "ref": commit, "dry_run": true}
	preview, err := s.coreCall(ctx, "integration", "install", args)
	if err != nil {
		t.Fatal("preview", err)
	}
	plan := preview.(catalog.Plan)
	if plan.Commit != commit || !plan.DryRun || started() != before {
		t.Fatal("invalid preview or premature restart")
	}
	delete(args, "dry_run")
	args["approved_commit"] = commit
	args["approved_license_sha256"] = plan.LicenseSHA256
	args["approved_archive_sha256"] = plan.ArchiveSHA256
	args["yes"] = true
	if _, err = s.coreCall(ctx, "integration", "install", args); err != nil {
		t.Fatal("activation", err)
	}
	snapshot, _ := s.pool.View()
	result, err := s.coreCall(ctx, "integration", "connect", map[string]any{"domain": domain})
	form, _ := result.(map[string]any)
	var fault *config.Fault
	if !errors.As(err, &fault) || fault.Code != "flow_input_required" || form["type"] != "form" || form["flow_id"] == "" || form["fields"] == nil {
		t.Fatal("expected initial configuration form", err)
	}
	if _, err := os.Stat(manifest); err != nil {
		t.Fatal(err)
	}
	after := started()
	if before != after || !snapshot.Ready {
		t.Fatal("unexpected restart or pool not ready")
	}
	logs, err := exec.CommandContext(ctx, docker, "logs", id).CombinedOutput()
	if err != nil || bytes.Contains(logs, []byte("Cannot find integration")) {
		t.Fatal("engine log check failed", err)
	}
	t.Logf("published %s@%s, same engine %s, pool ready, immediate form step %v, no Cannot find integration", domain, commit, after, form["step_id"])
	if _, err = s.coreCall(ctx, "integration", "install", args); err != nil || started() != after {
		t.Fatal("duplicate install", err)
	}
	t.Log("same commit confirmed without another restart")
}
