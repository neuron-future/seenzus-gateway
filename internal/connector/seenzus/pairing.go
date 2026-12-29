package seenzus

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const pairingFile = "seenzus-pairing.json"

var browserKey = regexp.MustCompile("^[a-f0-9]{64}$")

type pairingSession struct {
	API, ID, State, AuthorizationURL string
	Created                          time.Time
	Expires                          time.Time
	V2                               bool
	UnbindV1                         bool
}

func authorization() error {
	return config.NewError(3, "authorization_required", "complete authorization using the URL in private/seenzus-pairing.json, then repeat bind")
}
func apiBase(raw string) (string, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || strings.ContainsAny(raw, "?#\\") {
		return "", invalid()
	}
	// Require ASCII (including Punycode) so HTTP's IDNA lookup cannot turn a
	// custom hostname into a production origin after policy checks.
	host := u.Hostname()
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return "", invalid()
		}
	}
	ip := net.ParseIP(host)
	if u.Scheme != "https" && !(u.Scheme == "http" && (ip != nil && ip.IsLoopback() || host == "localhost")) {
		return "", invalid()
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

type pairingFailure struct {
	status int
	reason string
	retry  bool
}

func (*pairingFailure) Error() string { return "pairing request failed" }

// A revoked request must not reach a pooled connection, even when the
// transport would have both a ready connection and a ready Done channel.
type commitTransport struct{ next http.RoundTripper }

func (t commitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	return t.next.RoundTrip(req)
}

// net/http can detach a dial from the request's cancellation. Keep commit
// sockets private to this attempt and use its original deadline and revocation.
func newCommitTransport(ctx context.Context) commitTransport {
	base := http.DefaultTransport
	standard, ok := base.(*http.Transport)
	if !ok {
		// Preserve injected in-memory transports. Never replace them with a network dial.
		return commitTransport{next: base}
	}
	tr := standard.Clone()
	tr.DisableKeepAlives = true
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	tr.DialContext = func(_ context.Context, network, address string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		conn := &commitConn{Conn: raw, ctx: ctx}
		if err := access.RegisterAdminBarrier(ctx, conn.revoke); err != nil {
			return nil, err
		}
		return conn, nil
	}
	// Register before the first TLS handshake byte. CONNECT tunnels also
	// use the wrapped DialContext above, below the transport's TLS layer.
	tr.DialTLS = nil
	tr.DialTLSContext = func(dialCtx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		raw, err := tr.DialContext(dialCtx, network, address)
		if err != nil {
			return nil, err
		}
		cfg := tr.TLSClientConfig.Clone()
		if cfg == nil {
			cfg = &tls.Config{}
		}
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
		cfg.NextProtos = []string{"http/1.1"}
		conn := tls.Client(raw, cfg)
		if err := conn.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, err
		}
		return conn, nil
	}
	return commitTransport{next: tr}
}

type commitWriteHook struct{} // test pause after the last check, before socket I/O

type commitConn struct {
	net.Conn
	ctx     context.Context
	revoked atomic.Bool
	writeMu sync.Mutex
}

func (c *commitConn) Write(data []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.revoked.Load() || c.ctx.Err() != nil {
		if c.Conn != nil {
			_ = c.Conn.Close()
		}
		return 0, context.Canceled
	}
	if pause, ok := c.ctx.Value(commitWriteHook{}).(func(*commitConn)); ok {
		pause(c)
	}
	return c.Conn.Write(data)
}

func (c *commitConn) revoke() {
	c.revoked.Store(true)
	// Interrupt a blocked Write before joining it, never the other way round.
	_ = c.Conn.SetDeadline(time.Unix(1, 0))
	_ = c.Conn.Close()
	c.writeMu.Lock()
	c.writeMu.Unlock()
}

