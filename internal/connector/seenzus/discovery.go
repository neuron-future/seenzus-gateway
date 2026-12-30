package seenzus

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// The installer grants a single, short LAN invitation, never a general
// management credential. The discovery name is independent of both secrets.
func (c *Connector) openDiscovery(ctx context.Context, p *directPair, out object, choice string) error {
	addresses := c.discoveryIPs
	if addresses == nil {
		addresses = localListenIPs
	}
	ips, err := addresses()
	if err != nil {
		return err
	}
	// The direct management socket supplies the reachable address. Never
	// infer it from Host, forwarded headers or the caller's remote address.
	preferred := os.Getenv("SEENZUS_GATEWAY_PAIR_LAN_IP")
	if dst, _ := ctx.Value(http.LocalAddrContextKey).(*net.TCPAddr); preferred == "" && dst != nil && dst.IP.IsPrivate() && dst.IP.To4() != nil {
		preferred = dst.IP.String()
	}
	if preferred != "" {
		if choice != "" && choice != preferred {
			return lanUnavailable()
		}
		choice = preferred
	}
	if choice == "" && len(ips) > 1 {
		options := make([]string, len(ips))
		for i, ip := range ips {
			options[i] = ip.String()
		}
		delete(out, "invitation_id")
		out["status"], out["lan_addresses"] = "select_interface", options
		return nil
	}
	ip := ips[0]
	if choice != "" {
		ip = net.ParseIP(choice)
		if !slices.ContainsFunc(ips, ip.Equal) {
			return lanUnavailable()
		}
	}
	p.rid = strings.ToLower(rand.Text())
	p.expires = time.Now().UTC().Add(5 * time.Minute)
	if err := c.startLAN(p, out, ip); err != nil {
		return err
	}
	// Keep a failed replacement from invalidating an existing invitation.
	// Retire the previous announcement before the first packet of this one.
	c.clearPair()
	c.pairing = p
	advertise := c.advertise
	if advertise == nil {
		advertise = advertiseDiscovery
	}
	// A blocked multicast socket must not block a pinned invitation by IP.
	ad, err := advertise(p.listener.Addr().(*net.TCPAddr), p.rid, p.expires)
	if err == nil {
		p.ad = ad
	}
	out["rid"], out["environment"], out["advertising"] = p.rid, p.environment, p.ad.active()
	return nil
}

// A dropped success response can be retried without granting a second
// binding. Only the current binding and the identical claim qualify.
// This memory-only receipt is never advertised or restored.
type claimReceipt struct {
	pair     *directPair
	until    time.Time
	listener net.Listener
	timer    *time.Timer
}

func (c *Connector) closeReceipt() {
	if r := c.receipt; r != nil {
		c.receipt = nil
		r.timer.Stop()
		r.listener.Close()
	}
}

func (c *Connector) rememberClaim(p *directPair, ln net.Listener) {
	until := time.Now().Add(time.Minute)
	if p.expires.Before(until) {
		until = p.expires
	}
	r := &claimReceipt{pair: p, listener: ln, until: until}
	c.receipt = r
	r.timer = time.AfterFunc(time.Until(until), func() {
		c.life.Lock()
		defer c.life.Unlock()
		if c.receipt == r {
			c.closeReceipt()
		}
	})
}

func (c *Connector) replayClaim(p *directPair) bool {
	r := c.receipt
	if r == nil || r.pair != p || !time.Now().Before(r.until) {
		return false
	}
	b, err := c.load()
	return err == nil && b.Broker != "" && !b.Retiring && b.SessionID == p.cloud.ID
}

// A private invitation can request one Device Flow session. LAN callers
// never supply broker credentials, a cloud origin or an account identity.
func (c *Connector) claimDiscovery(p *directPair, w http.ResponseWriter, r *http.Request, raw []byte) {
	var in struct {
		Token       string `json:"claim_token"`
		RID         string `json:"rid"`
		Environment string `json:"environment"`
		Request     string `json:"request_id"`
	}
	_, valid := claimFields(raw, "claim_token", "rid", "environment", "request_id")
	if !valid || json.Unmarshal(raw, &in) != nil || !browserKey.MatchString(in.Request) {
		w.WriteHeader(400)
		return
	}
	digest := sha256.Sum256([]byte(in.Token))
	if len(in.Token) != 64 || subtle.ConstantTimeCompare(digest[:], p.digest[:]) != 1 || in.RID != p.rid {
		w.WriteHeader(403)
		return
	}
	if in.Environment != p.environment {
		w.WriteHeader(400)
		return
	}
	c.life.Lock()
	defer c.life.Unlock()
	if p.claimID != "" && p.claimID != in.Request {
		w.WriteHeader(409)
		return
	}
	if ready := p.claimReady; ready != nil {
		c.life.Unlock()
		select {
		case <-ready:
		case <-r.Context().Done():
		}
		c.life.Lock()
		if r.Context().Err() != nil {
			return
		}
	}
	if c.parent == nil || c.parent.Err() != nil || !time.Now().Before(p.expires) {
		w.WriteHeader(410)
		return
	}
	if c.pairing != p {
		if !c.replayClaim(p) {
			w.WriteHeader(410)
			return
		}
	} else if !c.discoveryAvailable(p) {
		c.clearPair()
		w.WriteHeader(409)
		return
	} else if p.claimID == "" {
		p.claimID = in.Request
		p.claimReady = make(chan struct{})
		if p.ad != nil {
			p.ad.stop()
			p.ad = nil
		}
		c.notify()
		err := c.authorizeDiscovery(p)
		close(p.claimReady)
		p.claimReady = nil
		if err != nil {
			if c.pairing == p {
				c.failDevice()
			}
			w.WriteHeader(503)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(object{"authorization_url": p.cloud.AuthorizationURL, "expires_at": p.expires})
}

func (c *Connector) discoveryAvailable(p *directPair) bool {
	b, err := c.load()
	return err == nil && b.Broker == "" && !b.Retiring && b.Pending == nil && !c.pending.Load() && !c.committing &&
		guarded(p.issuer, func() error { return nil }) == nil
}

// Hold a reservation, never the connector lock, across the network call.
// A cancelled or replaced invitation cannot install a late session.
func (c *Connector) authorizeDiscovery(p *directPair) error {
	ctx, cancel := context.WithDeadline(c.parent, minTime(p.expires, time.Now().Add(7*time.Second)))
	p.cancel = cancel
	candidate := &directPair{environment: p.environment}
	base := environments[p.environment]
	c.life.Unlock()
	session, device, err := c.createDevicePair(ctx, base, "", candidate)
	c.life.Lock()
	defer cancel()
	if err != nil || ctx.Err() != nil || c.pairing != p || !c.discoveryAvailable(p) {
		return unavailable()
	}
	p.cloud, p.device = session, device
	p.wireEnvironment, p.removalVerifier = candidate.wireEnvironment, candidate.removalVerifier
	p.expires = minTime(p.expires, session.Expires)
	p.timer.Reset(time.Until(p.expires))
	watch, cancelWatch := context.WithCancel(c.parent)
	p.cancel = cancelWatch
	go c.watchDevice(watch, p)
	return nil
}
