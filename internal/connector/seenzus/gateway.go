package seenzus

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Gateway is wired before Run. No raw daemon command, file or provider URL
// can be selected by the broker.
type Gateway interface {
	Info(context.Context) (map[string]any, error)
	Search(context.Context, string) (map[string]any, error)
	Auth(ctx, lifetime context.Context, action, owner string, body map[string]any) (map[string]any, error)
	Changes() <-chan struct{}
}

func (c *Connector) SetGateway(g Gateway) { c.gateway = g; c.localInfo = g.Info }

// v2Namespace is the fixed four-byte protocol identifier shared by the
// cloud command path, pairing URI scheme and MQTT client ID. Keep it
// independent of the executable name across releases.
const v2Namespace = "\x6d\x6f\x74\x65"
const gatewayPrefix = "/api/seenzus/" + v2Namespace + "/"

var ownerID = regexp.MustCompile("^[a-f0-9]{64}$")

// Only the daemon host can extend trust. One malformed entry invalidates
// the entire list. Never authorize the catch-all custom environment.
func (c *Connector) trustedEnvironment(label string) bool {
	if environments[label] != "" {
		return true
	}
	if label == "custom" || !environmentLabel.MatchString(label) {
		return false
	}
	list, configured := os.LookupEnv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS")
	if c.trust != nil {
		if !c.trust[label] {
			return false
		}
		// If both sources exist, require approval from both.
		if !configured {
			return true
		}
	}
	found := false
	for _, entry := range strings.Split(list, ",") {
		if entry == "custom" || !environmentLabel.MatchString(entry) {
			return false
		}
		found = found || entry == label
	}
	return found
}

func (c *Connector) trustedGateway(b Binding) bool {
	return c.trustedEnvironment(b.Environment) && secureWebPair(b)
}

func secureWebPair(b Binding) bool {
	if b.Source != "web_pair" || b.WorldID == "" || b.SourceID == "" || b.BridgeID == "" || b.Retiring || b.Pending != nil || b.Broker == "" || b.Username == "" || b.Password == "" {
		return false
	}
	u := endpoint(b.Broker)
	return u.Scheme == "mqtts" || u.Scheme == "wss"
}

// Only correlation IDs go into this bounded replay fence. Never pass an
// authorization request or result to the durable device operation ledger.
type gatewayFence struct {
	mu  sync.Mutex
	ids map[string]time.Time
}

func (f *gatewayFence) accept(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if f.ids == nil {
		f.ids = make(map[string]time.Time)
	}
	for key, end := range f.ids {
		if !now.Before(end) {
			delete(f.ids, key)
		}
	}
	if _, seen := f.ids[id]; seen || len(f.ids) >= 2048 {
		return false
	}
	f.ids[id] = now.Add(10 * time.Minute)
	return true
}

func (c *Connector) manage(ctx context.Context, b Binding, r command) response {
	if !c.trustedGateway(b) || c.pending.Load() || c.gateway == nil || c.bindingCtx == nil || c.bindingCtx.Err() != nil || ctx.Err() != nil {
		return denied(403, "Gateway unavailable")
	}
	action := strings.TrimPrefix(r.Path, gatewayPrefix)
	if r.Method == "POST" {
		switch action {
		case "lan/grant":
			return c.localGrant(ctx, b, r.Body)
		case "lan/receipt/ack":
			return c.localAck(ctx, b, r.Body)
		}
	}
	bad := denied(400, "Invalid gateway request")
	owner := str(r.Body["owner"])
	if !ownerID.MatchString(owner) || r.Body["owner"] != owner {
		return bad
	}
	var data object
	var err error
	switch r.Method + " " + action {
	case "GET integrations":
		if len(r.Body) != 1 {
			return bad
		}
		data, err = c.gateway.Info(ctx)
	case "GET integrations/search":
		q := strings.TrimSpace(str(r.Body["query"]))
		if len(r.Body) != 2 || q == "" || len([]rune(q)) > 64 {
			return bad
		}
		data, err = c.gateway.Search(ctx, q)
	case "GET auth/status", "POST auth/start", "POST auth/submit", "POST auth/callback", "POST auth/cancel":
		if r.Method == "POST" && !c.fence.accept(r.MsgID) {
			return denied(409, "Duplicate or busy")
		}
		data, err = c.gateway.Auth(ctx, c.bindingCtx, strings.TrimPrefix(action, "auth/"), owner, r.Body)
		var fault *config.Fault
		if (action == "auth/start" || action == "auth/cancel") && errors.As(err, &fault) {
			if fault.Code == "invalid_authorization" {
				return bad
			}
			if action == "auth/start" && fault.Code == "authorization_conflict" {
				return response{outcome: outcome{Status: 409, Error: "authorization_conflict"}}
			}
		}
	default:
		return denied(404, "Endpoint unavailable")
	}
	if err != nil || ctx.Err() != nil || c.bindingCtx.Err() != nil {
		return denied(409, "Gateway request unavailable")
	}
	return response{outcome: outcome{Status: 200, Data: data}}
}
