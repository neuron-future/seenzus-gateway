package seenzus

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type localPool struct {
	devicePool
	calls                                              atomic.Int32
	offline, unknown, rejected, readbackFailed, manual bool
}

func (p *localPool) View() (pool.Snapshot, <-chan struct{}) {
	return pool.Snapshot{Ready: true, Devices: []pool.Device{{Entities: []pool.Entity{{ID: "switch.fixture", Available: !p.offline}}}}}, nil
}
func (p *localPool) PrepareControl(domain, service string, body object, person bool) (func(context.Context) (any, error), error) {
	if domain != "switch" || service != "turn_on" || len(body) != 1 || body["entity_id"] != "switch.fixture" {
		return nil, invalid()
	}
	return func(context.Context) (any, error) {
		p.calls.Add(1)
		if p.unknown {
			return nil, errors.New("readback unavailable")
		}
		if p.rejected {
			return object{"rejected": true}, errors.New("registry changed")
		}
		states := []object{{"entity_id": "switch.fixture", "state": "on", "last_updated": "fixture-update"}}
		if p.readbackFailed {
			return object{"accepted": true, "service_changes": states}, errors.New("timeout")
		}
		if p.manual {
			return object{"confirmed": true, "states": states, "service_changes": []object{}}, nil
		}
		return object{"confirmed": true, "states": states, "service_changes": states}, nil
	}, nil
}

type localClient struct {
	*localServer
	t      *testing.T
	pool   *localPool
	body   object
	aead   cipher.AEAD
	cancel context.CancelFunc
}

func fixtureHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (c *Connector) localGrant(ctx context.Context, b Binding, body object) response {
	return c.acceptGrant(ctx, b, command{Body: body})
}

func newLocalClient(t *testing.T) *localClient {
	t.Helper()
	p := &localPool{}
	c := &Connector{pool: p, localInfo: func(context.Context) (object, error) {
		return object{"groups": []object{}, "companions": []string{"fixture"}, "private": "hidden"}, nil
	}}
	b := Binding{Environment: "cn", WorldID: "world", BridgeID: "bridge", SourceID: "source", Source: "web_pair", Broker: "mqtts://fixture.invalid", Username: "fixture", Password: fixtureHex(16)}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s := newLocalServer(ctx, c, b)
	c.local.Store(s)
	s.address = "192.168.1.2"
	issued := time.Now().UnixMilli() - 100
	claim, _ := json.Marshal(object{"accountId": "world", "userId": "member", "bridgeId": "bridge", "sourceId": "source", "entityId": "switch.fixture", "service": "switch.turn_on", "issuedAt": issued, "expiresAt": issued + 120000})
	ticket := base64.RawURLEncoding.EncodeToString(claim) + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	target := object{"deviceId": "device", "controlKey": "control", "entityId": "switch.fixture", "service": "switch.turn_on", "ticket": ticket}
	key := make([]byte, 32)
	rand.Read(key)
	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	body := object{"sourceId": "source", "bridgeId": "bridge", "grantId": fixtureHex(16), "issuedAt": float64(issued), "ttlMs": float64(120000), "key": hex.EncodeToString(key), "targets": []any{target}}
	client := &localClient{s, t, p, body, aead, cancel}
	r := c.localGrant(ctx, b, body)
	if r.Status != 200 || obj(r.Data)["grantId"] != body["grantId"] || len(obj(r.Data)) != 1 {
		t.Fatal("grant response")
	}
	return client
}

