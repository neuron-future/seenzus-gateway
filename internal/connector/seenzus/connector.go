package seenzus

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

const bindingFile = "seenzus-binding.json"

type devicePool interface {
	View() (pool.Snapshot, <-chan struct{})
	Do(context.Context, string, map[string]any) (any, error)
	PrepareControl(string, string, map[string]any) (func(context.Context) (any, error), error)
}

// UpdateSource deliberately accepts no parameters from the broker. Wake
// queues an ordinary, rate-limited check against the local trusted source.
type UpdateSource interface {
	Status() map[string]any
	Wake()
}

type Connector struct {
	gateway                Gateway
	bindingCtx             context.Context
	fence                  gatewayFence
	local                  atomic.Pointer[localServer]
	localInfo              func(context.Context) (map[string]any, error)
	updates                UpdateSource
	wakeMu                 sync.Mutex
	lastWake               time.Time
	beforeCommit           func() // test barrier after authorization, before dispatch
	agents                 *access.Store
	root                   string
	pool                   devicePool
	life                   sync.Mutex
	parent                 context.Context
	cancel                 context.CancelFunc
	done                   chan struct{}
	lastHeartbeat          atomic.Int64
	connected              atomic.Bool
	pending                atomic.Bool
	requests, errors       atomic.Uint64
	opMu                   sync.Mutex
	changed                chan struct{}
	lastOwner, lastFailure string
	publicURL              string
	committing             bool
	provisioning           bool
	browserCommitID        string
	browserWindow          context.Context
	synced                 atomic.Int64
	pairing                *directPair
	lanAddress             func() (net.IP, error)
}

func New(root string, p *pool.Pool) *Connector {
	return NewWithAgents(root, p, access.New(root))
}

// NewWithAgents shares the daemon's revocation lock with deferred activation.
func NewWithAgents(root string, p *pool.Pool, agents *access.Store) *Connector {
	return NewWithAgentsAndUpdates(root, p, agents, nil)
}

func NewWithAgentsAndUpdates(root string, p *pool.Pool, agents *access.Store, updates UpdateSource) *Connector {
	return &Connector{root: root, pool: p, agents: agents, updates: updates}
}

func NewWithUpdates(root string, p *pool.Pool, updates UpdateSource) *Connector {
	return NewWithAgentsAndUpdates(root, p, access.New(root), updates)
}

func (c *Connector) presence(b Binding, status string) object {
	out := presence(b, status, c.requests.Load(), c.errors.Load())
	out["bridgeVersion"] = config.BuildVersion
	// Use the same host policy as management requests and LAN grants.
	if c.gateway != nil && trustedGateway(b) && !c.pending.Load() {
		capabilities := obj(out["capabilities"])
		capabilities["integration_pairing"] = true
		capabilities["integration_pairing_language"] = true
	}
	if status == "online" {
		c.localPresence(b, out)
	}
	if c.updates != nil {
		v := c.updates.Status()
		next := str(v["latest_version"])
		available := (v["state"] == "ready" || v["state"] == "available") && config.ReleaseVersion(next)
		out["updateAvailable"] = available
		if available {
			out["latestVersion"] = next
		}
	}
	return out
}

func (c *Connector) load() (Binding, error) {
	var b Binding
	e := config.ReadPrivate(c.root, bindingFile, &b)
	if errors.Is(e, os.ErrNotExist) {
		return b, nil
	}
	if e != nil {
		return b, unavailable()
	}
	if b.Environment != "" && !environmentLabel.MatchString(b.Environment) {
		return Binding{}, unavailable()
	}
	if p := b.Pending; p != nil {
		base, err := apiBase(p.API)
		if err != nil || base != p.API {
			return Binding{}, unavailable()
		}
		if !matchesEnvironment(base, b.Environment) || b.Source != "web_pair" || b.Broker == "" || b.Retiring || !secureCredentials(b) || len(p.Token) < 32 || len(p.Token) > 256 || p.Expires.IsZero() || !segment.MatchString(b.SessionID) {
			return Binding{}, unavailable()
		}
	}
	if b.Broker != "" {
		normalized, err := binding(object{"broker": b.Broker, "bridge_id": b.BridgeID, "topic_root": b.TopicRoot})
		if err != nil || normalized.BridgeID != b.BridgeID || normalized.TopicRoot != b.TopicRoot || normalized.Broker != b.Broker {
			return Binding{}, unavailable()
		}
	}
	return b, nil
}

