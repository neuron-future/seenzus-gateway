package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
)

// Start a package with a different embedded sample, without an OTA journal.
// Occupy the control port to fail after template preparation but before
// launching any engine. Only the disposable executable gets a receipt.
func TestPackageStartupRollback034(t *testing.T) {
	if root := os.Getenv("SEENZUS_GATEWAY_TEST_PACKAGE_ROOT"); root != "" {
		cfg, err := config.Load(root)
		if err != nil || updater.HasPending(root) || !fatalStartup(root, cfg, false) || !deploy.PendingFullRefresh(filepath.Join(root, "deploy")) {
			t.Fatal("expected a managed package upgrade without OTA")
		}
		var fault *config.Fault
		if err := Run(t.Context(), root, false); !errors.As(err, &fault) || fault.Code != "listen_failed" {
			t.Fatal("expected first startup to fail at listen", err)
		}
		return
	}
	files, err := deploy.ManagedTemplates()
	if err != nil {
		t.Fatal(err)
	}
	full := bytes.ReplaceAll(files["compose.full.yml"], []byte("\r\n"), []byte("\n"))
	full = regexp.MustCompile(`seenzus-gateway:[0-9.]+`).ReplaceAllLiteral(full, []byte("seenzus-gateway:0.3.4"))
	if fmt.Sprintf("%x", sha256.Sum256(full)) != "e76ce90982b5e2d2091d775710b3636a9a0f8dec2f3229fdf7cdb4fc83b73100" {
		t.Fatal("expected official 0.3.4 bytes")
	}
	files["compose.full.yml"] = full
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "package.test.exe")
	src, err := filepath.Abs("../../deploy/compose.full.yml")
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(tmp, "next.yml")
	overlay := filepath.Join(tmp, "overlay.json")
	spec, _ := json.Marshal(map[string]any{"Replace": map[string]string{src: next}})
	if err := os.WriteFile(next, bytes.Replace(full, []byte("seenzus-gateway:0.3.4"), []byte("seenzus-gateway:next"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlay, spec, 0600); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-overlay", overlay, "-o", bin, ".")
	config.HideWindow(build)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile package: %v %s", err, out)
	}
	for _, mode := range []string{"task", "service"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := config.Init(root, config.Settings{Listen: listener.Addr().String(), EnginePort: 2, BrokerPort: 3, Desired: true}); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "deploy")
			if err := deploy.Materialize(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "compose.full.yml"), full, 0600); err != nil {
				t.Fatal(err)
			}
			receipt, _ := json.Marshal(map[string]string{"Binary": bin, "Data": root, "Mode": mode})
			if err := os.WriteFile(bin+".install.json", receipt, 0600); err != nil {
				t.Fatal(err)
			}
			child := exec.CommandContext(t.Context(), bin, "-test.run=^TestPackageStartupRollback034$")
			child.Env = append(os.Environ(), "SEENZUS_GATEWAY_TEST_PACKAGE_ROOT="+root, "SEENZUS_GATEWAY_HOME="+root)
			config.HideWindow(child)
			if out, err := child.CombinedOutput(); err != nil {
				t.Fatalf("first start: %v %s", err, out)
			}
			for path, original := range files {
				got, err := os.ReadFile(filepath.Join(dir, path))
				if err != nil || !bytes.Equal(got, original) {
					t.Fatalf("failed package changed %s: %v", path, err)
				}
			}
			if err := deploy.CheckReleaseTemplates(dir, mode == "service"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
