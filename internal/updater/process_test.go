package updater

import (
	"context"
	"encoding/hex"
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
)

const childTest = "-test.run=^TestTrialProcess$"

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
		if e = AfterDaemon(t.Context(), root); e != nil {
			t.Fatal(e)
		}
		return
	}
	if role != 'g' && role != 'r' && role != 'f' {
		t.Fatal("unknown image")
	}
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
		if _, e = m.Do(ctx, "rollback", map[string]any{"yes": true}); e != nil {
			t.Fatal(e)
		}
		if e = AfterDaemon(t.Context(), root); e != nil {
			t.Fatal(e)
		}
	}
}
func TestProcessUpgrade(t *testing.T) {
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
			next := append(image[:len(image):len(image)], mode.role)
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
		})
	}
}
