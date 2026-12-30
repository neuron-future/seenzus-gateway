package config

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOwnerNameAndApproval(t *testing.T) {
	root := t.TempDir()
	if err := Init(root, Settings{Listen: "127.0.0.1:12345", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	code, err := IssueOwnerCode(root)
	if err != nil {
		t.Fatal(err)
	}
	pw := "valid passphrase"
	for _, name := range []string{"", "2foo", " foo", "a/b", "äbc", "a\n", strings.Repeat("A", 33)} {
		if AuthenticateOwner(root, name, pw, code, true) == nil {
			t.Fatal("accepted invalid account")
		}
	}
	name := "B._-" + strings.Repeat("a", 28)
	for _, bad := range []string{"123456", code[:5] + "-" + code[5:]} {
		if AuthenticateOwner(root, name, pw, bad, true) == nil {
			t.Fatal("accepted malformed code")
		}
	}
	if err := AuthenticateOwner(root, name, pw, " "+strings.ToLower(code)+" ", true); err != nil {
		t.Fatal(err)
	}
	if AuthenticateOwner(root, name, pw, "", false) != nil || AuthenticateOwner(root, strings.ToLower(name), pw, "", false) == nil || AuthenticateOwner(root, "owner", pw, "", false) == nil {
		t.Fatal("stored username not enforced")
	}
}

func TestOwnerLegacyIdentity(t *testing.T) {
	root := t.TempDir()
	if err := Init(root, Settings{Listen: "127.0.0.1:12345", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	s, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	pw := "legacy passphrase"
	o := ownerRecord{Install: s.InstallID, Scheme: ownerKDF, Salt: make([]byte, 16)}
	o.Verifier, err = deriveOwner(pw, o.Salt)
	if err != nil || atomicJSON(filepath.Join(root, ownerFile), o) != nil {
		t.Fatal("legacy fixture")
	}
	if AuthenticateOwner(root, "owner", pw, "", false) != nil || AuthenticateOwner(root, "other", pw, "", false) == nil {
		t.Fatal("legacy owner login")
	}
	o.Username = "wrong name"
	if atomicJSON(filepath.Join(root, ownerFile), o) != nil {
		t.Fatal("corrupt fixture")
	}
	if _, _, err := OwnerState(root); err == nil {
		t.Fatal("corrupt name treated as unclaimed")
	}
}

func TestOwnerClaimOnceAndPersist(t *testing.T) {
	var previous ownerRecord
	for _, legacy := range []bool{false, true} {
		root := t.TempDir()
		if e := Init(root, Settings{Listen: "127.0.0.1:12345", EnginePort: 2, BrokerPort: 3}); e != nil {
			t.Fatal(e)
		}
		if legacy {
			if err := Update(root, func(s *Settings) { s.OwnerSetup = false; s.Connectors = []string{"fixture"} }); err != nil {
				t.Fatal(err)
			}
			if err := WritePrivate(root, "seenzus-binding.json", map[string]string{"bridge": "test"}); err != nil {
				t.Fatal(err)
			}
		}
		before, _ := os.ReadFile(filepath.Join(root, "config.json"))
		auth, _ := os.ReadFile(filepath.Join(root, "private", "daemon.json"))
		password := "long isolated fixture password"
		setup := func(code string) error { return AuthenticateOwner(root, "owner", password, code, true) }
		if setup("") == nil {
			t.Fatal("unapproved claim")
		}
		old, e := IssueOwnerCode(root)
		if e != nil {
			t.Fatal(e)
		}
		active, e := IssueOwnerCode(root)
		if e != nil {
			t.Fatal(e)
		}
		if setup(old) == nil || AuthenticateOwner(root, "owner", "short", active, true) == nil {
			t.Fatal("superseded or weak")
		}
		var group sync.WaitGroup
		var wins atomic.Int32
		for i := 0; i < 8; i++ {
			group.Add(1)
			go func() {
				defer group.Done()
				if setup(active) == nil {
					wins.Add(1)
				}
			}()
		}
		group.Wait()
		if wins.Load() != 1 || setup(active) == nil {
			t.Fatal("claim was not atomic")
		}
		if _, err := IssueOwnerCode(root); err == nil {
			t.Fatal("second window")
		}
		if AuthenticateOwner(root, "owner", password, "", false) != nil || AuthenticateOwner(root, "owner", password+"!", "", false) == nil || AuthenticateOwner(root, "other", password, "", false) == nil {
			t.Fatal("authentication")
		}
		record, e := readOwner(root)
		if e != nil || record.Scheme != ownerKDF || bytes.Equal(previous.Salt, record.Salt) || bytes.Equal(previous.Verifier, record.Verifier) {
			t.Fatal("verifier")
		}
		previous = record
		path := filepath.Join(root, ownerFile)
		raw, _ := os.ReadFile(path)
		if bytes.Contains(raw, []byte(password)) || bytes.Contains(raw, []byte(active)) {
			t.Fatal("plaintext stored")
		}
		if st, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0600 {
			t.Fatal("owner permissions")
		}
		after, _ := os.ReadFile(filepath.Join(root, "config.json"))
		creds, _ := os.ReadFile(filepath.Join(root, "private", "daemon.json"))
		if !bytes.Equal(before, after) || !bytes.Equal(auth, creds) {
			t.Fatal("existing settings or credentials changed")
		}
		if legacy {
			var b map[string]string
			if ReadPrivate(root, "seenzus-binding.json", &b) != nil || b["bridge"] != "test" {
				t.Fatal("binding changed")
			}
		}
	}
}

func TestOwnerExpiredAndCorrupt(t *testing.T) {
	root := t.TempDir()
	if err := Init(root, Settings{Listen: "127.0.0.1:12345", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	code, err := IssueOwnerCode(root)
	if err != nil {
		t.Fatal(err)
	}
	record, err := readOwner(root)
	if err != nil {
		t.Fatal(err)
	}
	record.Until = time.Now().Add(-time.Minute)
	path := filepath.Join(root, ownerFile)
	if atomicJSON(path, record) != nil || AuthenticateOwner(root, "owner", "example long password", code, true) == nil {
		t.Fatal("expired")
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = IssueOwnerCode(root); err == nil {
		t.Fatal("corrupt storage must fail closed")
	}
}

func TestLANListen(t *testing.T) {
	for _, v := range []string{"0.0.0.0:9792", "8.8.8.8:9792", "127.0.0.1:9792", "[::]:9792", "host:9792", "192.168.1.101:0", "192.168.1.101:0999"} {
		if _, err := LANListen(v); err == nil {
			t.Fatal(v)
		}
	}
	for _, v := range []string{"192.168.1.101:9792", "192.168.1.101:9793", "[fd00::1]:443"} {
		if _, err := LANListen(v); err != nil {
			t.Fatal(v)
		}
	}
}

func TestOwnerPrestage(t *testing.T) {
	root := t.TempDir()
	if _, err := IssueOwnerCode(root); err == nil {
		t.Fatal("uninitialized root")
	}
	if err := os.WriteFile(filepath.Join(root, "web-lan.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Init(root, Settings{Listen: "127.0.0.1:12345", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	if s, e := Load(root); e != nil || !s.OwnerSetup {
		t.Fatal("expected first setup")
	}
	if c, p, e := OwnerState(root); e != nil || c || p {
		t.Fatal("pre-staging cannot authorize setup")
	}
}

func TestOwnerOfflineSeedIntegrity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "headless")
	if _, err := PrepareOwner(root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ownerFile)
	var seed ownerRecord
	if err := load(path, &seed); err != nil {
		t.Fatal(err)
	}
	seed.Challenge[0] ^= 1
	if err := atomicJSON(path, seed); err != nil {
		t.Fatal(err)
	}
	if Init(root, Settings{}) == nil {
		t.Fatal("activated a modified approval")
	}
	if _, err := os.Lstat(filepath.Join(root, "config.json")); !os.IsNotExist(err) {
		t.Fatal("published settings before validation")
	}
}

func TestOwnerInstallReservation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "headless")
	if _, err := PrepareOwner(root); err != nil {
		t.Fatal(err)
	}
	const reservation = "seenzus-gateway-reserved"
	cfg := Settings{Listen: "127.0.0.1:12000", EnginePort: 2, BrokerPort: 3}
	if err := InitInstall(root, cfg, reservation); err != nil {
		t.Fatal(err)
	}
	s, err := Load(root)
	if err != nil || s.InstallID != reservation || !s.OwnerSetup || s.Initializing {
		t.Fatal("first installation lost its reservation or owner setup")
	}
	if claimed, pending, err := OwnerState(root); err != nil || claimed || !pending {
		t.Fatal("approval not bound to installation")
	}
}

func TestOwnerOfflineWindow(t *testing.T) {
	root := filepath.Join(t.TempDir(), "headless")
	code, err := PrepareOwner(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareOwner(root); err == nil {
		t.Fatal("reused output directory")
	}
	cfg := Settings{Listen: "127.0.0.1:12000", EnginePort: 2, BrokerPort: 3}
	before := time.Now()
	if err = Init(root, cfg); err != nil {
		t.Fatal(err)
	}
	o, err := readOwner(root)
	if err != nil || o.Install == "" || o.Until.Before(before.Add(24*time.Hour)) || o.Until.After(time.Now().Add(24*time.Hour)) {
		t.Fatal("first boot window")
	}
	o.Until = time.Now().Add(-time.Minute)
	if atomicJSON(filepath.Join(root, ownerFile), o) != nil || Init(root, cfg) != nil || AuthenticateOwner(root, "owner", "test setup password", code, true) == nil {
		t.Fatal("restarted approval clock")
	}
}