// The private binding is authoritative. Reconcile the public index after an interruption.
func (c *Connector) synchronizeIndex(b Binding) error {
	settings, err := config.Load(c.root)
	if err != nil {
		return err
	}
	var wanted []string
	if b.Broker != "" && b.Pending == nil {
		wanted = []string{"seenzus"}
	}
	if len(settings.Connectors) == len(wanted) && (len(wanted) == 0 || settings.Connectors[0] == wanted[0]) {
		return nil
	}
	return config.UpdateConnectors(c.root, wanted)
}
func (c *Connector) start(b Binding) {
	if c.parent == nil || c.parent.Err() != nil || b.Broker == "" || b.Retiring || b.Pending != nil {
		return
	}
	ctx, cancel := access.WithBindingLifetime(c.parent)
	c.bindingCtx = ctx
	c.cancel = cancel
	c.done = make(chan struct{})
	done := c.done
	go func() { defer close(done); c.runBinding(ctx, b) }()
}
func (c *Connector) stop() {
	if c.cancel != nil {
		c.cancel()
		<-c.done
		c.cancel = nil
	}
}
func (c *Connector) Run(ctx context.Context) {
	c.life.Lock()
	c.parent = ctx
	b, e := c.load()
	if e == nil {
		c.pending.Store(b.Retiring)
		c.lastOwner = b.PairOwner
	}
	// Controls consult both durable indexes on demand. A full union is needed
	// only at backup/restore boundaries, never to bring the read channel online.
	if e == nil && c.synchronizeIndex(b) == nil {
		c.start(b)
	}
	if e == nil && b.Pending != nil {
		c.resumeCommit(ctx, b)
	}
	c.life.Unlock()
	joinSetup := startPanther(ctx, c)
	defer joinSetup()
	retry := time.NewTicker(3 * time.Second)
	defer retry.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-retry.C:
			c.life.Lock()
			if !c.committing {
				if current, err := c.load(); err == nil && current.Pending != nil {
					c.resumeCommit(ctx, current)
				}
			}
			c.life.Unlock()
			if c.pending.Load() {
				c.life.Lock()
				if current, err := c.load(); err == nil && current.Retiring {
					_ = c.finishRetirement(ctx, current)
				}
				c.life.Unlock()
			}
		}
	}
	c.life.Lock()
	c.stop()
	c.clearPair()
	c.parent = nil
	c.notify()
	c.life.Unlock()
}
func (c *Connector) status(b Binding) object {
	cfg, _ := config.Load(c.root)
	result := object{"machine_name": first(cfg.MachineName, c.defaultName()), "pending_commit": b.Pending != nil, "ha_instance_id": cfg.InstallID, "world_name": b.WorldName, "world_id": b.WorldID, "source_name": b.SourceName, "source_id": b.SourceID, "device_count": c.synced.Load(), "environment": first(b.Environment, b.SourceName), "kind": "seenzus", "bound": b.Broker != "" && b.Pending == nil, "pending_cleanup": b.Retiring, "connected": c.connected.Load(), "bridge_id": b.BridgeID, "topic_root": b.TopicRoot, "request_count": c.requests.Load(), "error_count": c.errors.Load()}
	if ts := c.lastHeartbeat.Load(); b.Broker != "" && ts > 0 {
		result["heartbeat_seconds"] = int64(time.Since(time.Unix(ts, 0)).Seconds())
	}
	return result
}
func (c *Connector) Do(ctx context.Context, action string, args object) (any, error) {
	c.life.Lock()
	defer c.life.Unlock()
	b, err := c.load()
	if err != nil {
		return nil, err
	}
	if c.provisioning && (action == "bind" || action == "unbind") {
		return nil, provisioningBusy()
	}
	if action == "bind" && args["operation"] == "wait" {
		return c.waitPair(ctx, args)
	}
	if b.Pending != nil && action != "status" {
		if action == "bind" && args["mode"] != nil && (args["operation"] == "poll" || args["operation"] == "inspect" || args["operation"] == "open") {
			return c.direct(ctx, b, args)
		}
		if action == "bind" && args["request_id"] != nil && args["request_id"] == b.Pending.RequestID {
			return nil, authorization()
		}
		return nil, config.NewError(4, "pending_commit", "Waiting for seenzus to confirm the binding.")
	}
	switch action {
	case "status":
		return c.status(b), nil
	case "unbind":
		c.clearPair()
		if b.Broker != "" && !b.Retiring {
			b.Retiring = true
			if config.WritePrivate(c.root, bindingFile, b) != nil {
				return nil, unavailable()
			}
		}
		c.pending.Store(b.Retiring)
		c.stop() // Drain every old publisher before issuing retained tombstones.
		if err = c.finishRetirement(ctx, b); err != nil {
			return nil, err
		}
		return c.status(Binding{}), nil
	case "bind":
		if _, ok := args["mode"]; ok {
			return c.direct(ctx, b, args)
		}
		if access.PairingIssuer(ctx).Window != nil && args["manual"] != true {
			return c.browserRelay(ctx, b, args)
		}
		if b.Retiring {
			return nil, cleanupPending()
		}
		var next Binding
		if manual, _ := args["manual"].(bool); manual {
			next, err = binding(args)

		} else {
			if b.Broker != "" {
				return nil, config.NewError(2, "already_bound", "unbind the existing connector before pairing")
			}
			next, err = c.pair(ctx, args)
		}
		if err != nil {
			return nil, err
		}
		if args["request_id"] != nil && !secureCredentials(next) {
			return nil, config.NewError(2, "broker_tls_required", "Use encrypted transport for a remote broker.")
		}
		if b.Broker != "" && !sameBinding(b, next) {
			return nil, config.NewError(2, "already_bound", "unbind the existing connector before selecting another environment")
		}
		var out any
		err = guarded(access.PairingIssuer(ctx), func() error {
			c.clearPair()
			var err error
			out, err = c.storeBinding(b, next)
			return err
		})
		return out, err
	default:
		return nil, invalid()
	}
}
func (c *Connector) storeBinding(b, next Binding) (any, error) {
	var err error
	// Retain the previous spelling before an equivalent bind overwrites it.
	if err = rememberBroker(c.root, b); err != nil {
		return nil, unavailable()
	}
	if err = config.WritePrivate(c.root, bindingFile, next); err != nil {
		return nil, unavailable()
	}
	if err = c.synchronizeIndex(next); err != nil {
		if config.WritePrivate(c.root, bindingFile, b) != nil {
			c.stop()
		}
		return nil, unavailable()
	}
	if c.cancel == nil {
		c.start(next)
	}
	c.notify()
	return c.status(next), nil
}
func (c *Connector) runBinding(ctx context.Context, b Binding) {
	if c.localInfo != nil && localBinding(b) {
		s := newLocalServer(ctx, c, b)
		c.local.Store(s)
		defer c.local.Store(nil)
		waitLocal := s.start()
		defer waitLocal()
	}
	delay := time.Second
	immediate := true
	for ctx.Err() == nil {
		began := time.Now()
		abandoned := c.session(ctx, b)
		c.connected.Store(false)
		if ctx.Err() != nil {
			return
		}
		c.errors.Add(1)
		if time.Since(began) > 30*time.Second {
			delay = time.Second
			immediate = true
		}
		// Recover an invalidated transport immediately, but back off on repeated failures.
		if abandoned && immediate {
			immediate = false
			continue
		}
		immediate = true
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if delay < 16*time.Second {
			delay *= 2
		}
	}
}

