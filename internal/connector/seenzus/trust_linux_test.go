package seenzus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const trustEnvTest = "SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS"

func TestMachineTrustPolicy(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires isolated root-owned fixtures")
	}
	t.Setenv(trustEnvTest, "lab")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"absent", "good", "unsafe-dir", "wrong-owner", "mode", "symlink", "hardlink", "oversize", "directory"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "etc")
			must(os.Mkdir(dir, 0755))
			path := filepath.Join(dir, trustFile)
			if mode != "absent" && mode != "directory" {
				must(os.WriteFile(path, []byte("lab,second\n"), 0600))
			}
			switch mode {
			case "unsafe-dir":
				must(os.Chmod(dir, 0777))
			case "wrong-owner":
				must(os.Chown(path, 65534, -1))
			case "mode":
				must(os.Chmod(path, 0644))
			case "symlink":
				must(os.Rename(path, path+".old"))
				must(os.Symlink(path+".old", path))
			case "hardlink":
				must(os.Link(path, path+".other"))
			case "directory":
				must(os.Mkdir(path, 0700))
			case "oversize":
				must(os.WriteFile(path, []byte(strings.Repeat("a", 16385)), 0600))
			}
			c := &Connector{trust: readMachineTrust(root)}
			if c.trustedEnvironment("lab") != (mode == "absent" || mode == "good") || c.trustedEnvironment("second") || (c.trust == nil) != (mode == "absent") {
				t.Fatal("incorrect file/environment intersection or unsafe fallback")
			}
			if mode == "good" {
				t.Setenv(trustEnvTest, "")
				must(os.Unsetenv(trustEnvTest))
				if !c.trustedEnvironment("second") || !c.trustedEnvironment("lab") {
					t.Fatal("file alone did not authorize both labels")
				}
				t.Setenv(trustEnvTest, "lab,custom")
				if c.trustedEnvironment("lab") {
					t.Fatal("invalid environment expanded trust")
				}
			}
		})
	}
	root := t.TempDir()
	must(os.Mkdir(filepath.Join(root, "etc"), 0755))
	for _, raw := range []string{"", "\n", "lab,", "lab,lab", "lab,custom", "lab,cn", "lab,global", "lab,Upper", "lab, other", "lab\nother", "lab\n\n", "lab,*", "lab," + strings.Repeat("x", 33), "lab,\x00", "lab\nEXTRA=value"} {
		must(os.WriteFile(filepath.Join(root, "etc", trustFile), []byte(raw), 0600))
		if policy := readMachineTrust(root); policy == nil || len(policy) != 0 {
			t.Fatal("malformed file did not disable trust")
		}
	}
}

// The isolated runner supplies real mounts and a synthetic /etc policy.
func TestMachineTrustStartup(t *testing.T) {
	if os.Getenv("TEST_MACHINE_TRUST_FIXTURE") != "1" {
		t.Skip("requires isolated Linux fixture")
	}
	t.Setenv(trustEnvTest, "")
	if err := os.Unsetenv(trustEnvTest); err != nil {
		t.Fatal(err)
	}
	b := Binding{Source: "web_pair", Environment: "lab", WorldID: "world", SourceID: "source", BridgeID: "bridge", Broker: "wss://broker.example.test", Username: "test", Password: "fixture"}
	for range 2 {
		c := New(machineRootTest, nil)
		c.bindingCtx = t.Context()
		c.SetGateway(&fakeGateway{})
		checkPairingCapabilities(t, c, b, true)
		read := command{Method: "GET", Path: gatewayPrefix + "integrations", Body: object{"owner": strings.Repeat("a", 64)}}
		if c.dispatch(t.Context(), b, read).Status != 200 || c.clientOptions(b).MaxIncomingPacketSize != maxGrantBytes+1024 || officialIssuer(b) {
			t.Fatal("incorrect management boundary")
		}
		for _, env := range []string{"custom", "other"} {
			other := b
			other.Environment = env
			checkPairingCapabilities(t, c, other, false)
			if c.dispatch(t.Context(), other, read).Status != 403 {
				t.Fatal("untrusted management")
			}
		}
	}
	if New(t.TempDir(), nil).trustedGateway(b) {
		t.Fatal("machine trust leaked to personal installation")
	}
	t.Setenv(trustEnvTest, "lab")
	for _, root := range []string{"/dir", "/file"} {
		data, err := os.ReadFile(filepath.Join(root, "etc", trustFile))
		if err != nil || string(data) != "lab\n" {
			t.Fatal("missing mounted fixture", err)
		}
		c := &Connector{trust: readMachineTrust(root)}
		if c.trustedGateway(b) {
			t.Fatal("mounted trust or environment fallback accepted")
		}
	}
}
