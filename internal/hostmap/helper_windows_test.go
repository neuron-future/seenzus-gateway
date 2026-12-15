package hostmap

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestHelperRoundTrip(t *testing.T) {
	// Never invoke runas or resolve a system hosts path in a test.
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture")
	raw := []byte("\xef\xbb\xbf# original\r\n127.0.0.1 localhost")
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"expired", "changed", "conflict", "add", "remove"} {
		remove := scenario == "remove"
		next, _ := rewrite(raw, remove)
		script := helperCommand(raw, next, remove)
		if !remove {
			listener, e := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if e != nil {
				t.Fatal(e)
			}
			defer listener.Close()
			gate := &recheck{listener: listener, snapshot: "test", expires: time.Now().Add(time.Minute)}
			if scenario == "expired" {
				gate.expires = time.Now().Add(-time.Second)
			}
			script = gate.directive() + script
			go gate.confirm(t.Context(), func() (string, error) {
				if scenario == "changed" {
					return "other", nil
				}
				return "test", nil
			}, func(context.Context) bool { return scenario != "conflict" })
		}
		start := strings.Index(script, "$path = ")
		end := strings.Index(script, "function Check-Location")
		if start < 0 || end <= start {
			t.Fatal("missing fixture insertion")
		}
		script = script[:start] + "$path = [Environment]::GetEnvironmentVariable('SEENZUS_GATEWAY_TEST_FILE')\n" + script[end:]
		if strings.Contains(script, "SystemDirectory") || strings.Contains(script, "drivers") {
			t.Fatal("unsafe test helper")
		}
		cmd := exec.Command(filepath.Join(sys, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script)
		cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_TEST_FILE="+path, "PSModuleAnalysisCachePath=NUL")
		out, e := cmd.CombinedOutput()
		if scenario != "add" && !remove {
			if e == nil || cmd.ProcessState.ExitCode() != 4 {
				t.Fatalf("unexpected recheck %s %s", scenario, out)
			}
			next = raw
		} else if e != nil {
			t.Fatalf("helper %v %v %s", remove, e, out)
		}
		got, e := os.ReadFile(path)
		if e != nil || !bytes.Equal(next, got) {
			t.Fatal("unexpected bytes")
		}
		raw = next
	}
}
