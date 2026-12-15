package config

import (
	"path/filepath"
	"testing"
)

func TestLanguagePersistsAndMigrates(t *testing.T) {
	t.Setenv("LC_ALL", "zh_CN.UTF-8")
	t.Setenv("LANG", "en_US")
	root := filepath.Join(t.TempDir(), "seenzus-gateway")
	d, err := Defaults()
	if err != nil {
		t.Fatal(err)
	}
	if err := Init(root, d); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		s, err := Load(root)
		if err != nil || s.Language != want {
			t.Fatalf("language = %q; err=%v", s.Language, err)
		}
	}
	check("zh-Hans")
	t.Setenv("LC_ALL", "en_GB.UTF-8")
	if err := Init(root, d); err != nil {
		t.Fatal(err)
	}
	check("zh-Hans")
	if err := Update(root, func(s *Settings) { s.Language = "" }); err != nil {
		t.Fatal(err)
	}
	if err := Init(root, d); err != nil {
		t.Fatal(err)
	}
	check("en")
	t.Setenv("LC_ALL", "unknown")
	if defaultLanguage() != "en" {
		t.Fatal("unsupported locale did not fall back to English")
	}
}
