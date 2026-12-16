package webui

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedApplication(t *testing.T) {
	app := New()
	request := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		app.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
		return recorder
	}
	index := request("GET", "/")
	if index.Code != http.StatusOK || !strings.Contains(index.Body.String(), `id="app"`) {
		t.Fatal("missing bundled application")
	}
	for _, path := range []string{"/", "/auth/test-id_01", "/auth/test-id_01?code=fixture&state=fixture"} {
		r := request("GET", path)
		if r.Code != 200 || r.Body.String() != index.Body.String() || r.Header().Get("Cache-Control") != "no-store" || r.Header().Get("Referrer-Policy") != "no-referrer" || r.Header().Get("Content-Security-Policy") != "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'; object-src 'none'" {
			t.Fatal("application shell or headers", path)
		}
		if out := request("HEAD", path); out.Code != 200 || out.Body.Len() != 0 {
			t.Fatal("HEAD", path)
		}
	}
	assets := regexp.MustCompile(`/assets/[A-Za-z0-9_.-]+\.(?:css|js)`).FindAllString(index.Body.String(), -1)
	if len(assets) != 2 {
		t.Fatalf("expected a stylesheet and script, found %d", len(assets))
	}
	for _, path := range assets {
		r := request("GET", path)
		if r.Code != 200 || r.Body.Len() == 0 || !strings.Contains(r.Header().Get("Cache-Control"), "immutable") || r.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatal("embedded asset", path)
		}
		disk, err := os.ReadFile(filepath.Join("..", "..", "web", "dist", path))
		if err != nil || !bytes.Equal(disk, r.Body.Bytes()) {
			t.Fatal("served asset differs from built dashboard", path)
		}
		if strings.HasSuffix(path, ".js") {
			for _, label := range []string{"cleanup_pending", "强制仅解绑本地", "Force local unbind", "binding_changed", "seenzus 绑定已变更", "The seenzus binding has changed"} {
				if !bytes.Contains(disk, []byte(label)) {
					t.Fatal("missing embedded unbind UI", label)
				}
			}
		}
	}
	for _, path := range []string{"/other", "/api/web/token", "/auth/", "/auth/id/extra", "/assets/unknown.js", "/assets/../index.html", "/index.html"} {
		if r := request("GET", path); r.Code != 404 {
			t.Errorf("unexpected shell on %s", path)
		}
	}
	if r := request("POST", "/"); r.Code != 405 {
		t.Fatal("unexpected method allowed")
	}
}
