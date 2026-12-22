package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"

	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"errors"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func fixture(t *testing.T) (*Manager, ed25519.PrivateKey) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "data")
	if e := config.Init(root, config.Settings{Listen: "127.0.0.1:9831", EnginePort: 2, BrokerPort: 3}); e != nil {
		t.Fatal(e)
	}
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	m := New(root, func() {})
	m.key = pub
	m.mode = "native"
	m.current = "1.0.0"
	bin := filepath.Join(filepath.Dir(root), "bin")
	if e = config.RestrictDir(bin); e != nil {
		t.Fatal(e)
	}
	m.exe = filepath.Join(bin, "seenzus-gateway.exe")
	m.runningSHA = sum([]byte("installed"))
	if e = os.WriteFile(m.exe, []byte("installed"), 0755); e != nil {
		t.Fatal(e)
	}
	return m, key
}
func header(osName, arch string) []byte {
	b := make([]byte, 128)
	le := binary.LittleEndian
	switch osName {
	case "windows":
		copy(b, "MZ")
		le.PutUint32(b[60:], 64)
		copy(b[64:], "PE")
		le.PutUint16(b[68:], 0x8664)
	case "linux":
		copy(b, "\x7fELF\x02\x01")
		le.PutUint16(b[18:], 62)
	case "darwin":
		le.PutUint32(b, 0xfeedfacf)
		le.PutUint32(b[4:], 0x100000c)
	}
	if arch == "arm64" && osName == "linux" {
		le.PutUint16(b[18:], 183)
	}
	return b
}
func signed(doc manifest, key ed25519.PrivateKey) proof {
	raw, _ := json.Marshal(doc)
	return proof{raw, ed25519.Sign(key, raw)}
}
func document(url string, payload []byte) manifest {
	return manifest{Version: "2.0.0", Channel: "stable", Targets: map[string]artifact{target: {URL: url, Size: int64(len(payload)), SHA: sum(payload)}}, NotesURL: "https://github.com/neuron-future/seenzus-gateway-releases/releases/tag/v2.0.0", NotesSummary: "Release"}
}
func TestManualEngineOffer(t *testing.T) {
	old := engine.ReleaseEngine
	defer func() { engine.ReleaseEngine = old }()
	engine.ReleaseEngine = config.EngineRepository + "@sha256:" + strings.Repeat("1", 64)
	m, key := fixture(t)
	body := header(runtime.GOOS, runtime.GOARCH)
	var p proof
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest":
			w.Write(p.Raw)
		case "/manifest.sig":
			w.Write(p.Signature)
		case "/binary":
			hits.Add(1)
			w.Write(body)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	m.cfg.ManifestURL = server.URL + "/manifest"
	m.cfg.AutoDownload = true
	m.cfg.AutoApply = true
	if err := config.Update(m.root, func(s *config.Settings) { s.Update = m.cfg }); err != nil {
		t.Fatal(err)
	}
	m.transport = server.Client().Transport.(*http.Transport)
	doc := document(server.URL+"/binary", body)
	doc.EngineImage = engine.ReleaseEngine
	p = signed(doc, key)
	if err := m.Check(t.Context()); err != nil || hits.Load() != 1 || m.Status()["state"] != "ready" {
		t.Fatal("matching pin", err)
	}
	doc.EngineImage = config.EngineRepository + "@sha256:" + strings.Repeat("2", 64)
	p = signed(doc, key)
	for _, download := range []bool{false, true} {
		if err := m.check(t.Context(), download); err != nil {
			t.Fatal(err)
		}
		view := m.Status()
		if view["state"] != "available" || view["manual_install_required"] != true || view["staged_sha256"] != "" || view["notes_url"] != doc.NotesURL || hits.Load() != 1 {
			t.Fatal("offered native update", view)
		}
	}
	st, _ := m.snapshot()
	st.Phase = "ready"
	if err := m.save(st); err != nil {
		t.Fatal(err)
	}
	if m.Status()["state"] == "ready" {
		t.Fatal("trusted stale cache")
	}
	m.init()
	if m.st.Phase != "available" {
		t.Fatal("restarted with incompatible cached download", m.st.Phase)
	}
	m.mode = "native"
	for _, args := range []map[string]any{{"dry_run": true}, {"yes": true}, {"engine": true, "yes": true}} {
		_, err := m.Do(t.Context(), "apply", args)
		var fault *config.Fault
		if !errors.As(err, &fault) || fault.Code != "update_manual_install" {
			t.Fatal(err)
		}
	}
	var fault *config.Fault
	if _, err := m.Do(t.Context(), "rollback", map[string]any{"dry_run": true}); !errors.As(err, &fault) || fault.Code != "update_no_backup" {
		t.Fatal("rollback incorrectly gated", err)
	}
}

