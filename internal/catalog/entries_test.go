package catalog

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

// Exercise the real entry reader with a synthetic pinned package. A registry
// change after the first successful read must stop the next side effect.
func TestLiveEntryGuard(t *testing.T) {
	for _, failure := range []string{"xiaomi_home", "xiaomi_miio", "offline"} {
		for _, phase := range []string{"publish", "activation", "resume", "discovery"} {
			t.Run(failure+"/"+phase, func(t *testing.T) {
				var changed atomic.Bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					up := websocket.Upgrader{}
					ws, err := up.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer ws.Close()
					var m map[string]any
					ws.WriteJSON(map[string]string{"type": "auth_required"})
					ws.ReadJSON(&m)
					ws.WriteJSON(map[string]string{"type": "auth_ok"})
					if ws.ReadJSON(&m) != nil || m["type"] != "config_entries/get" {
						return
					}
					rows := []map[string]string{}
					if changed.Load() {
						if failure == "offline" {
							return
						}
						rows = append(rows, map[string]string{"domain": failure, "entry_id": "other", "state": "loaded"})
					}
					ws.WriteJSON(map[string]any{"type": "result", "id": 1, "success": true, "result": rows})
				}))
				defer srv.Close()
				var c *Catalog
				var dir string
				var p Plan
				if phase == "resume" {
					c, dir, p = verifiedPending(t)
				} else {
					data := fixture(t, "", 0)
					c = pinnedFixture(t, data)
					c.client.Transport = transport(func(*http.Request) (*http.Response, error) { return response(200, data), nil })
					raw, err := c.Do(t.Context(), "install", map[string]any{"domain": "fixture_lamp", "dry_run": true})
					if err != nil {
						t.Fatal(err)
					}
					p = raw.(Plan)
					dir = filepath.Join(c.root, "engine", "custom_components", p.Domain)
				}
				if err := config.WritePrivate(c.root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
					t.Fatal(err)
				}
				ha := engine.New(c.root, "", srv.Listener.Addr().(*net.TCPAddr).Port, 0)
				reads := 0
				c.CheckEntries = func(ctx context.Context) error {
					err := flow.CheckTrialEntries(ctx, ha)
					reads++
					if reads == 1 {
						if err != nil {
							t.Fatal(err)
						}
						if phase == "publish" {
							changed.Store(true)
						}
					}
					return err
				}
				c.BeginActivation = func() (context.Context, func()) {
					if phase == "activation" || phase == "resume" {
						changed.Store(true)
					}
					return t.Context(), func() {}
				}
				c.Activate = func(a Activation) error {
					if phase == "discovery" {
						changed.Store(true)
						if err := a.Verify(a.Context); err != nil {
							return err
						}
					}
					t.Fatal("activation side effect reached")
					return nil
				}
				if _, err := c.Do(t.Context(), "install", confirmPending(p)); err == nil || reads < 2 {
					t.Fatal("missing live check", reads, err)
				}
				if phase == "publish" {
					if _, err := os.Stat(dir); !os.IsNotExist(err) {
						t.Fatal("published", err)
					}
				} else if _, err := os.Stat(filepath.Join(dir, pending)); err != nil {
					t.Fatal("lost pending state", err)
				}
				changed.Store(false)
				c.BeginActivation = nil
				c.Activate = func(a Activation) error { return a.Verify(a.Context) }
				if _, err := c.Do(t.Context(), "install", confirmPending(p)); err != nil {
					t.Fatal("retry", err)
				}
			})
		}
	}
}
