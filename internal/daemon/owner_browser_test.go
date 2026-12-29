package daemon

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Invoked by npm test. No real gateway, Docker daemon, DNS or OS trust changes.
func TestOwnerChromium(t *testing.T) {
	if os.Getenv("SEENZUS_GATEWAY_CHROMIUM_FIXTURE") != "1" {
		t.Skip("run npm --prefix web test")
	}
	caKey, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Disposable test CA"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, e := x509.CreateCertificate(rand.Reader, root, root, &caKey.PublicKey, caKey)
	if e != nil {
		t.Fatal(e)
	}
	var sites []map[string]any
	var localURL string
	for i, origin := range []string{siteA, siteB, siteC} {
		name := []string{"Alpha", "Bravo", "Charlie"}[i]
		entity := "sensor." + strings.ToLower(name)
		fake := &deviceEngine{states: map[string]string{entity: []string{"11", "22", "33"}[i]}}
		s, _ := deviceFixture(t, fake)
		var code string
		if i == 2 {
			// Model the offline install station and a fresh headless data root.
			s.root = filepath.Join(t.TempDir(), "offline-root")
			code, e = config.PrepareOwner(s.root)
			if e != nil {
				t.Fatal(e)
			}
			if e = config.Init(s.root, config.Settings{Listen: s.listen, EnginePort: 2, BrokerPort: 3}); e != nil {
				t.Fatal(e)
			}
		} else {
			code, e = config.IssueOwnerCode(s.root)
			if e != nil {
				t.Fatal(e)
			}
		}
		if e = config.Update(s.root, func(cfg *config.Settings) { cfg.MachineName = name; cfg.OwnerSetup = i == 2 }); e != nil {
			t.Fatal(e)
		}
		settings, e := config.Load(s.root)
		if e != nil {
			t.Fatal(e)
		}
		newServer := func() *Server {
			app := &Server{root: s.root, listen: s.listen, lanOrigin: origin, site: s.site, pool: s.pool, icons: s.icons, agents: s.agents, connector: s.connector}
			app.instance.Store(settings.InstallID)
			return app
		}
		var current atomic.Pointer[Server]
		if i == 0 {
			local := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				current.Load().serveClients(w, r)
			}))
			s.listen = local.Listener.Addr().String()
			current.Store(newServer())
			local.Start()
			t.Cleanup(local.Close)
			localURL = local.URL
		} else {
			current.Store(newServer())
		}
		u, _ := url.Parse(origin)
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 2)), IPAddresses: []net.IP{net.ParseIP(u.Hostname())}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature, NotBefore: root.NotBefore, NotAfter: root.NotAfter}
		cert, err := x509.CreateCertificate(rand.Reader, leaf, root, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = "192.168.1.20:32000"
			app := current.Load()
			// The fixture controls only the in-process HTTP layer and fake inventory.
			// Stub the companion overview to keep Docker entirely out of this test.
			switch r.URL.Path {
			case "/fixture/expire":
				app.browsers.mu.Lock()
				for key, session := range app.browsers.sessions {
					session.until = time.Now().Add(-time.Minute)
					app.browsers.sessions[key] = session
				}
				app.browsers.mu.Unlock()
				w.WriteHeader(204)
				return
			case "/fixture/restart":
				current.Store(newServer())
				w.WriteHeader(204)
				return
			case "/fixture/change":
				fake.mu.Lock()
				fake.states[entity] = "15"
				fake.mu.Unlock()
				app.pool.RequestRefresh()
				w.WriteHeader(204)
				return
			case "/api/web/command":
				b, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(b))
				var request webRequest
				if json.Unmarshal(b, &request) == nil && request.Group == "gateway" {
					if _, _, ok := app.browser(r, origin); !ok {
						w.WriteHeader(401)
						return
					}
					webResult(w, map[string]any{"engine": map[string]bool{"managed": true}, "pool": map[string]bool{"ready": true}, "dashboard": app.dashboardInfo()}, nil)
					return
				}
				if request.Group != "device" || (request.Action != "list" && request.Action != "get" && request.Action != "history") {
					w.WriteHeader(403)
					return
				}
			}
			app.serveLAN(w, r)
		}))
		// Exercise the production loader with per-instance, short-lived test keys.
		testDir := t.TempDir()
		id := fileIdentity{Listen: u.Host, Certificate: filepath.Join(testDir, "cert.pem"), Key: filepath.Join(testDir, "key.pem")}
		rawKey, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil || os.WriteFile(id.Certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0600) != nil ||
			os.WriteFile(id.Key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey}), 0600) != nil {
			t.Fatal("temporary TLS identity")
		}
		address, policy, err := id.serverIdentity()
		if err != nil || address != origin {
			t.Fatal("file identity did not match")
		}
		id.Listen = "192.168.1.200:9792"
		if _, _, err = id.serverIdentity(); err == nil {
			t.Fatal("wrong IP SAN")
		}
		server.TLS = policy
		server.StartTLS()
		t.Cleanup(server.Close)
		sites = append(sites, map[string]any{"origin": origin, "name": name, "code": code, "port": server.Listener.Addr().(*net.TCPAddr).Port})
	}
	data, e := json.Marshal(map[string]any{"ca": der, "sites": sites, "localURL": localURL, "temp": t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("..", "..", "web", "tests", "owner.mjs"), "--driver")
	cmd.Stdin = bytes.NewReader(data)
	result, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Chromium browser fixture: %v %s", err, result)
	}
	t.Log(string(result))
}
