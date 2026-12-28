package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type gatewayReply struct {
	status          int
	body            []byte
	session         string
	rejectedSession bool
}

const maxHandoffs = 256
const handoffLifetime = 10 * time.Minute

type handoff struct {
	sequence   uint64
	id         string
	generation uint64
	expires    time.Time
}
type stdioBridge struct {
	client           *http.Client
	url, token       string
	policy           Access
	init             []byte
	session, version string
	generation       uint64
	pending          map[[32]byte]handoff
	sequence         uint64
	eviction         *[8192]int64
}

// Four timestamp buckets retain a bounded replay guard for evicted live
// operations. Digest collisions may conservatively require explicit recovery
// until the original handoff expires. No URL, session ID or bearer is retained.
func evictionBuckets(key [32]byte) [4]uint16 {
	var idx [4]uint16
	for i := range idx {
		idx[i] = binary.BigEndian.Uint16(key[i*2:]) % 8192
	}
	return idx
}
func (b *stdioBridge) previouslyEvicted(key [32]byte, now time.Time) bool {
	if b.eviction == nil {
		return false
	}
	for _, i := range evictionBuckets(key) {
		if b.eviction[i] <= now.UnixNano() {
			return false
		}
	}
	return true
}
func (b *stdioBridge) prune(now time.Time) {
	for key, item := range b.pending {
		if !now.Before(item.expires) {
			delete(b.pending, key)
		}
	}
}
func (b *stdioBridge) remember(key [32]byte, item handoff) {
	if prior, ok := b.pending[key]; ok {
		item.sequence = prior.sequence
	} else {
		if len(b.pending) >= maxHandoffs {
			var oldest [32]byte
			var seq uint64
			for k, v := range b.pending {
				if seq == 0 || v.sequence < seq {
					seq = v.sequence
					oldest = k
				}
			}
			if b.eviction == nil {
				b.eviction = new([8192]int64)
			}
			deadline := b.pending[oldest].expires.UnixNano()
			for _, i := range evictionBuckets(oldest) {
				b.eviction[i] = max(b.eviction[i], deadline)
			}
			delete(b.pending, oldest)
		}
		b.sequence++
		item.sequence = b.sequence
	}
	if item.expires.IsZero() {
		item.expires = time.Now().Add(handoffLifetime)
	}
	b.pending[key] = item
}

