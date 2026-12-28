package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const nativeInit = `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"elicitation":{"url":{}}},"clientInfo":{"name":"long-running-client"}}}`

func toolFrame(name string, args Object) string {
	return frame("tools/call", Object{"name": name, "arguments": args})
}
func stdioExchange(t *testing.T, s *httptest.Server, access Access, frames ...string) []Object {
	t.Helper()
	input := strings.Join(frames, "\n")
	var output bytes.Buffer
	if err := ServeStdio(t.Context(), strings.NewReader(input), &output, s.URL, "unit", access); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&output)
	var items []Object
	for {
		var r Object
		err := dec.Decode(&r)
		if err == io.EOF {
			return items
		}
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, r)
	}
}
func TestStdioUnbindNeverReachesLegacyDaemon(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(200)
	}))
	defer server.Close()
	request := toolFrame("seenzus_gateway_configure_connector", Object{"action": "unbind"})
	for _, policy := range []Access{{}, {ReadOnly: true}, {AllowDestructive: true}} {
		replies := stdioExchange(t, server, policy, request)
		if posts.Load() != 0 || len(replies) != 1 {
			t.Fatal("legacy unbind forwarded", posts.Load())
		}
		got, _ := json.Marshal(replies[0]["result"])
		want, _ := json.Marshal(toolResult(nil, unbindHandoff()))
		var expected Object
		json.Unmarshal(want, &expected)
		canonical, _ := json.Marshal(expected)
		if !bytes.Equal(got, canonical) || !strings.Contains(string(got), "unbind_operator_required") {
			t.Fatal("wrong handoff", string(got))
		}
	}
}

func TestStdioLostControlReply(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	result := stdioExchange(t, server, Access{}, toolFrame("seenzus_gateway_control_device", Object{"id": "lamp", "service": "switch.turn_on"}))
	raw, _ := json.Marshal(result)
	if posts.Load() != 1 || !strings.Contains(string(raw), "Never automatically retry") || strings.Contains(string(raw), "retry when") {
		t.Fatal("ambiguous control outcome", string(raw))
	}
}

