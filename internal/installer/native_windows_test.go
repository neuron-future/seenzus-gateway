package installer

import (
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestNativeWSLResume(t *testing.T) {
	saved := engine.ReleaseRuntime
	defer func() { engine.ReleaseRuntime = saved }()
	engine.ReleaseRuntime = digest([]byte("test"))
	platform := &nativePlatform{plan: sandbox(t), waiting: true}
	platform.plan.NoHosts = true
	path, cmd, err := platform.resumeCommand()
	if err != nil || !strings.HasPrefix(path, platform.plan.runtimeDir()) || !strings.HasSuffix(cmd, " install --mode task --yes --no-hosts") || strings.Contains(cmd, "--scope system") {
		t.Fatal("resume command", err)
	}
	if phase, e := platform.Preflight(t.Context()); e != nil || phase != WaitingForRestart {
		t.Fatal("restart lost", e)
	}
	platform.plan.Scope = "system"
	if _, _, e := platform.resumeCommand(); e == nil {
		t.Fatal("system continuation accepted")
	}
}
