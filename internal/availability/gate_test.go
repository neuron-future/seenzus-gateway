package availability

import (
	"os"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestTrialGate(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 18123, BrokerPort: 1883}); err != nil {
		t.Fatal(err)
	}
	s, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	const key = "SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL"
	valid := "noncommercial:" + s.InstallID
	for _, legacy := range []bool{false, true} {
		if err := config.Update(root, func(c *config.Settings) { c.OfferDeferred = legacy }); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{"<unset>", "", "wrong", "noncommercial:wrong", valid} {
			t.Setenv(key, v)
			if v == "<unset>" {
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
			for _, d := range []string{XiaomiHome, "xiaomi_miio"} {
				want := d == XiaomiHome && (!trialBuild || !legacy && v == valid)
				if (Check(root, d) == nil) != want || (Search(root, d) == nil) != want || HiddenDomains(root)[d] == want {
					t.Errorf("legacy=%v value=%q domain=%s want=%v", legacy, v, d, want)
				}
			}
		}
	}
	for _, bad := range []string{"bad id", "bad:id", "bad/id", s.InstallID + " ", s.InstallID + "\n", s.InstallID[:len(s.InstallID)-1] + "!"} {
		if err := config.Update(root, func(c *config.Settings) { c.OfferDeferred = false; c.InstallID = bad }); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, "noncommercial:"+bad)
		if (Check(root, XiaomiHome) == nil) == trialBuild {
			t.Errorf("invalid disk ID %q", bad)
		}
	}
}