func pairingRequest(ctx context.Context, base, method, path string, body any) (object, error) {
	var in io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		in = bytes.NewReader(raw)
	}
	req, e := http.NewRequestWithContext(ctx, method, base+"/integrations/ha/web-pairing/"+path, in)
	if e != nil {
		return nil, invalid()
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Cache-Control", "no-store")
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if path == "callback/commit" {
		client.Transport = newCommitTransport(ctx)
	}
	res, e := client.Do(req)
	if e != nil {
		return nil, unavailable()
	}
	defer res.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(res.Body, (128<<10)+1))
	if e != nil || len(raw) > 128<<10 {
		return nil, unavailable()
	}
	var out object
	if !jsontext.Value(raw).IsValid() || json.Unmarshal(raw, &out) != nil || out == nil {
		if res.StatusCode != http.StatusOK {
			return nil, &pairingFailure{status: res.StatusCode}
		}
		return nil, unavailable()
	}
	if res.StatusCode != http.StatusOK {
		return nil, &pairingFailure{res.StatusCode, str(out["error"]), out["retryable"] == true}
	}
	if out["isSuccess"] == false {
		return nil, unavailable()
	}
	if inner := obj(out["data"]); inner != nil && (out["code"] != nil || out["message"] != nil || out["isSuccess"] != nil) {
		out = inner
	}
	if out["ok"] == false {
		return nil, unavailable()
	}
	return out, nil
}
func (c *Connector) pair(ctx context.Context, args object) (Binding, error) {
	var none Binding
	var session pairingSession
	name := pairingFile
	if args["request_id"] != nil {
		return none, invalid()
	}
	err := config.ReadPrivate(c.root, name, &session)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return none, unavailable()
	}
	base, err := apiBase(first(str(args["api_base"]), session.API))
	if err != nil {
		if str(args["api_base"]) == "" && session.API == "" {
			return none, config.NewError(3, "authorization_required", "supply the pairing environment API base and callback URI")
		}
		return none, err
	}
	if session.ID != "" && time.Since(session.Created) < 20*time.Minute && base != session.API {
		return none, config.NewError(2, "pairing_environment", "a pairing session already exists for another environment")
	}
	if session.ID == "" || time.Since(session.Created) >= 20*time.Minute {
		if str(args["code"]) != "" || str(args["session_id"]) != "" {
			return none, invalid()
		}
		redirect := str(args["redirect_uri"])
		// Only explicit legacy native callbacks use this compatibility path.
		// Gateway-managed and browser-owned callbacks use the v2 transaction.
		u, e := url.Parse(redirect)
		if e != nil || u.Scheme != v2Namespace || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return none, invalid()
		}
		p := &directPair{environment: environmentFor(base), redirect: redirect}
		session, err = c.createPair(ctx, base, "seenzus-gateway", p)
		if err != nil {
			return none, err
		}
		if config.WritePrivate(c.root, name, session) != nil {
			return none, unavailable()
		}
		return none, authorization()
	}
	if id := str(args["session_id"]); id != "" && id != session.ID {
		return none, invalid()
	}
	var payload object
	if code := str(args["code"]); code != "" {
		stateKey := str(args["state"])
		if len(code) > 4096 || session.State == "" || subtle.ConstantTimeCompare([]byte(stateKey), []byte(session.State)) != 1 {
			return none, invalid()
		}
		if config.WritePrivate(c.root, name, pairingSession{}) != nil {
			return none, unavailable()
		}
		payload, err = pairingRequest(ctx, base, "POST", "callback/exchange", object{"sessionId": session.ID, "state": stateKey, "code": code})
	} else {
		payload, err = pairingRequest(ctx, base, "GET", "session/"+url.PathEscape(session.ID), nil)
	}
	if err != nil {
		return none, err
	}
	if id := str(payload["sessionId"]); id != session.ID || payload["catalogRemoval"] != nil {
		return none, invalid()
	}
	if str(args["code"]) == "" {
		return none, authorization()
	}
	b, e := bindingFromPair(payload, session.ID)
	if e != nil || !secureCredentials(b) {
		return none, invalid()
	}
	return b, nil
}

