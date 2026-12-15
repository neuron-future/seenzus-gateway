package cli

import (
	"context"
	"strings"
	"testing"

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
