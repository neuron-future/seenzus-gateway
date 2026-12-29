package seenzus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/net/dns/dnsmessage"
)

type discoveryFixture struct {
	*Connector
	active atomic.Int32
	starts atomic.Int32
	owner  bool
	cloud  *fixtureV2
	env    string
}

func newDiscoveryFixture(t *testing.T, owner bool) *discoveryFixture {
	t.Setenv("SEENZUS_GATEWAY_PAIR_LAN_IP", "")
	d := &discoveryFixture{Connector: testPairConnector(t), owner: owner}
	d.discoveryIPs = func() ([]net.IP, error) { return []net.IP{net.IPv4(127, 0, 0, 1)}, nil }
	d.env = "cn"
	if owner {
		d.env = "global"
	}
	d.cloud = v2Server(t, d.Connector, 1)
	d.cloud.result.Store("discovery")
	original := environments[d.env]
	environments[d.env] = d.cloud.server.URL + "/api/seenzus"
	t.Cleanup(func() { d.ClosePairing(); environments[d.env] = original })
	if owner {
		code, err := config.IssueOwnerCode(d.root)
		if err != nil || config.AuthenticateOwner(d.root, "owner", "isolated test passphrase", code, true) != nil {
			t.Fatal("owner enrollment")
		}
	}
	d.advertise = func(addr *net.TCPAddr, rid string, until time.Time) (*advertisement, error) {
		if !addr.IP.IsLoopback() || addr.Port <= 0 || !until.After(time.Now()) || !until.Before(time.Now().Add(6*time.Minute)) || len(rid) < 20 {
			t.Error("invalid advertised endpoint")
		}
		if d.active.Add(1) != 1 {
			t.Error("concurrent advertisements")
		}
		d.starts.Add(1)
		return &advertisement{stop: func() { d.active.Add(-1) }}, nil
	}
	return d
}

func (d *discoveryFixture) approved(t *testing.T) context.Context {
	return access.WithPairingAuthority(t.Context(), access.PairingAuthority{
		Owner: "local-admin", Browser: true,
		Discovery: func(f func() error) error { return config.WithCurrentOwner(d.root, d.owner, f) },
	})
}

func discoverArgs(expected string) object {
	return object{"mode": "lan", "operation": "discover", "environment": "cn", "expected_invitation_id": expected}
}

func (d *discoveryFixture) open(t *testing.T, expected string) object {
	t.Helper()
	args := discoverArgs(expected)
	args["environment"] = d.env
	value, err := d.Do(d.approved(t), "bind", args)
	if err != nil {
		t.Fatal(err)
	}
	out := obj(value)
	raw, err := base64.RawURLEncoding.DecodeString(str(out["connection_code"]))
	var ticket object
	if err != nil || json.Unmarshal(raw, &ticket) != nil || ticket["environment"] != d.env || ticket["rid"] != out["rid"] ||
		str(out["qr_text"]) != "seenzus://pair?mode=lan&code="+str(out["connection_code"]) {
		t.Fatal("bad app invitation")
	}
	ticket["invitation_id"] = out["invitation_id"]
	ticket["advertising"] = out["advertising"]
	return ticket
}

func discoveryBody(ticket object, request string) object {
	return object{"claim_token": ticket["claim_token"], "rid": ticket["rid"], "environment": ticket["environment"], "request_id": fmt.Sprintf("%x", sha256.Sum256([]byte(request)))}
}

