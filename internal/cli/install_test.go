package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

func TestLocalManagement(t *testing.T) {
	for _, cmd := range localCommands {
		if _, ok := control.Lookup(cmd.Group, cmd.Action); ok {
			t.Fatal("exposed over gateway", cmd)
		}
	}
	for _, bad := range []string{"install --target cloud", "uninstall --stdin", "agent install", "agent uninstall --client all --read-only", "status --purge-data", "agent install --scope user --client agy", "install --purge-data", "install --sandbox="} {
		if _, err := parse(strings.Fields(bad), nil); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	for _, line := range []string{"uninstall --purge-data", "agent uninstall --client all"} {
		v, err := parse(strings.Fields(line), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, exit := runLocal(context.Background(), v); exit != 3 {
			t.Fatal("missing confirmation", line, exit)
		}
	}
}

func TestLANCAHostOnly(t *testing.T) {
	for _, line := range []string{"lan-ca --target local", "lan-ca --target cloud", "lan-ca extra", "lan-ca --yes"} {
		if _, err := parse(strings.Fields(line), nil); err == nil {
			t.Fatal("accepted", line)
		}
	}
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	v, err := parse([]string{"lan-ca", "--read-only", "--json"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res, n := execute(t.Context(), v, nil, nil, false); n != 4 || res.Data != nil {
		t.Fatal("export without a configured identity")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("export initialized a gateway")
	}
}

func TestOwnerCodeHostOnly(t *testing.T) {
	for _, bad := range []string{"owner-code --json", "owner-code --target local", "owner-code --read-only", "owner-code --yes", "owner-code extra"} {
		if _, err := parse(strings.Fields(bad), nil); err == nil {
			t.Fatal(bad)
		}
	}
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	if e := config.Init(root, config.Settings{Listen: "127.0.0.1:12000", EnginePort: 2, BrokerPort: 3}); e != nil {
		t.Fatal(e)
	}
	v, e := parse([]string{"owner-code"}, nil)
	if e != nil {
		t.Fatal(e)
	}
	if res, n := execute(t.Context(), v, nil, nil, false); n != 3 || res.Data != nil {
		t.Fatal("redirected output allowed")
	}
	if _, pending, _ := config.OwnerState(root); pending {
		t.Fatal("unexpected approval")
	}
	res, n := execute(t.Context(), v, nil, nil, true)
	if n != 0 || len(res.Data.(map[string]string)["owner_setup_code"]) != 26 {
		t.Fatal("missing setup code")
	}
}

func TestOwnerPrepareOffline(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "per-device")
	for _, argv := range [][]string{{"owner-prepare"}, {"owner-prepare", dir, "--json"}, {"owner-prepare", dir, "--target", "local"}} {
		if _, err := parse(argv, nil); err == nil {
			t.Fatal("accepted non-local preparation option")
		}
	}
	v, err := parse([]string{"owner-prepare", dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, n := execute(t.Context(), v, nil, nil, false); n != 3 {
		t.Fatal("redirected preparation")
	}
	res, n := execute(t.Context(), v, nil, nil, true)
	if n != 0 {
		t.Fatal("could not prepare offline installation")
	}
	code := res.Data.(map[string]string)["owner_setup_code"]
	if _, n = execute(t.Context(), v, nil, nil, true); n == 0 {
		t.Fatal("overwrote preparation")
	}
	seed, err := os.ReadFile(filepath.Join(dir, "local-owner.json"))
	if err != nil || len(code) != 26 || strings.Contains(string(seed), code) {
		t.Fatal("invalid preparation")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "local-owner.json"), seed, 0600); err != nil {
		t.Fatal(err)
	}
	defaults := config.Settings{Listen: "127.0.0.1:12000", EnginePort: 2, BrokerPort: 3}
	if err := config.Init(root, defaults); err != nil {
		t.Fatal(err)
	}
	claim := func(c string) error {
		return config.AuthenticateOwner(root, "owner", "fixture local password", c, true)
	}
	if claim("") == nil || claim("wrong") == nil || claim(code) != nil || claim(code) == nil {
		t.Fatal("headless approval must be required and single use")
	}
	if err := config.Init(root, defaults); err != nil || claim(code) == nil || config.AuthenticateOwner(root, "owner", "fixture local password", "", false) != nil {
		t.Fatal("reopened enrollment")
	}
}
