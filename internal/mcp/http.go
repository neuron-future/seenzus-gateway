package mcp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const Version = "2025-11-25"
const MaxFrame = 256 << 10

// Set only when the request was rejected before its JSON-RPC body was dispatched.
const invalidSessionHeader = "X-seenzus-gateway-MCP-Session-Invalid"

func supported(v string) bool { return v == Version || v == "2025-06-18" || v == "2025-03-26" }

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func response(id json.RawMessage, result any, err *rpcError) Object {
	r := Object{"jsonrpc": "2.0", "id": id}
	if err != nil {
		r["error"] = err
	} else {
		r["result"] = result
	}
	return r
}
func writeRPC(w http.ResponseWriter, r Object) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(r)
}
func validID(id json.RawMessage) bool {
	if len(id) == 0 {
		return true
	}
	return id[0] == '"' || id[0] >= '0' && id[0] <= '9' || id[0] == '-'
}

// A short-lived capability receipt remembers URL elicitation support. It conveys
// no authorization. Every POST still uses the daemon's current bearer policy.
var receiptKey = func() []byte { k := make([]byte, 32); rand.Read(k); return k }()

func signReceipt(payload, authorization string) string {
	mac := hmac.New(sha256.New, receiptKey)
	mac.Write([]byte(payload))
	mac.Write([]byte{0})
	mac.Write([]byte(authorization))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
func issueReceipt(auth string) string {
	var nonce [16]byte
	rand.Read(nonce[:])
	payload := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) + "." + base64.RawURLEncoding.EncodeToString(nonce[:])
	return payload + "." + signReceipt(payload, auth)
}
func validReceipt(raw, auth string) bool {
	if len(raw) > 160 {
		return false
	}
	p := strings.Split(raw, ".")
	if len(p) != 3 {
		return false
	}
	expires, e := strconv.ParseInt(p[0], 10, 64)
	return e == nil && expires > time.Now().Unix() && hmac.Equal([]byte(p[2]), []byte(signReceipt(p[0]+"."+p[1], auth)))
}
func accepts(raw string) bool {
	if raw == "" {
		return true
	}
	for _, part := range strings.Split(raw, ",") {
		media, params, e := mime.ParseMediaType(strings.TrimSpace(part))
		if e != nil {
			continue
		}
		if q, ok := params["q"]; ok {
			n, err := strconv.ParseFloat(q, 64)
			if err != nil || n <= 0 {
				continue
			}
		}
		if media == "application/json" || media == "*/*" {
			return true
		}
	}
	return false
}

// Handler is mounted behind the daemon's authenticated /mcp route. The
// supplied closure is scoped to the authenticated identity on this request.
func Handler(access Access, call Call) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != "POST" {
			w.Header().Set("Allow", "POST")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if content != "application/json" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		if !accepts(r.Header.Get("Accept")) {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		version := r.Header.Get("MCP-Protocol-Version")
		if version != "" && !supported(version) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		receipt := r.Header.Get("Mcp-Session-Id")
		if receipt != "" && !validReceipt(receipt, r.Header.Get("Authorization")) {
			w.Header().Set(invalidSessionHeader, "1")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxFrame))
		if e != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		var req request
		if !jsontext.Value(body).IsValid() {
			writeRPC(w, response(nil, nil, &rpcError{-32700, "Parse error", nil}))
			return
		}
		if json.Unmarshal(body, &req) != nil || req.JSONRPC != "2.0" || req.Method == "" || !validID(req.ID) {
			writeRPC(w, response(nil, nil, &rpcError{-32600, "Invalid Request", nil}))
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		var problem *rpcError
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
				Capabilities    struct {
					Elicitation map[string]json.RawMessage `json:"elicitation"`
				} `json:"capabilities"`
			}
			if json.Unmarshal(req.Params, &p) != nil || p.ProtocolVersion == "" {
				problem = &rpcError{-32602, "Invalid initialize parameters", nil}
				break
			}
			negotiated := p.ProtocolVersion
			if !supported(negotiated) {
				negotiated = Version
			}
			if urlCap := bytes.TrimSpace(p.Capabilities.Elicitation["url"]); negotiated == Version && len(urlCap) > 1 && urlCap[0] == '{' {
				w.Header().Set("Mcp-Session-Id", issueReceipt(r.Header.Get("Authorization")))
			}
			result = Object{"protocolVersion": negotiated, "capabilities": Object{"tools": Object{}}, "serverInfo": Object{"name": "seenzus-gateway", "version": "2"}, "instructions": instructions}
		case "ping":
			result = Object{}
		case "tools/list":
			list := []Object{}
			for _, s := range specs {
				if s.visible(access) {
					list = append(list, s.descriptor())
				}
			}
			result = Object{"tools": list}
		case "tools/call":
			native := receipt != "" && (version == "" || version == Version)
			invoke := call
			if native {
				invoke = resumeElicitation(receipt, sha256.Sum256([]byte(r.Header.Get("Authorization"))), call)
			}
			result, problem = handleTool(r.Context(), invoke, access, req.Params, native)
		default:
			problem = &rpcError{-32601, "Method not found", nil}
		}
		writeRPC(w, response(req.ID, result, problem))
	})
}

type toolCall struct {
	Name      string `json:"name"`
	Arguments Object `json:"arguments"`
}

func (p toolCall) deviceWrite() bool {
	return p.Name == "seenzus_gateway_control_device" && p.Arguments["dry_run"] != true
}

func handleTool(ctx context.Context, call Call, access Access, payload json.RawMessage, native bool) (any, *rpcError) {
	var p toolCall
	if json.Unmarshal(payload, &p) != nil || p.Name == "" {
		return nil, &rpcError{-32602, "Invalid tool call", nil}
	}
	if p.Arguments == nil {
		p.Arguments = Object{}
	}
	v, e := run(ctx, call, access, p.Name, p.Arguments)
	result := commandResult(v, e, p.deviceWrite())
	if e == nil && native && (p.Name == "seenzus_gateway_connect_integration" || p.Name == "seenzus_gateway_configure_connector") {
		handoff := result["structuredContent"].(Object)
		if p.Arguments["operation"] != "wait" && handoff["status"] == "action_required" && handoff["auth_url"] != nil && handoff["session_id"] != nil {
			return nil, &rpcError{-32042, "User authorization is required", Object{"elicitations": []Object{{"mode": "url", "message": "Open the gateway page to complete authorization.", "url": handoff["auth_url"], "elicitationId": handoff["session_id"]}}, "handoff": handoff}}
		}
	}
	return result, nil
}