func TestDiscoveryDNSWire(t *testing.T) {
	d := newDiscoveryFixture(t, false)
	ticket := d.open(t, "")
	addr, err := net.ResolveTCPAddr("tcp4", strings.TrimPrefix(str(ticket["address"]), "https://"))
	if err != nil {
		t.Fatal(err)
	}
	rid := str(ticket["rid"])
	cfg, _ := config.Load(d.root)
	for _, ttl := range []uint32{15, 0} {
		msg := discoveryPacket(addr, rid, ttl)
		wire, err := msg.Pack()
		var decoded dnsmessage.Message
		if err != nil || decoded.Unpack(wire) != nil || !decoded.Response || !decoded.Authoritative || len(decoded.Answers) != 4 ||
			len(decoded.Additionals)+len(decoded.Authorities)+len(decoded.Questions) != 0 {
			t.Fatal("invalid DNS-SD response")
		}
		for _, secret := range []string{cfg.InstallID, str(ticket["machine_name"]), str(ticket["claim_token"]), str(ticket["invitation_id"]), str(ticket["cert_sha256"]), "://"} {
			if secret != "" && bytes.Contains(wire, []byte(secret)) {
				t.Fatal("private data in DNS")
			}
		}
		for _, rr := range decoded.Answers {
			if rr.Header.TTL != ttl {
				t.Fatal("wrong ttl")
			}
		}
		ptr, srv, txt, a := decoded.Answers[0], decoded.Answers[1], decoded.Answers[2], decoded.Answers[3]
		if ptr.Header.Name.String() != "_seenzus-gw._tcp.local." || ptr.Body.(*dnsmessage.PTRResource).PTR != srv.Header.Name ||
			srv.Header.Name.String() != rid+"."+discoveryService || srv.Body.(*dnsmessage.SRVResource).Target != a.Header.Name ||
			srv.Body.(*dnsmessage.SRVResource).Port != uint16(addr.Port) || a.Header.Name.String() != "gw-"+rid+".local." ||
			a.Body.(*dnsmessage.AResource).A != [4]byte(addr.IP.To4()) || txt.Header.Name != srv.Header.Name ||
			!slices.Equal(txt.Body.(*dnsmessage.TXTResource).TXT, []string{"v=1", "rid=" + rid}) {
			t.Fatal("unexpected records or TXT fields")
		}
		for _, rr := range decoded.Answers {
			q := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: rr.Header.Name, Type: rr.Header.Type, Class: dnsmessage.ClassINET}}}
			packet, _ := q.Pack()
			if !discoveryQuery(packet, &msg) || discoveryQuery(wire, &msg) || discoveryQuery(packet[:4], &msg) {
				t.Fatal("unexpected query handling", rr.Header.Type)
			}
		}
	}
}

// Only the reported address is synthetic. The listener always runs on loopback.
type discoveryTestListener struct {
	net.Listener
	addr *net.TCPAddr
}

func (l discoveryTestListener) Addr() net.Addr { return l.addr }

