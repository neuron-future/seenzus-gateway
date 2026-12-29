package installer

import (
	"net/http"
	"runtime"
	"slices"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// scripts/test_platform_runtimes.py repeats this case with real linker flags.
// Only pure selection runs without the sandbox marker. No host hook runs.
func TestR1LinkedPackage(t *testing.T) {
	p := sandbox(t)
	root := p.Sandbox
	p.Sandbox = ""
	p.NoHosts, p.Doctor = true, doctorReady
	if err := p.selectPackage(); err != nil {
		t.Fatal(err)
	}
	if engine.ReleaseRuntime == "" {
		if p.Distribution != nil {
			t.Fatal("plain build selected a native runtime")
		}
		return
	}
	d := p.Distribution
	if d == nil || d.Backend != engine.NativeBackend(runtime.GOOS) || d.Artifact.SHA256 != digest([]byte("fixture")) || d.Artifact.Size != 7 || !slices.Equal(d.Artifact.Sources, []string{"https://example.invalid/runtime.tar", "https://mirror.invalid/runtime.tar"}) {
		t.Fatal("incorrect linked package")
	}
	if _, ok := d.Platform.(*nativePlatform); !ok {
		t.Fatal("missing native adapter")
	}
	p.Sandbox = root
	platform := &fakePlatform{}
	d.Platform, d.Backend = platform, "fixture"
	d.transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != d.Artifact.Sources[0] {
			t.Fatal("unexpected mirror")
		}
		return response("fixture"), nil
	})
	if _, err := Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	state, e := p.checkpoint()
	if e != nil || state.Phase != "ready" || state.Active != engine.ReleaseRuntime || !slices.Equal(platform.events, []string{"trial"}) {
		t.Fatal("selected payload did not commit", e)
	}
}
