package daemon

import (
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type fixtureRuntime struct{ engine.Runtime }

func (fixtureRuntime) Info() engine.RuntimeInfo {
	return engine.RuntimeInfo{Backend: "fixture", ContractVersion: 1, Managed: true}
}
func init() {
	engine.RegisterRuntime("fixture", func(c *engine.Client) engine.Runtime { return fixtureRuntime{engine.Docker(c)} })
}

func TestR2RuntimeSelectionAndBoot(t *testing.T) {
	s, _ := entryFixture(t)
	if e := config.Update(s.root, func(cfg *config.Settings) { cfg.Backend = "fixture"; cfg.Generation = "old" }); e != nil {
		t.Fatal(e)
	}
	if e := s.reset(); e != nil {
		t.Fatal(e)
	}
	if e := config.Update(s.root, func(cfg *config.Settings) { cfg.Backend = "docker"; cfg.Generation = "new" }); e != nil {
		t.Fatal(e)
	}
	if e := s.reset(); e != nil {
		t.Fatal(e)
	}
	defer s.sessions.Close()
	if s.runtime.Info().Backend != "fixture" || s.runtime.Launch().DataDir != s.root {
		t.Fatal("wrong runtime")
	}
	cmd, _ := control.Lookup("", "doctor")
	result, e := s.dispatch(t.Context(), cmd, nil)
	if e != nil {
		t.Fatal(e)
	}
	data := result.(map[string]any)
	if data["runtime_generation"] != "old" || data["runtime_backend"] != "fixture" || data["install_id"] != s.bootIdentity || s.bootIdentity == "" {
		t.Fatal("doctor adopted a different boot")
	}
}
