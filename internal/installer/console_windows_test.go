package installer

import (
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/windows"
)

// Exercise the generated WScript action in isolation without registering a
// scheduled task, starting a gateway or connecting to a real Docker engine.
func TestMain(m *testing.M) {
	if os.Getenv("SEENZUS_GATEWAY_LAUNCHER_FIXTURE") == "1" && len(os.Args) == 2 {
		switch os.Args[1] {
		case "__launcher", "__launch-daemon":
			os.Exit(LaunchDaemon())
		case "daemon":
			window, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow").Call()
			if window == 0 {
				os.Exit(37)
			}
			os.Exit(38)
		}
	}
	os.Exit(m.Run())
}

func TestScheduledLauncher(t *testing.T) {
	p := sandbox(t)
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	p.wscript = filepath.Join(system, "wscript.exe")
	if _, err = Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	if err = p.verifyTask([]byte(p.taskXML())); err != nil {
		t.Fatal(err)
	}
	if err = p.verifyTask([]byte(strings.ReplaceAll(p.taskXML(), "LeastPrivilege", "HighestAvailable"))); err == nil {
		t.Fatal("accepted changed principal")
	}
	if err = p.verifyTask([]byte(strings.ReplaceAll(p.taskXML(), "launch.vbs", "foreign.vbs"))); err == nil {
		t.Fatal("accepted foreign task")
	}
	child := daemonCommand(p.binary)
	if !windowsNoConsole(child) || len(child.Args) != 2 || child.Args[1] != "daemon" || child.Path != p.binary {
		t.Fatal("scheduled daemon requires CREATE_NO_WINDOW")
	}
	cmd := exec.CommandContext(t.Context(), p.wscript, "//B", "//NoLogo", p.launcher)
	cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_LAUNCHER_FIXTURE=1", "SEENZUS_GATEWAY_HOME="+p.data)
	config.HideWindow(cmd)
	if err = cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 37 {
		t.Fatalf("launcher did not forward the console-free daemon exit status: %v", err)
	}
}

func TestServiceAccountACL(t *testing.T) {
	h := sha1.New()
	if err := binary.Write(h, binary.LittleEndian, utf16.Encode([]rune(strings.ToUpper(serviceName)))); err != nil {
		t.Fatal(err)
	}
	buf := h.Sum(nil)
	sid := "S-1-5-80"
	for i := 0; i < len(buf); i += 4 {
		sid += fmt.Sprintf("-%d", binary.LittleEndian.Uint32(buf[i:]))
	}
	if sid != config.GatewayServiceSID || serviceAccount != `NT SERVICE\SeenzusGateway` {
		t.Fatal("service account identity changed")
	}
	if _, err := windows.SecurityDescriptorFromString("O:BA" + config.GatewayServiceACL); err != nil {
		t.Fatal(err)
	}
}

func windowsNoConsole(c *exec.Cmd) bool {
	return c.SysProcAttr != nil && c.SysProcAttr.HideWindow && c.SysProcAttr.CreationFlags&0x08000000 != 0
}

func interruptedTask(t *testing.T) plan {
	p := sandbox(t)
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	old, ok, e := p.load()
	if !ok || e != nil {
		t.Fatal("fixture receipt")
	}
	if e = os.Rename(p.binary, p.binary+".prev"); e != nil {
		t.Fatal(e)
	}
	dir := filepath.Join(p.data, "updates")
	if e = config.RestrictDir(dir); e != nil {
		t.Fatal(e)
	}
	journal, _ := json.Marshal(map[string]any{"id": strings.Repeat("a", 64), "previous_sha256": old.SHA256, "sha256": strings.Repeat("b", 64), "version": "2.0.0", "previous_version": "1.0.0", "receipt": true})
	writeFixture(t, filepath.Join(dir, "pending.json"), string(journal))
	writeFixture(t, filepath.Join(dir, "state.json"), `{"transaction":"pending","state":"applying"}`)
	return p
}
func TestInterruptedTask(t *testing.T) {
	for _, action := range []string{"launch", "install", "uninstall", "rollback", "busy", "tampered"} {
		t.Run(action, func(t *testing.T) {
			p := interruptedTask(t)
			switch action {
			case "launch":
				system, e := windows.GetSystemDirectory()
				if e != nil {
					t.Fatal(e)
				}
				cmd := exec.CommandContext(t.Context(), filepath.Join(system, "wscript.exe"), "//B", "//NoLogo", p.launcher)
				cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_LAUNCHER_FIXTURE=1", "SEENZUS_GATEWAY_HOME="+p.data)
				config.HideWindow(cmd)
				if e = cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 37 {
					t.Fatalf("fallback did not launch the restored daemon: %v", e)
				}
			case "install", "uninstall":
				p.Uninstall = action == "uninstall"
				if _, e := Run(t.Context(), p.Options); e != nil {
					t.Fatal(e)
				}
			case "rollback":
				if ok, e := updater.OfflineRollback(p.data, p.binary); !ok || e != nil {
					t.Fatal(e)
				}
			case "busy", "tampered":
				if action == "busy" {
					l := flock.New(filepath.Join(p.data, ".daemon.lock"))
					if e := l.Lock(); e != nil {
						t.Fatal(e)
					}
					defer l.Unlock()
				} else {
					writeFixture(t, p.binary+".prev", "tampered")
				}
				if _, e := Run(t.Context(), p.Options); e == nil {
					t.Fatal("unsafe recovery")
				}
				absent(t, p.binary)
				if !updater.HasPending(p.data) {
					t.Fatal("pending removed")
				}
				return
			}
			if updater.HasPending(p.data) {
				t.Fatal("pending not cleared")
			}
			if p.Uninstall {
				absent(t, p.binary)
				return
			}
			r, ok, e := p.load()
			b, err := os.ReadFile(p.binary)
			if e != nil || err != nil || !ok || r.SHA256 != digest(b) {
				t.Fatal("inconsistent restored receipt")
			}
		})
	}
}
