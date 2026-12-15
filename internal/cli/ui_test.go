package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDashboardCommandOriginAndBrowserLaunch(t *testing.T) {
	v, err := parse([]string{"ui", "--read-only", "--target", "remote", "--open"}, strings.NewReader(""))
	if err != nil || !v.openUI || !v.readOnly || v.target != "remote" || len(v.args) != 0 {
		t.Fatal("ui options not parsed")
	}
	for _, args := range [][]string{{"status", "--open"}, {"ui", "--stdin"}, {"ui", "--yes"}, {"ui", "--url", "https://other.invalid"}} {
		if _, e := parse(args, strings.NewReader("{}")); e == nil {
			t.Fatal("invalid ui option accepted")
		}
	}
	fake := strings.Repeat("a", 64)
	path := "/#ticket=" + fake
	var foreign atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/ui" || r.Header.Get("X-seenzus-gateway-Read-Only") != "1" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("unexpected issuance request")
		}
		base := "http://" + r.Host
		if foreign.Load() {
			base = "https://example.invalid"
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]string{"url": base + path}})
	}))
	defer srv.Close()
	ep := endpoint{url: srv.URL, token: "fixture"}
	launched := ""
	res, n := dashboardLink(t.Context(), ep, v, func(raw string) error { launched = raw; return nil })
	b, _ := json.Marshal(res)
	if n != 0 || launched != srv.URL+path || strings.Contains(string(b), fake) {
		t.Fatal("browser launch or output redaction failed")
	}
	res, n = dashboardLink(t.Context(), ep, v, func(raw string) error { return errors.New(raw) })
	b, _ = json.Marshal(res)
	if n == 0 || strings.Contains(string(b), fake) {
		t.Fatal("browser error exposed link")
	}
	v.openUI = false
	res, n = dashboardLink(t.Context(), ep, v, nil)
	b, _ = json.Marshal(res)
	if n != 0 || !strings.Contains(string(b), fake) {
		t.Fatal("requested login link missing")
	}
	foreign.Store(true)
	res, n = dashboardLink(t.Context(), ep, v, nil)
	b, _ = json.Marshal(res)
	if n == 0 || strings.Contains(string(b), "example.invalid") || strings.Contains(string(b), fake) {
		t.Fatal("opened foreign target or echoed invalid response")
	}
}
