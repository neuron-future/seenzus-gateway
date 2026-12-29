package updater

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const childTest = "-test.run=^TestTrialProcess$"

const full034SHA = "e76ce90982b5e2d2091d775710b3636a9a0f8dec2f3229fdf7cdb4fc83b73100"

func checkOriginalTemplates(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "deploy")
	full, err := os.ReadFile(filepath.Join(dir, "compose.full.yml"))
	if err != nil || sum(full) != full034SHA {
		t.Fatal("0.3.4 would reject compose.full.yml", err)
	}
	for _, machine := range []bool{false, true} {
		if err := deploy.CheckReleaseTemplates(dir, machine); err != nil {
			t.Fatal(err)
		}
	}
}

// Build a real successor with different embedded bytes even when the
// checkout still ships 0.3.4. Only the child uses the Go build overlay.
func successorImage(t *testing.T, full []byte) []byte {
	t.Helper()
	dir := t.TempDir()
	src, err := filepath.Abs("../../deploy/compose.full.yml")
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "compose.full.yml")
	overlay := filepath.Join(dir, "overlay.json")
	spec, _ := json.Marshal(map[string]any{"Replace": map[string]string{src: replacement}})
	next := bytes.Replace(full, []byte("seenzus-gateway:0.3.4"), []byte("seenzus-gateway:next"), 1)
	for path, data := range map[string][]byte{replacement: next, overlay: spec} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "successor.exe")
	cmd := exec.CommandContext(t.Context(), "go", "test", "-c", "-overlay", overlay, "-o", bin, ".")
	config.HideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile successor: %v %s", err, out)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Use separate, executable copies of the test program. Each has a different