func expiredReceipt(r *http.Request) {
	p := "1.test-nonce"
	r.Header.Set("Mcp-Session-Id", p+"."+signReceipt(p, r.Header.Get("Authorization")))
}
func TestStdioAmbiguousAuthorizationRequiresExplicitRestart(t *testing.T) {
	var attempts int
	h := Handler(Access{}, stub)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if strings.Contains(string(raw), "seenzus_gateway_configure_connector") {
			attempts++
			// The gateway response was lost after a binding could have been created.
			if attempts == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	start := toolFrame("seenzus_gateway_configure_connector", Object{"action": "bind"})
	replies := stdioExchange(t, server, Access{}, nativeInit, start, start, nativeInit, start)
	if len(replies) != 5 || attempts != 2 || replies[1]["error"] == nil {
		t.Fatal("unexpected requests after ambiguous response")
	}
	result := replies[2]["result"].(Object)["structuredContent"].(Object)
	if result["error"].(Object)["code"] != "authorization_recovery_required" || replies[4]["error"].(Object)["code"] != -32042.0 {
		t.Fatal("expected explicit recovery before restarting authorization")
	}
}

func TestStdioRenewalKeepsCapabilitiesAndReadOnlyPolicy(t *testing.T) {
	var initialized, notifications, checks int
	var receipt string
	handler := Handler(Access{ReadOnly: true}, stub)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer unit" || r.Header.Get("X-seenzus-gateway-Read-Only") != "1" || r.Header.Get("X-seenzus-gateway-Allow-Destructive") != "" {
			t.Error("changed bridge identity or read-only policy")
		}
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var msg request
		_ = json.Unmarshal(raw, &msg)
		if msg.Method == "initialize" {
			initialized++
			if string(raw) != nativeInit || r.Header.Get("Mcp-Session-Id") != "" {
				t.Error("renewal changed init parameters or reused stale receipt")
			}
		}
		if msg.Method == "notifications/initialized" {
			notifications++
		}
		if msg.Method == "tools/call" {
			checks++
			if checks == 2 {
				expiredReceipt(r)
			} else if r.Header.Get("Mcp-Session-Id") != receipt || receipt == "" {
				t.Error("lost live session")
			}
		}
		w2 := httptest.NewRecorder()
		handler.ServeHTTP(w2, r)
		if id := w2.Header().Get("Mcp-Session-Id"); id != "" {
			receipt = id
		}
		for k, vs := range w2.Header() {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(w2.Code)
		_, _ = w.Write(w2.Body.Bytes())
	}))
	defer s.Close()
	read := toolFrame("seenzus_gateway_get_status", Object{"section": "audit"})
	write := toolFrame("seenzus_gateway_set_service", Object{"id": "mosquitto", "enabled": true})
	results := stdioExchange(t, s, Access{ReadOnly: true, AllowDestructive: true}, nativeInit, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, read, read, write, read)
	if len(results) != 5 || initialized != 2 || notifications != 2 || checks != 5 {
		t.Fatal("incorrect renewal/response counts", len(results), initialized, notifications, checks)
	}
	for i := 1; i < len(results); i++ {
		if results[i]["result"].(Object)["isError"] != (i == 3) {
			t.Fatal("read/write policy after renewal", i)
		}
	}
}
func TestStdioRetriesWritesOnlyOnPreDispatchRejection(t *testing.T) {
	for _, definite := range []bool{false, true} {
		t.Run(map[bool]string{false: "ambiguous", true: "confirmed"}[definite], func(t *testing.T) {
			var init, attempts, executed int
			h := Handler(Access{}, func(ctx context.Context, g, a string, args Object) (any, error) {
				executed++
				return stub(ctx, g, a, args)
			})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var msg request
				_ = json.Unmarshal(raw, &msg)
				if msg.Method == "initialize" {
					init++
				}
				if msg.Method == "tools/call" {
					attempts++
					if attempts == 1 {
						if definite {
							expiredReceipt(r)
						} else {
							executed++
							w.WriteHeader(404)
							return
						}
					}
				}
				h.ServeHTTP(w, r)
			}))
			defer s.Close()
			results := stdioExchange(t, s, Access{}, nativeInit, toolFrame("seenzus_gateway_set_service", Object{"id": "mosquitto", "enabled": true}))
			if len(results) != 2 || executed != 1 {
				t.Fatal("unsafe replay", executed)
			}
			if definite {
				if init != 2 || attempts != 2 || results[1]["error"] != nil {
					t.Fatal("confirmed recovery failed")
				}
			} else if init != 1 || attempts != 1 || results[1]["error"] == nil {
				t.Fatal("ambiguous write was replayed")
			}
		})
	}
}
func TestStdioPendingURLAfterRenewalUsesOwnedStatusOnly(t *testing.T) {
	for _, available := range []bool{true, false} {
		t.Run(map[bool]string{true: "available", false: "gateway-restarted"}[available], func(t *testing.T) {
			var starts, polls, reads int
			h := Handler(Access{}, func(ctx context.Context, g, a string, args Object) (any, error) {
				if g == "auth" && a == "start" {
					starts++
				}
				if g == "auth" && a == "status" {
					polls++
					if args["session_id"] != "owned" {
						t.Fatal("wrong session")
					}
					if !available {
						return nil, config.NewError(3, "session_unavailable", "Unavailable.")
					}
				}
				return stub(ctx, g, a, args)
			})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer unit" {
					t.Fatal("cross-identity retry")
				}
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				if strings.Contains(string(raw), "seenzus_gateway_get_status") {
					reads++
					if reads == 1 {
						expiredReceipt(r)
					}
				}
				h.ServeHTTP(w, r)
			}))
			defer s.Close()
			start := toolFrame("seenzus_gateway_connect_integration", Object{"domain": "mqtt"})
			explicit := toolFrame("seenzus_gateway_connect_integration", Object{"domain": "mqtt", "operation": "connect"})
			frames := []string{nativeInit, start, toolFrame("seenzus_gateway_get_status", Object{}), explicit}
			if !available {
				frames = append(frames, start)
			}
			res := stdioExchange(t, s, Access{}, frames...)
			if res[1]["error"].(Object)["code"] != -32042.0 || starts != 1 {
				t.Fatal("duplicate start", starts)
			}
			data := res[3]["result"].(Object)["structuredContent"].(Object)
			if available {
				if data["status"] != "completed" || polls != 1 {
					t.Fatal("lost pending authorization")
				}
			} else {
				if data["error"].(Object)["code"] != "authorization_recovery_required" || polls != 2 {
					t.Fatal("lost session reissued")
				}
			}
		})
	}
}
