package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

func TestR1InstallEntry(t *testing.T) {
	for _, bad := range []string{"uninstall --open", "agent install --client all --open", "install --sandbox fixture --open"} {
		if _, e := parse(strings.Fields(bad), nil); e == nil {
			t.Fatal(bad)
		}
	}
	for _, ready := range []bool{false, true} {
		v, e := parse(strings.Fields("install --yes --open --no-hosts"), nil)
		if e != nil || !control.Bool(v.args, "open") {
			t.Fatal("desktop option", e)
		}
		root := filepath.Join(t.TempDir(), "seenzus-gateway-m3-entry")
		if os.Mkdir(root, 0700) != nil || os.WriteFile(filepath.Join(root, ".seenzus-gateway-sandbox"), []byte("isolated-seenzus-gateway-install"), 0600) != nil {
			t.Fatal("fixture")
		}
		t.Setenv("SEENZUS_GATEWAY_LISTEN", "127.0.0.1:19200")
		var events []string
		run := func(ctx context.Context, o installer.Options) (any, error) {
			o.Sandbox = root
			return installer.Run(ctx, o)
		}
		doctor := func(_ context.Context, data string) (any, error) {
			events = append(events, "doctor")
			cfg, e := config.Load(data)
			backend := cfg.Backend
			if backend == "" {
				backend = "docker"
			}
			return map[string]any{"install_id": cfg.InstallID, "runtime_backend": backend, "runtime_generation": cfg.Generation, "engine": map[string]any{"managed": true}, "pool": map[string]any{"ready": ready}, "runtime_recovery_pending": false, "checks": map[string]any{"control_api": "ready", "engine_api": "ready", "recovery_mode": false, "safe_mode": false}}, e
		}
		open := func(url string) error { events = append(events, url); return nil }
		_, e = installPackage(t.Context(), installer.Options{Yes: true, NoHosts: true}, control.Bool(v.args, "open"), run, doctor, open)
		want := []string{"doctor"}
		if ready {
			want = append(want, "http://127.0.0.1:19200/")
		}
		if (e == nil) != ready || !slices.Equal(events, want) {
			t.Fatal(events, e)
		}
	}
	res, exit := control.Result(nil, installer.ErrRestartRequired)
	if exit != 4 || res.Error == nil || res.Error.Code != "runtime_restart_required" || !strings.Contains(res.Error.Suggestion, "sign in") {
		t.Fatal("restart guidance")
	}
}
