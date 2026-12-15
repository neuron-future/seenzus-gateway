package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
)

// Use an isolated test binary with a disposable public pin. Exercise the
// real daemon Host check and signed trial commit without binding a LAN port.
func TestUpdateTLSHealthCommit(t *testing.T) {
	if os.Getenv("SEENZUS_GATEWAY_TEST_TLS_TRIAL") == "1" {
		runTLSHealthTrial(t)
		return
	}
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "gateway.test.exe")
	flags := fmt.Sprintf("-X github.com/neuron-future/seenzus-gateway/internal/updater.publicKeyHex=%x -X github.com/neuron-future/seenzus-gateway/internal/config.BuildVersion=2.0.0", pub)
	cmd := exec.CommandContext(t.Context(), "go", "test", "-c", "-ldflags", flags, "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile: %v %s", err, out)
	}
	image, e := os.ReadFile(bin)
	if e != nil {
		t.Fatal(e)
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(image))
	for _, host := range []string{"", "localhost"} {
		t.Run("host-"+host, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "data")
			if e := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3, Update: config.DefaultUpdate()}); e != nil {
				t.Fatal(e)
			}
			updates := filepath.Join(root, "updates")
			if e := config.RestrictDir(updates); e != nil {
				t.Fatal(e)
			}
			id, e := config.Random()
			if e != nil {
				t.Fatal(e)
			}
			raw := []byte(fmt.Sprintf(`{"version":"2.0.0","channel":"stable","targets":{"%s-%s":{"size":%d,"url":"https://example.invalid/test","sha256":"%s"}}}`, runtime.GOOS, runtime.GOARCH, len(image), sha))
			for name, value := range map[string]any{
				"state.json":   map[string]any{"state": "applying", "transaction": "pending", "proof": map[string]any{"Raw": raw, "Signature": ed25519.Sign(key, raw)}},
				"pending.json": map[string]any{"id": id, "previous_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("old"))), "sha256": sha, "previous_version": "1.0.0", "version": "2.0.0", "receipt": false},
			} {
				data, e := json.Marshal(value)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(filepath.Join(updates, name), data, 0600); e != nil {
					t.Fatal(e)
				}
			}
			child := exec.CommandContext(t.Context(), bin, "-test.run=^TestUpdateTLSHealthCommit$", "-test.v")
			child.Env = append(os.Environ(), "SEENZUS_GATEWAY_TEST_TLS_TRIAL=1", "SEENZUS_GATEWAY_TEST_HOST="+host, "SEENZUS_GATEWAY_HOME="+root, "SEENZUS_GATEWAY_UPDATE_TRIAL="+id, "SEENZUS_GATEWAY_CONTAINER=", "SEENZUS_GATEWAY_EXTERNAL_ENGINE=")
			if b, e := child.CombinedOutput(); e != nil {
				t.Fatalf("%v %s", e, b)
			}
		})
	}
}

func runTLSHealthTrial(t *testing.T) {
	root, host := os.Getenv("SEENZUS_GATEWAY_HOME"), os.Getenv("SEENZUS_GATEWAY_TEST_HOST")
	if !updater.HasPending(root) {
		t.Fatal("missing test trial")
	}
	s := &Server{root: root}
	server := httptest.NewUnstartedServer(s)
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	s.listen = net.JoinHostPort(host, port)
	if err := config.Update(root, func(c *config.Settings) { c.Listen = s.listen }); err != nil {
		t.Fatal(err)
	}
	s.updates = updater.New(root, func() {})
	s.startupReady.Store(true)
	server.StartTLS()
	defer server.Close()
	cert := filepath.Join(t.TempDir(), "leaf.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", cert)
	for _, h := range []string{"external.invalid", "127.0.0.1", "::1"} {
		if host != "" && h != "external.invalid" {
			continue
		}
		req, err := http.NewRequest("GET", server.URL+"/api/v1/health", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = net.JoinHostPort(h, port)
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if h == "external.invalid" && res.StatusCode != 403 || h != "external.invalid" && res.StatusCode != 200 {
			t.Fatalf("%s returned %d", h, res.StatusCode)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.updates.Run(ctx) }()
	for updater.HasPending(root) && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	b, e := os.ReadFile(filepath.Join(root, "updates", "state.json"))
	var state struct{ Transaction string }
	if e != nil || json.Unmarshal(b, &state) != nil || state.Transaction != "committed" || updater.HasPending(root) {
		t.Fatal("real HTTPS probe did not commit")
	}
}
