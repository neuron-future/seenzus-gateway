package seenzus

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Optionally exercise real retained storage and acknowledgements using a dedicated
// loopback broker. The proxy simulates losing only this connector's transport.
func TestLocalBrokerRetirementAfterOfflineRestart(t *testing.T) {
	raw := os.Getenv("SEENZUS_GATEWAY_TEST_BROKER")
	if raw == "" {
		t.Skip("set SEENZUS_GATEWAY_TEST_BROKER to a dedicated loopback mqtt:// address")
	}
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "mqtt" || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("test requires a loopback TCP broker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	prefix := "seenzus-gateway-contract/" + uuid()
	direct, _ := binding(object{"broker": raw, "bridge_id": "fixture", "topic_root": prefix})
	observer := mqtt.NewClient(clientOptions(direct).SetClientID("observe-" + uuid()))
	if !wait(ctx, observer.Connect()) {
		t.Fatal("test broker unavailable")
	}
	defer observer.Disconnect(100)
	topics := routes(direct)
	for _, suffix := range []string{"presence", "catalog"} {
		if !publish(ctx, observer, topics.path(suffix), true, object{"fixture": true}) {
			t.Fatal("could not seed retained data")
		}
		defer func() { observer.Publish(topics.path(suffix), 1, true, []byte{}).WaitTimeout(time.Second) }()
	}
	countRetained := func() int {
		t.Helper()
		var count atomic.Int32
		barrier := make(chan struct{}, 1)
		sub := topics.path("#")
		if !wait(ctx, observer.Subscribe(sub, 1, func(_ mqtt.Client, m mqtt.Message) {
			if m.Retained() {
				count.Add(1)
			}
			if m.Topic() == topics.path("barrier") {
				barrier <- struct{}{}
			}
		})) {
			t.Fatal("subscribe failed")
		}
		if !wait(ctx, observer.Publish(topics.path("barrier"), 1, false, "ok")) {
			t.Fatal("barrier failed")
		}
		select {
		case <-barrier:
		case <-ctx.Done():
			t.Fatal("barrier timeout")
		}
		if !wait(ctx, observer.Unsubscribe(sub)) {
			t.Fatal("unsubscribe failed")
		}
		return int(count.Load())
	}
	if countRetained() != 2 {
		t.Fatal("expected two old retained messages")
	}
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var online atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			client, err := proxy.Accept()
			if err != nil {
				return
			}
			if !online.Load() {
				client.Close()
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer client.Close()
				up, e := net.DialTimeout("tcp", u.Host, time.Second)
				if e != nil {
					return
				}
				defer up.Close()
				done := make(chan struct{})
				go func() { _, _ = io.Copy(up, client); up.Close(); close(done) }()
				_, _ = io.Copy(client, up)
				client.Close()
				<-done
			}()
		}
	}()
	defer func() { proxy.Close(); wg.Wait() }()
	root := t.TempDir()
	if err = config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	con := New(root, nil)
	args := object{"manual": true, "broker": "mqtt://" + proxy.Addr().String(), "bridge_id": "fixture", "topic_root": prefix}
	if _, err = con.Do(ctx, "bind", args); err != nil {
		t.Fatal(err)
	}
	_, err = con.Do(ctx, "unbind", object{"yes": true})
	var fault *config.Fault
	if !errors.As(err, &fault) || fault.Code != "cleanup_pending" || fault.Exit != 4 {
		t.Fatal("offline unbind reported success")
	}
	status, err := con.Do(ctx, "status", nil)
	if err != nil || obj(status)["pending_cleanup"] != true || obj(status)["bound"] != true || countRetained() != 2 {
		t.Fatal("lost the cleanup obligation")
	}
	if _, err = con.Do(ctx, "bind", args); err == nil {
		t.Fatal("pending retirement allowed another binding")
	}
	online.Store(true)
	// A new process must perform both tombstones without resuming subscriptions or presence.
	restarted := New(root, nil)
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { restarted.Run(run); close(done) }()
	defer func() { stop(); <-done }()
	for {
		v, err := restarted.Do(ctx, "status", nil)
		if err != nil {
			t.Fatal(err)
		}
		if obj(v)["bound"] == false && obj(v)["pending_cleanup"] == false {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("retirement did not resume")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if countRetained() != 0 {
		t.Fatal("retained records survived successful unbind")
	}
}