func TestBindingIDStaysLocal(t *testing.T) {
	c := newLocalClient(t)
	c.binding.BindingID = fixtureHex(32)
	c.connector.SetGateway(new(fakeGateway))
	c.connector.bindingCtx = c.ctx
	info := c.connector.manage(c.ctx, c.binding, command{Method: "GET", Path: gatewayPrefix + "integrations", Body: object{"owner": strings.Repeat("a", 64)}})
	grant := c.connector.manage(c.ctx, c.binding, command{Method: "POST", Path: gatewayPrefix + "lan/grant", Body: c.body})
	if info.Status != 200 || grant.Status != 200 {
		t.Fatal("expected successful management and LAN grant responses")
	}
	for _, v := range []any{c.connector.presence(c.binding, "online"), c.connector.presence(c.binding, "offline"), info.Data, grant.Data} {
		raw, err := json.Marshal(v)
		if err != nil || strings.Contains(string(raw), c.binding.BindingID) || strings.Contains(string(raw), "binding_id") {
			t.Fatal("local binding ID exposed remotely")
		}
	}
}

func (c *localClient) packet(raw []byte) string {
	iv := make([]byte, 12)
	rand.Read(iv)
	iv[0] &= 127
	header := "SZL2 " + str(c.body["grantId"]) + " " + hex.EncodeToString(iv)
	return header + " " + base64.StdEncoding.EncodeToString(c.aead.Seal(nil, iv, raw, []byte(header)))
}
func (c *localClient) decode(line, reply string) object {
	if reply == "" {
		return nil
	}
	fields := strings.Split(line, " ")
	iv, _ := hex.DecodeString(fields[2])
	iv[0] |= 128
	sealed, err := base64.StdEncoding.DecodeString(reply)
	if err != nil {
		c.t.Fatal("invalid response encoding")
	}
	plain, err := c.aead.Open(nil, iv, sealed, []byte(strings.Join(fields[:3], " ")))
	var out object
	if err != nil || json.Unmarshal(plain, &out) != nil {
		c.t.Fatal("response authentication failed")
	}
	return out
}
func (c *localClient) send(req object) object {
	raw, _ := json.Marshal(req)
	line := c.packet(raw)
	return c.decode(line, c.frame(c.ctx, line))
}
func (c *localClient) hello() string {
	response := c.send(object{"action": "hello"})
	challenge := str(response["challenge"])
	if response["bridgeId"] != "bridge" || response["sourceId"] != "source" || localHex(challenge, 16) == nil {
		c.t.Fatal("handshake failed")
	}
	return challenge
}
func (c *localClient) controlRequest() object {
	return object{"action": "control", "deviceId": "device", "controlKey": "control", "service": "switch.turn_on", "operationId": fixtureHex(16), "challenge": c.hello()}
}

func TestLocalExchange(t *testing.T) {
	c := newLocalClient(t)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err == nil {
			c.exchange(conn)
		}
	}()
	conn, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	line := c.packet([]byte(`{"action":"hello"}`))
	if _, err = conn.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	<-done
	challenge := c.decode(line, strings.TrimSuffix(reply, "\n"))["challenge"]
	info := object{"action": "info", "challenge": challenge}
	if r := c.send(info); len(r) != 2 || r["groups"] == nil || r["companions"] == nil {
		t.Fatal("diagnostics escaped scope")
	}
	if c.send(info) != nil || c.frame(c.ctx, line) != "" {
		t.Fatal("reused challenge or IV")
	}
	if c.send(object{"action": "info", "challenge": fixtureHex(16)}) != nil {
		t.Fatal("unissued challenge")
	}
	expired := c.hello()
	c.grants[str(c.body["grantId"])].challenges[expired] = time.Now().Add(-time.Second)
	if c.send(object{"action": "info", "challenge": expired}) != nil {
		t.Fatal("expired challenge")
	}
}

func TestLocalAtomicReplay(t *testing.T) {
	c := newLocalClient(t)
	req := c.controlRequest()
	raw, _ := json.Marshal(req)
	line := c.packet(raw)
	if c.frame(c.ctx, line[:len(line)-4]+"****") != "" {
		t.Fatal("accepted damaged ciphertext")
	}
	var replies atomic.Int32
	var workers sync.WaitGroup
	for i := 0; i < 24; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			packet := line
			if i%2 == 0 {
				packet = c.packet(raw)
			}
			if c.frame(c.ctx, packet) != "" {
				replies.Add(1)
			}
		}()
	}
	workers.Wait()
	if replies.Load() != 1 || c.pool.calls.Load() != 1 {
		t.Fatal("control replay")
	}
	req["challenge"] = c.hello()
	if c.send(req) != nil || c.pool.calls.Load() != 1 {
		t.Fatal("operation ID replay")
	}
}

