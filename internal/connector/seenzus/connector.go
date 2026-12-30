package seenzus

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

const bindingFile = "seenzus-binding.json"

type devicePool interface {
	View() (pool.Snapshot, <-chan struct{})
	Do(context.Context, string, map[string]any) (any, error)
	PrepareControl(string, string, map[string]any, bool) (func(context.Context) (any, error), error)
}

// UpdateSource deliberately accepts no parameters from the broker. Wake
// queues an ordinary, rate-limited check against the local trusted source.
type UpdateSource interface {
	Status() map[string]any
	Wake()
}

type Connector struct {
	catalogDisabledBinding string // last verified disabled status, protected by life
	catalogEpoch           string // verified in this process, protected by life
	catalogWake            chan struct{}
	catalogCancel          context.CancelFunc
	catalogDone            chan struct{} // closed under life when the HTTP request returns
	catalogStop            *catalogStop  // permanent rejection awaiting a durable stop
	flowWrites             int           // configuration POSTs holding back deletion planning
	flowRefresh            bool          // deletion evidence overlapped a configuration POST
	catalogView            atomic.Pointer[catalogProjection]
	catalogChanged         func()
	cloud                  cloudSync
	origins                map[string]string // Immutable administrator policy for new relay invitations.
	trust                  map[string]bool   // nil keeps the original environment-only policy.
	history                mqttHistory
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
	afterRemoval           func()
	blockedDevices         map[string]bool // reappearances awaiting durable pruning, protected by life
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
	synced                 catalogProgress
	pairing                *directPair
	lanAddress             func() (net.IP, error)
	discoveryIPs           func() ([]net.IP, error)
	listenLAN              func(string, string) (net.Listener, error)
	advertise              func(*net.TCPAddr, string, time.Time) (*advertisement, error)
	receipt                *claimReceipt
}

func New(root string, p *pool.Pool) *Connector {
	return NewWithAgents(root, p, access.New(root))
}

// NewWithAgents shares the daemon's revocation lock with deferred activation.
func NewWithAgents(root string, p *pool.Pool, agents *access.Store) *Connector {
	return NewWithAgentsAndUpdates(root, p, agents, nil)
}

func NewWithAgentsAndUpdates(root string, p *pool.Pool, agents *access.Store, updates UpdateSource) *Connector {
	c := &Connector{root: root, pool: p, agents: agents, updates: updates, origins: machineOrigins(root), trust: machineTrust(root),
		cloud: cloudSync{wake: make(chan string, 1), ack: make(chan struct{}, 1)}}
	if p != nil {
		p.OnRegistry = c.observeRegistry
		c.afterRemoval = p.AfterRemoval
		c.catalogChanged = p.ProjectionChanged
	}
	c.catalogWake = make(chan struct{}, 1)
	return c
}

func NewWithUpdates(root string, p *pool.Pool, updates UpdateSource) *Connector {
	return NewWithAgentsAndUpdates(root, p, access.New(root), updates)
}

