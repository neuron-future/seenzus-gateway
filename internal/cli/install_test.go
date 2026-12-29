package cli

import (
	"context"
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
