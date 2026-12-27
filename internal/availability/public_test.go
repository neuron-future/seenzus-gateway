//go:build !xiaomi_home_trial

package availability

import (
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestHomeTrialPublicBuild(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 18123, BrokerPort: 1883}); err != nil {
		t.Fatal(err)
	}
	s, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL", "noncommercial:"+s.InstallID)
	for _, domain := range []string{"xiaomi_home", "xiaomi_miio"} {
		if Check(root, domain) == nil || Search(root, domain) == nil {
			t.Fatal("public build opened", domain)
		}
	}
}
