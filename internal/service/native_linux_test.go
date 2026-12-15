package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/backup"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// scripts/verify_m1_linux_owner.py drives these phases with real containers on
// an isolated native Linux volume and checks post-restore broker delivery.
func TestLinuxOwnerBackup(t *testing.T) {
	phase := os.Getenv("SEENZUS_GATEWAY_LINUX_PHASE")
	if phase == "" {
		t.Skip("requires the isolated rootful Docker harness")
	}
	const root = "/gateway"
	const source, target = "27193:27193", "28714:28715"
	owner := engine.DataOwner()
	if owner != source && owner != target {
		t.Fatal("fixture requires its designated non-root identity")
	}
	c := engine.New(root, root+"/deploy", 8123, 1883)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	switch phase {
	case "prepare":
		d, e := config.Defaults()
		if e != nil {
			t.Fatal(e)
		}
		if e = config.Init(root, d); e != nil {
			t.Fatal(e)
		}
		if e = deploy.Materialize(c.Deploy); e != nil {
			t.Fatal(e)
		}
		for _, name := range []string{"mosquitto", "engine"} {
			if e = os.MkdirAll(filepath.Join(root, name), 0700); e != nil {
				t.Fatal(e)
			}
		}
	case "passwords":
		auth, e := brokerCredentials(c)
		if e != nil {
			t.Fatal(e)
		}
		record, e := passwordRecord(auth)
		if e != nil {
			t.Fatal(e)
		}
		cmd := exec.CommandContext(ctx, "sh", "-ec", updatePasswords)
		cmd.Stdin = strings.NewReader(record)
		if e = cmd.Run(); e != nil {
			t.Fatal("broker password setup failed")
		}
	case "onboard":
		if e := c.Onboard(ctx); e != nil {
			t.Fatal("non-root engine initialization:", e)
		}
	case "verify-restored-token":
		if owner != target {
			t.Fatal("expected migration target")
		}
		var before, after struct{ Token string }
		if e := config.ReadPrivate(root, "engine.json", &before); e != nil || before.Token == "" {
			t.Fatal("missing migrated credential")
		}
		if e := c.Onboard(ctx); e != nil {
			t.Fatal("migrated engine could not initialize")
		}
		if e := config.ReadPrivate(root, "engine.json", &after); e != nil || before.Token != after.Token {
			t.Fatal("engine required a replacement credential")
		}
	case "publish", "read":
		auth, e := brokerCredentials(c)
		if e != nil {
			t.Fatal(e)
		}
		opts := mqtt.NewClientOptions().AddBroker("tcp://127.0.0.1:1883").SetUsername(auth.Username).SetPassword(auth.Password).SetClientID("native-owner-test").SetAutoReconnect(false)
		client := mqtt.NewClient(opts)
		token := client.Connect()
		if !token.WaitTimeout(8*time.Second) || token.Error() != nil {
			t.Fatal("authenticated broker connection failed")
		}
		defer client.Disconnect(200)
		const topic = "fixture/backup/owner"
		if phase == "publish" {
			tok := client.Publish(topic, 1, true, "saved")
			if !tok.WaitTimeout(4*time.Second) || tok.Error() != nil {
				t.Fatal("retained publish failed")
			}
			return
		}
		received := make(chan bool, 1)
		tok := client.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) { received <- m.Retained() && string(m.Payload()) == "saved" })
		if !tok.WaitTimeout(4*time.Second) || tok.Error() != nil {
			t.Fatal("subscribe failed")
		}
		select {
		case ok := <-received:
			if !ok {
				t.Fatal("incorrect restored retained state")
			}
		case <-time.After(4 * time.Second):
			t.Fatal("missing retained state")
		}
	case "backup":
		stop := func(context.Context) error { return nil }
		m := backup.New(root, c.Deploy, stop, stop)
		var before = map[string][]byte{}
		probe := filepath.Join(root, "engine", "migration-mode-test")
		if e := os.WriteFile(probe, []byte("fixture data"), 0640); e != nil {
			t.Fatal(e)
		}
		if e := os.Chmod(probe, os.ModeSetuid|os.ModeSetgid|0640); e != nil {
			t.Fatal(e)
		}
		for _, name := range []string{"mosquitto/passwords", "mosquitto/mosquitto.db", "engine/.storage/auth", "private/engine.json"} {
			p := filepath.Join(root, name)
			info, e := os.Stat(p)
			if e != nil {
				t.Fatal(e)
			}
			if info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
				t.Fatalf("wrong owner on %s", name)
			}
			if name == "mosquitto/passwords" && info.Mode().Perm() != 0600 {
				t.Fatal("broker verifier permissions changed")
			}
			before[name], e = os.ReadFile(p)
			if e != nil || len(before[name]) == 0 {
				t.Fatal("cannot read protected data", name)
			}
		}
		v, e := m.Do(ctx, "create", nil)
		if e != nil {
			t.Fatal("backup:", e)
		}
		for name := range before {
			if e = os.WriteFile(filepath.Join(root, name), []byte("fixture-corruption"), 0600); e != nil {
				t.Fatal(e)
			}
		}
		if _, e = m.Do(ctx, "restore", map[string]any{"id": v.(backup.Info).ID, "yes": true}); e != nil {
			t.Fatal("restore:", e)
		}
		for name, want := range before {
			b, e := os.ReadFile(filepath.Join(root, name))
			if e != nil || !bytes.Equal(b, want) {
				t.Fatal("restore mismatch", name)
			}
		}
	case "migrate":
		if owner != target {
			t.Fatal("expected migration target")
		}
		nop := func(context.Context) error { return nil }
		m := backup.New(root, c.Deploy, nop, nop)
		list, e := m.Do(ctx, "list", nil)
		if e != nil || len(list.([]backup.Info)) != 1 {
			t.Fatal("expected one transferred signed archive")
		}
		id := list.([]backup.Info)[0].ID
		args := map[string]any{"id": id, "yes": true}
		keyfile := filepath.Join(root, "backups", ".signing-key")
		key, e := os.ReadFile(keyfile)
		if e != nil || len(key) != 32 {
			t.Fatal("missing migrated signing key")
		}
		if e = os.WriteFile(keyfile, make([]byte, 32), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e = m.Do(ctx, "restore", args); e == nil {
			t.Fatal("restore accepted the wrong migration key")
		}
		if _, e = os.Stat(filepath.Join(root, "engine", "migration-mode-test")); !os.IsNotExist(e) {
			t.Fatal("unauthenticated snapshot changed live data")
		}
		if e = os.WriteFile(keyfile, key, 0600); e != nil {
			t.Fatal(e)
		}
		if _, e = m.Do(ctx, "restore", args); e != nil {
			t.Fatal("cross-UID restore:", e)
		}
		for _, name := range []string{"engine", "engine/.storage/auth", "private", "private/engine.json",
			"mosquitto", "mosquitto/passwords", "mosquitto/mosquitto.db", "engine/migration-mode-test"} {
			st, err := os.Stat(filepath.Join(root, name))
			if err != nil {
				t.Fatal(err)
			}
			id := st.Sys().(*syscall.Stat_t)
			if id.Uid != uint32(os.Geteuid()) || id.Gid != uint32(os.Getegid()) ||
				st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
				t.Fatalf("nonportable ownership or special permissions on %s", name)
			}
			want := map[string]os.FileMode{"private": 0700, "private/engine.json": 0600, "mosquitto/passwords": 0600, "engine/migration-mode-test": 0640}
			if mode, checked := want[name]; checked && st.Mode().Perm() != mode {
				t.Fatalf("unexpected permissions on %s", name)
			}
		}
	case "source-denied":
		if owner != source {
			t.Fatal("expected former owner")
		}
		for _, name := range []string{"private/engine.json", "backups/.signing-key", "mosquitto/passwords"} {
			if _, err := os.ReadFile(filepath.Join(root, name)); !errors.Is(err, os.ErrPermission) {
				t.Fatal("former owner could access migrated data", name)
			}
		}
	default:
		t.Fatal("unknown fixture phase")
	}
}
