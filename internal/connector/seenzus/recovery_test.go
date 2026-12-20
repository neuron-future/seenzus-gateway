package seenzus

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestRestoringAnOlderPortableBaselineCannotReplayControls(t *testing.T) {
	root := t.TempDir()
	c := New(root, nil)
	b := Binding{Broker: "mqtt://localhost", BridgeID: "unit"}
	request := func(key string) command {
		return command{Method: "POST", Path: "/api/services/switch/toggle", MsgID: key, OperationKey: key, Body: object{"entity_id": "switch.fixture"}}
	}
	first, second, pending := request("early"), request("late"), request("interrupted")
	mark := func(q command, complete bool) {
		t.Helper()
		key, reply := c.claim(b, q)
		if reply != nil || key == "" {
			t.Fatal("claim failed")
		}
		if complete && !c.complete(key, outcome{Status: 200, Data: []any{}}) {
			t.Fatal("complete failed")
		}
	}
	mark(first, true)
	portablePath := filepath.Join(root, "private", operationDB)
	baseline, err := os.ReadFile(portablePath)
	if err != nil {
		t.Fatal(err)
	}
	mark(second, true)
	mark(pending, false)
	// A damaged binding cannot supply aliases. Its journal still needs to
	// merge with the restored portable store so later commands stay fenced.
	if err := os.WriteFile(filepath.Join(root, "private", bindingFile), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	// Restore swaps private/, while the live journal stays at its original location.
	if err := os.WriteFile(portablePath, baseline, 0600); err != nil {
		t.Fatal(err)
	}
	if err := SyncOperations(root); err != nil {
		t.Fatal(err)
	}
	verify := func(dir string, q command, want int) {
		t.Helper()
		_, r := New(dir, nil).claim(b, q)
		if r == nil || r.Status != want {
			t.Fatalf("unexpected replay for %s", q.OperationKey)
		}
	}
	verify(root, first, 200)
	verify(root, second, 200)
	verify(root, pending, 409)
	migrated := t.TempDir()
	portable, err := os.ReadFile(portablePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.RestrictDir(filepath.Join(migrated, "private")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(migrated, "private", operationDB), portable, 0600); err != nil {
		t.Fatal(err)
	}
	if err := SyncOperations(migrated); err != nil {
		t.Fatal(err)
	}
	verify(migrated, second, 200)
	verify(migrated, pending, 409)
}

func TestOverloadedCommandGetsCorrelatedRefusal(t *testing.T) {
	queue := make(chan incoming, 1)
	ok := false
	ack := func() { ok = true }
	item := incoming{id: "topic-id", payload: []byte(`{"method":"GET","msgId":"effective-id"}`), ack: ack}
	if enqueue(queue, item) != nil {
		t.Fatal("queue refused an available slot")
	}
	r := enqueue(queue, item)
	if len(queue) != 1 || r == nil {
		t.Fatal("queue capacity exceeded")
	}
	if r.id != "effective-id" || r.status != 429 || r.reason != "command_overload" || ok {
		t.Fatal("incorrect overload handling")
	}
	r.ack()
	if !ok {
		t.Fatal("missing MQTT acknowledgment")
	}
}

func TestPermanentControlKeysBeyondLegacyCapacity(t *testing.T) {
	root := t.TempDir()
	c := New(root, nil)
	b := Binding{Broker: "mqtt://localhost", BridgeID: "fixture"}
	q := command{MsgID: "old", OperationKey: "key", Method: "POST", Path: "/api/services/switch/turn_on", Body: object{"entity_id": "switch.fixture"}}
	key := func(s string) string { return digest([]string{b.Broker, b.TopicRoot, b.BridgeID, b.SourceID, s}) }
	old := record{Fingerprint: digest([]any{q.Method, q.Path, q.Body}), Completed: &outcome{Status: 200, Data: []any{}}, At: time.Now().Add(-400 * 24 * time.Hour)}
	rows := map[string]record{}
	for i := 0; i < 4200; i++ {
		rows[key(strconv.Itoa(i))] = old
	}
	rows[key(q.OperationKey)] = old
	pending := old
	pending.Completed = nil
	rows[key("interrupted")] = pending
	if err := config.WritePrivate(root, operationsFile, rows); err != nil {
		t.Fatal(err)
	}
	if err := SyncOperations(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "private", operationsFile)); !os.IsNotExist(err) {
		t.Fatal("legacy import not finished")
	}
	q.MsgID = "fresh-delivery"
	if _, r := c.claim(b, q); r == nil || r.Status != 200 {
		t.Fatal("completed key expired")
	}
	q.OperationKey = "interrupted"
	if _, r := c.claim(b, q); r == nil || r.Error != "control_outcome_unknown" {
		t.Fatal("pending key expired")
	}
	q.OperationKey = "new-after-4202"
	id, r := c.claim(b, q)
	if id == "" || r != nil || !c.complete(id, outcome{Status: 200, Data: []any{}}) {
		t.Fatal("new command unavailable after legacy capacity")
	}
	q.OperationKey = "key"
	if _, r = c.claim(b, q); r == nil || r.Status != 200 {
		t.Fatal("new key evicted old one")
	}
}

func TestMQTTPacketLimitIncludesCommandTopic(t *testing.T) {
	b := Binding{Broker: "mqtt://localhost", BridgeID: "fixture", TopicRoot: "seenzus/v2"}
	limit := clientOptions(b).MaxIncomingPacketSize
	if limit != maxCommandBytes+1024 || limit <= maxCommandBytes+2+220+8+160+9+160+2 {
		t.Fatal("incorrect preallocation limit")
	}
}
