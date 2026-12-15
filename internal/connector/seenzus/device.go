package seenzus

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Keep the poll credential out of pairingSession, which legacy clients serialize.
type devicePolling struct {
	secret   string
	interval time.Duration
}

func deviceUnsupported() error {
	return config.NewError(4, "device_flow_unsupported", "The pairing service does not support Device Flow. Update the service before pairing.")
}

// claimHash is reserved for a trusted local provisioning flow. A normal QR
// invitation has no claim step and must omit it.
func (c *Connector) createDevicePair(ctx context.Context, base, claimHash, env string) (pairingSession, *devicePolling, error) {
	var none pairingSession
	if claimHash != "" && !browserKey.MatchString(claimHash) {
		return none, nil, invalid()
	}
	cfg, err := config.Load(c.root)
	if err != nil || cfg.InstallID == "" || len(cfg.InstallID) > 64 {
		return none, nil, unavailable()
	}
	state, err := config.Random()
	if err != nil {
		return none, nil, unavailable()
	}
	s, _ := c.pool.View()
	body := object{"flow": "device", "protocolVersion": 2, "environment": env, "state": state, "haInstanceId": cfg.InstallID,
		"bridgeName": c.machineName(), "bridgeVersion": config.BuildVersion, "platform": "homeassistant", "haVersion": s.EngineVersion}
	if claimHash != "" {
		body["claimHash"] = claimHash
	}
	reply, err := pairingRequest(ctx, base, "POST", "session", body)
	if err != nil {
		var f *pairingFailure
		if errors.As(err, &f) && (f.status == 404 || f.status == 400 && (f.reason == "invalid_pairing_context" || f.reason == "missing_redirect_or_state")) {
			return none, nil, deviceUnsupported()
		}
		return none, nil, unavailable()
	}
	if reply["flow"] != "device" || reply["protocolVersion"] != float64(2) {
		return none, nil, deviceUnsupported()
	}
	id, secret := str(reply["sessionId"]), str(reply["deviceSecret"])
	key, e := base64.RawURLEncoding.Strict().DecodeString(secret)
	link := str(reply["pairingPageUrl"])
	expiry, err := time.Parse(time.RFC3339Nano, str(reply["expiresAt"]))
	if reply["ok"] != true || reply["environment"] != env || reply["status"] != "pending" ||
		!strings.HasPrefix(id, "wps_") || len(id) <= 4 || !segment.MatchString(id) ||
		len(secret) != 43 || e != nil || len(key) != 32 || err != nil || !expiry.After(time.Now()) ||
		!validDeviceLink(base, link, id) {
		return none, nil, invalid()
	}
	interval := 2 * time.Second
	if raw, ok := reply["interval"]; ok {
		n, ok := raw.(float64)
		if !ok || n < 1 || n > pairLifetime.Seconds() || n != float64(int(n)) {
			return none, nil, invalid()
		}
		interval = time.Duration(n) * time.Second
	}
	return pairingSession{API: base, ID: id, State: state, AuthorizationURL: link, Created: time.Now().UTC(), Expires: expiry, V2: true}, &devicePolling{secret, interval}, nil
}

func validDeviceLink(base, link, id string) bool {
	if len(link) > 2953 || strings.ContainsAny(link, "#\\%") {
		return false
	}
	origin, e := url.Parse(base)
	u, err := url.Parse(link)
	if e != nil || err != nil || u.User != nil || origin.Scheme != u.Scheme || u.Path != "/pair" || u.RawQuery != "session_id="+id || strings.HasSuffix(u.Host, ":") {
		return false
	}
	canonical := func(v *url.URL) string {
		port := v.Port()
		if port == "" {
			if v.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		}
		return net.JoinHostPort(strings.ToLower(v.Hostname()), port)
	}
	return canonical(origin) == canonical(u)
}

func (c *Connector) watchDevice(ctx context.Context, p *directPair) {
	delay := p.device.interval
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		c.life.Lock()
		if !c.deviceActive(ctx, p) {
			c.life.Unlock()
			return
		}
		c.life.Unlock()
		// No connector lock during HTTP. An authorized response consumes the secret
		// server-side, so never retry a failed exchange or a lost result returning 404.
		reply, err := pairingRequest(ctx, p.cloud.API, "POST", "session/poll", object{"sessionId": p.cloud.ID, "deviceSecret": p.device.secret})
		c.life.Lock()
		if !c.deviceActive(ctx, p) {
			c.life.Unlock()
			return
		}
		var f *pairingFailure
		switch {
		case err != nil && (!errors.As(err, &f) || f.status == 429 || f.status == 408 || f.status >= 500):
			delay = max(p.device.interval, min(delay*2, 30*time.Second))
		case err != nil || reply["ok"] != true || reply["sessionId"] != p.cloud.ID:
			c.failDevice()
			c.life.Unlock()
			return
		case reply["status"] == "pending" && reply["code"] == nil && reply["state"] == nil:
			delay = p.device.interval
		default:
			code := str(reply["code"])
			if reply["status"] != "authorized" || strings.TrimSpace(code) == "" || len(code) > 4096 ||
				subtle.ConstantTimeCompare([]byte(p.cloud.State), []byte(str(reply["state"]))) != 1 {
				c.failDevice()
			} else {
				_, _, _ = c.exchangePair(p, code, false)
			}
			c.life.Unlock()
			return
		}
		c.life.Unlock()
		timer.Reset(delay)
	}
}

// Caller holds life. A late response must never clear a replacement invitation.
func (c *Connector) deviceActive(ctx context.Context, p *directPair) bool {
	if c.pairing != p || p.consumed {
		return false
	}
	if ctx.Err() != nil || !time.Now().Before(p.expires) || p.issuer.Window != nil && p.issuer.Window.Err() != nil || guarded(p.issuer, func() error { return nil }) != nil {
		c.clearPair()
		return false
	}
	return true
}
func (c *Connector) failDevice() {
	c.lastFailure = "pairing_failed"
	c.clearPair()
}