func TestLocalLimitedActions(t *testing.T) {
	c := newLocalClient(t)
	for _, field := range []string{"deviceId", "controlKey", "service", "entityId", "data", "operationId"} {
		req := c.controlRequest()
		req[field] = "wrong"
		if r := c.send(req); r != nil && r["outcome"] != "rejected" {
			t.Fatal("unexpected write", field)
		}
	}
	c.pool.offline = true
	if c.send(c.controlRequest())["outcome"] != "rejected" || c.pool.calls.Load() != 0 {
		t.Fatal("offline target")
	}
	c.pool.offline = false
	c.pool.unknown = true
	if c.send(c.controlRequest()) != nil || c.pool.calls.Load() != 1 {
		t.Fatal("ambiguous outcome")
	}
	c.pool.unknown = false
	if c.send(c.controlRequest())["outcome"] != "confirmed" || c.pool.calls.Load() != 2 {
		t.Fatal("confirmed write")
	}
}

func TestLocalGrantScope(t *testing.T) {
	c := newLocalClient(t)
	original := c.grants[str(c.body["grantId"])]
	if c.connector.localGrant(c.ctx, c.binding, c.body).Status != 200 || c.grants[str(c.body["grantId"])] != original {
		t.Fatal("duplicate renewed grant")
	}
	for field, value := range (object{"grantId": fixtureHex(16), "key": fixtureHex(32), "ttlMs": 120001.0, "issuedAt": float64(time.Now().UnixMilli() - 120001), "sourceId": "other", "bridgeId": "other", "targets": []any{object{}}}) {
		old := c.body[field]
		c.body[field] = value
		if c.connector.localGrant(c.ctx, c.binding, c.body).Status < 400 {
			t.Fatal("grant accepted", field)
		}
		c.body[field] = old
	}
	if r := c.connector.presence(c.binding, "online"); r["lanAddress"] != c.address || r["mqttTls"] != true || obj(r["capabilities"])["lan_v2"] != true {
		t.Fatal("discovery missing")
	}
	if c.connector.presence(c.binding, "offline")["lanAddress"] != nil {
		t.Fatal("offline announcement")
	}
	b := c.binding
	b.SourceID = "other"
	if c.connector.localGrant(c.ctx, b, c.body).Status < 400 || c.connector.presence(b, "online")["lanAddress"] != nil {
		t.Fatal("binding mismatch")
	}
	for _, ip := range []string{"127.0.0.1", "100.65.12.7", "192.168.1.255", "10.0.1.0", "::1", "198.51.100.1"} {
		if localIPv4(net.ParseIP(ip)) {
			t.Fatal("non LAN", ip)
		}
	}
	c.connector.pending.Store(true)
	if c.send(object{"action": "hello"}) != nil {
		t.Fatal("retiring")
	}
	c.connector.pending.Store(false)
	original.deadline = time.Now().Add(-time.Second)
	if c.send(object{"action": "hello"}) != nil {
		t.Fatal("expired")
	}
	c.cancel()
	if c.connector.localGrant(t.Context(), c.binding, c.body).Status < 400 {
		t.Fatal("cancelled binding")
	}
}