func cleanupPending() error {
	return config.NewError(4, "cleanup_pending", "connector unbind is pending broker acknowledgement")
}

// Caller holds life. Keep the credential and the retirement marker until both
// retained empty payloads receive PUBACK. Repeating a tombstone is idempotent.
func (c *Connector) finishRetirement(ctx context.Context, b Binding) error {
	if b.Broker != "" {
		if err := rememberBroker(c.root, b); err != nil {
			return unavailable()
		}
		if !b.Retiring || ctx.Err() != nil {
			return cleanupPending()
		}
		if !retireWithOptions(ctx, b, clientOptions(b), mqtt.NewClient) {
			return cleanupPending()
		}
	}
	if config.WritePrivate(c.root, pairingFile, pairingSession{}) != nil || c.synchronizeIndex(Binding{}) != nil || config.WritePrivate(c.root, bindingFile, Binding{}) != nil {
		return unavailable()
	}
	c.pending.Store(false)
	c.synced.Store(0)
	c.lastHeartbeat.Store(0)
	c.lastOwner, c.lastFailure = "", ""
	c.notify()
	return nil
}

func retireWithOptions(ctx context.Context, b Binding, opts *mqtt.ClientOptions, newClient func(*mqtt.ClientOptions) mqtt.Client) bool {
	fence := attachTransportFence(opts)
	m := newClient(opts)
	if !connectMQTT(m, fence) {
		return false
	}
	pub := &sessionPublisher{client: m, topics: routes(b), fenceTransport: fence.Fence}
	return pub.retire(ctx)
}