func (c *Connector) presence(b Binding, status string) object {
	out := presence(b, status, c.requests.Load(), c.errors.Load())
	out["bridgeVersion"] = config.BuildVersion
	// Only labels covered by the active machine policy are online-only.
	// Unmapped bindings keep their original offline and will capabilities.
	if (status == "online" || !c.mapsLabel(b.Environment)) && c.gateway != nil && c.trustedGateway(b) && !c.pending.Load() {
		capabilities := obj(out["capabilities"])
		capabilities["integration_pairing"] = true
		capabilities["integration_pairing_language"] = true
		capabilities["integration_pairing_cancel"] = true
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
	rec, e := readRecordFile(c.root)
	if e != nil {
		return Binding{}, e
	}
	return validatedBinding(rec.Binding)
}

func validatedBinding(b Binding) (Binding, error) {
	if b.Cloud != nil && (!b.Cloud.valid(b) || !control.ValidUnbindOption("binding_id", b.BindingID)) {
		return Binding{}, unavailable()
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
	c.catalogEpoch = ""
	c.catalogDisabledBinding = ""
	if rec, err := readRecordFile(c.root); err == nil && rec.Catalog != nil && c.syncBindingRecord() == nil {
		c.projectCatalog(rec)
	}
	c.resetChecks()
	c.parent = ctx
	b, e := c.load()
	if e == nil {
		c.pending.Store(b.Retiring)
		c.lastOwner = b.PairOwner
	}
	// Controls consult both durable indexes on demand. A full union is needed
	// only at backup/restore boundaries, never to bring the read channel online.
	if e == nil && c.synchronizeIndex(b) == nil && b.Cloud == nil {
		c.start(b)
	}
	if e == nil && b.Pending != nil {
		c.resumeCommit(ctx, b)
	}
	c.life.Unlock()
	var receipts sync.WaitGroup
	receipts.Go(func() { c.receiptLoop(ctx) })
	receipts.Go(func() { c.catalogLoop(ctx) })
	defer receipts.Wait()
	c.reconcile(ctx, "")
	c.life.Lock()
	if current, err := c.load(); err == nil && current.Cloud != nil && c.cancel == nil && c.synchronizeIndex(current) == nil {
		c.start(current)
	}
	c.life.Unlock()
	joinSetup := startPanther(ctx, c)
	defer joinSetup()
	retry := time.NewTicker(3 * time.Second)
	defer retry.Stop()
	check := time.NewTicker(time.Second)
	defer check.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case hint := <-c.cloud.wake:
			c.reconcile(ctx, hint)
		case <-check.C:
			c.reconcile(ctx, "")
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
				if current, err := c.load(); err == nil && current.Retiring && current.Cloud == nil {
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

// A retained clear and a confirmed empty catalog both have count zero.
// Publish the count and its validity together for concurrent status readers.
type catalogProgress struct{ count atomic.Pointer[int64] }

func (p *catalogProgress) reset()        { p.count.Store(nil) }
func (p *catalogProgress) Store(n int64) { p.count.Store(&n) }
func (p *catalogProgress) Load() int64   { n, _ := p.snapshot(); return n }
func (p *catalogProgress) snapshot() (int64, bool) {
	if n := p.count.Load(); n != nil {
		return *n, true
	}
	return 0, false
}

func (c *Connector) status(b Binding) object {
	connected := c.connected.Load()
	count, ready := c.synced.snapshot()
	cfg, cfgErr := config.Load(c.root)
	result := object{"machine_name": first(cfg.MachineName, c.defaultName()), "pending_commit": b.Pending != nil, "ha_instance_id": cfg.InstallID, "world_name": b.WorldName, "world_id": b.WorldID, "source_name": b.SourceName, "source_id": b.SourceID, "device_count": count, "catalog_ready": connected && ready, "environment": first(b.Environment, b.SourceName), "kind": "seenzus", "suggest": cfgErr == nil && b.Broker == "" && cfg.SeenzusTip != TipDeclined, "bound": b.Broker != "" && b.Pending == nil, "pending_cleanup": b.Retiring, "connected": connected, "bridge_id": b.BridgeID, "topic_root": b.TopicRoot, "request_count": c.requests.Load(), "error_count": c.errors.Load()}
	// A recorded refusal suppresses suggestions, never an explicit future bind.
	if b.Broker != "" && b.Pending == nil {
		result["catalog_removal_enabled"] = false
		projection := c.catalogView.Load()
		switch {
		case b.CatalogRemoval.Proof == "":
			result["catalog_removal_reason"] = "pairing_missing_catalog_removal_proof"
		case !c.removalAuthorized(b):
			result["catalog_removal_reason"] = "pairing_not_authorized"
		case b.BindingID != "" && c.catalogDisabledBinding == b.BindingID:
			result["catalog_removal_reason"] = "cloud_disabled"
		case projection != nil && projection.binding == b.BindingID && projection.reason != "":
			result["catalog_removal_reason"] = projection.reason
			if projection.reason == catalogTooLarge || projection.reason == catalogRejectedSize {
				result["catalog_removal_limit_bytes"] = maxCatalogBytes
			}
		case c.catalogEpoch == "":
			result["catalog_removal_reason"] = "disabled_or_unverified"
		default:
			result["catalog_removal_enabled"] = true
		}
	}
	switch {
	case b.Broker != "" || b.Pending != nil:
		result["setup_choice"] = "seenzus"
	case cfgErr != nil:
		result["setup_choice"] = "unknown"
	case cfg.SeenzusTip == TipDeclined:
		result["setup_choice"] = "independent"
	case cfg.SeenzusTip == "":
		result["setup_choice"] = "undecided"
	default:
		result["setup_choice"] = "prompted"
	}
	if ts := c.lastHeartbeat.Load(); b.Broker != "" && ts > 0 {
		result["heartbeat_seconds"] = int64(time.Since(time.Unix(ts, 0)).Seconds())
	}
	if g := b.Cloud; g != nil && b.Pending == nil {
		result["unbind_supported"] = true
		result["pending_cleanup"] = b.Retiring || g.Request != ""
		result["force_allowed"] = c.cloud.offlineID == b.BindingID && !g.Denied
		switch {
		case g.Denied:
			result["unbind_state"] = "insufficient_permission"
		case c.cloud.offlineID == b.BindingID:
			result["unbind_state"] = "unbind_offline"
		case b.Retiring:
			result["unbind_state"] = "unbind_revoking"
		case g.Request != "":
			result["unbind_state"] = "unbind_unverified"
		}
	}
	return result
}

type localDiagnosticsKey struct{}
type localBindingIDKey struct{}

// WithLocalBindingID enables the unbind precondition in authenticated
// loopback status responses, without enabling diagnostics for the dashboard.
func WithLocalBindingID(ctx context.Context) context.Context {
	return context.WithValue(ctx, localBindingIDKey{}, true)
}

// WithLocalDiagnostics marks a daemon request after authentication and
// loopback socket verification. No command argument can opt into it.
func WithLocalDiagnostics(ctx context.Context) context.Context {
	return context.WithValue(ctx, localDiagnosticsKey{}, true)
}

func (c *Connector) Do(ctx context.Context, action string, args object) (any, error) {
	c.life.Lock()
	defer c.life.Unlock()
	b, err := c.load()
	if err != nil {
		return nil, err
	}
	if action == "unbind" {
		for key, value := range args {
			if !control.ValidUnbindOption(key, value) {
				return nil, config.NewError(2, "invalid_request", "Invalid connector unbind arguments.")
			}
		}
		bridgeID, checkBridge := args["bridge_id"]
		bindingID, checkBinding := args["binding_id"]
		if checkBridge && (b.Broker == "" || bridgeID != b.BridgeID) ||
			checkBinding && (b.Broker == "" || bindingID != b.BindingID) {
			return nil, config.NewError(3, "binding_changed", "The connector binding has changed. Check the current binding before retrying.")
		}
	}
	if c.provisioning && (action == "bind" || action == "unbind") {
		return nil, provisioningBusy()
	}
	if action == "bind" && args["operation"] == "wait" {
		return c.waitPair(ctx, args)
	}
	// A legacy admin and the local owner share a principal. Check the
	// caller's own approval under life before any path can displace a window,
	// including a manual bind or an unbind with no durable binding yet.
	if p := c.pairing; p != nil && p.rid != "" && (action == "bind" || action == "unbind") {
		op := args["operation"]
		observe := action == "bind" && args["mode"] != nil && (op == "inspect" || op == "poll" || op == "open" || op == "rename")
		if !observe {
			issuer := access.PairingIssuer(ctx)
			if issuer.Discovery == nil || issuer.Discovery(func() error { return nil }) != nil {
				return nil, config.NewError(3, "pairing_busy", "Use the trusted installer or local owner session to change this invitation.")
			}
		}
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
		result := c.status(b)
		result["pairing_pending"] = c.pairing != nil && time.Now().Before(c.pairing.expires)
		if ctx.Value(localBindingIDKey{}) == true && b.Broker != "" && b.Pending == nil {
			// Upgrade a legacy binding once under life. Never expose an ID
			// that a restart or another status reader cannot recover.
			if b.BindingID == "" {
				b.BindingID, err = config.Random()
				if err != nil || c.writeBinding(b) != nil {
					return nil, unavailable()
				}
			}
			if !control.ValidUnbindOption("binding_id", b.BindingID) {
				return nil, unavailable()
			}
			result["binding_id"] = b.BindingID
		}
		if ctx.Value(localDiagnosticsKey{}) == true {
			result["mqtt_diagnostics"] = c.history.status()
		}
		return result, nil
	case "dismiss":
		if err = config.Update(c.root, func(s *config.Settings) { s.SeenzusTip = TipDeclined }); err != nil {
			return nil, err
		}
		return c.status(b), nil
	case "unbind":
		if b.Cloud != nil {
			return c.requestCloudUnbind(ctx, b, args)
		}
		force := control.Bool(args, "force")
		if !force && !control.Bool(args, "yes") {
			return nil, config.NewError(3, "confirmation_required", "Confirm removal of the legacy binding before unbinding.")
		}
		// Pin the cleanup scope before stopping publishers. A retry must
		// never widen a local-only retirement back to broker cleanup.
		if b.Broker != "" && (!b.Retiring || force && !b.RetireLocalOnly) {
			b.Retiring = true
			b.RetireLocalOnly = force
			if c.writeBinding(b) != nil {
				return nil, unavailable()
			}
		}
		c.clearPair()
		c.pending.Store(b.Retiring)
		c.stop() // Drain every old publisher before issuing retained tombstones.
		if err = c.finishRetirement(ctx, b); err != nil {
			return nil, err
		}
		result := c.status(Binding{})
		if force || b.RetireLocalOnly {
			result["local_only"] = true
		}
		return result, nil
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
	// Every new binding gets a fresh identity even when bridge IDs are reused.
	next.BindingID, err = config.Random()
	if err != nil {
		return nil, unavailable()
	}
	// Retain the previous spelling before an equivalent bind overwrites it.
	if err = rememberBroker(c.root, b); err != nil {
		return nil, unavailable()
	}
	if err = c.writeBinding(next); err != nil {
		return nil, unavailable()
	}
	if err = c.synchronizeIndex(next); err != nil {
		if c.writeBinding(b) != nil {
			c.stop()
		}
		return nil, unavailable()
	}
	c.resetChecks()
	// A new durable binding can win the race with recovery of a previous
	// visible-but-unsynced clear. Never inherit the old LAN retirement gate.
	c.pending.Store(next.Retiring)
	if c.cancel == nil {
		c.start(next)
	}
	if next.Pending == nil {
		c.wakeBinding(next)
		c.wakeCatalog()
	}
	c.notify()
	return c.status(next), nil
}
func (c *Connector) runBinding(ctx context.Context, b Binding) {
	if c.localInfo != nil && c.trustedGateway(b) {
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
		c.synced.reset()
		if ctx.Err() != nil {
			return
		}
		c.wakeBinding(b)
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

// Caller holds life. The persisted retirement mode applies to every retry.
func (c *Connector) finishRetirement(ctx context.Context, b Binding) error {
	if b.Cloud != nil {
		return unconfirmed()
	}
	if b.Broker != "" {
		if err := rememberBroker(c.root, b); err != nil {
			return unavailable()
		}
		if !b.Retiring || ctx.Err() != nil {
			return cleanupPending()
		}
		if !b.RetireLocalOnly && !c.retireWithOptions(ctx, b, c.clientOptions(b), mqtt.NewClient) {
			return cleanupPending()
		}
	}
	return c.clearBinding()
}

func (c *Connector) clearBinding() error {
	if config.WritePrivate(c.root, pairingFile, pairingSession{}) != nil || c.synchronizeIndex(Binding{}) != nil || c.writeBinding(Binding{}) != nil {
		return unavailable()
	}
	c.finishLocalClear()
	return nil
}

func (c *Connector) finishLocalClear() {
	c.resetChecks()
	c.pending.Store(false)
	c.synced.reset()
	c.lastHeartbeat.Store(0)
	c.lastOwner, c.lastFailure = "", ""
	c.notify()
}

func (c *Connector) retireWithOptions(ctx context.Context, b Binding, opts *mqtt.ClientOptions, newClient func(*mqtt.ClientOptions) mqtt.Client) bool {
	// Paho's implicit 3.1 retry can mask a transient 3.1.1 refusal with
	// an authentication error. Negotiate only on an explicit version refusal.
	start := time.Now()
	deadline := start.Add(6 * time.Second)
	for version := uint(4); ; version = 3 {
		o := *opts // each dial needs its own fence and callbacks
		o.SetProtocolVersion(version)
		a := newAttempt(b)
		a.started = start
		fence := attachTransportFence(&o)
		fence.attempt = a
		o.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			a.observe("conn_lost", err)
			a.trigger("conn_lost", "connection", "session", err, nil)
		})
		m := newClient(&o)
		err := connectMQTT(m, fence, deadline)
		if version == 4 && err == packets.ErrorRefusedBadProtocolVersion && ctx.Err() == nil {
			continue
		}
		defer c.history.finish(a, "retire")
		if err != nil {
			return b.Retiring && (err == packets.ErrorRefusedBadUsernameOrPassword || err == packets.ErrorRefusedNotAuthorised)
		}
		pub := &sessionPublisher{client: m, topics: routes(b), fenceTransport: fence.Fence, attempt: a, transport: fence, ws: a.row.Transport == "ws" || a.row.Transport == "wss", sessionCtx: ctx}
		return pub.retire(ctx)
	}
}

func connectMQTT(m mqtt.Client, fence *transportFence, deadline time.Time) error {
	var token mqtt.Token
	if time.Now().Before(deadline) {
		token = m.Connect()
	}
	var err error
	if left := time.Until(deadline); left <= 0 || !token.WaitTimeout(left) {
		err = context.DeadlineExceeded
		fence.attempt.trigger("connect_timeout", "connect", "session", err, nil)
	} else if err = token.Error(); err != nil {
		fence.attempt.trigger("connect_error", "connect", "session", err, nil)
	} else {
		return nil
	}
	fence.Fence()
	m.Disconnect(0)
	return err
}

func wait(ctx context.Context, t mqtt.Token) bool {
	timer := time.NewTimer(publishTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.Done():
		return t.Error() == nil && ctx.Err() == nil
	case <-timer.C:
		return false
	}
}

func (p *sessionPublisher) retire(ctx context.Context) bool {
	defer p.handoffs.Wait()
	defer p.closeClient(100)
	defer p.acks.Wait()
	for _, name := range []string{"catalog", "presence"} {
		j := p.job(ctx, name+"_clear", p.topics.path(name), true, []byte{})
		if p.send(ctx, j) != admitted || !j.wait(ctx) {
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
		p.attempt.closingNow()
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

func publish(ctx context.Context, m mqtt.Client, topic string, retained bool, v any) bool {
	return (&sessionPublisher{client: m}).publish(ctx, "result", topic, retained, v, 0)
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

func (c *Connector) clientOptions(b Binding) *mqtt.ClientOptions {
	// Paho checks the Remaining Length before allocating its payload buffer. The
	// longest accepted command topic is below 600 bytes, plus the QoS packet ID.
	timeout := 4 * time.Second
	if u := endpoint(b.Broker); u.Scheme == "ws" || u.Scheme == "wss" {
		timeout = 10 * time.Second
	}
	return mqtt.NewClientOptions().SetLogger(slog.New(slog.DiscardHandler)).AddBroker(mqttURL(b)).SetClientID(v2Namespace + "-" + digest([]string{b.TopicRoot, b.BridgeID})[:20]).SetUsername(b.Username).SetPassword(b.Password).SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}).SetAutoReconnect(false).SetConnectTimeout(4 * time.Second).SetWriteTimeout(timeout).SetKeepAlive(30 * time.Second).SetMaxIncomingPacketSize(c.packetLimit(b) + 1024)
}

func (c *Connector) session(parent context.Context, b Binding) bool {
	return c.sessionWithClient(parent, b, mqtt.NewClient)
}

func (c *Connector) sessionWithClient(parent context.Context, b Binding, newClient func(*mqtt.ClientOptions) mqtt.Client) bool {
	return c.sessionWithOptions(parent, b, c.clientOptions(b), newClient)
}

func (c *Connector) sessionWithOptions(parent context.Context, b Binding, opts *mqtt.ClientOptions, newClient func(*mqtt.ClientOptions) mqtt.Client) (abandoned bool) {
	a := newAttempt(b)
	defer func() {
		kind := "retry"
		if parent.Err() != nil {
			kind = "shutdown"
		}
		c.history.finish(a, kind)
	}()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	t := routes(b)
	in := make(chan incoming, 16)
	opts.SetAutoAckDisabled(true)
	fence := attachTransportFence(opts)
	fence.attempt = a
	will, _ := json.Marshal(c.presence(b, "offline"))
	opts.SetBinaryWill(t.path("presence"), will, 1, true)
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		a.observe("conn_lost", err)
		if parent.Err() == nil && ctx.Err() == nil {
			a.trigger("conn_lost", "connection", "session", err, nil)
		}
		cancel()
	})
	m := newClient(opts)
	if connectMQTT(m, fence, time.Now().Add(6*time.Second)) != nil {
		return
	}
	pub := &sessionPublisher{connector: c, client: m, binding: b, topics: t, stateGate: make(chan struct{}, 1), sessionCancel: cancel, sessionCtx: ctx, fenceTransport: fence.Fence, transport: fence, attempt: a, ws: a.row.Transport == "ws" || a.row.Transport == "wss"}
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
		pub.acks.Wait()
		if !pub.abandoned.Load() && m.IsConnectionOpen() && !(b.Cloud != nil && c.pending.Load()) {
			off, done := context.WithTimeout(context.Background(), time.Second)
			fence.offline.Store(true)
			pub.publish(off, "offline", t.path("presence"), true, c.presence(b, "offline"), 0)
			done()
			pub.acks.Wait()
		}
		pub.closeClient(100)
		pub.handoffs.Wait()
		abandoned = pub.abandoned.Load()
	}()
	// An ordered Paho callback never calls Publish or waits for a PUBACK.
	// Its dedicated producer is bounded independently of command workers.
	refusals := make(chan *mqttJob, 16)
	workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case j := <-refusals:
				if pub.send(ctx, j) != admitted {
					return
				}
				j.ack()
			}
		}
	})
	refuse := func(r refusal) {
		if ctx.Err() != nil {
			return
		}
		c.errors.Add(1)
		raw, _ := json.Marshal(result(b, r.id, outcome{Status: r.status, Error: r.reason}))
		j := pub.job(ctx, "refusal", t.path("result/"+r.id), false, raw)
		j.ack = r.ack
		select {
		case refusals <- j:
		default:
			pub.stopJob(j, "publish:refusal:queue_full", "queue", nil, false)
		}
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
		if len(msg.Payload()) > int(c.packetLimit(b)) || (len(msg.Payload()) > maxCommandBytes && !grantEnvelope(msg.Payload())) {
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
	sub := m.Subscribe(t.path("command/+"), 1, handler)
	if !wait(ctx, sub) {
		if ctx.Err() == nil {
			if err := sub.Error(); err != nil {
				a.trigger("subscribe_error", "subscribe", "session", err, nil)
			} else {
				a.trigger("subscribe_timeout", "subscribe", "session", context.DeadlineExceeded, nil)
			}
		}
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
					if ctx.Err() == nil {
						a.trigger("conn_lost", "connection", "full", mqtt.ErrNotConnected, nil)
					}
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
					if !pub.sendResult(ctx, id, item.sequence, r) {
						cancel()
						return
					}
					item.ack()
					// Reconciliation may stop this session immediately. Wait
					// for the QoS 1 result before waking the reconciler.
					if r.checkBinding {
						c.wakeBinding(b)
					}
					if r.fullSnapshotReady && r.Status == 200 {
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
	if c.gateway != nil && c.trustedGateway(b) {
		changes := c.gateway.Changes()
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-changes:
					if !pub.publish(ctx, "auth_change", t.path("state/auth_session_changed"), false, object{}, 0) {
						cancel()
						return
					}
				}
			}
		}()
	}
	online := func(op string) bool {
		ok := pub.publish(ctx, op, t.path("presence"), true, c.presence(b, "online"), 0)
		if ok {
			a.online()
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
	if !online("online") {
		return
	}
	c.connected.Store(true)
	c.wakeBinding(b)
	workers.Go(func() {
		heartbeat := time.NewTicker(30 * time.Second)
		defer heartbeat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-heartbeat.C:
				if !online("heartbeat") {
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
				return pub.publish(ctx, "lan_receipt", t.path("state/lan_control"), false, v, 0)
			})
		}()
	}
	pub.syncPool(ctx)
	if ctx.Err() == nil {
		a.trigger("pool_sync_exit", "sync", "session", nil, nil)
	}
	return
}

func (p *sessionPublisher) sendResult(ctx context.Context, id string, sequence uint64, r response) bool {
	var barrier uint64
	if r.fullSnapshotReady && r.Status == 200 {
		barrier = sequence
	}
	return p.publish(ctx, "result", p.topics.path("result/"+id), false, result(p.binding, id, r.outcome), barrier)
}
