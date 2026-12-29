package seenzus

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// WithPairOwner attaches the authenticated caller's stable identity to a pairing command.
func WithPairOwner(ctx context.Context, id string) context.Context {
	return access.WithPairingAuthority(ctx, access.PairingAuthority{Owner: id})
}

const pairLifetime = 10 * time.Minute

var environments = map[string]string{
	"cn":     "https://app.seenzus.cn/api/seenzus",
	"global": "https://seenzus.ai/api/seenzus",
}

type directPair struct {
	removalVerifier            string // memory only, never part of pairingSession
	id                         string
	mode                       string
	environment                string // Local label for status, persistence and trust.
	mappedOrigin               string // Canonical HTTPS origin pinned by machine policy, if any.
	wireEnvironment            string // Fixed when the relay accepts this session.
	issuer                     access.PairingAuthority
	approvalID                 string
	candidate                  *Binding
	expires                    time.Time
	timer                      *time.Timer
	cancel                     context.CancelFunc
	listener                   net.Listener
	digest                     [32]byte
	address                    string
	cloud                      pairingSession
	device                     *devicePolling
	redirect, scope, requestID string
	consumed                   bool
	stopAuth                   func() bool
	rid                        string
	ad                         *advertisement
	claimID                    string
	claimReady                 chan struct{}
}

