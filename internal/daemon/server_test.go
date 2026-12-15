package daemon

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

func TestHTTPAuthorizationAndInput(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 8123, BrokerPort: 1883}); err != nil {
		t.Fatal(err)
	}
	var auth config.Auth
	if err := config.ReadPrivate(root, "daemon.json", &auth); err != nil {
		t.Fatal(err)
	}
	s := Server{root: root}
	for _, tc := range []struct {
		method, path, token, body string
		http                      int
	}{
		{"POST", "/v1/up", "", "{}", 401},
		{"POST", "/v1/up", auth.Read, `{"dry_run":true}`, 403},
		{"POST", "/v1/up", auth.Admin, `{"dry_run":true}`, 200},
		{"GET", "/v1/up", auth.Admin, "", 405},
		{"GET", "/v1/target/list", auth.Admin, "", 404},
		{"GET", "/v1/backup/list", auth.Read, "", 200},
		{"POST", "/v1/backup/restore", auth.Admin, "{}", 400},
		{"POST", "/v1/backup/list", auth.Admin, "{} {}", 400},
		{"POST", "/v1/backup/list", auth.Admin, "null", 400},
		{"POST", "/v1/backup/list?q=1", auth.Admin, "{}", 400},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		s.templates = filepath.Join(root, "deploy")
		s.ServeHTTP(w, r)
		if w.Code != tc.http {
			t.Errorf("%s %s got %d expected %d", tc.method, tc.path, w.Code, tc.http)
		}
		var res control.Envelope
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.OK != (tc.http == 200) {
			t.Fatal("invalid envelope")
		}
		if strings.Contains(w.Body.String(), auth.Admin) || strings.Contains(w.Body.String(), auth.Read) {
			t.Fatal("credential exposed")
		}
	}
}
