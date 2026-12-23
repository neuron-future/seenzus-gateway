package seenzus

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func checkUnmappedMachinePresence(t *testing.T, root string) {
	t.Helper()
	if !config.MachineGateway(root) {
		t.Fatal("expected machine installation")
	}
	t.Setenv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS", "lab")
	b := Binding{Source: "web_pair", Environment: "lab", WorldID: "world", SourceID: "source", BridgeID: "bridge", Broker: "wss://broker.example.test", Username: "test", Password: "fixture"}
	for _, policy := range []map[string]string{nil, parseOrigins(""), parseOrigins("invalid"), parseOrigins("https://other.example.test other")} {
		c := &Connector{root: root, gateway: &fakeGateway{}, origins: policy}
		checkPairingCapabilities(t, c, b, true)
		caps := obj(c.presence(b, "offline")["capabilities"])
		for _, key := range []string{"integration_pairing", "integration_pairing_language", "integration_pairing_cancel"} {
			if caps[key] != true {
				t.Errorf("missing %s without matching policy", key)
			}
		}
	}
}

func TestOriginMappedInvitation(t *testing.T) {
	const suffix = "/pair?session_id=wps_id"
	for _, tc := range []struct {
		base, other string
		want        bool
	}{
		{"https://[2001:db8::1]", "https://[2001:0db8:0:0::1]:443", true},
		{"https://Lab.example.test:443", "https://lab.example.test", true},
		{"https://lab.example.test", "https://LAB.example.test:443", true},
		{"https://lab.example.test", "https://lab.example.test:444", false},
		{"https://lab.example.test", "https://lab.example.test.evil.test", false},
		{"https://lab.example.test", "https://user@lab.example.test", false},
		{"https://lab.example.test", "http://lab.example.test", false},
		{"https://[2001:db8::1]", "https://[2001:db8::2]", false},
	} {
		base := tc.base + "/api/seenzus"
		pin := httpsOrigin(base)
		if pin == "" || validCloudLink(base, tc.other+"/approve", pin) != tc.want || validDeviceLink(base, tc.other+suffix, "wps_id", pin) != tc.want {
			t.Errorf("inconsistent invitation origin: %+v", tc)
		}
	}
	const base = "https://lab.example.test"
	for _, path := range []string{"/other?session_id=wps_id", "/pair?session_id=wps_other", suffix + "&extra=1", suffix + "#x", "/%70air?session_id=wps_id"} {
		if validDeviceLink(base, base+path, "wps_id", httpsOrigin(base)) {
			t.Errorf("accepted %s", path)
		}
	}
}