func TestDiscoveryNetworks(t *testing.T) {
	d := newDiscoveryFixture(t, false)
	wired, wifi := "10.10.1.5", "192.168.33.8"
	d.discoveryIPs = func() ([]net.IP, error) { return []net.IP{net.ParseIP(wired), net.ParseIP(wifi)}, nil }
	var listened, announced string
	d.listenLAN = func(network, address string) (net.Listener, error) {
		ip, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ln, err := net.Listen(network, "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		addr := &net.TCPAddr{IP: net.ParseIP(ip), Port: ln.Addr().(*net.TCPAddr).Port}
		listened = "https://" + addr.String()
		return discoveryTestListener{ln, addr}, nil
	}
	d.advertise = func(addr *net.TCPAddr, rid string, until time.Time) (*advertisement, error) {
		msg := discoveryPacket(addr, rid, 15)
		ip := msg.Answers[3].Body.(*dnsmessage.AResource).A
		port := msg.Answers[1].Body.(*dnsmessage.SRVResource).Port
		announced = fmt.Sprintf("https://%s:%d", net.IP(ip[:]), port)
		return &advertisement{stop: func() {}}, nil
	}
	for _, tc := range []struct{ name, local, choice, want string }{
		{"wired", wired, "", wired}, {"wifi", wifi, "", wifi},
		{"host", "127.0.0.1", "", ""}, {"host-wifi", "127.0.0.1", wifi, wifi},
		{"host-wired", "127.0.0.1", wired, wired}, {"stale", "127.0.0.1", "10.11.2.3", "deny"},
		{"wrong-LAN", wifi, wired, "deny"}, {"removed", "10.11.2.3", "", "deny"},
		{"configured", wifi, "", wired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer d.ClosePairing()
			if tc.name == "configured" {
				t.Setenv("SEENZUS_GATEWAY_PAIR_LAN_IP", wired)
			}
			listened, announced = "", ""
			ctx := context.WithValue(d.approved(t), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(tc.local)})
			args := discoverArgs("")
			if tc.choice != "" {
				args["lan_ip"] = tc.choice
			}
			v, err := d.Do(ctx, "bind", args)
			if tc.want == "deny" {
				if err == nil || listened != "" || announced != "" {
					t.Fatal("accepted inaccessible address")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			out := obj(v)
			if tc.want == "" {
				choices, _ := out["lan_addresses"].([]string)
				if !slices.Equal(choices, []string{wired, wifi}) || listened != "" || announced != "" || out["invitation_id"] != nil {
					t.Fatal("host silently selected a network")
				}
				return
			}
			var ticket object
			code := str(out["connection_code"])
			raw, e := base64.RawURLEncoding.DecodeString(code)
			if e != nil || json.Unmarshal(raw, &ticket) != nil || out["qr_text"] != "seenzus://pair?mode=lan&code="+code ||
				!strings.HasPrefix(listened, "https://"+tc.want+":") || ticket["address"] != listened || announced != listened {
				t.Fatal("listener, DNS-SD and App invitation must use the selected LAN")
			}
		})
	}
}

// Exercise the real UDP reader, scheduled announcement, query and goodbye
// without joining the host's multicast group or reaching another device.
func TestDiscoveryLoopbackUDP(t *testing.T) {
	socket := func() *net.UDPConn {
		t.Helper()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	app, gateway := socket(), socket()
	d := newDiscoveryFixture(t, false)
	d.advertise = func(addr *net.TCPAddr, rid string, expires time.Time) (*advertisement, error) {
		return serveDiscovery(gateway, app.LocalAddr().(*net.UDPAddr), addr, rid, expires)
	}
	ticket := d.open(t, "")
	read := func(ttl uint32) {
		t.Helper()
		buf := make([]byte, 2048)
		app.SetReadDeadline(time.Now().Add(4 * time.Second))
		n, _, err := app.ReadFromUDP(buf)
		var msg dnsmessage.Message
		if err != nil || msg.Unpack(buf[:n]) != nil || len(msg.Answers) != 4 {
			t.Fatal("missing response", err)
		}
		srv := msg.Answers[1].Body.(*dnsmessage.SRVResource)
		if msg.Answers[1].Header.Name.String() != str(ticket["rid"])+"."+discoveryService || !strings.HasSuffix(str(ticket["address"]), fmt.Sprintf(":%d", srv.Port)) {
			t.Fatal("advertised wrong listener")
		}
		for _, rr := range msg.Answers {
			if rr.Header.TTL != ttl {
				t.Fatal("unexpected TTL", rr.Header.TTL)
			}
		}
	}
	read(15)
	read(15)
	time.Sleep(1100 * time.Millisecond)
	q := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(discoveryService), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET}}}
	query, _ := q.Pack()
	if _, err := app.WriteToUDP(query, gateway.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	read(15)
	if n, err := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, "app")); err != nil || n != 200 {
		t.Fatal("claim failed", n)
	}
	read(0)
	if _, err := gateway.WriteToUDP(query, app.LocalAddr().(*net.UDPAddr)); !errors.Is(err, net.ErrClosed) {
		t.Fatal("advertiser not closed at commit")
	}
}

