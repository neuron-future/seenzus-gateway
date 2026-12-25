package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Keep the existing unit and receipt usable. Administrator policies are
// outside the managed resources even when reinstalling or uninstalling.
func TestManagedTrustLifecycle(t *testing.T) {
	root := t.TempDir()
	p := plan{Options: Options{Sandbox: root, Mode: "systemd", Scope: "system", Yes: true},
		binary: filepath.Join(root, "usr/local/bin/seenzus-gateway"), data: filepath.Join(root, "var/lib/seenzus-gateway"),
		unit: filepath.Join(root, "etc/systemd/system/seenzus-gateway.service")}
	p.state = p.binary + ".install.json"
	report := map[string]any{}
	if err := p.install(t.Context(), receipt{}, false, report); err != nil {
		t.Fatal(err)
	}
	old, installed, err := p.load()
	if err != nil || !installed {
		t.Fatal("missing receipt", err)
	}
	unit := readFixture(t, p.unit)
	if strings.Contains(unit, "TRUSTED_CUSTOM_ENVIRONMENTS") || strings.Contains(unit, "EnvironmentFile=") {
		t.Fatal("trust must not change the managed unit")
	}
	path := filepath.Join(root, "etc/seenzus-gateway-trusted-environments.conf")
	writeFixture(t, path, "lab\n")
	if err := p.install(t.Context(), old, true, report); err != nil {
		t.Fatal(err)
	}
	r, installed, err := p.load()
	if err != nil || !installed || r.UnitSHA256 != old.UnitSHA256 || readFixture(t, p.unit) != unit {
		t.Fatal("unit identity changed", err)
	}
	properties := "LoadState=loaded\nFragmentPath=" + p.unit + "\nDropInPaths="
	if ok, err := p.verifyUnit(properties); !ok || err != nil {
		t.Fatal("managed unit rejected", err)
	}
	if _, err := p.verifyUnit(properties + p.unit + ".d/trust.conf"); err == nil {
		t.Fatal("trust drop-in accepted")
	}
	if err := p.uninstall(t.Context(), r, installed, report); err != nil {
		t.Fatal(err)
	}
	absent(t, p.binary)
	absent(t, p.unit)
	absent(t, p.state)
	if readFixture(t, path) != "lab\n" {
		t.Fatal("administrator policy modified")
	}
}

func TestSystemUnitCheckBeforeDown(t *testing.T) {
	// With no data, down used to return success without checking the unit.
	// A cancelled context prevents launching the host's systemctl.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := plan{Options: Options{Mode: "systemd", Scope: "system"}, data: t.TempDir()}
	if err := p.down(ctx); !errors.Is(err, context.Canceled) && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected early systemctl failure, got %v", err)
	}
}
