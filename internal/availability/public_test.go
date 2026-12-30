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
	for _, name := range []string{"米家", "小米", "Mi Home", "mijia", "Xiaomi Home", XiaomiHome} {
		if Search(root, name) != nil {
			t.Fatal("missing public Xiaomi Home search", name)
		}
	}
	if TrialRequested() || Check(root, XiaomiHome) != nil || Check(root, "xiaomi_miio") == nil || Search(root, "Mi IO") == nil {
		t.Fatal("wrong public scope")
	}
	for _, domain := range []string{XiaomiHome, "xiaomi_miio", "xiaomi_ble", "xiaomi"} {
		if !LogoHidden(root, domain) {
			t.Fatal("restricted vendor icon", domain)
		}
	}
}