func TestDiscoveryWindowLifecycle(t *testing.T) {
	d := newDiscoveryFixture(t, false)
	ctx := d.approved(t)
	if _, err := d.Do(ctx, "bind", object{"mode": "relay", "operation": "inspect"}); err != nil || d.starts.Load() != 0 {
		t.Fatal("inspection advertised")
	}
	for _, issuer := range []access.PairingAuthority{
		{}, {Owner: "local-admin", Browser: true}, {Owner: "agent/test", Discovery: access.PairingIssuer(ctx).Discovery, Browser: true}, {Owner: "local-admin", Discovery: access.PairingIssuer(ctx).Discovery, MCP: true},
	} {
		if _, err := d.Do(access.WithPairingAuthority(t.Context(), issuer), "bind", discoverArgs("")); err == nil {
			t.Fatal("unapproved discovery")
		}
	}
	first := d.open(t, "")
	if d.active.Load() != 1 || first["advertising"] != true {
		t.Fatal("missing announcement")
	}
	if _, err := d.Do(ctx, "bind", discoverArgs("")); err == nil {
		t.Fatal("stale open")
	}
	second := d.open(t, str(first["invitation_id"]))
	if first["rid"] == second["rid"] || first["cert_sha256"] == second["cert_sha256"] || first["claim_token"] == second["claim_token"] || d.active.Load() != 1 {
		t.Fatal("rotation reused an identity")
	}
	if _, err := submitClaim(t, first, "/api/pair/claim", discoveryBody(first, "old")); err == nil {
		t.Fatal("old listener remained")
	}
	if _, err := d.Do(ctx, "bind", object{"mode": "lan", "operation": "cancel", "invitation_id": second["invitation_id"]}); err != nil || d.active.Load() != 0 {
		t.Fatal("cancel failed")
	}
	third := d.open(t, "")
	d.life.Lock()
	d.pairing.timer.Reset(time.Millisecond)
	d.life.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for d.active.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if d.active.Load() != 0 {
		t.Fatal("expiry did not withdraw")
	}
	if n, _ := submitClaim(t, third, "/api/pair/claim", discoveryBody(third, "expired")); n == 200 {
		t.Fatal("expired claim")
	}
	d.advertise = func(*net.TCPAddr, string, time.Time) (*advertisement, error) {
		return nil, errors.New("multicast unavailable")
	}
	fallback := d.open(t, "")
	if fallback["advertising"] != false {
		t.Fatal("failed multicast reported as success")
	}
	if n, err := submitClaim(t, fallback, "/api/pair/claim", discoveryBody(fallback, "fallback")); n != 200 || err != nil {
		t.Fatal("pinned fallback unavailable")
	}
}

func TestDiscoveryOwnerControl(t *testing.T) {
	d := newDiscoveryFixture(t, true)
	legacy := access.WithPairingAuthority(t.Context(), access.PairingAuthority{
		Owner: "local-admin", Browser: true, Commit: func(f func() error) error { return f() },
	})
	for _, op := range []string{"cancel", "lan", "relay", "manual", "unbind", "authorizing"} {
		t.Run(op, func(t *testing.T) {
			defer d.ClosePairing()
			ticket := d.open(t, "")
			id := ticket["invitation_id"]
			cancel := object{"mode": "lan", "operation": "cancel", "invitation_id": id}
			action, args := "bind", cancel
			switch op {
			case "lan", "relay":
				args = object{"mode": op, "operation": "start", "expected_invitation_id": id}
				if op == "relay" {
					args["environment"] = d.env
				}
			case "manual":
				args = object{"manual": true, "broker": "mqtt://127.0.0.1:1", "bridge_id": "web", "topic_root": "fixture"}
			case "unbind":
				action, args = "unbind", object{"yes": true}
			case "authorizing":
				if n, err := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, "phone")); n != 200 || err != nil {
					t.Fatal("claim reservation failed")
				}
			}
			if _, err := d.Do(legacy, action, args); err == nil {
				t.Fatal("legacy admin displaced the owner's invitation")
			}
			stale := access.PairingIssuer(d.approved(t))
			stale.Discovery = func(func() error) error { return invalid() }
			if _, err := d.Do(access.WithPairingAuthority(t.Context(), stale), action, args); err == nil {
				t.Fatal("expired approval displaced the owner's invitation")
			}
			got, err := d.Do(legacy, "bind", object{"mode": "lan", "operation": "inspect"})
			if err != nil || obj(got)["invitation_id"] != id || obj(got)["authorizing"] != (op == "authorizing") {
				t.Fatal("invitation changed")
			}
			if _, err := d.Do(d.approved(t), "bind", cancel); err != nil || d.active.Load() != 0 {
				t.Fatal("owner could not cancel")
			}
		})
	}
	for _, mode := range []string{"lan", "relay"} {
		args := object{"mode": mode}
		if mode == "relay" {
			args["environment"] = d.env
		}
		value, err := d.Do(legacy, "bind", args)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Do(legacy, "bind", object{"mode": mode, "operation": "cancel", "invitation_id": obj(value)["invitation_id"]}); err != nil {
			t.Fatal("ordinary invitation lost legacy controls")
		}
	}
}