func TestSignedCheck(t *testing.T) {
	for _, mode := range []string{"good", "blocked", "replaced", "wrong-key", "signature", "downgrade", "equal", "invalid", "redirect", "too-large", "hash", "magic", "channel", "missing", "size", "bad-url", "notify", "manual", "tamper", "state-link", "stage-link", "pending-link", "receipt-link"} {
		t.Run(mode, func(t *testing.T) {
			m, key := fixture(t)
			body := header(runtime.GOOS, runtime.GOARCH)
			if mode == "magic" {
				body[0] ^= 1
			}
			var p proof
			var hits atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/manifest":
					if mode == "redirect" {
						http.Redirect(w, r, "http://127.0.0.1:1/unsafe", 302)
						return
					}
					w.Write(p.Raw)
				case "/manifest.sig":
					w.Write(p.Signature)
				case "/binary":
					hits.Add(1)
					w.Write(body)
				default:
					t.Error("unexpected route")
				}
			}))
			defer server.Close()
			doc := document(server.URL+"/binary", body)
			a := doc.Targets[target]
			switch mode {
			case "blocked":
				m.st.Failed = []string{doc.Version}
			case "wrong-key":
				_, key, _ = ed25519.GenerateKey(rand.Reader)
			case "downgrade":
				doc.Version = "0.9.9"
			case "equal":
				doc.Version = m.current
			case "invalid":
				doc.Version = "2.01.3"
			case "too-large":
				a.Size = maxArtifact + 1
			case "hash":
				body[100] ^= 1
			case "channel":
				doc.Channel = "beta"
			case "size":
				a.Size--
			case "bad-url":
				a.URL = "http://host.invalid/data"
			case "manual":
				m.cfg.AutoDownload = false
			case "notify":
				t.Setenv("SEENZUS_GATEWAY_CONTAINER", "1")
				m.mode = "notify_only"
			}
			doc.Targets[target] = a
			if mode == "missing" {
				delete(doc.Targets, target)
			}
			p = signed(doc, key)
			if mode == "signature" {
				p.Raw = append(p.Raw, ' ')
			}
			m.cfg.ManifestURL = server.URL + "/manifest"
			if e := config.Update(m.root, func(s *config.Settings) { s.Update = m.cfg }); e != nil {
				t.Fatal(e)
			}
			m.transport = server.Client().Transport.(*http.Transport)
			if strings.HasSuffix(mode, "-link") {
				d, e := m.storage(true)
				if e != nil {
					t.Fatal(e)
				}
				d.Close()
				path := filepath.Join(m.root, "updates", "state.json")
				switch mode {
				case "stage-link":
					path = filepath.Join(m.root, "updates", "staging")
				case "pending-link":
					path = filepath.Join(m.root, "updates", "pending.json")
				case "receipt-link":
					path = m.exe + ".install.json"
				}
				outside := t.TempDir()
				if mode == "stage-link" && runtime.GOOS == "windows" {
					cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", path, outside)
					config.HideWindow(cmd)
					if e = cmd.Run(); e != nil {
						t.Fatal(e)
					}
				} else if e = os.Symlink(outside, path); e != nil {
					if runtime.GOOS == "windows" {
						t.Skip("symlink privilege, covered by Linux")
					}
					t.Fatal(e)
				}
				defer func() {
					entries, _ := os.ReadDir(outside)
					if len(entries) != 0 {
						t.Error("write through link")
					}
				}()
			}
			err := m.Check(t.Context())
			view := m.Status()
			switch mode {
			case "blocked":
				if err != nil || view["state"] != "rolled_back" || view["last_error"] != "version_blocked" || hits.Load() != 0 {
					t.Fatal("failed version downloaded")
				}
			case "replaced":
				if err != nil || view["state"] != "ready" {
					t.Fatal("not ready")
				}
				if e := os.WriteFile(m.exe, []byte("replaced"), 0755); e != nil {
					t.Fatal(e)
				}
				if _, e := m.Do(t.Context(), "apply", map[string]any{"yes": true}); e == nil {
					t.Fatal("changed binary accepted")
				}
			case "equal", "downgrade":
				if err != nil || view["state"] != "idle" || hits.Load() != 0 {
					t.Fatal("downgrade")
				}
			case "notify":
				if err != nil || view["state"] != "available" || hits.Load() != 0 || view["upgrade_hint"] != containerHint(doc.Version) {
					t.Fatal("notify")
				}
				if _, e := m.Do(t.Context(), "apply", map[string]any{"yes": true}); e == nil {
					t.Fatal("container apply")
				}
			case "manual":
				if err != nil || view["state"] != "available" || hits.Load() != 0 {
					t.Fatal("manual")
				}
				if _, e := m.Do(t.Context(), "check", map[string]any{"download": true}); e != nil || m.Status()["state"] != "ready" {
					t.Fatal("manual download")
				}
			case "pending-link", "receipt-link":
				if _, e := m.Do(t.Context(), "apply", map[string]any{"yes": true}); e == nil {
					t.Fatal("unsafe target")
				}
			case "good", "tamper":
				if err != nil || view["state"] != "ready" || view["staged_sha256"] != a.SHA || hits.Load() != 1 {
					t.Fatal("not ready", err, view["last_error"])
				}
				if mode == "tamper" {
					if e := os.WriteFile(filepath.Join(m.root, "updates", "staging", doc.Version, "payload"), []byte("changed"), 0600); e != nil {
						t.Fatal(e)
					}
					if _, e := m.Do(t.Context(), "apply", map[string]any{"yes": true}); e == nil {
						t.Fatal("tampered stage")
					}
					return
				}
				if _, e := m.Do(t.Context(), "apply", map[string]any{"dry_run": true}); e != nil {
					t.Fatal(e)
				}
				if _, e := os.Stat(m.exe + ".install.json.lock"); !os.IsNotExist(e) {
					t.Fatal("dry run wrote lock")
				}
				if _, e := m.Do(t.Context(), "dismiss", map[string]any{"version": doc.Version}); e != nil || m.Status()["dismissed_version"] != doc.Version {
					t.Fatal("dismiss")
				}
			default:
				if err == nil || view["state"] == "ready" {
					t.Fatal("unsafe release admitted", mode)
				}
			}
		})
	}
}
func TestExistingInstallManifestRequests(t *testing.T) {
	const mirror = "https://mirror.example.com/ota/stable/ota-manifest.json"
	for _, tc := range []struct{ source, channel, want string }{
		{config.DefaultManifest, "stable", config.DefaultManifest},
		{config.DefaultManifest, "beta", "https://neuron-future.github.io/seenzus-gateway-releases/ota/beta/ota-manifest.json"},
		{mirror, "stable", mirror},
		{mirror, "beta", mirror},
	} {
		m, key := fixture(t)
		if err := config.Update(m.root, func(s *config.Settings) {
			s.Update.ManifestURL = tc.source
			s.Update.Channel = tc.channel
			s.Update.AutoDownload = false
		}); err != nil {
			t.Fatal(err)
		}
		m.init()
		doc := document("https://example.org/binary", []byte("payload"))
		doc.Channel = tc.channel
		p := signed(doc, key)
		var requests []string
		m.transport = &http.Transport{}
		m.transport.RegisterProtocol("https", manifestTransport(func(r *http.Request) (*http.Response, error) {
			requests = append(requests, r.URL.String())
			data := p.Raw
			if strings.HasSuffix(r.URL.Path, ".sig") {
				data = p.Signature
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}, nil
		}))
		if _, err := m.Do(t.Context(), "check", nil); err != nil {
			t.Fatal(err)
		}
		if len(requests) != 2 || requests[0] != tc.want || requests[1] != tc.want+".sig" ||
			m.Status()["latest_version"] != doc.Version || m.Status()["channel"] != tc.channel {
			t.Fatalf("unexpected requests or status for %+v: %v %+v", tc, requests, m.Status())
		}
	}
}

