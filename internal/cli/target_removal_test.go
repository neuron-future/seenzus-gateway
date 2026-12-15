package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestRemovedLegacyTargetCannotSendBearerToSurvivor(t *testing.T) {
	var firstRequests, secondRequests atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { firstRequests.Add(1) }))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondRequests.Add(1)
		if r.Header.Get("Authorization") != "Bearer rebound-fixture" {
			t.Error("unexpected credential reached surviving URL")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer second.Close()
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	defaults, e := config.Defaults()
	if e != nil {
		t.Fatal(e)
	}
	if e = config.Init(root, defaults); e != nil {
		t.Fatal(e)
	}
	entries := config.Targets{Active: "room", Entries: map[string]config.Target{"room": {URL: first.URL}, "ROOM": {URL: second.URL}}}
	raw, _ := json.Marshal(entries)
	if e = os.WriteFile(filepath.Join(root, "targets.json"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	if e = config.WritePrivate(root, "target-ROOM.json", map[string]string{"token": "old-fixture"}); e != nil {
		t.Fatal(e)
	}
	stale := config.Targets{Entries: map[string]config.Target{"ROOM": entries.Entries["ROOM"]}}
	call := func() int {
		v, err := parse([]string{"status", "--target", "ROOM"}, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		_, exit := execute(context.Background(), v, strings.NewReader(""), &stderr, false)
		return exit
	}
	if _, err := remoteEndpoint(root, "ROOM", stale); err == nil {
		t.Fatal("stale CLI view missed a collision")
	}
	if call() != 3 {
		t.Fatal("ambiguous target authorized")
	}
	if e = config.ChangeTarget(root, "remove", "room", "", ""); e != nil {
		t.Fatal(e)
	}
	if _, err := remoteEndpoint(root, "ROOM", stale); err == nil {
		t.Fatal("stale caller resolved a different target identity")
	}
	if call() != 3 || firstRequests.Load() != 0 || secondRequests.Load() != 0 {
		t.Fatal("surviving URL received a request before rebinding")
	}
	if e = config.ChangeTarget(root, "remove", "ROOM", "", ""); e != nil {
		t.Fatal(e)
	}
	if e = config.ChangeTarget(root, "add", "ROOM", second.URL, "rebound-fixture"); e != nil {
		t.Fatal(e)
	}
	if call() != 0 || firstRequests.Load() != 0 || secondRequests.Load() != 1 {
		t.Fatal("explicit URL-specific rebind failed")
	}
}