func (b *stdioBridge) post(ctx context.Context, raw []byte, session, version string) (gatewayReply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(raw))
	if err != nil {
		return gatewayReply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+b.token)
	if b.policy.RemoteTarget {
		req.Header.Set("X-Seenzus-Gateway-Remote-Target", "1")
	}
	if b.policy.ReadOnly {
		req.Header.Set("X-seenzus-gateway-Read-Only", "1")
	}
	if b.policy.AllowDestructive && !b.policy.ReadOnly {
		req.Header.Set("X-seenzus-gateway-Allow-Destructive", "1")
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	if version != "" {
		req.Header.Set("MCP-Protocol-Version", version)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return gatewayReply{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
	if err != nil || len(body) > 16<<20 {
		return gatewayReply{}, errors.New("invalid gateway frame")
	}
	return gatewayReply{resp.StatusCode, body, resp.Header.Get("Mcp-Session-Id"), resp.StatusCode == 404 && resp.Header.Get(invalidSessionHeader) == "1"}, nil
}
func negotiated(reply gatewayReply) string {
	var r struct {
		Result struct {
			Version string `json:"protocolVersion"`
		} `json:"result"`
	}
	if reply.status != 200 || json.Unmarshal(reply.body, &r) != nil || !supported(r.Result.Version) {
		return ""
	}
	return r.Result.Version
}
func (b *stdioBridge) renew(ctx context.Context) bool {
	if len(b.init) == 0 || b.session == "" {
		return false
	}
	reply, err := b.post(ctx, b.init, "", "")
	if err != nil || negotiated(reply) != b.version || reply.session == "" {
		return false
	}
	ready, err := b.post(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), reply.session, b.version)
	if err != nil || ready.status != 202 {
		return false
	}
	b.generation++
	b.session = reply.session
	return true
}

// Match the authorization operation independently of its JSON-RPC request ID.
// Status queries and connector unbinds have no implicit authorization retry.
func authorizationKey(msg request) ([32]byte, string, bool, string) {
	if msg.Method != "tools/call" || msg.ID == nil {
		return [32]byte{}, "", false, ""
	}
	var p struct {
		Name      string
		Arguments Object
	}
	if json.Unmarshal(msg.Params, &p) != nil || p.Arguments == nil {
		return [32]byte{}, "", false, ""
	}
	if p.Name == "seenzus_gateway_connect_integration" && (p.Arguments["operation"] == "status" || p.Arguments["operation"] == "wait") || p.Name == "seenzus_gateway_configure_connector" && p.Arguments["action"] == "status" {
		sid, _ := p.Arguments["session_id"].(string)
		return [32]byte{}, "", false, sid
	}
	switch p.Name {
	case "seenzus_gateway_connect_integration":
		if p.Arguments["operation"] == nil {
			p.Arguments["operation"] = "connect"
		}
		if p.Arguments["operation"] != "connect" && p.Arguments["operation"] != "reauth" && p.Arguments["operation"] != "install" && p.Arguments["operation"] != "submit" {
			return [32]byte{}, "", false, ""
		}
	case "seenzus_gateway_configure_connector":
		op := p.Arguments["operation"]
		if p.Arguments["action"] != "bind" || (p.Arguments["mode"] != nil && op != nil && op != "start") {
			return [32]byte{}, "", false, ""
		}
	default:
		return [32]byte{}, "", false, ""
	}
	raw, _ := json.Marshal(p)
	return sha256.Sum256(raw), p.Name, true, ""
}
func statusFrame(id json.RawMessage, name, session string) []byte {
	args := Object{"session_id": session}
	if name == "seenzus_gateway_connect_integration" {
		args["operation"] = "status"
	} else {
		args["action"] = "status"
	}
	raw, _ := json.Marshal(Object{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": Object{"name": name, "arguments": args}})
	return raw
}

type authReply struct {
	Error *struct {
		Code int
		Data struct {
			Handoff struct {
				ID      string    `json:"session_id"`
				Expires time.Time `json:"expires_at"`
			}
		}
	}
	Result *struct {
		IsError    bool
		Structured struct {
			Status  string
			Session string `json:"session_id"`
			Error   struct{ Code string }
		} `json:"structuredContent"`
	}
}

func terminalAuthorization(status string) bool {
	return status == "completed" || status == "expired" || status == "failed"
}
func sessionFailure(id json.RawMessage) []byte {
	v := toolResult(nil, config.NewError(3, "authorization_recovery_required", "The previous authorization cannot be resumed. Check its session status or restart the MCP connection to begin a new authorization."))
	raw, _ := json.Marshal(response(id, v, nil))
	return raw
}
func (b *stdioBridge) send(ctx context.Context, msg request, raw []byte) ([]byte, error) {
	if msg.Method == "initialize" {
		r, e := b.post(ctx, raw, "", "")
		if e != nil {
			return nil, e
		}
		if version := negotiated(r); version != "" {
			b.init = bytes.Clone(raw)
			b.version = version
			b.session = r.session
			b.generation++
			clear(b.pending)
			b.eviction = nil
		}
		return normalReply(r)
	}
	// An older daemon can interpret an empty unbind as destructive. Do
	// not contact it, even to negotiate a session for this request.
	var call toolCall
	if msg.Method == "tools/call" && json.Unmarshal(msg.Params, &call) == nil && call.Name == "seenzus_gateway_configure_connector" && call.Arguments["action"] == "unbind" {
		if msg.ID == nil {
			return nil, nil
		}
		return json.Marshal(response(msg.ID, toolResult(nil, unbindHandoff()), nil))
	}
	key, name, tracked, statusID := authorizationKey(msg)
	tracked = tracked && b.session != ""
	old, exists := b.pending[key]
	now := time.Now()
	b.prune(now)
	if tracked && !exists && b.previouslyEvicted(key, now) {
		return sessionFailure(msg.ID), nil
	}
	// Without a reply, the daemon may already have created a session. Keep
	// an uncertain attempt so a later generation cannot silently repeat it.
	rememberUncertain := func() {
		if tracked && !exists {
			b.remember(key, handoff{generation: b.generation})
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		payload := raw
		resuming := tracked && exists && (old.id == "" || old.generation != b.generation || !old.expires.IsZero() && !time.Now().Before(old.expires))
		if resuming {
			if old.id == "" {
				return sessionFailure(msg.ID), nil
			}
			payload = statusFrame(msg.ID, name, old.id)
		}
		r, e := b.post(ctx, payload, b.session, b.version)
		if e != nil {
			rememberUncertain()
			return nil, e
		}
		if r.rejectedSession {
			if attempt == 0 && b.renew(ctx) {
				continue
			}
			return nil, errors.New("gateway session unavailable")
		}
		body, e := normalReply(r)
		if e != nil {
			rememberUncertain()
			return nil, e
		}
		if tracked || statusID != "" {
			var result authReply
			if json.Unmarshal(body, &result) != nil || result.Result == nil && result.Error == nil {
				rememberUncertain()
				return nil, errors.New("invalid tool response")
			}
			if statusID != "" {
				if result.Result != nil && !result.Result.IsError && result.Result.Structured.Session == statusID && terminalAuthorization(result.Result.Structured.Status) {
					for k, h := range b.pending {
						if h.id == statusID {
							delete(b.pending, k)
						}
					}
				}
				return body, nil
			}
			switch {
			case result.Error != nil && result.Error.Code == -32042:
				if !resuming {
					h := result.Error.Data.Handoff
					b.remember(key, handoff{id: h.ID, generation: b.generation, expires: h.Expires})
				}
			case resuming && (result.Result == nil || result.Result.IsError):
				if result.Result != nil && result.Result.Structured.Error.Code == "session_unavailable" {
					return sessionFailure(msg.ID), nil
				}
				// Other status errors may be transient. Keep the original session binding.
			case result.Result != nil && !result.Result.IsError:
				delete(b.pending, key)
			}
		}
		return body, nil
	}
	return nil, errors.New("gateway session unavailable")
}
func normalReply(r gatewayReply) ([]byte, error) {
	if r.status == 202 {
		return nil, nil
	}
	if r.status != 200 || !json.Valid(r.body) {
		return nil, errors.New("invalid gateway response")
	}
	return r.body, nil
}

// ServeStdio carries one complete JSON-RPC document per line to the same
// control daemon as HTTP clients. The bearer stays bound to its selected URL.
func ServeStdio(ctx context.Context, in io.Reader, out io.Writer, url, token string, policy Access) error {
	b := stdioBridge{client: &http.Client{Timeout: 11 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, url: url, token: token, policy: policy, pending: map[[32]byte]handoff{}}
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), MaxFrame+1)
	for scan.Scan() {
		raw := scan.Bytes()
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var msg request
		_ = json.Unmarshal(raw, &msg)
		body, err := b.send(ctx, msg, raw)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if msg.ID == nil && msg.Method != "" {
				continue
			}
			failure := response(msg.ID, nil, &rpcError{-32000, "Gateway request failed. Check authentication, session and availability.", nil})
			var call toolCall
			if msg.Method == "tools/call" && json.Unmarshal(msg.Params, &call) == nil && call.deviceWrite() {
				failure = response(msg.ID, commandResult(nil, config.NewError(4, "unavailable", "No device control response was received."), true), nil)
			}
			if err = json.NewEncoder(out).Encode(failure); err != nil {
				return err
			}
			continue
		}
		if body == nil {
			continue
		}
		var compact bytes.Buffer
		if err = json.Compact(&compact, body); err != nil {
			return err
		}
		compact.WriteByte('\n')
		if _, err = compact.WriteTo(out); err != nil {
			return err
		}
	}
	if scan.Err() != nil {
		return errors.New("MCP input is unavailable or exceeds the message size limit.")
	}
	return nil
}
