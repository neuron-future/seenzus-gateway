package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestWaitLocalDoctor(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/doctor" || r.Header.Get("X-Seenzus-Gateway-Read-Only") != "1" {
			t.Error("unexpected doctor request")
		}
		io.WriteString(w, `{"ok":true,"data":{"engine":{"managed":true},"pool":{"ready":true},"checks":{"control_api":"ready","engine_api":"ready","recovery_mode":false,"safe_mode":false},"runtime_recovery_pending":false}}`)
	}))
	defer server.Close()
	root := t.TempDir()
	if e := config.Init(root, config.Settings{Listen: strings.TrimPrefix(server.URL, "http://"), EnginePort: 2, BrokerPort: 3}); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(root, "targets.json"), []byte(`{"active":"different-gateway"}`), 0600); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, e := waitLocalDoctor(ctx, root); e != nil {
		t.Fatal(e)
	}
	if e := config.Update(root, func(c *config.Settings) { c.Listen = "192.0.2.1:9792" }); e != nil {
		t.Fatal(e)
	}
	if _, e := waitLocalDoctor(ctx, root); e == nil {
		t.Fatal("used nonlocal doctor")
	}
}

func TestR2WildcardLocalProbe(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "fixture")
	for _, listen := range []string{"0.0.0.0:9792", "[::]:9792"} {
		root := t.TempDir()
		if err := config.Init(root, config.Settings{Listen: listen, EnginePort: 2, BrokerPort: 3}); err != nil {
			t.Fatal(err)
		}
		ep, err := resolve(root, "local", true)
		if err != nil || ep.url != "https://127.0.0.1:9792" {
			t.Fatal("wrong local probe address", err)
		}
	}
}
