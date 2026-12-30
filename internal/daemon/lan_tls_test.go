package daemon

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const testLAN = "192.168.1.101:9792"

func lanFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLANAutoLifecycle(t *testing.T) {
	s, _ := entryFixture(t)
	if _, err := config.IssueOwnerCode(s.root); err != nil {
		t.Fatal(err)
	}
	device := filepath.Join(s.root, "private", "devices.json")
	if err := os.WriteFile(device, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	unchanged := map[string][]byte{}
	for _, path := range []string{device, filepath.Join(s.root, "local-owner.json"), filepath.Join(s.root, "config.json"), filepath.Join(s.root, "private", "daemon.json")} {
		unchanged[path] = lanFile(t, path)
	}
	id := &localIdentity{root: s.root, listen: testLAN}
	now := time.Now().UTC()
	if err := id.load(now); err != nil {
		t.Fatal(err)
	}
	trust := id.trust()
	roots := x509.NewCertPool()
	roots.AddCert(id.ca)
	for _, name := range []string{"192.168.1.101", "localhost", "127.0.0.1", "::1"} {
		if _, err := id.pair.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name, CurrentTime: now}); err != nil {
			t.Fatal(err)
		}
	}
	if id.pair.Leaf.VerifyHostname("192.168.1.102") == nil || !id.ca.MaxPathLenZero || id.pair.Leaf.IsCA ||
		id.ca.PublicKeyAlgorithm != x509.ECDSA || id.ca.Equal(id.pair.Leaf) {
		t.Fatal("unexpected identity")
	}
	path := filepath.Join(s.root, "lan-tls", "identity.json")
	before := lanFile(t, path)
	restarted := &localIdentity{root: s.root, listen: "192.168.1.101:443"}
	origin, cfg, err := restarted.serverIdentity()
	if err != nil || origin != "https://192.168.1.101" || !bytes.Equal(before, lanFile(t, path)) || restarted.trust().Leaf != trust.Leaf {
		t.Fatal("restart did not reuse identity", err)
	}
	// A real loopback TLS handshake with IP verification and no SNI.
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			err = c.(*tls.Conn).HandshakeContext(t.Context())
		}
		done <- err
	}()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", ln.Addr().String(), &tls.Config{RootCAs: roots, ServerName: "192.168.1.101"})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	moved := &localIdentity{root: s.root, listen: "192.168.1.102:9792"}
	if err = moved.load(now); err != nil {
		t.Fatal(err)
	}
	if moved.trust().CA != trust.CA || moved.trust().Leaf == trust.Leaf || moved.pair.Leaf.VerifyHostname("192.168.1.101") == nil || moved.pair.Leaf.VerifyHostname("192.168.1.102") != nil {
		t.Fatal("incorrect IP rotation")
	}
	previous := moved.trust().Leaf
	renewAt := moved.pair.Leaf.NotAfter.Add(-renewBefore)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if _, err := moved.certificate(renewAt); err != nil {
				t.Error(err)
			}
			if moved.trust().CA != trust.CA {
				t.Error("CA changed")
			}
		})
	}
	wg.Wait()
	if moved.trust().Leaf == previous {
		t.Fatal("missing automatic renewal")
	}
	reload := &localIdentity{root: s.root, listen: moved.listen}
	if reload.load(renewAt) != nil || reload.trust().Leaf != moved.trust().Leaf {
		t.Fatal("renewal not persisted")
	}
	if err = reload.load(reload.pair.Leaf.NotAfter.Add(time.Hour)); err != nil || reload.trust().CA != trust.CA {
		t.Fatal("expired leaf recovery")
	}
	if reload.load(reload.ca.NotAfter) == nil {
		t.Fatal("expired CA was replaced")
	}
	for path, content := range unchanged {
		if !bytes.Equal(content, lanFile(t, path)) {
			t.Fatal("unrelated state changed")
		}
	}
}