func connectMQTT(m mqtt.Client, fence *transportFence) bool {
	token := m.Connect()
	if !token.WaitTimeout(6*time.Second) || token.Error() != nil {
		// Paho may still be negotiating a protocol fallback. Close this
		// connection and reject any later dial before returning ownership.
		fence.Fence()
		m.Disconnect(0)
		return false
	}
	return true
}

func wait(ctx context.Context, t mqtt.Token) bool {
	return pendingPublish{t, time.Now().Add(publishTimeout)}.wait(ctx)
}

type pendingPublish struct {
	token    mqtt.Token
	deadline time.Time
}

func (p pendingPublish) wait(ctx context.Context) bool {
	if p.token == nil || ctx.Err() != nil || time.Until(p.deadline) <= 0 {
		return false
	}
	timer := time.NewTimer(time.Until(p.deadline))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-p.token.Done():
		return ctx.Err() == nil && p.token.Error() == nil
	case <-timer.C:
		return false
	}
}

func (p *sessionPublisher) retire(ctx context.Context) bool {
	defer p.closeClient(100)
	for _, name := range []string{"catalog", "presence"} {
		if !p.publishBytes(ctx, p.topics.path(name), true, []byte{}) {
			return false
		}
	}
	return true
}

func (p *sessionPublisher) closeClient(quiesce uint) {
	p.disconnectOnce.Do(func() {
		if p.abandoned.Load() {
			quiesce = 0
		}
		p.client.Disconnect(quiesce)
	})
}

func (p *sessionPublisher) abandon() {
	p.abandonOnce.Do(func() {
		p.abandoned.Store(true)
		if p.fenceTransport != nil {
			p.fenceTransport()
		}
		if p.sessionCancel != nil {
			p.sessionCancel()
		}
		p.closeClient(0)
	})
}

// Paho cannot withdraw a blocked Publish. Once it returns, the caller owns
// the token and distinguishes a pending QoS 0 write from a QoS 1 PUBACK.
func (p *sessionPublisher) admit(ctx context.Context, watch *stateWatch, send func() mqtt.Token) pendingPublish {
	var revision <-chan struct{}
	if watch != nil {
		revision = watch.view.revision
	}
	deadline := time.Now().Add(publishTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if ctx.Err() != nil || p.abandoned.Load() || !time.Now().Before(deadline) {
		return pendingPublish{}
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	const (
		waiting = iota
		publishing
		returned
		canceled
	)
	var phase atomic.Int32
	result := make(chan mqtt.Token, 1)
	go func(initial <-chan struct{}) {
		select {
		case <-initial:
			result <- nil
			return
		default:
		}
		if ctx.Err() != nil || p.abandoned.Load() || !time.Now().Before(deadline) {
			result <- nil
			return
		}
		if !phase.CompareAndSwap(waiting, publishing) {
			return
		}
		token := send()
		phase.Store(returned)
		result <- token
	}(revision)
	// Only this goroutine advances the private view. Leave the caller's
	// revision intact so it will still process changes after admission.
waitingForAdmission:
	for {
		select {
		case <-ctx.Done():
			break waitingForAdmission
		case <-timer.C:
			break waitingForAdmission
		case token := <-result:
			return pendingPublish{token, deadline}
		case <-revision:
			if !watch.refresh(p.connector.pool) {
				break waitingForAdmission
			}
			revision = watch.view.revision
		}
	}
	// If admission has not started, revoke permission to enter Paho. If
	// Publish returned before cancellation, do not disconnect a healthy client.
	switch phase.Swap(canceled) {
	case publishing:
		p.abandon()
	case returned:
		return pendingPublish{<-result, deadline}
	}
	return pendingPublish{}
}

func (p *sessionPublisher) publishBytes(ctx context.Context, topic string, retained bool, raw []byte) bool {
	return p.admit(ctx, nil, func() mqtt.Token { return p.client.Publish(topic, 1, retained, raw) }).wait(ctx)
}

func (p *sessionPublisher) publish(ctx context.Context, topic string, retained bool, v any) bool {
	if ctx.Err() != nil {
		return false
	}
	raw, err := json.Marshal(v)
	return err == nil && p.publishBytes(ctx, topic, retained, raw)
}

func publish(ctx context.Context, m mqtt.Client, topic string, retained bool, v any) bool {
	return (&sessionPublisher{client: m}).publish(ctx, topic, retained, v)
}

func mqttURL(b Binding) string {
	u := endpoint(b.Broker)
	switch u.Scheme {
	case "mqtt":
		u.Scheme = "tcp"
	case "mqtts":
		u.Scheme = "ssl"
	}
	return u.String()
}

type incoming struct {
	id       string
	payload  []byte
	retained bool
	ack      func()
	sequence uint64
}
type refusal struct {
	id     string
	ack    func()
	status int
	reason string
}

// Once admission fills, produce a correlated rejection without waiting for a
// worker or for another incoming packet on the same MQTT connection.
func enqueue(queue chan<- incoming, item incoming) *refusal {
	select {
	case queue <- item:
		return nil
	default:
	}
	id := item.id
	if req, ok := parseCommand(id, item.payload); ok {
		id = req.MsgID
	}
	return &refusal{id, item.ack, 429, "command_overload"}
}

func (c *Connector) handleCommand(ctx context.Context, b Binding, item incoming) (string, response) {
	req, ok := parseCommand(item.id, item.payload)
	if !ok {
		return item.id, response{outcome: outcome{Status: 400, Error: "invalid_json"}}
	}
	if item.retained {
		return req.MsgID, denied(403, "Retained commands cannot execute")
	}
	c.requests.Add(1)
	run, stop := context.WithTimeout(ctx, 12*time.Second)
	defer stop()
	return req.MsgID, c.dispatch(run, b, req)
}

func clientOptions(b Binding) *mqtt.ClientOptions {
	// Paho checks the Remaining Length before allocating its payload buffer. The
	// longest accepted command topic is below 600 bytes, plus the QoS packet ID.
	return mqtt.NewClientOptions().AddBroker(mqttURL(b)).SetClientID(v2Namespace + "-" + digest([]string{b.TopicRoot, b.BridgeID})[:20]).SetUsername(b.Username).SetPassword(b.Password).SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}).SetAutoReconnect(false).SetConnectTimeout(4 * time.Second).SetWriteTimeout(4 * time.Second).SetKeepAlive(30 * time.Second).SetMaxIncomingPacketSize(packetLimit(b) + 1024)
}