func TestLocalReceipts(t *testing.T) {
	c := newLocalClient(t)
	req := c.controlRequest()
	id := str(req["operationId"])
	if c.send(req)["outcome"] != "confirmed" || len(c.receipts) != 1 {
		t.Fatal("offline write")
	}
	if c.commandState("switch.other", "on", "fixture-update") || c.commandState("switch.fixture", "off", "fixture-update") || !c.commandState("switch.fixture", "on", "fixture-update") || c.commandState("switch.fixture", "on", "fixture-update") {
		t.Fatal("state event attribution")
	}
	ack := object{"operationId": id}
	c.connector.localAck(t.Context(), c.binding, ack)
	if len(c.receipts) != 1 {
		t.Fatal("premature ack removed receipt")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.flush(ctx, func(r localReceipt) bool {
		if r.Operation != id || r.Outcome != "confirmed" || r.Ticket != obj(c.body["targets"].([]any)[0])["ticket"] {
			t.Fatal("incorrect receipt")
		}
		cancel()
		return true
	})
	if len(c.receipts) != 1 {
		t.Fatal("PUBACK removed receipt")
	}
	if _, delay := c.nextReceipt(time.Now()); delay <= 0 {
		t.Fatal("no backoff")
	}
	if replay, _ := c.nextReceipt(time.Now().Add(2 * time.Second)); replay.Operation != id {
		t.Fatal("retry lost operation")
	}
	other := c.binding
	other.BridgeID = "wrong"
	if c.connector.localAck(t.Context(), other, ack).Status < 400 || len(c.receipts) != 1 {
		t.Fatal("cross binding ack")
	}
	if c.connector.localAck(t.Context(), c.binding, ack).Status != 200 || len(c.receipts) != 0 {
		t.Fatal("application acknowledgement")
	}
	req["challenge"] = c.hello()
	if c.send(req) != nil || c.pool.calls.Load() != 1 {
		t.Fatal("ack allowed write replay")
	}
	c.send(c.controlRequest())
	if len(c.receipts) != 1 {
		t.Fatal("missing receipt")
	}
	c.prune(time.Now().Add(25 * time.Hour))
	if len(c.receipts) != 0 || len(c.operations) != 0 || len(c.grants) != 0 {
		t.Fatal("did not expire")
	}
}

func TestLocalRejectUntrusted(t *testing.T) {
	c := newLocalClient(t)
	for _, modify := range []func(*Binding){
		func(b *Binding) { b.Source = "manual" },
		func(b *Binding) { b.Environment = "custom" },
		func(b *Binding) { b.Retiring = true },
		func(b *Binding) { b.Broker = "mqtt://fixture.invalid" },
		func(b *Binding) { b.WorldID = "" },
		func(b *Binding) { b.Pending = &pendingCommit{} },
	} {
		b := c.binding
		modify(&b)
		if c.connector.trustedGateway(b) {
			t.Fatal("untrusted binding")
		}
	}
	c.address = ""
	if c.connector.presence(c.binding, "online")["lanAddress"] != nil || c.connector.localGrant(c.ctx, c.binding, c.body).Status < 400 {
		t.Fatal("inactive listener")
	}
}

func TestLocalStrictWire(t *testing.T) {
	c := newLocalClient(t)
	for _, raw := range []string{
		"{\"action\":\"hello\",\"action\":\"hello\"}",
		"{\"ACTION\":\"hello\"}",
		"{\"action\":\"hello\",\"extra\":1}",
		"{\"action\":\"hello\"}null",
	} {
		if c.frame(c.ctx, c.packet([]byte(raw))) != "" {
			t.Fatal("invalid action accepted")
		}
	}
	iv := make([]byte, 12)
	rand.Read(iv)
	iv[0] |= 128
	header := "SZL2 " + str(c.body["grantId"]) + " " + hex.EncodeToString(iv)
	ciphertext := c.aead.Seal(nil, iv, []byte("{\"action\":\"hello\"}"), []byte(header))
	if c.frame(c.ctx, header+" "+base64.StdEncoding.EncodeToString(ciphertext)) != "" {
		t.Fatal("response IV accepted")
	}
	valid := c.packet([]byte("{\"action\":\"hello\"}"))
	parts := strings.Split(valid, " ")
	damaged, _ := base64.StdEncoding.DecodeString(parts[3])
	damaged[0] ^= 1
	parts[3] = base64.StdEncoding.EncodeToString(damaged)
	if c.frame(c.ctx, strings.Join(parts, " ")) != "" || c.frame(c.ctx, valid) == "" {
		t.Fatal("invalid tag consumed IV")
	}
}

func TestLocalTicketScope(t *testing.T) {
	c := newLocalClient(t)
	target := obj(c.body["targets"].([]any)[0])
	for key, value := range map[string]string{"entityId": "switch.other", "service": "switch.turn_off", "ticket": "malformed"} {
		original := target[key]
		target[key] = value
		if c.parseGrant(c.ctx, c.body) != nil {
			t.Fatal("scope violation", key)
		}
		target[key] = original
	}
	c.body["targets"] = []any{target, target}
	if c.parseGrant(c.ctx, c.body) != nil {
		t.Fatal("ambiguous grant")
	}
	c.body["targets"] = []any{}
	c.body["issuedAt"] = float64(time.Now().UnixMilli() - 6000)
	if c.parseGrant(c.ctx, c.body) != nil {
		t.Fatal("clock skew")
	}
	g := c.grants[str(c.body["grantId"])]
	if g.operationTime(g.deadline.Add(-1234*time.Millisecond)) != g.expiresAt-1234 {
		t.Fatal("monotonic attribution")
	}
	for _, domain := range []string{"switch", "fan", "light", "lock", "cover", "climate", "input_boolean", "water_heater", "humidifier", "homeassistant"} {
		for _, service := range []string{"turn_on", "turn_off", "toggle", "open"} {
			a := localAction{"device", "key", domain + "." + service}
			allowed := (domain == "switch" || domain == "fan" || domain == "light" || domain == "climate" || domain == "water_heater" || domain == "input_boolean" || domain == "humidifier") && (service == "turn_on" || service == "turn_off")
			if a.allowed(domain+".entity") != allowed {
				t.Fatal("allow-list", domain, service)
			}
		}
	}
}

func TestLocalReceiptAttribution(t *testing.T) {
	c := newLocalClient(t)
	c.pool.manual = true
	if c.send(c.controlRequest())["outcome"] != "confirmed" || c.commandState("switch.fixture", "on", "fixture-update") {
		t.Fatal("GET readback masked a physical change")
	}
	c.pool.manual = false
	c.pool.rejected = true
	if c.send(c.controlRequest())["outcome"] != "rejected" || c.commandState("switch.fixture", "on", "manual") {
		t.Fatal("preflight failure masked a real event")
	}
	c.pool.rejected = false
	c.pool.readbackFailed = true
	if c.send(c.controlRequest())["outcome"] != "accepted" || c.commandState("switch.fixture", "on", "manual") || !c.commandState("switch.fixture", "on", "fixture-update") {
		t.Fatal("accepted service lost on readback error")
	}
}

func TestLocalContainerNetwork(t *testing.T) {
	if lanNamespace(true, false, false) || lanNamespace(true, true, true) || !lanNamespace(true, true, false) || !lanNamespace(false, false, false) {
		t.Fatal("host network selection")
	}
}

func TestLocalPowerModeReceipt(t *testing.T) {
	c := newLocalClient(t)
	for _, mode := range []string{"cool", "heat"} {
		attempt := &localAttempt{entity: "climate.ac", state: "on", until: time.Now().Add(time.Minute), done: make(chan struct{})}
		c.mu.Lock()
		c.commands["op"] = attempt
		c.mu.Unlock()
		result := make(chan bool, 1)
		go func() { result <- c.commandState("climate.ac", mode, "stamp") }()
		c.mu.Lock()
		attempt.state = "cool"
		attempt.updated = "stamp"
		close(attempt.done)
		c.mu.Unlock()
		if matched := <-result; matched != (mode == "cool") {
			t.Error("wrong event attribution", mode)
		}
	}
}