func TestLANAutoReadOnlyAndStorage(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	dir := filepath.Join(root, "lan-tls")
	path := filepath.Join(dir, "identity.json")
	ro := &localIdentity{root: root, listen: testLAN, readOnly: true}
	if ro.load(now) == nil {
		t.Fatal("read-only issuance")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("unexpected write")
	}
	rw := &localIdentity{root: root, listen: testLAN}
	if err := rw.load(now); err != nil {
		t.Fatal(err)
	}
	before := lanFile(t, path)
	if err := ro.load(rw.pair.Leaf.NotAfter.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.certificate(rw.pair.Leaf.NotAfter); err == nil {
		t.Fatal("expired leaf in read-only mode")
	}
	ro.listen = "192.168.1.102:9792"
	if ro.load(now) == nil || !bytes.Equal(before, lanFile(t, path)) {
		t.Fatal("read-only reissue")
	}
	if runtime.GOOS != "windows" {
		for name, mode := range map[string]os.FileMode{dir: 0700, path: 0600} {
			st, err := os.Stat(name)
			if err != nil || st.Mode().Perm() != mode {
				t.Fatal("permissions")
			}
			if os.Chmod(name, mode|0044) != nil || rw.load(now) == nil || os.Chmod(name, mode) != nil {
				t.Fatal("unsafe permissions accepted")
			}
		}
	}
	if err := os.Link(path, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if rw.load(now) == nil {
		t.Fatal("multiple links")
	}
	if err := os.Rename(path, filepath.Join(root, "saved")); err != nil {
		t.Fatal(err)
	}
	if (&localIdentity{root: root, listen: testLAN}).load(now) == nil {
		t.Fatal("missing identity was silently regenerated")
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if rw.load(now) == nil || string(lanFile(t, path)) != "{}" {
		t.Fatal("corrupt identity overwritten")
	}
}

func TestLANAutoExternalPriority(t *testing.T) {
	s, _ := entryFixture(t)
	external := &localIdentity{root: t.TempDir(), listen: testLAN}
	if err := external.load(time.Now()); err != nil {
		t.Fatal(err)
	}
	var rec lanRecord
	if ok, err := config.ReadLANIdentity(external.root, &rec); err != nil || !ok {
		t.Fatal("missing fixture", err)
	}
	cert, key := filepath.Join(t.TempDir(), "server.pem"), filepath.Join(t.TempDir(), "key.pem")
	c := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rec.Leaf})
	k := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: rec.LeafKey})
	if os.WriteFile(cert, c, 0600) != nil || os.WriteFile(key, k, 0600) != nil {
		t.Fatal("fixture")
	}
	raw, _ := json.Marshal(map[string]string{"listen": testLAN, "certificate": cert, "key": key})
	p, err := config.ParseLANPolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	origin, cfg, err := s.lanProvider(p).serverIdentity()
	if err != nil || origin != siteA || !cfg.Certificates[0].Leaf.Equal(external.pair.Leaf) || !bytes.Equal(c, lanFile(t, cert)) || !bytes.Equal(k, lanFile(t, key)) {
		t.Fatal("external TLS")
	}
	p.Key += ".missing"
	if _, _, err = s.lanProvider(p).serverIdentity(); err == nil {
		t.Fatal("fallback")
	}
	if _, err = os.Stat(filepath.Join(s.root, "lan-tls")); !os.IsNotExist(err) {
		t.Fatal("generated identity for external policy")
	}
	// An unusable optional store cannot disable control, owner recovery,
	// or an independent legacy combined PEM.
	if err := os.WriteFile(filepath.Join(s.root, "lan-tls"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if s.lanListener() != nil || s.dashboardInfo()["lan"] != "disabled" {
		t.Fatal("unexpected LAN exposure")
	}
	if err := os.WriteFile(filepath.Join(s.root, "web-lan.json"), []byte(`{"listen":"192.168.1.101:9792"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if s.lanListener() != nil || s.dashboardInfo()["lan"] != "invalid_identity" {
		t.Fatal("unsafe automatic identity")
	}
	r := entryReq(localOrigin, "/api/v1/health", nil, false)
	r.Method = "GET"
	if entryResponse(s, r).Code != 200 {
		t.Fatal("loopback recovery unavailable")
	}
	if _, err := config.IssueOwnerCode(s.root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cert, append(c, k...), 0600); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(map[string]string{"Listen": testLAN, "Certificate": cert, "Key": cert})
	p, err = config.ParseLANPolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, ext, err := s.lanProvider(p).serverIdentity(); err != nil || !ext.Certificates[0].Leaf.Equal(external.pair.Leaf) {
		t.Fatal("legacy PEM unavailable")
	}
	for _, extra := range []string{`,"certificate":""`, `,"key":null`, `,"certificate":"","key":""`, `,"listen":"192.168.1.102:443"`, `,"extra":1`} {
		if _, err = config.ParseLANPolicy([]byte(`{"listen":"192.168.1.101:9792"` + extra + "}")); err == nil {
			t.Fatal("accepted malformed policy")
		}
	}
}

func TestLANExpiredStatus(t *testing.T) {
	for _, readonly := range []bool{false, true} {
		s, _ := entryFixture(t)
		s.lanState, s.lanOrigin = "ready", siteA
		id := &localIdentity{root: s.root, listen: testLAN}
		s.lanTLS = id
		now := time.Now()
		if err := id.load(now.Add(-89 * 24 * time.Hour)); err != nil {
			t.Fatal(err)
		}
		id.readOnly = readonly
		if !readonly {
			if err := os.Rename(filepath.Join(s.root, "lan-tls", "identity.json"), filepath.Join(s.root, "saved")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := id.certificate(now); err != nil {
			t.Fatal("valid certificate lost", err)
		}
		want := "failed"
		if readonly {
			want = "read_only"
		}
		if status := s.dashboardInfo(); status["lan"] != "ready" || status["lan_renewal"] != want {
			t.Error("blocked renewal not reported")
		}
		id.pair.Leaf.NotAfter = now.Add(-time.Second)
		if _, err := id.certificate(now); err == nil {
			t.Fatal("expired handshake")
		}
		status := s.dashboardInfo()
		if status["lan"] != "invalid_identity" || status["lan_url"] != "" || status["lan_leaf_sha256"] != "" || status["lan_ca_url"] != "" {
			t.Error("stale identity still advertised")
		}
		r := entryReq(localOrigin, "/lan-trust", nil, false)
		r.Method = "GET"
		if entryResponse(s, r).Code == 200 {
			t.Error("expired trust page still published")
		}
	}
}

func TestLANAutoTrustBoundary(t *testing.T) {
	s, _ := entryFixture(t)
	p, err := config.ParseLANPolicy([]byte(`{"listen":"192.168.1.101:9792"}`))
	if err != nil {
		t.Fatal(err)
	}
	s.lanTLS = s.lanProvider(p).(*localIdentity)
	s.lanOrigin, _, err = s.lanTLS.serverIdentity()
	if err != nil {
		t.Fatal(err)
	}
	s.lanState = "ready"
	status := s.dashboardInfo()
	if status["lan_ca_url"] != localOrigin+"/lan-trust/ca.crt" || status["lan_leaf_sha256"] != fmt.Sprintf("%X", sha256.Sum256(s.lanTLS.pair.Leaf.Raw)) {
		t.Fatal("missing CLI trust info")
	}
	get := func(url string) *http.Request {
		r := entryReq(localOrigin, url, nil, false)
		r.Method = "GET"
		return r
	}
	const download = "/lan-trust/ca.crt"
	w := entryResponse(s, get(download))
	ca, err := x509.ParseCertificate(w.Body.Bytes())
	if err != nil || !ca.Equal(s.lanTLS.ca) || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Set-Cookie") != "" || status["lan_ca_sha256"] != fmt.Sprintf("%X", sha256.Sum256(w.Body.Bytes())) {
		t.Fatal("invalid public CA")
	}
	page := entryResponse(s, get("/lan-trust"))
	if page.Code != 200 || !strings.Contains(page.Body.String(), status["lan_ca_sha256"]) || !strings.Contains(page.Body.String(), status["lan_leaf_sha256"]) {
		t.Fatal("trust page")
	}
	var rec lanRecord
	if _, err := config.ReadLANIdentity(s.root, &rec); err != nil {
		t.Fatal(err)
	}
	info, _ := json.Marshal(status)
	for _, payload := range [][]byte{info, w.Body.Bytes(), page.Body.Bytes()} {
		for _, secret := range [][]byte{rec.CAKey, rec.LeafKey} {
			if bytes.Contains(payload, secret) || bytes.Contains(payload, []byte(base64.StdEncoding.EncodeToString(secret))) || bytes.Contains(payload, []byte("PRIVATE KEY")) {
				t.Fatal("secret exposed")
			}
		}
	}
	for _, edit := range []func(*http.Request){
		func(r *http.Request) { r.Method = "POST" },
		func(r *http.Request) { r.Header.Set("Origin", siteC) },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
		func(r *http.Request) { r.Header.Set("Forwarded", "for=test") },
		func(r *http.Request) { r.RemoteAddr = "192.168.1.2:1234" },
		func(r *http.Request) { r.Host = "127.0.0.1:9793" },
		func(r *http.Request) { r.URL.RawQuery = "key=1" },
	} {
		r := get(download)
		edit(r)
		if entryResponse(s, r).Code < 400 {
			t.Fatal("unexpected access")
		}
	}
	r := httptest.NewRequest("GET", siteA+download, nil)
	r.RemoteAddr = net.JoinHostPort("192.168.1.10", "3210")
	r.TLS.ServerName = ""
	out := httptest.NewRecorder()
	s.serveLAN(out, r)
	if out.Code != 404 {
		t.Fatal("LAN trust bypass")
	}
	policy := filepath.Join(s.root, "web-lan.json")
	if _, err := LocalLANCA(s.root); err == nil {
		t.Fatal("exported disabled CA")
	}
	if err := os.WriteFile(policy, []byte(`{"listen":"192.168.1.101:9792"}`), 0600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(s.root, "lan-tls", "identity.json")
	before := lanFile(t, record)
	s.publicURL = "https://proxy.invalid"
	if entryResponse(s, get(download)).Code != 404 || s.dashboardInfo()["lan_ca_url"] != "" {
		t.Fatal("proxy enabled HTTP access")
	}
	der, err := LocalLANCA(s.root)
	if err != nil || !bytes.Equal(der, ca.Raw) || !bytes.Equal(before, lanFile(t, record)) {
		t.Fatal("read-only public CA export")
	}
	external, _ := json.Marshal(map[string]string{"listen": testLAN, "certificate": filepath.Join(s.root, "a.pem"), "key": filepath.Join(s.root, "b.pem")})
	if err := os.WriteFile(policy, external, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LocalLANCA(s.root); err == nil {
		t.Fatal("exported stale CA for external policy")
	}
	s.publicURL = ""
	s.lanTLS = nil
	if entryResponse(s, get(download)).Code != 404 || s.dashboardInfo()["lan_ca_url"] != "" {
		t.Fatal("inactive identity exposed")
	}
}