type manifestTransport func(*http.Request) (*http.Response, error)

func (f manifestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLegacyManifestRequests(t *testing.T) {
	const old = "https://neuron-future.github.io/seenzus-gateway-ota/ota/stable/ota-manifest.json"
	for _, tc := range []struct{ url, channel, want string }{
		{old, "stable", config.DefaultManifest},
		{old, "beta", strings.Replace(config.DefaultManifest, "/stable/", "/beta/", 1)},
		{old + ".custom", "beta", old + ".custom"},
		{"https://updates.example.org/stable/channel", "beta", "https://updates.example.org/stable/channel"},
	} {
		var got []string
		m := Manager{transport: &http.Transport{}}
		m.transport.RegisterProtocol("https", manifestTransport(func(r *http.Request) (*http.Response, error) {
			got = append(got, r.URL.String())
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data"))}, nil
		}))
		if _, err := m.fetch(t.Context(), config.UpdateSettings{ManifestURL: tc.url, Channel: tc.channel}); err != nil || len(got) != 2 || got[0] != tc.want || got[1] != tc.want+".sig" {
			t.Fatal(got, err)
		}
	}
}

func TestPublicDistribution(t *testing.T) {
	if config.DefaultUpdate().ManifestURL != "https://neuron-future.github.io/seenzus-gateway-releases/ota/stable/ota-manifest.json" {
		t.Fatal("unexpected distribution origin")
	}
	const releases = "https://github.com/neuron-future/seenzus-gateway-releases/releases"
	for _, url := range []string{releases, releases + "/tag/v0.3.0"} {
		if safeNotes(url) != url {
			t.Fatal(url)
		}
	}
	for _, url := range []string{"https://github.com/neuron-future/seenzus-gateway/releases/tag/v0.3.0",
		releases + "/", releases + "/tag/v00.3.0", releases + "/tag/v1.2.3?x",
		releases + "/tag/v1.2." + strings.Repeat("9", 61)} {
		if safeNotes(url) != "" {
			t.Fatal(url)
		}
	}
}

func TestPolicy(t *testing.T) {
	for _, s := range []string{"1.2", "1.2.3+tag", "01.9.9", "1.0.0-beta", "-1.0.0", "1.2.3\n"} {
		if newer(s, "0.0.1") {
			t.Fatal(s)
		}
	}
	if !newer("1.10.0", "1.9.9999") {
		t.Fatal("numeric order")
	}
	for _, s := range []string{"javascript:alert(1)", "https://github.com@x.invalid/", "https://github.com/neuron-future/seenzus-gateway-releases/releases/../x", "https://github.com/neuron-future/seenzus-gateway-releases/releases/\n"} {
		if safeNotes(s) != "" {
			t.Fatal(s)
		}
	}
	for _, ip := range []string{"127.0.0.1", "::1", "::ffff:192.168.1.1", "169.254.169.254", "fc00::a", "100.64.0.1"} {
		if publicAddress(netip.MustParseAddr(ip)) {
			t.Fatal(ip)
		}
	}
	if !publicAddress(netip.MustParseAddr("198.18.1.2")) {
		t.Fatal("TUN fake-ip 198.18.0.0/15 should be allowed")
	}
	for _, osName := range []string{"windows", "linux", "darwin"} {
		arch := "amd64"
		if osName == "darwin" {
			arch = "arm64"
		}
		b := header(osName, arch)
		if !validHeader(bytes.NewReader(b), osName, arch) {
			t.Fatal("valid header rejected")
		}
		if validHeader(bytes.NewReader(b), osName, "foreign") {
			t.Fatal("foreign machine")
		}
		b[0] ^= 1
		if validHeader(bytes.NewReader(b), osName, arch) {
			t.Fatal("corrupt header")
		}
	}
	m, _ := fixture(t)
	if e := config.Update(m.root, func(s *config.Settings) { s.Update.ManifestURL = "http://invalid.example/manifest" }); e == nil {
		t.Fatal("plain HTTP")
	}
	if _, e := m.Do(t.Context(), "config", map[string]any{"manifest_url": "https://invalid.example/test"}); e == nil {
		t.Fatal("runtime URL override")
	}
	m.Wake()
	<-m.wake
	m.Wake()
	if len(m.wake) != 0 {
		t.Fatal("cooldown")
	}
}
func TestSingleFlight(t *testing.T) {
	m, key := fixture(t)
	var calls atomic.Int32
	gate := make(chan struct{})
	var p proof
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest" {
			calls.Add(1)
			<-gate
			w.Write(p.Raw)
		} else {
			w.Write(p.Signature)
		}
	}))
	defer server.Close()
	p = signed(document(server.URL+"/artifact", header(runtime.GOOS, runtime.GOARCH)), key)
	m.cfg.ManifestURL = server.URL + "/manifest"
	m.cfg.AutoDownload = false
	m.transport = server.Client().Transport.(*http.Transport)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if m.Check(t.Context()) != nil {
				t.Error("check")
			}
		})
	}
	time.Sleep(150 * time.Millisecond)
	close(gate)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("duplicate check", calls.Load())
	}
}

