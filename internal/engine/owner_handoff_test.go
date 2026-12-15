package engine

import (
	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMachineProvision(t *testing.T) {
	root := t.TempDir()
	client := New(root, filepath.Join(root, "deploy"), 18123, 1883)
	if err := deploy.Materialize(client.Deploy); err != nil {
		t.Fatal(err)
	}
	if err := deploy.VerifyMachine(client.Deploy); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"engine_guard.py", "compose.machine.yml"} {
		p := filepath.Join(client.Deploy, name)
		raw, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		if err := os.WriteFile(p, make([]byte, len(raw)), 0600); err != nil {
			t.Fatal(err)
		}
		if deploy.VerifyMachine(client.Deploy) == nil {
			t.Fatal("changed guard accepted")
		}
		if err := os.WriteFile(p, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var owner authState
	if client.importOwner(&owner) == nil {
		t.Fatal("missing owner")
	}
	dir := filepath.Join(root, "engine")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, ".seenzus-gateway-owner")
	b := []byte(`{"username":"seenzus-gateway","password":"` + strings.Repeat("a", 43) + `"}`)
	if err := os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	if err := client.importOwner(&owner); err != nil {
		t.Fatal(err)
	}
	var restored authState
	if err := config.ReadPrivate(root, "engine.json", &restored); err != nil || restored.Password != owner.Password || restored.Username != "seenzus-gateway" {
		t.Fatal("handoff failed")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("handoff remained")
	}
	if err := client.importOwner(&restored); err != nil {
		t.Fatal(err)
	}
}