func TestOriginPolicy(t *testing.T) {
	const good = "https://Lab.example.test:443 lab-1\n"
	m := parseOrigins(good + "https://lab.example.test:8443 lab-2\nhttps://[2001:db8::1] lab-3\n")
	for url, want := range map[string]string{
		"HTTPS://LAB.EXAMPLE.TEST/api/seenzus": "lab-1", "https://lab.example.test:443": "lab-1",
		"https://lab.example.test:8443/api": "lab-2", "https://[2001:db8:0::1]:443": "lab-3",
		"https://lab.example.test.evil.test": "", "https://evil.test/lab.example.test": "", "https://lab.example.test:444": "",
		"https://lab.example.test@evil.test": "", "https://evil@lab.example.test": "", "https://lab.example.test.:443": "",
		"https://[lab.example.test]": "", "https://lab.example.test:": "", "https://lab.example.test:0443": "",
		"http://lab.example.test": "", "https://lab.example.test\\@evil.test": "",
	} {
		if got := m[httpsOrigin(url)]; got != want {
			t.Errorf("%q: got %q want %q", url, got, want)
		}
	}
	for _, bad := range []string{
		"https://lab.example.test", // duplicate after case and default-port normalization
		"http://localhost", "https://*.example.test", "https://*", "https://.test",
		"https://bad..test", "https://bad_.test", "https://-bad.test", "https://例.test",
		"https://example.test/", "https://example.test/api", "https://example.test?",
		"https://example.test#", "https://a@b.test", "https://example.test:0",
		"https://example.test:65536", "https://example.test:", "https://example.test:00443",
		"https://127.1", "https://0x7f000001", "https://0.0.0.0", "https://[::]", "https://[fe80::1%25zone]",
	} {
		if parseOrigins(good+bad+" other") != nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, base := range environments {
		if parseOrigins(good+httpsOrigin(base)+" other") != nil {
			t.Error("remapped production")
		}
	}
	for _, bad := range []string{"", "custom", "cn", "global", "UPPER", "x_y", "x y", "*", strings.Repeat("a", 33)} {
		if parseOrigins(good+"https://another.test "+bad) != nil {
			t.Errorf("accepted label %q", bad)
		}
	}
}

func TestOriginMappedDeviceCommit(t *testing.T) {
	c := testPairConnector(t)
	f := v2Server(t, c, 1)
	f.result.Store("fallback")
	tls := httptest.NewTLSServer(f.server.Config.Handler)
	defer tls.Close()
	old := http.DefaultTransport
	http.DefaultTransport = tls.Client().Transport
	defer func() { http.DefaultTransport = old }()
	const label = "lab-1"
	c.origins = parseOrigins(tls.URL + " " + label)
	if startDevice(t, c, tls.URL)["environment"] != label {
		t.Fatal("not mapped")
	}
	waitDevice(t, c, "bound")
	f.mu.Lock()
	labels := slices.Clone(f.sessionLabels)
	f.mu.Unlock()
	if !slices.Equal(labels, []string{label, "custom"}) || f.commits.Load() != 1 {
		t.Fatal("wrong wire negotiation or commit")
	}
	reloaded := New(c.root, nil)
	b, err := reloaded.load()
	if err != nil || b.Source != "web_pair" || b.Environment != label || b.Pending != nil {
		t.Fatal("lost committed label", err)
	}
	reloaded.SetGateway(&fakeGateway{})
	check := func(b Binding, want bool) {
		t.Helper()
		checkPairingCapabilities(t, reloaded, b, want)
		if reloaded.trustedGateway(b) != want {
			t.Fatal("wrong trust or capability")
		}
	}
	const trust = "SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS"
	t.Setenv(trust, "")
	check(b, false)
	t.Setenv(trust, label)
	check(b, true)
	for _, change := range []func(*Binding){
		func(b *Binding) { b.Source = "manual" },
		func(b *Binding) { b.Environment = "custom" },
		func(b *Binding) { b.Pending = &pendingCommit{} },
		func(b *Binding) { b.Broker = "mqtt://broker.example.test:1883" },
	} {
		other := b
		change(&other)
		check(other, false)
	}
}

func TestOriginRelayBoundaries(t *testing.T) {
	const origin = "https://lab.example.test"
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	for _, mode := range []string{"none", "miss", "match", "redirect", "wrong-label", "foreign-page", "legacy-page", "device-ipv6", "legacy-443", "mcp"} {
		t.Run(mode, func(t *testing.T) {
			c := testPairConnector(t)
			c.origins = parseOrigins(origin + " lab")
			base := origin
			want := "lab"
			ctx := t.Context()
			switch mode {
			case "device-ipv6":
				base = "https://[2001:db8::1]"
				c.origins = parseOrigins(base + " lab")
			case "none":
				c.origins = nil
				want = "custom"
			case "miss":
				base += ":8443"
				want = "custom"
			case "mcp":
				ctx = access.WithPairingAuthority(ctx, access.PairingAuthority{Owner: "local-admin", MCP: true})
			}
			args := object{"mode": "relay", "environment": "custom", "api_base": base + "/api/seenzus"}
			if mode == "legacy-page" || mode == "legacy-443" {
				args["callback_scope"] = "local"
			}
			calls := 0
			http.DefaultTransport = sessionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls != 1 || httpsOrigin(r.URL.String()) != httpsOrigin(base) {
					t.Fatal("redirect followed")
				}
				var body object
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["environment"] != want {
					t.Fatal("wrong session label")
				}
				if mode == "redirect" {
					return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://other.example.test/"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				reply := deviceReply(base, "wps_fixture")
				reply["environment"] = want
				switch mode {
				case "device-ipv6":
					reply["pairingPageUrl"] = "https://[2001:db8:0::1]:443/pair?session_id=wps_fixture"
				case "legacy-443":
					reply["pairingPageUrl"] = origin + ":443/ha-connect"
				case "wrong-label":
					reply["environment"] = "other"
				case "foreign-page":
					reply["pairingPageUrl"] = "https://other.example.test/pair?session_id=wps_fixture"
				case "legacy-page":
					reply["pairingPageUrl"] = strings.TrimSuffix(environments["cn"], "/api/seenzus") + "/ha-connect"
				}
				return customRelayTransport(func(*http.Request) object { return reply }).RoundTrip(r)
			})
			out, err := c.Do(ctx, "bind", args)
			if mode == "none" || mode == "miss" || mode == "match" || mode == "device-ipv6" || mode == "legacy-443" {
				if err != nil || obj(out)["environment"] != want {
					t.Fatal("incorrect relay label", err)
				}
				c.ClosePairing()
			} else if err == nil || c.pairing != nil {
				t.Fatal("unsafe invitation")
			}
			if mode == "mcp" && calls != 0 {
				t.Error("MCP initiated custom pairing")
			}
		})
	}
}