// hash and an embedded fixture role. No production binary has a test switch.
func TestTrialProcess(t *testing.T) {
	if os.Getenv("SEENZUS_GATEWAY_PROCESS_FIXTURE") != "update-trial" {
		return
	}
	root := os.Getenv("SEENZUS_GATEWAY_HOME")
	file, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	image, e := os.ReadFile(file)
	if e != nil {
		t.Fatal(e)
	}
	role := image[len(image)-1]
	if role == 'x' {
		os.Exit(41)
	}
	if role == 'h' {
		time.Sleep(time.Minute)
		os.Exit(42)
	}
	key, e := os.ReadFile(filepath.Join(root, "public.fixture"))
	if e != nil {
		t.Fatal(e)
	}
	publicKeyHex = hex.EncodeToString(key)
	config.BuildVersion = "1.0.0"
	if role == 'g' || role == 'r' || role == 'f' {
		config.BuildVersion = "2.0.0"
	}
	if e = Recover(root); e != nil {
		t.Fatal(e)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	m := New(root, stop)
	if m.mode != "native" {
		t.Fatal("test install not writable")
	}
	m.startArgs = []string{childTest}
	m.window = 10 * time.Second
	if os.Getenv("SEENZUS_GATEWAY_FIXTURE_TIMEOUT") == "short" {
		m.window = time.Second
	}
	if role == '1' {
		s, _ := m.snapshot()
		if s.Phase == "rolled_back" {
			checkOriginalTemplates(t, root)
			if e = os.WriteFile(filepath.Join(root, "old.started"), []byte("ok"), 0600); e != nil {
				t.Fatal(e)
			}
			return
		}
		if _, e = m.Do(ctx, "apply", map[string]any{"yes": true, "version": "2.0.0"}); e != nil {
			t.Fatal(e)
		}
		if ctx.Err() == nil {
			t.Fatal("old daemon not asked to drain")
		}
		if os.Getenv("SEENZUS_GATEWAY_FIXTURE_LEGACY") == "1" {
			// 0.3.4 wrote a pending transaction without a template backup.
			s, _ = m.snapshot()
			s.TrialTemplates = nil
			if e = m.save(s); e != nil {
				t.Fatal(e)
			}
		}
		if e = AfterDaemon(t.Context(), root); e != nil {
			t.Fatal(e)
		}
		return
	}
	if role != 'g' && role != 'r' && role != 'f' {
		t.Fatal("unknown image")
	}
	if e = PrepareTemplates(root); e != nil {
		t.Fatal(e)
	}
	checkOriginalTemplates(t, root)
	cfg, e := config.Load(root)
	if e != nil {
		t.Fatal(e)
	}
	l, e := net.Listen("tcp", cfg.Listen)
	if e != nil {
		t.Fatal(e)
	}
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(200)
		if role == 'f' {
			m.Healthy() // A stray local signal cannot override ready=false.
			_ = json.NewEncoder(w).Encode(map[string]any{"version": config.BuildVersion, "ready": false})
			_ = os.WriteFile(filepath.Join(root, "not-ready"), []byte("served"), 0600)
			return
		}
		m.Healthy()
		_ = json.NewEncoder(w).Encode(map[string]any{"version": config.BuildVersion, "ready": true})
	})}
	go server.Serve(l)
	defer server.Close()
	if role == 'f' {
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(filepath.Join(root, "not-ready")); err == nil {
					time.Sleep(400 * time.Millisecond)
					stop()
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		if m.confirm(ctx) {
			t.Fatal("committed before managed startup")
		}
		os.Exit(43)
	}
	if !m.confirm(ctx) {
		t.Fatal("new image did not confirm health")
	}
	if role == 'r' {
		path := filepath.Join(root, "deploy", "compose.full.yml")
		full, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(full, []byte("seenzus-gateway:next")) {
			t.Fatal("committed successor did not refresh template", err)
		}
		changed := bytes.Clone(full)
		changed[0] ^= 1
		if err := os.WriteFile(path, changed, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Do(ctx, "rollback", map[string]any{"yes": true}); err == nil || HasPending(root) {
			t.Fatal("rollback accepted a modified template")
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, changed) {
			t.Fatal("rollback overwrote a modified template", err)
		}
		if err := os.WriteFile(path, full, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "refreshed"), full, 0600); err != nil {
			t.Fatal(err)
		}
		if _, e = m.Do(ctx, "rollback", map[string]any{"yes": true}); e != nil {
			t.Fatal(e)
		}
		if e = AfterDaemon(t.Context(), root); e != nil {
			t.Fatal(e)
		}
	}
}
func TestProcessUpgrade(t *testing.T) {
	files, e := deploy.ManagedTemplates()
	if e != nil {
		t.Fatal(e)
	}
	full := bytes.ReplaceAll(files["compose.full.yml"], []byte("\r\n"), []byte("\n"))
	full = regexp.MustCompile(`seenzus-gateway:[0-9.]+`).ReplaceAllLiteral(full, []byte("seenzus-gateway:0.3.4"))
	files["compose.full.yml"] = full
	var successor []byte
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	image, e := os.ReadFile(exe)
	if e != nil {
		t.Fatal(e)
	}
	for _, mode := range []struct {
		name string
		role byte
	}{{"healthy", 'g'}, {"supervised-rollback", 'r'}, {"wrong-version", 'v'}, {"startup-failure", 'f'}, {"crash", 'x'}, {"timeout", 'h'}} {
		t.Run(mode.name, func(t *testing.T) {
			m, key := fixture(t)
			t.Setenv("SEENZUS_GATEWAY_CONTAINER", "")
			t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
			t.Setenv("SEENZUS_GATEWAY_TLS_KEY", "")
			l, e := net.Listen("tcp4", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			addr := l.Addr().String()
			l.Close()
			if e = config.Update(m.root, func(c *config.Settings) { c.Listen = addr }); e != nil {
				t.Fatal(e)
			}
			old := append(image[:len(image):len(image)], '1')
			base := image
			if mode.role == 'r' || mode.role == 'f' {
				if successor == nil {
					successor = successorImage(t, full)
				}
				base = successor
			}
			next := append(base[:len(base):len(base)], mode.role)
			dir := filepath.Join(m.root, "deploy")
			if e = deploy.Materialize(dir); e != nil {
				t.Fatal(e)
			}
			if e = os.WriteFile(filepath.Join(dir, "compose.full.yml"), full, 0600); e != nil {
				t.Fatal(e)
			}
			checkOriginalTemplates(t, m.root)
			doc := document("https://example.invalid/binary", next)
			bin := m.exe
			receipt, _ := json.Marshal(map[string]any{"Data": m.root, "Binary": bin, "Mode": "task", "Scope": "user", "SHA256": sum(old), "Hosts": true})
			for name, data := range map[string][]byte{bin: old, bin + ".install.json": receipt, filepath.Join(m.root, "public.fixture"): m.key} {
				if e = os.WriteFile(name, data, 0755); e != nil {
					t.Fatal(e)
				}
			}
			preserve := map[string]string{}
			for _, name := range []string{"config.json", "private/daemon.json"} {
				b, e := os.ReadFile(filepath.Join(m.root, name))
				if e != nil {
					t.Fatal(e)
				}
				preserve[name] = sum(b)
			}
			d, e := m.stage(doc.Version, true)
			if e != nil {
				t.Fatal(e)
			}
			if e = atomicBytes(d, "payload", next); e != nil {
				t.Fatal(e)
			}
			d.Close()
			if e = m.save(state{Phase: "ready", Signed: signed(doc, key)}); e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, childTest)
			cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_HOME="+m.root, "SEENZUS_GATEWAY_PROCESS_FIXTURE=update-trial")
			if mode.role == 'r' {
				cmd.Env = append(cmd.Env, "SEENZUS_GATEWAY_FIXTURE_LEGACY=1")
			}
			if mode.role == 'h' {
				cmd.Env = append(cmd.Env, "SEENZUS_GATEWAY_FIXTURE_TIMEOUT=short")
			}
			config.HideWindow(cmd)
			if output, e := cmd.CombinedOutput(); e != nil {
				t.Fatalf("fixture %v %s", e, output)
			}
			if mode.role == 'f' {
				if _, err := os.Stat(filepath.Join(m.root, "not-ready")); err != nil {
					t.Fatal("never served ready=false")
				}
			}
			if mode.role == 'r' {
				got, err := os.ReadFile(filepath.Join(m.root, "refreshed"))
				if err != nil || !bytes.Contains(got, []byte("seenzus-gateway:next")) {
					t.Fatal("never reached post-refresh rollback", err)
				}
				t.Logf("successor refreshed compose.full.yml to %s and rejected a one-byte edit", sum(got))
			}
			s, e := m.loadState()
			if e != nil {
				t.Fatal(e)
			}
			expected := sum(old)
			if mode.role == 'g' {
				expected = sum(next)
				if s.Transaction != "committed" || s.LastGood != "2.0.0" || s.Previous == nil || s.Previous.PreviousSHA != sum(old) {
					t.Fatal("missing commit or backup")
				}
			} else {
				if s.Phase != "rolled_back" || !s.blocked(doc.Version) {
					t.Fatal("failure not quarantined")
				}
				if _, e = os.Stat(filepath.Join(m.root, "old.started")); e != nil {
					t.Fatal("old executable was not relaunched")
				}
				m.runningSHA = sum(old)
				s.Phase = "ready"
				s.Signed = signed(doc, key)
				if e = m.save(s); e != nil {
					t.Fatal(e)
				}
				if _, e = m.Do(t.Context(), "apply", map[string]any{"yes": true}); e == nil {
					t.Fatal("re-applied failed version")
				}
			}
			if _, e = m.pending(); !os.IsNotExist(e) {
				t.Fatal("pending not removed")
			}
			i, e := m.installation(false)
			if e != nil {
				t.Fatal(e)
			}
			values, sha, e := i.receipt(m.root)
			if e != nil || sha != expected || string(values["Hosts"]) != "true" || !match(i.Root, i.name, expected) {
				t.Fatal("receipt or executable inconsistent")
			}
			i.close()
			for name, sha := range preserve {
				b, e := os.ReadFile(filepath.Join(m.root, name))
				if e != nil || sum(b) != sha {
					t.Fatal("gateway configuration changed")
				}
			}
			t.Logf("%s/%s %s, executable and receipt SHA-256 match, config intact", runtime.GOOS, runtime.GOARCH, s.Transaction)
			if mode.role == 'g' {
				m.current = "2.0.0"
				m.runningSHA = sum(next)
				m.show(s)
				if _, e = m.Do(t.Context(), "rollback", map[string]any{"yes": true}); e != nil {
					t.Fatalf("manual rollback: %#v", e)
				}
				handoffs.Delete(m.root)
				restored, e := os.ReadFile(bin)
				if e != nil || sum(restored) != sum(old) {
					t.Fatal("manual rollback")
				}
			}
			checkOriginalTemplates(t, m.root)
			for path, want := range files {
				got, err := os.ReadFile(filepath.Join(dir, path))
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("rollback did not restore %s: %v", path, err)
				}
			}
			if got, err := os.ReadFile(bin + ".install.json"); err != nil || !bytes.Equal(got, receipt) {
				t.Fatal("rollback did not restore original receipt", err)
			}
			t.Logf("rollback verified %d templates including 0.3.4 %s, original receipt and executable", len(files), full034SHA)
		})
	}
}