func TestDiscoveryUDPExit(t *testing.T) {
	d := newDiscoveryFixture(t, false)
	socket := func() *net.UDPConn {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	app, gateway := socket(), socket()
	d.advertise = func(addr *net.TCPAddr, rid string, expires time.Time) (*advertisement, error) {
		return serveDiscovery(gateway, app.LocalAddr().(*net.UDPAddr), addr, rid, expires)
	}
	ticket := d.open(t, "")
	if ticket["advertising"] != true {
		t.Fatal("advertiser never started")
	}
	gateway.Close()
	deadline := time.Now().Add(time.Second)
	for {
		v, err := d.Do(d.approved(t), "bind", object{"mode": "lan", "operation": "inspect"})
		if err != nil || obj(v)["invitation_id"] != ticket["invitation_id"] || obj(v)["connection_code"] != nil {
			t.Fatal("lost original invitation or exposed private code")
		}
		if obj(v)["advertising"] == false {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closed UDP listener still reported as advertising")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n, err := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, "fallback")); n != 200 || err != nil {
		t.Fatal("original TLS invitation no longer usable")
	}
}

func TestDiscoveryTwoGateways(t *testing.T) {
	a, b := newDiscoveryFixture(t, false), newDiscoveryFixture(t, true)
	registry := &syncFixturePool{view: fixtureSnapshot(1), changed: make(chan struct{})}
	b.pool = registry
	beforeCatalog := catalogStructureDigest(registry.view)
	first, second := a.open(t, ""), b.open(t, "")
	if first["rid"] == second["rid"] {
		t.Fatal("shared rid")
	}
	for _, token := range []any{first["claim_token"], second["rid"]} {
		body := discoveryBody(second, "wrong")
		body["claim_token"] = token
		if n, err := submitClaim(t, second, "/api/pair/claim", body); n != 403 || err != nil {
			t.Fatal("wrong proof", n)
		}
	}
	wrong := discoveryBody(first, "wrong")
	wrong["environment"] = "global"
	if n, _ := submitClaim(t, first, "/api/pair/claim", wrong); n != 400 {
		t.Fatal("environment mismatch")
	}
	if n, _ := submitClaim(t, first, "/api/pair/claim", testPayload(first["claim_token"])); n != 400 {
		t.Fatal("raw MQTT input accepted for an App invitation")
	}
	for i, d := range []*discoveryFixture{a, b} {
		ticket := []object{first, second}[i]
		before, err := config.Load(d.root)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		results := make(chan string, 2)
		for _, bridge := range []string{"alpha", "beta"} {
			wg.Go(func() {
				if n, _ := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, bridge)); n == 200 {
					results <- bridge
				}
			})
		}
		wg.Wait()
		close(results)
		if len(results) != 1 || d.active.Load() != 0 {
			t.Fatal("expected one winner and immediate withdrawal", len(results))
		}
		winner := <-results
		waitDevice(t, d.Connector, "bound")
		saved, err := d.load()
		if err != nil || saved.BridgeID != "bridge" || saved.BindingID == "" || !d.trustedGateway(saved) || d.cloud.exchanges.Load() != 1 || d.cloud.commits.Load() != 1 {
			t.Fatal("winner not persisted")
		}
		if d == b {
			view, _ := d.pool.View()
			if len(view.Devices) != 1 || catalogStructureDigest(view) != beforeCatalog {
				t.Fatal("LAN claim changed the Web-first registry")
			}
		}
		if n, err := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, winner)); err != nil || n != 200 {
			t.Fatal("retry failed", n)
		}
		if n, _ := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, "new")); n == 200 {
			t.Fatal("accepted changed payload")
		}
		if _, err := d.Do(d.approved(t), "bind", discoverArgs("")); err == nil || d.active.Load() != 0 {
			t.Fatal("bound gateway advertised")
		}
		d.ClosePairing()
		d.life.Lock()
		d.stop()
		d.life.Unlock()
		restarted := New(d.root, nil)
		loaded, err := restarted.load()
		if err != nil || loaded.BindingID != saved.BindingID || loaded.BridgeID != saved.BridgeID {
			t.Fatal("binding changed on retry/restart")
		}
		if _, err := restarted.Do(d.approved(t), "bind", discoverArgs("")); err == nil {
			t.Fatal("restarted bound gateway invited")
		}
		if _, err := restarted.Do(t.Context(), "unbind", object{"force": true, "yes": true}); err != nil {
			t.Fatal(err)
		}
		after, err := config.Load(d.root)
		claimed, pending, ownerErr := config.OwnerState(d.root)
		if err != nil || ownerErr != nil || claimed != d.owner || pending || before.InstallID != after.InstallID || len(after.Connectors) != 0 {
			t.Fatal("changed local ownership or installation")
		}
	}
}