// Inject cancellation after the same-directory copy or after backup rotation.
type cancelOnCandidate struct {
	context.Context
	dir        string
	cancel     context.CancelFunc
	rotatedSHA string
}

func (c cancelOnCandidate) Err() error {
	files, _ := os.ReadDir(c.dir)
	for _, file := range files {
		if c.rotatedSHA != "" {
			if strings.HasPrefix(file.Name(), "seenzus-gateway.exe.prev") {
				b, err := os.ReadFile(filepath.Join(c.dir, file.Name()))
				if err == nil && sum(b) == c.rotatedSHA {
					c.cancel()
				}
			}
		} else if strings.HasPrefix(file.Name(), ".ota-") {
			c.cancel()
		}
	}
	return c.Context.Err()
}

func TestPreSwapCancellationPreservesRollback(t *testing.T) {
	for _, phase := range []string{"candidate", "rotated"} {
		t.Run(phase, func(t *testing.T) {

			m, key := fixture(t)
			defer handoffs.Delete(m.root)
			t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
			health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/health" {
					t.Error(r.URL.Path)
				}
				m.Healthy()
				_ = json.NewEncoder(w).Encode(map[string]any{"version": "2.0.0", "ready": true})
			}))
			defer health.Close()
			if err := config.Update(m.root, func(c *config.Settings) { c.Listen = health.Listener.Addr().String() }); err != nil {
				t.Fatal(err)
			}
			receipt, _ := json.Marshal(map[string]any{"Binary": m.exe, "Data": m.root, "Mode": "task", "SHA256": m.runningSHA})
			if err := os.WriteFile(m.exe+".install.json", receipt, 0600); err != nil {
				t.Fatal(err)
			}
			prepare := func(version string, tag byte) {
				t.Helper()
				payload := append(header(runtime.GOOS, runtime.GOARCH), tag)
				doc := document("https://example.org/seenzus-gateway", payload)
				doc.Version = version
				d, err := m.stage(version, true)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				if err = atomicBytes(d, "payload", payload); err != nil {
					t.Fatal(err)
				}
				s, _ := m.snapshot()
				s.Phase, s.Signed = "ready", signed(doc, key)
				if err = m.save(s); err != nil {
					t.Fatal(err)
				}
			}
			prepare("2.0.0", 2)
			yes := map[string]any{"yes": true}
			if _, err := m.Do(t.Context(), "apply", yes); err != nil {
				t.Fatal(err)
			}
			tx, err := m.pending()
			if err != nil {
				t.Fatal(err)
			}
			handoffs.Delete(m.root)
			m.current, m.runningSHA = tx.Version, tx.SHA
			t.Setenv(trialEnv, tx.ID)
			m.window = 4 * time.Second
			if !m.confirm(t.Context()) || HasPending(m.root) {
				t.Fatal("first upgrade did not commit")
			}
			prepare("3.0.0", 3)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dir := filepath.Dir(m.exe)
			injected := cancelOnCandidate{Context: ctx, dir: dir, cancel: cancel}
			if phase == "rotated" {
				injected.rotatedSHA = tx.SHA
			}
			if _, err = m.Do(injected, "apply", yes); err == nil || ctx.Err() != context.Canceled || HasPending(m.root) {
				t.Fatalf("candidate cancellation: %v", err)
			}
			prev, err := os.ReadFile(filepath.Join(dir, tx.backup(filepath.Base(m.exe))))
			if err != nil || sum(prev) != tx.PreviousSHA {
				t.Fatal("lost previous backup", err)
			}
			if _, err = m.Do(t.Context(), "rollback", yes); err != nil {
				t.Fatal(err)
			}
			restored, err := os.ReadFile(m.exe)
			if err != nil || sum(restored) != tx.PreviousSHA || HasPending(m.root) {
				t.Fatal("rollback failed", err)
			}
		})
	}
}

