package hostmap

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	for _, scenario := range []string{"expired", "changed", "conflict", "revoked", "add", "remove"} {
		remove := scenario == "remove"
		next, _ := rewrite(raw, remove)
		lease, err := newWriteLease()
		if err != nil {
			t.Fatal(err)
		}
		defer lease.close()
		script := lease.helperCommand(raw, next, remove)
		if scenario == "revoked" {
			// Pause the isolated helper after the network approval, with
			// both handles open, but before entering its write section.
			script = strings.Replace(script, "$locked = $mutex.WaitOne(10000)", `
            [IO.File]::WriteAllText($path+'.held','held')
            while (![IO.File]::Exists($path+'.resume')) {
                if ($clock.ElapsedMilliseconds -gt 8500) { exit 8 }
                [Threading.Thread]::Sleep(20)
            }
            $locked = $mutex.WaitOne(10000)`, 1)
		}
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
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if scenario == "revoked" {
			until := time.Now().Add(12 * time.Second)
			for {
				if _, err := os.Stat(path + ".held"); err == nil {
					break
				}
				if time.Now().After(until) {
					t.Fatal("helper never reached approved write")
				}
				time.Sleep(20 * time.Millisecond)
			}
			// Simulate the original installer dying while the child survives.
			id := lease.id
			lease.close()
			if err := Revoke(id); err != nil {
				t.Fatal(err)
			}
			if b, e := os.ReadFile(path); e != nil || !bytes.Equal(b, raw) {
				t.Fatal("unexpected write before replay")
			}
			if err := os.WriteFile(path+".resume", nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		e := cmd.Wait()
		out := output.Bytes()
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

// If the child enters Replace first, replay must not observe "absent"
// until that critical section has completed.
func TestR4RevokeWaitsForWriter(t *testing.T) {
	l, err := newWriteLease()
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if state, e := windows.WaitForSingleObject(l.mutex, 1000); e != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatal("writer lock", e)
	}
	done := make(chan error, 1)
	go func() { done <- Revoke(l.id) }()
	select {
	case <-time.After(100 * time.Millisecond):
	case e := <-done:
		windows.ReleaseMutex(l.mutex)
		t.Fatal("replay passed active writer", e)
	}
	if err = windows.ReleaseMutex(l.mutex); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if state, e := windows.WaitForSingleObject(l.grant, 0); e != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatal("grant remained live", e)
	}
	if err = Revoke(l.id); err != nil {
		t.Fatal(err)
	}
	id := l.id
	l.close()
	if err = Revoke(id); err != nil {
		t.Fatal("expired lease", err)
	}
}
