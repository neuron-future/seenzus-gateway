package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/windows"
)

func TestServiceNotifyOnly(t *testing.T) {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !serviceIdentity("", filepath.Join(base, "seenzus-gateway", "bin", "seenzus-gateway.exe")) || !serviceIdentity(filepath.Join(base, "seenzus-gateway", "data"), "") {
		t.Fatal("service paths not recognized")
	}
	m, key := fixture(t)
	installed := m.runningSHA
	m.service = true
	m.init()
	m.quit = func() { t.Fatal("restarted service") }
	payload := header("windows", "amd64")
	var p proof
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest":
			w.Write(p.Raw)
		case "/manifest.sig":
			w.Write(p.Signature)
		case "/payload":
			t.Error("service fetched payload")
		default:
			http.NotFound(w, r)
		}
	}))
	defer source.Close()
	doc := document(source.URL+"/payload", payload)
	p = signed(doc, key)
	m.cfg.ManifestURL = source.URL + "/manifest"
	m.transport = source.Client().Transport.(*http.Transport)
	receipt, _ := json.Marshal(map[string]any{"Binary": m.exe, "Data": m.root, "Mode": "service", "Scope": "system", "SHA256": installed})
	if err := os.WriteFile(m.exe+".install.json", receipt, 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Do(t.Context(), "check", map[string]any{"download": true}); err != nil {
		t.Fatal(err)
	}
	view := m.Status()
	if view["mode"] != "notify_only" || view["state"] != "available" || view["latest_version"] != doc.Version || view["staged_sha256"] != "" || view["upgrade_hint"] != `& { $ErrorActionPreference='Stop'; .\scripts\install.ps1 -Mode service -DryRun; .\seenzus-gateway.exe uninstall --mode service --yes; if ($LASTEXITCODE -eq 0) { .\scripts\install.ps1 -Mode service } }` {
		t.Fatal(view)
	}
	for _, action := range []string{"apply", "rollback"} {
		for _, args := range []map[string]any{nil, {"yes": true}, {"dry_run": true}, {"yes": true, "engine": true}} {
			_, err := m.Do(t.Context(), action, args)
			var f *config.Fault
			if !errors.As(err, &f) || f.Code != "update_notify_only" || !strings.Contains(f.Message, ServiceHint) {
				t.Fatalf("%s: %v", action, err)
			}
		}
	}
	entries, err := os.ReadDir(filepath.Join(m.root, "updates"))
	if err != nil || len(entries) != 1 || entries[0].Name() != stateFile || HasPending(m.root) {
		t.Fatal(entries, err)
	}
	files, err := os.ReadDir(filepath.Dir(m.exe))
	data, readErr := os.ReadFile(m.exe + ".install.json")
	image, imageErr := os.ReadFile(m.exe)
	if err != nil || len(files) != 2 || readErr != nil || string(data) != string(receipt) || imageErr != nil || sum(image) != installed {
		t.Fatal("installation changed")
	}
}

func TestProbeLocalTLS(t *testing.T) {
	for _, scenario := range []string{"tls-wildcard", "tls-empty", "tls-hostname", "wrong-leaf", "not-ready", "wrong-version"} {
		t.Run(scenario, func(t *testing.T) {
			m, key := fixture(t)
			t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/health" {
					http.NotFound(w, r)
					return
				}
				if r.TLS != nil && r.Method == "GET" {
					if scenario == "tls-hostname" && (!strings.HasPrefix(r.Host, "mybox.lan:") || r.TLS.ServerName != "mybox.lan") {
						t.Error("lost Host/SNI")
					}
				}
				ready := scenario != "not-ready"
				version := "2.0.0"
				if scenario == "wrong-version" {
					version = m.current
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"version": version, "ready": ready})
			}))
			addr := server.Listener.Addr().String()
			if strings.HasPrefix(scenario, "tls-") || scenario == "wrong-leaf" {
				server.StartTLS()
				_, port, _ := net.SplitHostPort(addr)
				addr = "0.0.0.0:" + port
				if scenario == "tls-empty" {
					addr = ":" + port
				}
				if scenario == "tls-hostname" {
					addr = "mybox.lan:" + port
					m.lookup = func(_ context.Context, name string) ([]net.IPAddr, error) {
						if name != "mybox.lan" {
							t.Error("unexpected DNS query")
						}
						return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
					}
				}
				raw := server.Certificate().Raw
				if scenario == "wrong-leaf" {
					tmpl := &x509.Certificate{SerialNumber: big.NewInt(9), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
					var err error
					raw, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public().(ed25519.PublicKey), key)
					if err != nil {
						t.Fatal(err)
					}
				}
				path := filepath.Join(t.TempDir(), "service.crt")
				if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("SEENZUS_GATEWAY_TLS_CERT", path)
			} else {
				server.Start()
			}
			defer server.Close()

			if m.probe(t.Context(), addr, "2.0.0") != strings.HasPrefix(scenario, "tls-") {
				t.Fatal("unexpected health result")
			}
		})
	}
}

func TestUpdateStoppedSharing(t *testing.T) {
	m, _ := fixture(t)
	d, err := directory(filepath.Dir(m.exe))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err = atomicBytes(d, "seenzus-gateway.exe.prev", []byte("previous")); err != nil {
		t.Fatal(err)
	}
	path, err := windows.UTF16PtrFromString(m.exe)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan bool, 1)
	go func() {
		time.Sleep(150 * time.Millisecond)
		unchanged := match(d, "seenzus-gateway.exe", sum([]byte("installed")))
		released <- windows.CloseHandle(h) == nil && unchanged
	}()
	err = replaceStopped(d, "seenzus-gateway.exe.prev", "seenzus-gateway.exe")
	if !<-released || err != nil || !match(d, "seenzus-gateway.exe", sum([]byte("previous"))) {
		t.Fatalf("atomic stopped rollback: %v", err)
	}
}

func TestProbeRejectsNonlocalDNS(t *testing.T) {
	m, _ := fixture(t)
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "local.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", path)
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	local, external := net.IPAddr{IP: net.ParseIP("127.0.0.1")}, net.IPAddr{IP: net.ParseIP("93.184.216.34")}
	for _, answers := range [][]net.IPAddr{nil, {external}, {local, external}, {external, local}} {
		m.lookup = func(context.Context, string) ([]net.IPAddr, error) { return answers, nil }
		if _, e := m.probeIPs(t.Context(), "mybox.lan"); e == nil {
			t.Fatal("accepted non-local DNS")
		}
		if m.probe(t.Context(), "mybox.lan:"+port, "2.0.0") || hits.Load() != 0 {
			t.Fatal("unexpected dial")
		}
	}
}
