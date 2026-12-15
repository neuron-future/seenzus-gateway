package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestUpdateArguments(t *testing.T) {
	for _, tt := range []struct {
		line   string
		writes bool
		args   map[string]any
	}{
		{"gateway status --section update", false, map[string]any{"section": "update"}},
		{"update status --json", false, map[string]any{}},
		{"update check --download", true, map[string]any{"download": true}},
		{"update apply --yes --engine --version 1.2.3", true, map[string]any{"yes": true, "engine": true, "version": "1.2.3"}},
		{"update apply --dry-run", true, map[string]any{"dry_run": true}},
		{"update rollback --yes", true, map[string]any{"yes": true}},
		{"update dismiss 1.2.3", true, map[string]any{"version": "1.2.3"}},
		{"update config --enabled=false --channel beta --auto-download true --auto-apply false --check-interval-minutes 15", true, map[string]any{"enabled": false, "channel": "beta", "auto_download": true, "auto_apply": false, "check_interval_minutes": 15}},
	} {
		v, err := parse(strings.Fields(tt.line), strings.NewReader(""))
		if err != nil || v.cmd.Writes != tt.writes || !reflect.DeepEqual(v.args, tt.args) {
			t.Errorf("%s: %v, %v", tt.line, v, err)
		}
	}
	for _, line := range []string{"update status --yes", "update check --url https://example.invalid", "update check --version 1.2.3", "update dismiss", "update apply --version 1.2.03", "update config", "update config --enabled 1", "update config --channel nightly", "update config --check-interval-minutes 14", "update config --check-interval-minutes 10081", "status --download", "gateway status --engine", "gateway status --section apply"} {
		if _, err := parse(strings.Fields(line), strings.NewReader("")); err == nil {
			t.Errorf("accepted %s", line)
		}
	}
}

func TestUpdateRequiresExplicitConfirmation(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_HOME", t.TempDir())
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	// Even a failed confirmation check must never reach a live gateway.
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args map[string]any
		if r.Method != "POST" || r.URL.Path != "/v1/update/apply" || json.NewDecoder(r.Body).Decode(&args) != nil || args["yes"] != true || args["version"] != "1.2.3" {
			t.Error("unexpected update request")
		}
		_, _ = io.WriteString(w, `{"ok":true,"data":{"state":"applying"}}`)
	}))
	defer gateway.Close()
	t.Setenv("SEENZUS_GATEWAY_LISTEN", gateway.Listener.Addr().String())
	for _, action := range []string{"apply", "rollback"} {
		v, err := parse([]string{"update", action, "--stdin"}, strings.NewReader(`{"yes":true,"dry_run":true}`))
		if err != nil || len(v.args) != 0 {
			t.Fatalf("stdin injected policy: %v %v", v.args, err)
		}
		if res, exit := execute(t.Context(), v, strings.NewReader(""), io.Discard, false); exit != 3 || res.Error == nil || res.Error.Code != "confirmation_required" {
			t.Errorf("%s accepted without --yes: %v", action, res.Error)
		}
	}
	v, err := parse(strings.Fields("update apply --version 1.2.3 --yes --json"), strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if res, exit := execute(t.Context(), v, strings.NewReader(""), io.Discard, false); exit != 0 || !res.OK {
		t.Fatalf("confirmed update not dispatched: %v", res.Error)
	}
}