func (c *Connector) clearPair() {
	c.closeReceipt()
	p := c.pairing
	c.pairing = nil
	if p == nil {
		return
	}
	c.notify()
	if p.ad != nil {
		p.ad.stop()
	}
	if p.stopAuth != nil {
		p.stopAuth()
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	if p.cancel != nil {
		p.cancel()
	}
	if p.listener != nil {
		p.listener.Close()
	}
}
func (c *Connector) ClosePairing() { c.life.Lock(); defer c.life.Unlock(); c.clearPair() }

// Enrollment supersedes any invitation approved before a local owner existed.
func (c *Connector) CloseDiscovery() {
	c.life.Lock()
	defer c.life.Unlock()
	if c.pairing != nil && c.pairing.rid != "" {
		c.clearPair()
	}
}
func (c *Connector) machineName() string {
	s, e := config.Load(c.root)
	if e == nil && s.MachineName != "" {
		return s.MachineName
	}
	return c.defaultName()
}
func (c *Connector) defaultName() string {
	name, _ := os.Hostname()
	if validMachineName(name) {
		return name
	}
	return "seenzus-gateway"
}
func validMachineName(s string) bool {
	if s != strings.TrimSpace(s) || s == "" || utf8.RuneCountInString(s) > 64 || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

var environmentLabel = regexp.MustCompile("^[a-z0-9-]{1,32}$")

// A production label and its origin are inseparable. Custom labels are
// stored with their exact endpoint and survive a restart without CLI state.
func matchesEnvironment(base, label string) bool {
	expected := environmentFor(base)
	if expected != "custom" {
		return label == expected
	}
	_, reserved := environments[label]
	return !reserved && environmentLabel.MatchString(label)
}

func preset(args object) (string, string, error) {
	env := first(str(args["environment"]), "cn")
	raw := str(args["api_base"])
	if raw != "" && str(args["environment"]) == "" {
		env = "custom"
	}
	if env == "custom" {
		base, e := apiBase(raw)
		if e != nil {
			return "", "", e
		}
		if rawLabel, ok := args["custom_environment"]; ok {
			if args["environment"] != "custom" || raw == "" || environmentFor(base) != "custom" || !matchesEnvironment(base, str(rawLabel)) {
				return "", "", invalid()
			}
			env = str(rawLabel)
		}
		return env, base, nil
	}
	base, ok := environments[env]
	if !ok || raw != "" {
		return "", "", invalid()
	}
	return env, base, nil
}
func allowedArgs(a object, allowed ...string) bool {
	for key, v := range a {
		found := false
		for _, k := range allowed {
			if key == k {
				found = true
				break
			}
		}
		if !found {
			return false
		}
		if _, ok := v.(string); !ok {
			return false
		}
	}
	return true
}
func (c *Connector) direct(ctx context.Context, b Binding, a object) (any, error) {
	return c.directWithClaim(ctx, b, a, "")
}
func (c *Connector) directWithClaim(ctx context.Context, b Binding, a object, claimHash string) (any, error) {
	mode := str(a["mode"])
	if mode != "lan" && mode != "relay" {
		return nil, invalid()
	}
	op := first(str(a["operation"]), "start")
	allowed := []string{"kind", "mode", "operation"}
	switch op {
	case "discover":
		if mode != "lan" || a["expected_invitation_id"] == nil {
			return nil, invalid()
		}
		allowed = append(allowed, "expected_invitation_id", "environment", "lan_ip")
	case "start":
		allowed = append(allowed, "machine_name", "expected_invitation_id")
		if mode == "relay" {
			allowed = append(allowed, "environment", "api_base", "callback_scope", "custom_environment")
		}
	case "rename":
		allowed = append(allowed, "machine_name")
	case "paste":
		if mode != "relay" {
			return nil, invalid()
		}
		allowed = append(allowed, "link")
	case "cancel":
		allowed = append(allowed, "invitation_id")
	case "poll", "open", "inspect":
	case "approve", "reject":
		allowed = append(allowed, "approval_id")
	default:
		return nil, invalid()
	}
	if !allowedArgs(a, allowed...) || op == "paste" && str(a["link"]) == "" {
		return nil, invalid()
	}
	issuer := access.PairingIssuer(ctx)
	if issuer.Owner == "" {
		issuer.Owner = "local-admin"
	}
	operator := !issuer.MCP && issuer.Owner == "local-admin"
	if op == "discover" {
		if !operator || !issuer.Browser || issuer.Discovery == nil || issuer.Window != nil || environments[str(a["environment"])] == "" {
			return nil, invalid()
		}
		issuer.Commit = issuer.Discovery
		if b.Broker != "" || b.Retiring || b.Pending != nil || c.pending.Load() || c.committing {
			return nil, config.NewError(2, "already_bound", "This gateway is unavailable for pairing.")
		}
	}
	if _, ok := a["custom_environment"]; ok && (config.MachineGateway(c.root) || !operator || issuer.Browser || issuer.Window != nil || a["environment"] != "custom" || str(a["api_base"]) == "") {
		return nil, invalid()
	}
	if issuer.MCP && (op == "approve" || op == "reject" || op == "open" || op == "inspect" || op == "paste" || mode == "relay" && issuer.Window == nil && (a["api_base"] != nil || a["environment"] == "custom")) {
		return nil, invalid()
	}
	if c.pairing != nil && (!time.Now().Before(c.pairing.expires) || guarded(c.pairing.issuer, func() error { return nil }) != nil) {
		c.clearPair()
	}
	p := c.pairing
	// Do holds life through creation and replacement. An omitted selector
	// keeps legacy rotation, while an explicit empty ID requires no invite.
	if expected, supplied := a["expected_invitation_id"].(string); supplied {
		if !operator || (expected != "" && !segment.MatchString(expected)) {
			return nil, invalid()
		}
		if (p == nil && expected != "") || (p != nil && p.id != expected) {
			return nil, config.NewError(3, "pairing_changed", "This invitation has changed. Refresh its status.")
		}
	}
	reviewer := p != nil && operator && p.issuer.MCP
	switch op {
	case "open", "inspect", "poll", "approve", "reject":
	default:
		reviewer = false
	}
	if p != nil && p.issuer.Owner != issuer.Owner && !reviewer {
		return nil, config.NewError(3, "pairing_busy", "A different administrator owns the active pairing invitation.")
	}
	if b.Broker != "" {
		switch op {
		case "poll", "open", "inspect":
			result := c.status(b)
			result["status"] = "bound"
			if b.Pending != nil {
				result["status"] = "waiting"
				result["mode"] = "relay"
				result["expires_at"] = b.Pending.Expires
				if issuer.MCP && issuer.Owner != b.PairOwner {
					return nil, invalid()
				}
			}
			result["mode"] = mode
			return result, nil
		case "rename":
		default:
			return nil, config.NewError(2, "already_bound", "Unbind the existing connector before pairing.")
		}
	}
	if op == "rename" || a["machine_name"] != nil {
		name := str(a["machine_name"])
		if !validMachineName(name) {
			return nil, invalid()
		}
		if e := config.Update(c.root, func(s *config.Settings) { s.MachineName = name }); e != nil {
			return nil, unavailable()
		}
		if op == "rename" {
			return c.status(b), nil
		}
	}
	result := c.status(b)
	result["mode"] = mode
	if c.parent == nil || c.parent.Err() != nil {
		return nil, config.NewError(4, "not_running", "Start the gateway before pairing.")
	}
	if op == "cancel" {
		if issuer.Browser || a["invitation_id"] != nil {
			if p == nil || p.mode != mode || str(a["invitation_id"]) == "" || str(a["invitation_id"]) != p.id {
				return nil, config.NewError(3, "pairing_changed", "This invitation has changed. Refresh its status.")
			}
		} else if p != nil && p.mode != mode {
			return nil, invalid()
		}
		c.clearPair()
		result["status"] = "idle"
		return result, nil
	}
	if op == "approve" || op == "reject" {
		if !reviewer || p.mode != mode || p.candidate == nil || p.approvalID == "" || str(a["approval_id"]) != p.approvalID {
			return nil, invalid()
		}
		if op == "reject" {
			c.clearPair()
			result["status"] = "idle"
			return result, nil
		}
		return c.finishDirect(p, *p.candidate)
	}
	if op == "open" && p != nil || op == "poll" || op == "inspect" || op == "paste" {
		if p == nil || (op == "poll" || op == "paste") && p.mode != mode {
			if op == "paste" {
				return nil, invalid()
			}
			result["status"] = "idle"
			if c.lastFailure != "" && (operator || c.lastOwner == issuer.Owner) {
				result["status"] = "error"
				result["error"] = c.lastFailure
			}
			return result, nil
		}
		if op == "paste" {
			values, err := p.link(str(a["link"]))
			if err != nil {
				return nil, err
			}
			out, _, err := c.consume(p, values)
			return out, err
		}
		if p.mode == "relay" && p.device == nil {
			result["redirect_uri"], result["callback_scope"] = p.redirect, p.scope
		}
		result["status"] = "waiting"
		result["mode"] = p.mode
		result["invitation_id"] = p.id
		result["operator_review"] = reviewer
		result["environment"] = p.environment
		result["expires_at"] = p.expires
		result["address"] = p.address
		if p.rid != "" {
			result["rid"], result["advertising"] = p.rid, p.ad.active()
			result["authorizing"] = p.claimID != ""
		}
		if p.issuer.MCP && !reviewer && p.mode == "lan" {
			result["confirmation_url"] = p.issuer.ReviewURL
		}
		if p.candidate != nil {
			result["status"] = "approval_required"
			if reviewer {
				next := p.candidate
				result["approval_id"] = p.approvalID
				// The normalized broker includes the WS route. binding rejects userinfo, queries and fragments.
				result["broker"] = next.Broker
				result["bridge_id"] = next.BridgeID
				result["topic_root"] = next.TopicRoot
				result["source_name"] = next.SourceName
				result["environment"] = next.Environment
			}
		}
		return result, nil
	}
	p = &directPair{id: uuid(), mode: mode, issuer: issuer, expires: time.Now().UTC().Add(pairLifetime)}
	result["invitation_id"] = p.id
	if issuer.MCP && mode == "lan" {
		result["requires_operator_approval"] = true
		result["confirmation_url"] = issuer.ReviewURL
	}
	if op == "discover" {
		p.environment = str(a["environment"])
		err := guarded(issuer, func() error {
			return c.openDiscovery(ctx, p, result, str(a["lan_ip"]))
		})
		if err != nil {
			return nil, err
		}
		if result["lan_addresses"] != nil {
			return result, nil
		}
	} else if mode == "lan" {
		if e := c.startLAN(p, result, nil); e != nil {
			return nil, e
		}
	} else {
		env, base, e := preset(a)
		if e != nil {
			return nil, e
		}
		if !matchesEnvironment(base, env) {
			return nil, invalid()
		}
		// Resolve only after issuer checks. Never synthesize a caller override.
		if env == "custom" && len(c.origins) != 0 {
			if origin := httpsOrigin(base); c.origins[origin] != "" {
				env, p.mappedOrigin = c.origins[origin], origin
			}
		}
		p.environment = env
		if scope, legacy := a["callback_scope"]; legacy {
			if scope == "" {
				return nil, invalid()
			}
			if e = c.relayAddress(p, str(scope)); e != nil {
				return nil, e
			}
			p.cloud, e = c.createPair(ctx, base, c.machineName(), p)
			if e != nil || !validCloudLink(base, p.cloud.AuthorizationURL, p.mappedOrigin) {
				if p.listener != nil {
					p.listener.Close()
				}
				return nil, unavailable()
			}
			result["redirect_uri"], result["callback_scope"] = p.redirect, p.scope
		} else {
			p.cloud, p.device, e = c.createDevicePair(ctx, base, claimHash, p)
			if e != nil {
				return nil, e
			}
		}
		if !p.cloud.Expires.IsZero() && p.cloud.Expires.Before(p.expires) {
			p.expires = p.cloud.Expires
		}
		result["environment"] = env
		result["authorization_url"] = p.cloud.AuthorizationURL
		result["qr_text"] = p.cloud.AuthorizationURL
		result["connection_code"] = p.cloud.AuthorizationURL
	}
	result["expires_at"] = p.expires
	result["status"] = "waiting"
	if op != "discover" {
		c.clearPair()
		c.pairing = p
	}
	c.lastOwner, c.lastFailure = issuer.Owner, ""
	c.notify()
	p.timer = time.AfterFunc(time.Until(p.expires), func() {
		c.life.Lock()
		defer c.life.Unlock()
		if c.pairing == p {
			c.clearPair()
		}
	})
	if mode == "relay" {
		var watch context.Context
		watch, p.cancel = context.WithCancel(c.parent)
		if p.listener != nil {
			c.serveRelay(p)
		}
		if p.device != nil {
			go c.watchDevice(watch, p)
		} else if !p.cloud.V2 {
			go c.watchRelay(watch, p)
		}
	}
	return result, nil
}
func (c *Connector) watchRelay(ctx context.Context, p *directPair) {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// A legacy session endpoint can report expiry, never broker credentials.
		payload, err := pairingRequest(ctx, p.cloud.API, http.MethodGet, "session/"+url.PathEscape(p.cloud.ID), nil)
		if err == nil && payload["sessionId"] == p.cloud.ID && payload["status"] == "expired" {
			c.life.Lock()
			if c.pairing == p && !p.consumed {
				c.clearPair()
			}
			c.life.Unlock()
			return
		}
	}
}

func guarded(issuer access.PairingAuthority, f func() error) error {
	if issuer.Commit == nil {
		return f()
	}
	return issuer.Commit(f)
}

// Caller holds life. Revocation and the final binding write are serialized.
// The relay request has completed before this critical section.
func (c *Connector) finishDirect(p *directPair, next Binding) (any, error) {
	if c.pairing != p {
		return nil, invalid()
	}
	var receipt net.Listener
	defer func() {
		c.clearPair()
		if receipt != nil {
			c.rememberClaim(p, receipt)
		}
	}()
	var out any
	err := guarded(p.issuer, func() error {
		if c.parent == nil || c.parent.Err() != nil || !time.Now().Before(p.expires) || p.issuer.Window != nil && p.issuer.Window.Err() != nil {
			return unavailable()
		}
		b, err := c.load()
		if err != nil || b.Broker != "" {
			return unavailable()
		}
		next.PairOwner = p.issuer.Owner
		out, err = c.storeBinding(b, next)
		return err
	})
	if err != nil {
		c.lastFailure = "pairing_failed"
		return nil, err
	}
	if p.rid != "" {
		receipt, p.listener = p.listener, nil
	}
	result := obj(out)
	result["mode"] = p.mode
	result["status"] = "bound"
	return result, nil
}

func validCloudLink(base, raw, mappedOrigin string) bool {
	if len(raw) > 2953 {
		return false
	}
	u, e := url.Parse(raw)
	b, err := url.Parse(base)
	if e != nil || err != nil || u.User != nil || u.Fragment != "" || strings.ContainsAny(raw, "#\\") {
		return false
	}
	// A mapped session never gets the legacy production-page exception.
	if mappedOrigin != "" {
		return httpsOrigin(raw) == mappedOrigin
	}
	return u.Scheme == b.Scheme && strings.EqualFold(u.Host, b.Host) || u.Scheme == "https" && u.Host == "app.seenzus.cn" && u.Path == "/ha-connect"
}
func secureCredentials(b Binding) bool {
	u, e := url.Parse(b.Broker)
	return e == nil && (b.Username == "" && b.Password == "" || u.Scheme == "mqtts" || u.Scheme == "wss" || config.Loopback(u.Hostname()))
}
