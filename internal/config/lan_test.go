package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLANLegacyPolicy(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "server.pem"), filepath.Join(dir, "key.pem")
	for _, k := range []string{key, cert} {
		raw, _ := json.Marshal(map[string]string{"Listen": "192.168.1.2:443", "cErTiFiCaTe": cert, "KEY": k})
		p, err := ParseLANPolicy(raw)
		if err != nil || p.Listen != "192.168.1.2:443" || p.Certificate != cert || p.Key != k {
			t.Errorf("rejected legacy external policy (combined=%t): %v", cert == k, err)
		}
	}
	for _, bad := range []map[string]string{
		{"Listen": "192.168.1.2:443"},
		{"listen": "192.168.1.2:443", "Listen": "192.168.1.3:443", "key": key, "certificate": cert},
		{"listen": "192.168.1.2:443", "Key": key, "key": key, "certificate": cert},
		{"listen": "192.168.1.2:443", "KEY": key, "unknown": cert},
	} {
		raw, _ := json.Marshal(bad)
		if _, err := ParseLANPolicy(raw); err == nil {
			t.Fatal("ambiguous, unknown or implicit automatic policy accepted")
		}
	}
}

func TestLANInterruptedFirstPublication(t *testing.T) {
	root := t.TempDir()
	if WriteLANIdentity(root, true, make(chan int)) == nil {
		t.Fatal("expected encoding failure")
	}
	if _, err := os.Lstat(filepath.Join(root, "lan-tls")); !os.IsNotExist(err) {
		t.Fatal("failed write published incomplete identity")
	}
	if err := WriteLANIdentity(root, true, "retried"); err != nil {
		t.Fatal(err)
	}
	if WriteLANIdentity(root, true, "replaced") == nil {
		t.Fatal("replaced an existing identity")
	}
	var value string
	if ok, err := ReadLANIdentity(root, &value); !ok || err != nil || value != "retried" {
		t.Fatal("lost first successful publication", err)
	}
}
