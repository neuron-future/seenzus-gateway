package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBrokerPolicy(t *testing.T) {
	root := t.TempDir()
	if err := Materialize(root); err != nil {
		t.Fatal(err)
	}
	if err := VerifyBroker(root); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"compose.mosquitto.yml", "compose.full.yml"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || !strings.Contains(string(data), "${SEENZUS_GATEWAY_MQTT_BIND:-127.0.0.1}:${SEENZUS_GATEWAY_MQTT_PORT:-1883}:1883") {
			t.Fatal("loopback default", name)
		}
	}
	path := filepath.Join(root, "mosquitto", "mosquitto.conf")
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "allow_anonymous false") || !strings.Contains(string(raw), "password_file /mosquitto/data/passwords") {
		t.Fatal("missing authentication policy")
	}
	if err = os.WriteFile(path, []byte("# synthetic modified template"), 0600); err != nil {
		t.Fatal(err)
	}
	if VerifyBroker(root) == nil {
		t.Fatal("modified broker policy accepted")
	}
}