func (c *Connector) session(parent context.Context, b Binding) bool {
	return c.sessionWithClient(parent, b, mqtt.NewClient)
}

func (c *Connector) sessionWithClient(parent context.Context, b Binding, newClient func(*mqtt.ClientOptions) mqtt.Client) bool {
	return c.sessionWithOptions(parent, b, clientOptions(b), newClient)
}

func (c *Connector) sessionWithOptions(parent context.Context, b Binding, opts *mqtt.ClientOptions, newClient func(*mqtt.ClientOptions) mqtt.Client) (abandoned bool) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	t := routes(b)
	in := make(chan incoming, 16)
	opts.SetAutoAckDisabled(true)
	fence := attachTransportFence(opts)
	will, _ := json.Marshal(c.presence(b, "offline"))
	opts.SetBinaryWill(t.path("presence"), will, 1, true)
	opts.SetConnectionLostHandler(func(_ mqtt.Client, _ error) { cancel() })
	m := newClient(opts)
	// Always wait for the bounded handshake before abandoning a client, including on shutdown.
	if !connectMQTT(m, fence) {
		return
	}
	pub := &sessionPublisher{connector: c, client: m, binding: b, topics: t, stateGate: make(chan struct{}, 1), sessionCancel: cancel, fenceTransport: fence.Fence}
	var workers sync.WaitGroup
	var refusing sync.Mutex
	defer func() {
		cancel()
		workers.Wait()
		// An ordered callback runs outside workers. Finish any outstanding
		// admission before deciding whether this client can publish offline.
		refusing.Lock()
		refusing.Unlock()
		if !pub.abandoned.Load() && m.IsConnectionOpen() {
			off, done := context.WithTimeout(context.Background(), time.Second)
			pub.publish(off, t.path("presence"), true, c.presence(b, "offline"))
			done()
		}
		pub.closeClient(100)
		abandoned = pub.abandoned.Load()
	}()
	refuse := func(r refusal) {
		refusing.Lock()
		if ctx.Err() != nil {
			refusing.Unlock()
			return
		}
		c.errors.Add(1)
		raw, _ := json.Marshal(result(b, r.id, outcome{Status: r.status, Error: r.reason}))
		// Publish hands the small QoS-1 reply to Paho's writer with a bounded
		// write timeout. Waiting for PUBACK in this ordered callback would block
		// the reader that must receive it. The original command was not executed.
		token := pub.admit(ctx, nil, func() mqtt.Token {
			return m.Publish(t.path("result/"+r.id), 1, false, raw)
		}).token
		refusing.Unlock()
		if token == nil {
			cancel()
			return
		}
		select {
		case <-token.Done():
			if token.Error() != nil {
				cancel()
				return
			}
		default:
		}
		r.ack()
	}
	var sequence atomic.Uint64
	handler := func(_ mqtt.Client, msg mqtt.Message) {
		if ctx.Err() != nil {
			return
		}
		id, ok := strings.CutPrefix(msg.Topic(), t.path("command/"))
		if !ok || !segment.MatchString(id) {
			msg.Ack()
			return
		}
		if len(msg.Payload()) > int(packetLimit(b)) || (len(msg.Payload()) > maxCommandBytes && !grantEnvelope(msg.Payload())) {
			refuse(refusal{id, msg.Ack, 413, "payload_too_large"})
			return
		}
		if len(msg.Payload()) > maxCommandBytes && len(in) >= 2 {
			refuse(refusal{id, msg.Ack, 429, "command_overload"})
			return
		}
		item := incoming{id: id, payload: append([]byte(nil), msg.Payload()...), retained: msg.Retained(), ack: msg.Ack, sequence: sequence.Add(1)}
		if r := enqueue(in, item); r != nil {
			refuse(*r)
		}
	}
	if !wait(ctx, m.Subscribe(t.path("command/+"), 1, handler)) {
		return
	}
	stream := snapshotStream{pending: make(chan snapshotJob, 1)}
	workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case job := <-stream.pending:
				pub.snapshot(job.ctx, job.snapshot, "full_snapshot", job.id)
				job.cancel()
				if !m.IsConnectionOpen() {
					cancel()
					return
				}
			}
		}
	})
	for i := 0; i < 4; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case item := <-in:
					if ctx.Err() != nil {
						return
					}
					seq := pub.stateSeq.Load()
					id, r := c.handleCommand(ctx, b, item)
					if r.Status >= 400 {
						c.errors.Add(1)
					}
					if !pub.publish(ctx, t.path("result/"+id), false, result(b, id, r.outcome)) {
						cancel()
						return
					}
					item.ack()
					if r.fullSnapshotReady {
						r.fullSnapshot.capturedSeq = seq
						r.fullSnapshot.hasSeq = true
						stream.replace(ctx, item.sequence, id, r.fullSnapshot)
					}
					if r.catalog != nil {
						if _, ok := pub.retainCatalog(ctx, r.catalogSnapshot, "command", id, true, r.catalog); !ok {
							cancel()
							return
						}
					}
					for _, e := range r.states {
						pub.sendStateInGeneration(ctx, e, "command", id, &r.stateGeneration).wait(ctx)
					}
				}
			}
		}()
	}
	if c.gateway != nil && trustedGateway(b) {
		changes := c.gateway.Changes()
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-changes:
					if !pub.publish(ctx, t.path("state/auth_session_changed"), false, object{}) {
						cancel()
						return
					}
				}
			}
		}()
	}
	online := func() bool {
		ok := pub.publish(ctx, t.path("presence"), true, c.presence(b, "online"))
		if ok {
			c.lastHeartbeat.Store(time.Now().Unix())
		}
		return ok
	}
	// Remove any catalog retained by an earlier connection before advertising
	// the bridge online when the engine has not yet supplied a complete snapshot.
	if initial := pub.captureView(); !initial.Ready {
		if _, ok := pub.retainCatalog(ctx, initial, "startup_snapshot", "", false, nil); !ok {
			return
		}
	}
	if !online() {
		return
	}
	c.connected.Store(true)
	workers.Go(func() {
		heartbeat := time.NewTicker(30 * time.Second)
		defer heartbeat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-heartbeat.C:
				if !online() {
					cancel()
					return
				}
			}
		}
	})
	if s := c.local.Load(); s != nil && s.binding == b {
		workers.Add(1)
		go func() {
			defer workers.Done()
			s.flush(ctx, func(v localReceipt) bool {
				return pub.publish(ctx, t.path("state/lan_control"), false, v)
			})
		}()
	}
	pub.syncPool(ctx)
	return
}