func TestDiscoveryIdenticalRetries(t *testing.T) {
	d := newDiscoveryFixture(t, false)
	ticket := d.open(t, "")
	request := discoveryBody(ticket, "same")
	replies := make([]bytes.Buffer, 3)
	submit := func(index int) {
		if n, err := readClaim(t, ticket, "/api/pair/claim", request, &replies[index]); err != nil || n != 200 {
			t.Error("retry failed", n)
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { submit(0) })
	wg.Go(func() { submit(1) })
	wg.Wait()
	waitDevice(t, d.Connector, "bound")
	submit(2)
	var body object
	if json.Unmarshal(replies[0].Bytes(), &body) != nil || len(body) != 2 || body["expires_at"] == nil ||
		!strings.HasPrefix(str(body["authorization_url"]), d.cloud.server.URL+"/pair?session_id=") ||
		!bytes.Equal(replies[0].Bytes(), replies[1].Bytes()) || !bytes.Equal(replies[0].Bytes(), replies[2].Bytes()) ||
		d.cloud.exchanges.Load() != 1 || d.cloud.commits.Load() != 1 {
		t.Fatal("response or binding changed on retry")
	}
}

func TestDiscoveryCompetingWebAndApp(t *testing.T) {
	d := newDiscoveryFixture(t, false)
	ticket := d.open(t, "")
	ctx := d.approved(t)
	start := make(chan struct{})
	result := make(chan bool)
	go func() {
		<-start
		n, _ := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, "app"))
		result <- n == 200
	}()
	close(start)
	_, err := d.Do(ctx, "bind", object{"manual": true, "broker": "mqtt://127.0.0.1:1", "bridge_id": "web", "topic_root": "fixture"})
	app := <-result
	if err != nil && app {
		waitDevice(t, d.Connector, "bound")
	}
	current, readErr := d.load()
	if readErr != nil || (err == nil && current.BridgeID != "web") || (err != nil && (!app || current.BridgeID != "bridge")) || d.active.Load() != 0 || (current.BridgeID == "web" && d.cloud.commits.Load() != 0) {
		t.Fatal("expected exactly one durable Web/App winner")
	}
	if _, err := d.Do(ctx, "unbind", object{"force": true, "yes": true}); err != nil {
		t.Fatal(err)
	}
	if n, _ := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, "app")); n == 200 {
		t.Fatal("receipt survived unbind")
	}
}

func TestDiscoveryOwnerTransitionAndBindingRecheck(t *testing.T) {
	d := newDiscoveryFixture(t, false)
	ticket := d.open(t, "")
	code, err := config.IssueOwnerCode(d.root)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, "late")); n == 200 || d.active.Load() != 0 {
		t.Fatal("new setup did not fence commit")
	}
	if _, err := d.Do(d.approved(t), "bind", discoverArgs("")); err == nil {
		t.Fatal("pending setup bypass")
	}
	if config.AuthenticateOwner(d.root, "owner", "isolated test passphrase", code, true) != nil {
		t.Fatal("setup")
	}
	if _, err := d.Do(d.approved(t), "bind", discoverArgs("")); err == nil {
		t.Fatal("pre-owner approval reused")
	}
	d.owner = true
	ticket = d.open(t, "")
	external := Binding{Broker: "mqtt://127.0.0.1:1", BridgeID: "existing", TopicRoot: "fixture"}
	d.life.Lock()
	err = d.writeBinding(external)
	d.life.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := submitClaim(t, ticket, "/api/pair/claim", discoveryBody(ticket, "late")); n != 409 || d.active.Load() != 0 {
		t.Fatal("binding not rechecked", n)
	}
	if current, err := d.load(); err != nil || current.BridgeID != "existing" {
		t.Fatal("replaced existing binding")
	}
}
