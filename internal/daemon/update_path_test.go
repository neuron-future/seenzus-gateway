package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
)

func TestUpdateLinkedAncestor(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			t.Setenv("SEENZUS_GATEWAY_TLS_KEY", "")
			t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
			t.Setenv("SEENZUS_GATEWAY_CONTAINER", "")
			t.Setenv("SEENZUS_GATEWAY_EXTERNAL_ENGINE", "0")
			base := t.TempDir()
			real := filepath.Join(base, "real")
			alias := filepath.Join(base, "alias")
			if err := os.Mkdir(real, 0700); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS == "windows" {
				cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", alias, real)
				config.HideWindow(cmd)
				if err := cmd.Run(); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Symlink(real, alias); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(alias, "gateway")
			t.Setenv("SEENZUS_GATEWAY_HOME", root)
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := l.Addr().String()
			l.Close()
			settings := config.DefaultUpdate()
			settings.Enabled = enabled
			if err = config.Init(root, config.Settings{Listen: addr, EnginePort: 2, BrokerPort: 3, Update: settings}); err != nil {
				t.Fatal(err)
			}
			var auth config.Auth
			if err = config.ReadPrivate(root, "daemon.json", &auth); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Run(ctx, root, false) }()
			client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
			get := func(route string, data any) bool {
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+route, nil)
				if route == "/v1/update/status" {
					req.Header.Set("Authorization", "Bearer "+auth.Read)
				}
				resp, e := client.Do(req)
				if e != nil {
					return false
				}
				defer resp.Body.Close()
				return resp.StatusCode == 200 && json.NewDecoder(resp.Body).Decode(data) == nil
			}
			for {
				var h struct{ Ready bool }
				if get("/api/v1/health", &h) && h.Ready {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("unexpected exit: %v", err)
				case <-ctx.Done():
					t.Fatal("not ready")
				case <-time.After(25 * time.Millisecond):
				}
			}
			var view struct{ Data map[string]any }
			if !get("/v1/update/status", &view) || view.Data["mode"] != "notify_only" || view.Data["enabled"] != enabled || enabled && view.Data["last_error"] != "unsafe_home" {
				t.Fatalf("status: %v", view.Data)
			}
			cancel()
			if err = <-done; err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(filepath.Join(root, "updates")); !os.IsNotExist(err) {
				t.Fatal("wrote via link")
			}
			if err = os.Mkdir(filepath.Join(root, "updates"), 0700); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(root, "updates", "pending.json"), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			if !updater.HasPending(root) || updater.Recover(root) == nil {
				t.Fatal("unsafe journal accepted")
			}
		})
	}
}
