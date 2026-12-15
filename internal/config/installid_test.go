package config

import (
	"strings"
	"testing"
)

func TestInstallIDStable(t *testing.T) {
	root := t.TempDir()
	defaults := Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3}
	initID := func(root string) string {
		t.Helper()
		if err := Init(root, defaults); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(root)
		if err != nil || !strings.HasPrefix(cfg.InstallID, "seenzus-gateway-") || len(cfg.InstallID) > 64 {
			t.Fatal("invalid install id", err)
		}
		return cfg.InstallID
	}
	id := initID(root)
	if initID(root) != id || initID(t.TempDir()) == id {
		t.Fatal("installation identity not stable or unique")
	}
	if err := Update(root, func(s *Settings) { s.InstallID = "" }); err != nil {
		t.Fatal(err)
	}
	migrated := initID(root)
	if migrated == id || migrated != initID(root) {
		t.Fatal("legacy migration did not persist")
	}
}
