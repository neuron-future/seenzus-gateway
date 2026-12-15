package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
)

// Launch the real installed entry point, including receipt detection and
// signature verification. Compose only probes/removes an empty test project.
func TestUpdateDeferredDisable(t *testing.T) {
	if os.Getenv("SEENZUS_GATEWAY_TEST_ENGINE") != "1" {
		t.Skip("requires isolated Compose")
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "seenzus-gateway.exe")
	flags := fmt.Sprintf("-X github.com/neuron-future/seenzus-gateway/internal/updater.publicKeyHex=%x -X github.com/neuron-future/seenzus-gateway/internal/config.BuildVersion=2.0.0", pub)
	build := exec.CommandContext(t.Context(), "go", "build", "-ldflags", flags, "-o", bin, "../../cmd/seenzus-gateway")
	if out, e := build.CombinedOutput(); e != nil {
		t.Fatalf("build: %v %s", e, out)
	}
	image, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(image))
	for _, ota := range []bool{false, true} {
		t.Run(fmt.Sprintf("ota-%t", ota), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "home")
			for _, k := range []string{"SEENZUS_GATEWAY_EXTERNAL_ENGINE", "SEENZUS_GATEWAY_CONTAINER", "SEENZUS_GATEWAY_TLS_CERT", "SEENZUS_GATEWAY_TLS_KEY", "SEENZUS_GATEWAY_PUBLIC_URL", "SEENZUS_GATEWAY_UPDATE_TRIAL"} {
				t.Setenv(k, "")
			}
			t.Setenv("SEENZUS_GATEWAY_HOME", root)
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := l.Addr().String()
			l.Close()
			if err = config.Init(root, config.Settings{Listen: addr, EnginePort: 2, BrokerPort: 3, Desired: false, Update: config.DefaultUpdate()}); err != nil {
				t.Fatal(err)
			}
			c := engine.New(root, filepath.Join(root, "deploy"), 2, 3)
			t.Log("isolated project", c.Project())
			if err = c.SaveServices(engine.ServiceStates{"mosquitto": {Enabled: true, DisablePending: true, EntryID: "pending-id"}}); err != nil {
				t.Fatal(err)
			}
			write := func(name string, value any) {
				t.Helper()
				data, e := json.Marshal(value)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(name, data, 0600); e != nil {
					t.Fatal(e)
				}
			}
			storage := filepath.Join(root, "engine", ".storage")
			if err = os.MkdirAll(storage, 0700); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(storage, "core.config_entries"), json.RawMessage(`{"data":{"entries":[{"entry_id":"pending-id","domain":"mqtt","disabled_by":null}]}}`))
			write(bin+".install.json", map[string]any{"Binary": bin, "Data": root, "SHA256": sha})
			updates := filepath.Join(root, "updates")
			if ota {
				if err = config.RestrictDir(updates); err != nil {
					t.Fatal(err)
				}
				id, err := config.Random()
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("SEENZUS_GATEWAY_UPDATE_TRIAL", id)
				raw := []byte(fmt.Sprintf(`{"version":"2.0.0","channel":"stable","targets":{"%s-%s":{"size":%d,"url":"https://example.invalid/test","sha256":"%s"}}}`, runtime.GOOS, runtime.GOARCH, len(image), sha))
				write(filepath.Join(updates, "state.json"), map[string]any{"state": "applying", "transaction": "pending", "proof": map[string]any{"Raw": raw, "Signature": ed25519.Sign(key, raw)}})
				write(filepath.Join(updates, "pending.json"), map[string]any{"id": id, "previous_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("old"))), "sha256": sha, "previous_version": "1.0.0", "version": "2.0.0", "receipt": true})
			}
			var auth config.Auth
			if err = config.ReadPrivate(root, "daemon.json", &auth); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			cmd := exec.CommandContext(ctx, bin, "daemon")
			config.HideWindow(cmd)
			if err = cmd.Start(); err != nil {
				cancel()
				t.Fatal(err)
			}
			exited := make(chan struct{})
			go func() { cmd.Wait(); close(exited) }()
			defer func() { cancel(); <-exited }()
			client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
			for {
				select {
				case <-exited:
					t.Fatal("managed daemon exited during deferred disable")
				case <-ctx.Done():
					t.Fatal("startup or commit timed out")
				case <-time.After(100 * time.Millisecond):
				}
				res, e := client.Get("http://" + addr + "/api/v1/health")
				if e != nil {
					continue
				}
				var h struct {
					Ready   bool
					Version string
				}
				e = json.NewDecoder(res.Body).Decode(&h)
				res.Body.Close()
				if e == nil && res.StatusCode == 200 && h.Ready && h.Version == "2.0.0" && !updater.HasPending(root) {
					break
				}
			}
			req, _ := http.NewRequest("GET", "http://"+addr+"/v1/update/status", nil)
			req.Header.Set("Authorization", "Bearer "+auth.Read)
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			states, err := c.Services()
			if res.StatusCode != 200 || err != nil || !states["mosquitto"].DisablePending {
				t.Fatal("control unavailable or intent lost")
			}
			if ota {
				var s struct{ Transaction string }
				b, e := os.ReadFile(filepath.Join(updates, "state.json"))
				if e != nil || json.Unmarshal(b, &s) != nil || s.Transaction != "committed" {
					t.Fatal("signed trial did not commit")
				}
			}
		})
	}
}
