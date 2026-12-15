package flow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestClassifyManagedEntriesByPrivateIdentity(t *testing.T) {
	dir := t.TempDir()
	storage := filepath.Join(dir, "engine", ".storage")
	if e := os.MkdirAll(storage, 0700); e != nil {
		t.Fatal(e)
	}
	fields := map[string]any{"broker": "mosquitto", "port": 1883, "username": "fixture", "password": "fixture-pass"}
	entry := func(id string, d map[string]any) map[string]any {
		return map[string]any{"entry_id": id, "domain": "mqtt", "source": "user", "data": d}
	}
	rows := []map[string]any{entry("old", fields), entry("mine", fields), entry("other", map[string]any{"broker": "mosquitto", "port": 1883, "username": "different", "password": "fixture-pass"})}
	b, e := json.Marshal(map[string]any{"data": map[string]any{"entries": rows}})
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(storage, "core.config_entries"), b, 0600); e != nil {
		t.Fatal(e)
	}
	cases := []struct {
		ids                []string
		want               string
		complete, conflict bool
	}{
		{[]string{"mine", "other"}, "mine", true, false},
		{[]string{"other"}, "", true, false},
		{[]string{"committing"}, "", false, false},
		{[]string{"old", "mine"}, "", false, true},
	}
	for _, tt := range cases {
		id, done, err := matchRegistry(dir, "mqtt", fields, tt.ids)
		if id != tt.want || done != tt.complete || (err != nil) != tt.conflict {
			t.Fatalf("wrong disposition for %v", tt.ids)
		}
	}
}
