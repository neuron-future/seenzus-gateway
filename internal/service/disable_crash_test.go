package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/daemon"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
	"github.com/neuron-future/seenzus-gateway/internal/service"
)

// During this test alone, a copy of the test executable interposes one Docker
// call in a separate daemon process. All earlier commands reach real Docker.
// Killing the parent at this boundary prevents deferred rollback or commits.
func TestMain(m *testing.M) {
	real := os.Getenv("SEENZUS_GATEWAY_TEST_REAL_DOCKER")
	if real != "" && strings.EqualFold(strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"), "docker") {
		args := os.Args[1:]
		if len(args) > 0 && args[0] == "compose" && slices.Contains(args, "rm") && args[len(args)-1] == "mosquitto" {
			parent, err := os.FindProcess(os.Getppid())
			if err != nil || parent.Kill() != nil {
				os.Exit(3)
			}
			os.Exit(0)
		}
		cmd := exec.Command(real, args...)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestDisableCrashDaemon(t *testing.T) {
	root := os.Getenv("SEENZUS_GATEWAY_TEST_DAEMON_ROOT")
	if root == "" {
		t.Skip("subprocess helper")
	}
	if err := daemon.Run(t.Context(), root, false); err != nil {
		t.Fatal(err)
	}
}

func testPort(t *testing.T) int {
	t.Helper()
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestInterruptedDisableRestart(t *testing.T) {
	if os.Getenv("SEENZUS_GATEWAY_TEST_ENGINE") != "1" {
		t.Skip("set SEENZUS_GATEWAY_TEST_ENGINE=1 to use local Docker images")
	}
	root := t.TempDir()
	bin := t.TempDir()
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	stub := "docker"
	if runtime.GOOS == "windows" {
		stub += ".exe"
	}
	if e = os.Link(exe, filepath.Join(bin, stub)); e != nil {
		t.Fatal(e)
	}
	real, e := engine.DockerPath()
	if e != nil {
		t.Fatal(e)
	}
	settings := config.Settings{Listen: "127.0.0.1:" + strconv.Itoa(testPort(t)), EnginePort: testPort(t), BrokerPort: testPort(t), Desired: true}
	if e = config.Init(root, settings); e != nil {
		t.Fatal(e)
	}
	deployPath := filepath.Join(root, "deploy")
	if e = deploy.Materialize(deployPath); e != nil {
		t.Fatal(e)
	}
	var auth config.Auth
	if e = config.ReadPrivate(root, "daemon.json", &auth); e != nil {
		t.Fatal(e)
	}
	c := engine.New(root, deployPath, settings.EnginePort, settings.BrokerPort)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	t.Cleanup(func() {
		ctx, end := context.WithTimeout(context.Background(), time.Minute)
		defer end()
		if err := c.Down(ctx); err != nil {
			t.Error("cleanup", err)
		}
	})
	// Every subprocess is either reaped by Wait or terminated by the deferred cleanup.
	start := func(inject bool) (*exec.Cmd, chan error) {
		child := exec.CommandContext(ctx, exe, "-test.run=^TestDisableCrashDaemon$")
		child.Env = append(os.Environ(), "SEENZUS_GATEWAY_TEST_DAEMON_ROOT="+root)
		if inject {
			child.Env = append(child.Env, "SEENZUS_GATEWAY_TEST_REAL_DOCKER="+real, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { defer close(done); done <- child.Wait() }()
		t.Cleanup(func() { _ = child.Process.Kill(); <-done })
		return child, done
	}
	cli := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: time.Minute}
	defer cli.CloseIdleConnections()
	call := func(action, body string) (bool, error) {
		method := "POST"
		if body == "" {
			method = "GET"
		}
		req, e := http.NewRequestWithContext(ctx, method, "http://"+settings.Listen+"/v1/"+action, strings.NewReader(body))
		if e != nil {
			return false, e
		}
		req.Header.Set("Authorization", "Bearer "+auth.Admin)
		res, e := cli.Do(req)
		if e != nil {
			return false, e
		}
		defer res.Body.Close()
		var envelope struct {
			Ok bool `json:"ok"`
		}
		if e = json.NewDecoder(res.Body).Decode(&envelope); e != nil {
			return false, e
		}
		return envelope.Ok, nil
	}
	waitAPI := func() {
		t.Helper()
		for ctx.Err() == nil {
			if ok, _ := call("service/list", ""); ok {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatal("daemon startup timeout")
	}
	_, crashed := start(true)
	waitAPI()
	if ok, e := call("service/enable", `{"id":"mosquitto"}`); e != nil || !ok {
		t.Fatal("initial MQTT activation failed")
	}
	state, e := c.Services()
	if e != nil {
		t.Fatal(e)
	}
	id := state["mosquitto"].EntryID
	if !state["mosquitto"].Enabled || id == "" {
		t.Fatal("fixture service not enabled")
	}
	if ok, e := call("service/disable", `{"id":"mosquitto"}`); ok || e == nil {
		t.Fatal("daemon acknowledged injected interruption")
	}
	select {
	case err := <-crashed:
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal("daemon was not terminated")
		}
	case <-ctx.Done():
		t.Fatal("daemon crash timeout")
	}
	state, e = c.Services()
	if e != nil {
		t.Fatal(e)
	}
	if st := state["mosquitto"]; !st.DisablePending || !st.Enabled || st.EntryID != id {
		t.Fatal("durable pre-commit intent missing")
	}
	m, e := flow.Find(ctx, c, id)
	if e != nil || m["disabled_by"] != "user" {
		t.Fatal("crash did not occur after the engine entry was disabled")
	}
	running, e := c.ServiceRunning(ctx, "mosquitto")
	if e != nil || !running {
		t.Fatal("broker should still be running at crash boundary")
	}
	t.Log("daemon killed after durable entry disable, before broker stop and enabled=false commit")
	_, _ = start(false)
	waitAPI()
	state, e = c.Services()
	if e != nil {
		t.Fatal(e)
	}
	if st := state["mosquitto"]; st.DisablePending || st.Enabled || st.EntryID != id {
		t.Fatal("startup did not commit the interrupted deactivation")
	}
	running, e = c.ServiceRunning(ctx, "mosquitto")
	if e != nil || running {
		t.Fatal("startup left broker running")
	}
	m, e = flow.Find(ctx, c, id)
	if e != nil || m["disabled_by"] != "user" || m["state"] == "loaded" {
		t.Fatal("startup left the entry active")
	}
	if e = service.Recover(ctx, c); e != nil {
		t.Fatal("repeat recovery", e)
	}
	if ok, e := call("service/enable", `{"id":"mosquitto"}`); e != nil || !ok {
		t.Fatal("could not re-enable recovered service")
	}
	state, e = c.Services()
	if e != nil || !state["mosquitto"].Enabled || state["mosquitto"].EntryID != id {
		t.Fatal("did not reuse the managed entry")
	}
	t.Log("fresh daemon stopped broker, retained the disabled entry and committed enabled=false; replay and re-enable preserved ownership")
}