func TestDownloadProgress(t *testing.T) {
	m, key := fixture(t)
	body := header(runtime.GOOS, runtime.GOARCH)
	var p proof
	// Give each request its own stream. A cancelled handler may still be
	// unwinding when the retry starts.
	entered := make(chan chan []byte)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest":
			w.Write(p.Raw)
		case "/manifest.sig":
			w.Write(p.Signature)
		case "/binary":
			w.(http.Flusher).Flush()
			steps := make(chan []byte)
			select {
			case entered <- steps:
			case <-r.Context().Done():
				return
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case chunk := <-steps:
					if chunk == nil {
						return
					}
					w.Write(chunk)
					w.(http.Flusher).Flush()
				}
			}
		}
	}))
	defer server.Close()
	p = signed(document(server.URL+"/binary", body), key)
	m.cfg.ManifestURL = server.URL + "/manifest"
	m.cfg.AutoDownload = true
	m.transport = server.Client().Transport.(*http.Transport)
	for _, attempt := range []string{"cancel", "excess", "complete"} {
		t.Run(attempt, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- m.Check(ctx) }()
			var steps chan []byte
			select {
			case steps = <-entered:
			case err := <-result:
				t.Fatal("no download", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			send := func(chunk []byte) {
				select {
				case steps <- chunk:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			var readers sync.WaitGroup
			for range 4 {
				readers.Go(func() {
					last := 0
					for {
						s := m.Status()
						if s["state"] != "downloading" {
							return
						}
						n, total, pct := s["download_bytes"].(int64), s["download_total"].(int64), s["download_percent"].(int)
						if total != int64(len(body)) || n < 0 || n > total || pct < last || pct > 100 || pct != int(100*n/total) {
							t.Error("invalid progress", n, total, pct, last)
							return
						}
						last = pct
						time.Sleep(time.Millisecond)
					}
				})
			}
			await := func(n int) {
				t.Helper()
				for {
					s := m.Status()
					if s["download_bytes"] == int64(n) && s["download_percent"] == n*100/len(body) {
						return
					}
					if ctx.Err() != nil {
						t.Fatal("missing progress", n, s["state"])
					}
					time.Sleep(time.Millisecond)
				}
			}
			await(0)
			send(body[:54])
			await(54)
			if attempt == "cancel" {
				cancel()
			} else {
				send(body[54:])
				await(len(body))
				if attempt == "excess" {
					send([]byte{1})
				}
				close(steps)
			}
			err := <-result
			readers.Wait()
			s := m.Status()
			if attempt == "complete" {
				if err != nil || s["state"] != "ready" {
					t.Fatal(s["state"], err)
				}
			} else if err == nil || s["state"] != "error" {
				t.Fatal("accepted invalid stream")
			}
			for _, k := range []string{"download_bytes", "download_total", "download_percent"} {
				if _, ok := s[k]; ok {
					t.Error("progress leaked", k)
				}
			}
			if m.dlTotal.Load() != 0 || m.dlDone.Load() != 0 {
				t.Fatal("counter not reset")
			}
		})
	}
	m.show(state{Phase: "downloading"})
	for _, total := range []int64{0, -1, 10} {
		m.dlTotal.Store(total)
		m.dlDone.Store(15)
		s := m.Status()
		if s["download_bytes"] != max(total, 0) || (total <= 0 && s["download_percent"] != 0) || (total > 0 && s["download_percent"] != 100) {
			t.Fatal("bad clamp", total)
		}
	}
}

func TestUnsignedBuildHasNoTrustAnchor(t *testing.T) {
	if publicKeyHex != "" {
		t.Fatal("source build must have no OTA pin")
	}
	good, key := fixture(t)
	doc := document("https://example.invalid/binary", []byte("payload"))
	proof := signed(doc, key)
	if _, err := good.verify(proof, "stable"); err != nil {
		t.Fatal(err)
	}
	if err := good.save(state{Phase: "ready", Signed: proof}); err != nil {
		t.Fatal(err)
	}
	m := New(good.root, func() { t.Error("unexpected restart") })
	for _, pin := range []string{"", strings.Repeat("a", 64) + "0", strings.Repeat("z", 64), strings.Repeat("0", 64)} {
		if verificationKey(pin) != nil {
			t.Fatal("invalid pin accepted")
		}
	}
	if _, err := m.verify(proof, "stable"); err == nil {
		t.Fatal("accepted valid signature without pinned key")
	}
	if s := m.Status(); s["last_error"] != "signing_key_unconfigured" || s["latest_version"] != "" || s["staged_sha256"] != "" {
		t.Fatal(s)
	}
	m.transport = nil // A network call would panic.
	if m.Check(t.Context()) == nil || m.download(t.Context(), doc) == nil {
		t.Fatal("network path enabled")
	}
	if _, err := m.Do(t.Context(), "apply", map[string]any{"yes": true}); err == nil {
		t.Fatal("offline apply enabled")
	}
}

func TestEngineOnly(t *testing.T) {
	m, key := fixture(t)
	doc := document("https://example.invalid/release", []byte("fixture"))
	doc.Version = m.current
	doc.EngineImage = config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	current := "2026.12.1"
	m.SetEngineVersion(func() string { return current })
	var called int
	m.SetEngine(func(ctx context.Context, image, version, previous string) error {
		called++
		if image != doc.EngineImage || version != doc.EngineVersion || previous != current {
			t.Fatal("wrong target")
		}
		if _, err := m.Do(ctx, "rollback", map[string]any{"yes": true}); err == nil {
			t.Fatal("missing shared lock")
		}
		current = version
		return config.Update(m.root, func(s *config.Settings) { s.EngineImage = image })
	})
	args := map[string]any{"engine": true, "yes": true, "version": m.current}
	save := func() {
		t.Helper()
		if err := m.save(state{Phase: "idle", Signed: signed(doc, key)}); err != nil {
			t.Fatal(err)
		}
	}
	deny := func() {
		t.Helper()
		if _, err := m.Do(t.Context(), "apply", args); err == nil || called != 0 {
			t.Fatal("engine accepted")
		}
	}
	save()
	if m.Status()["latest_engine_version"] != "" {
		t.Fatal("invented version")
	}
	deny()
	doc.EngineVersion = "2026.12.2"
	pin := doc.EngineImage
	doc.EngineImage = config.EngineRepository + ":2026.12.2"
	save()
	deny()
	doc.EngineImage = pin
	save()
	pub := m.key
	m.key = nil
	if m.Status()["current_engine_version"] != current || m.Status()["latest_engine_version"] != nil {
		t.Fatal("missing trust projection")
	}
	deny()
	m.key = pub
	tampered := signed(doc, key)
	tampered.Raw[1] ^= 1
	if err := m.save(state{Phase: "idle", Signed: tampered}); err != nil {
		t.Fatal(err)
	}
	deny()
	save()
	if m.Status()["latest_engine_version"] != doc.EngineVersion || m.Status()["engine_apply_allowed"] != true {
		t.Fatal("missing signed offer")
	}
	args["engine_version"] = "2026.12.3"
	deny()
	args["engine_version"] = doc.EngineVersion
	args["dry_run"] = true
	if _, err := m.Do(t.Context(), "apply", args); err != nil || called != 0 {
		t.Fatal("preview modified the engine", err)
	}
	delete(args, "dry_run")
	original := m.engine
	m.SetEngine(func(context.Context, string, string, string) error { return errors.New("pull failed") })
	if _, err := m.Do(t.Context(), "apply", args); err == nil {
		t.Fatal("pull failure ignored")
	}
	m.SetEngine(original)
	if m.Status()["current_engine_image"] != config.BuiltinEngine {
		t.Fatal("preflight lost default engine")
	}
	save()
	if status := m.Status(); status["current_engine_image"] != config.BuiltinEngine || status["engine_result"] != "update_engine" || status["engine_apply_allowed"] != true {
		t.Fatal("preflight error should be retryable")
	}
	if err := config.WritePrivate(m.root, "engine-update.json", engine.Trial{Result: "update_engine_rolled_back", Version: doc.EngineVersion, Failed: []string{pin}}); err != nil {
		t.Fatal(err)
	}
	save()
	deny()
	if status := m.Status(); status["engine_result"] != "update_engine_rolled_back" || status["engine_apply_allowed"] != false || status["engine_result_version"] != doc.EngineVersion {
		t.Fatal("lost rejected image")
	}
	doc.EngineImage = config.EngineRepository + "@sha256:" + strings.Repeat("f", 64)
	save()
	for _, failure := range []struct {
		err  error
		code string
	}{
		{engine.ErrRolledBack, "update_engine_rolled_back"},
		{engine.ErrRollbackFailed, "update_engine_rollback_failed"},
	} {
		apply := m.engine
		m.SetEngine(func(context.Context, string, string, string) error { return failure.err })
		_, err := m.Do(t.Context(), "apply", args)
		m.SetEngine(apply)
		var fault *config.Fault
		if !errors.As(err, &fault) || fault.Code != failure.code {
			t.Fatal("unexpected recovery result", err)
		}
	}
	if _, err := m.Do(t.Context(), "apply", args); err != nil || called != 1 || m.Status()["engine_apply_allowed"] != false || m.Status()["current_engine_image"] != doc.EngineImage {
		t.Fatal("apply", err)
	}
}

func TestRetryDefaultEngineProjection(t *testing.T) {
	m, key := fixture(t)
	doc := document("https://example.invalid/release", []byte("fixture"))
	doc.Version = m.current
	doc.EngineImage = config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	doc.EngineVersion = "2026.12.2"
	current := "2026.12.1"
	m.SetEngineVersion(func() string { return current })
	attempts := 0
	m.SetEngine(func(_ context.Context, image, version, previous string) error {
		attempts++
		if attempts == 1 {
			return errors.New("pull unavailable")
		}
		current = version
		return config.Update(m.root, func(cfg *config.Settings) { cfg.EngineImage = image })
	})
	args := map[string]any{"engine": true, "yes": true, "version": m.current, "engine_version": doc.EngineVersion}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := m.save(state{Phase: "idle", Signed: signed(doc, key)}); err != nil {
			t.Fatal(err)
		}
		if status := m.Status(); status["current_engine_image"] != config.BuiltinEngine || status["engine_apply_allowed"] != true {
			t.Fatal("default lost before retry")
		}
		_, err := m.Do(t.Context(), "apply", args)
		if attempt == 1 {
			if err == nil || m.Status()["current_engine_image"] != config.BuiltinEngine {
				t.Fatal("preflight projection")
			}
		} else if err != nil || attempts != 2 || m.Status()["current_engine_image"] != doc.EngineImage {
			t.Fatal("retry projection", err)
		}
	}
}