// Some custom origins know their operator label, others only recognize "custom".
// Retry session creation once on an explicit origin mismatch, keeping the same
// endpoint, state and local trust label. Native legacy requests have no label.
func (p *directPair) requestSession(ctx context.Context, base string, body object) (object, bool, error) {
	// Enforce the ASCII origin boundary before either attempt, even for callers
	// that did not select the endpoint through preset.
	if _, err := apiBase(base); err != nil {
		return nil, false, err
	}
	wireEnv := p.environment
	v2 := body["protocolVersion"] == 2
	if v2 {
		body["environment"] = wireEnv
		body["capabilities"] = object{unbindCapability: true}
	}
	reply, err := pairingRequest(ctx, base, http.MethodPost, "session", body)
	var failure *pairingFailure
	retried := errors.As(err, &failure) && failure.status == http.StatusBadRequest && failure.reason == "pairing_origin_mismatch" &&
		v2 && wireEnv != "custom" && environmentFor(base) == "custom"
	if retried {
		wireEnv = "custom"
		body["environment"] = wireEnv
		reply, err = pairingRequest(ctx, base, http.MethodPost, "session", body)
	}
	if err != nil {
		return nil, retried, err
	}
	p.wireEnvironment = wireEnv
	return reply, retried, nil
}

func (c *Connector) createPair(ctx context.Context, base, machineName string, p *directPair) (pairingSession, error) {
	stateKey, err := config.Random()
	if err != nil {
		return pairingSession{}, unavailable()
	}
	s, _ := c.pool.View()
	body := object{"bridgeName": machineName, "bridgeVersion": config.BuildVersion, "platform": "homeassistant", "haVersion": s.EngineVersion, "redirectUri": p.redirect, "state": stateKey}
	if strings.HasSuffix(p.redirect, CallbackPath) && (strings.HasPrefix(p.redirect, "http://") || strings.HasPrefix(p.redirect, "https://")) {
		cfg, e := config.Load(c.root)
		if e != nil || cfg.InstallID == "" || len(cfg.InstallID) > 64 {
			return pairingSession{}, unavailable()
		}
		body["haInstanceId"], body["protocolVersion"] = cfg.InstallID, 2
		c.offerRemoval(p, base, body)
	}
	reply, retried, e := p.requestSession(ctx, base, body)
	if e != nil {
		return pairingSession{}, e
	}
	session := pairingSession{API: base, ID: str(reply["sessionId"]), State: stateKey, AuthorizationURL: first(str(reply["pairingPageUrl"]), str(reply["authorizeUrl"]), str(reply["pairingUrl"])), Created: time.Now().UTC(), V2: reply["protocolVersion"] == float64(2)}
	if reply["catalogRemoval"] != nil || p.removalVerifier != "" && (!session.V2 || httpsOrigin(session.AuthorizationURL) != httpsOrigin(base)) {
		return pairingSession{}, invalid()
	}
	// Only a first-attempt legacy response may omit the version and label.
	if !session.V2 && (retried || reply["protocolVersion"] != nil) {
		return pairingSession{}, invalid()
	}
	session.UnbindV1 = session.V2 && body["protocolVersion"] == 2 && obj(reply["capabilities"])[unbindCapability] == true
	if env := reply["environment"]; (session.V2 || env != nil) && env != p.wireEnvironment {
		return pairingSession{}, invalid()
	}
	if raw := str(reply["expiresAt"]); raw != "" {
		session.Expires, e = time.Parse(time.RFC3339Nano, raw)
		if e != nil || !session.Expires.After(time.Now()) {
			return pairingSession{}, invalid()
		}
	}
	if !segment.MatchString(session.ID) || session.ID == "." || session.ID == ".." || session.AuthorizationURL == "" {
		return pairingSession{}, unavailable()
	}
	return session, nil
}

