package installer

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type verifyFixture struct{ *fakePlatform }

func (v verifyFixture) Verify(root string, r io.Reader, sum string) error {
	return engine.VerifyPayload(root, "linux", sum, r)
}

func TestR1RepairRevalidatesBeforeActivation(t *testing.T) {
	p := sandbox(t)
	p.NoHosts, p.Doctor = true, doctorReady
	f := &fakePlatform{}
	data := runtimeArchive(t, "bin/podman", "lib/helper")
	p.Distribution = distribution(f, string(data))
	p.Distribution.Backend = "fixture"
	p.Distribution.Platform = verifyFixture{f}
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	sum := digest(data)
	if e := publishRuntime(t.Context(), p.data, "linux", strings.NewReader(string(data)), sum); e != nil {
		t.Fatal(e)
	}
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	before, e := config.Load(p.data)
	if e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(engine.RuntimeDir(p.data, sum), "lib", "helper")
	if os.WriteFile(path, []byte("edit"), 0700) != nil {
		t.Fatal("fixture")
	}
	if _, e = Run(t.Context(), p.Options); !errors.Is(e, engine.ErrRuntimeIntegrity) {
		t.Fatal("repair reused corrupt payload", e)
	}
	after, e := config.Load(p.data)
	if e != nil || before.InstallID != after.InstallID || before.Generation != after.Generation || len(f.events) != 1 {
		t.Fatal("repair changed deployment")
	}
}