var numericPort = regexp.MustCompile("^[0-9]{1,5}$")

func bindingFromPair(payload object, sessionID string) (Binding, error) {
	var none Binding
	mqtt := obj(payload["mqtt"])
	if mqtt == nil {
		return none, authorization()
	}
	host := str(mqtt["host"])
	if host == "" || len(host) > 253 || strings.ContainsAny(host, "[]/%@?# \\") || strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return none, invalid()
	}
	if port := mqtt["port"]; port != nil {
		if !numericPort.MatchString(fmt.Sprint(port)) {
			return none, invalid()
		}
		host = net.JoinHostPort(host, fmt.Sprint(port))
	}
	u := url.URL{Scheme: first(str(mqtt["scheme"]), "mqtt"), Host: host, Path: str(mqtt["path"])}
	b, err := binding(object{"broker": u.String(), "bridge_id": first(str(mqtt["bridgeId"]), str(payload["bridgeId"])), "topic_root": mqtt["topicRoot"], "username": mqtt["username"], "password": mqtt["password"]})
	if err != nil {
		return none, err
	}
	b.WorldID, b.WorldName = str(payload["worldId"]), str(payload["worldName"])
	b.Source = "web_pair"
	b.SessionID = sessionID
	b.SourceID = first(str(payload["sourceId"]), str(mqtt["sourceId"]))
	b.SourceType = first(str(payload["sourceType"]), str(mqtt["sourceType"]))
	b.SourceName = first(str(payload["sourceName"]), str(mqtt["sourceName"]))
	return b, nil
}

// The authenticated browser selected this service. Bind the direct invitation
// to its claimed session, including revocation and the session's own deadline.
func (c *Connector) browserRelay(ctx context.Context, b Binding, a object) (any, error) {
	id := str(a["request_id"])
	issuer := access.PairingIssuer(ctx)
	if !browserKey.MatchString(id) || issuer.Window.Err() != nil {
		return nil, invalid()
	}
	name := "seenzus-pairing-" + id + ".json"
	if raw := str(a["api_base"]); raw != "" {
		if c.pairing != nil || b.Broker != "" {
			return nil, invalid()
		}
		base, err := apiBase(raw)
		if err != nil {
			return nil, err
		}
		options := object{"mode": "relay", "operation": "start", "environment": environmentFor(base)}
		if options["environment"] == "custom" {
			options["api_base"] = base
		}
		_, err = c.direct(ctx, b, options)
		if err != nil {
			return nil, err
		}
		p := c.pairing
		p.requestID = id
		// Browser status needs only the public invitation and its identity.
		if err = config.WritePrivate(c.root, name, pairingSession{ID: p.cloud.ID, AuthorizationURL: p.cloud.AuthorizationURL}); err != nil {
			c.clearPair()
			return nil, unavailable()
		}
		p.stopAuth = context.AfterFunc(issuer.Window, func() {
			c.life.Lock()
			defer c.life.Unlock()
			if c.pairing == p {
				c.clearPair()
			}
		})
		return nil, authorization()
	}
	var expected pairingSession
	if config.ReadPrivate(c.root, name, &expected) != nil || expected.ID == "" {
		return nil, invalid()
	}
	if b.Broker != "" && !b.Retiring && b.SessionID == expected.ID && b.Pending == nil {
		return c.status(b), nil
	}
	p := c.pairing
	if p == nil || p.requestID != id || p.cloud.ID != expected.ID || p.issuer.Window != issuer.Window {
		return nil, invalid()
	}
	if str(a["code"]) == "" {
		return nil, authorization()
	}
	q, err := parseCallback(url.Values{"code": {str(a["code"])}, "state": {str(a["state"])}}.Encode())
	if err != nil {
		return nil, err
	}
	out, _, err := c.consume(p, q)
	if err == nil && obj(out)["pending_commit"] == true {
		return nil, authorization()
	}
	return out, err
}
