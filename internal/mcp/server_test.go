package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func frame(method string, params any) string {
	raw, _ := json.Marshal(Object{"jsonrpc": "2.0", "id": "probe", "method": method, "params": params})
	return string(raw)
}
func post(t *testing.T, h http.Handler, body string, headers http.Header) (*httptest.ResponseRecorder, Object) {
	t.Helper()
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out Object
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return w, out
}
func invoke(t *testing.T, h http.Handler, name string, args Object) Object {
	t.Helper()
	_, reply := post(t, h, frame("tools/call", Object{"name": name, "arguments": args}), nil)
	result, ok := reply["result"].(Object)
	if !ok {
		t.Fatal("expected tool result", reply)
	}
	return result
}
func stub(_ context.Context, g, a string, args Object) (any, error) {
	switch g + "/" + a {
	case "device/list":
		return []any{Object{"id": "a"}, Object{"id": "b"}, Object{"id": "c"}}, nil
	case "device/history":
		return [][]Object{{{"entity_id": "sensor.temp", "state": "17"}, {"entity_id": "sensor.temp", "state": "missing"}, {"entity_id": "sensor.temp", "state": "23"}}}, nil
	case "auth/start":
		return Object{"status": "action_required", "session_id": "owned", "auth_url": "http://localhost/auth/owned", "qr_text": "http://localhost/auth/owned", "expires_at": time.Now().Add(time.Minute)}, nil
	case "auth/status":
		return Object{"status": "completed", "session_id": args["session_id"]}, nil
	}
	return Object{"group": g, "action": a, "args": args}, nil
}

func TestNineToolsAndReadOnly(t *testing.T) {
	checks := []struct {
		name             string
		args             Object
		read, idempotent bool
	}{
		{"seenzus_gateway_get_status", Object{"section": "audit"}, true, true},
		{"seenzus_gateway_search_integrations", Object{"query": "fixture"}, true, true},
		{"seenzus_gateway_list_devices", Object{"limit": 1, "offset": 1, "fields": []string{"id"}}, true, true},
		{"seenzus_gateway_get_device", Object{"id": "unit"}, true, true},
		{"seenzus_gateway_get_device_history", Object{"id": "sensor.temp", "limit": 1, "offset": 1}, true, true},
		{"seenzus_gateway_control_device", Object{"id": "unit", "service": "light.turn_on", "dry_run": true, "data": Object{"brightness": 128}}, false, false},
		{"seenzus_gateway_connect_integration", Object{"operation": "reauth", "entry_id": "fixture"}, false, false},
		{"seenzus_gateway_set_service", Object{"id": "mosquitto", "enabled": true}, false, true},
		{"seenzus_gateway_configure_connector", Object{"action": "bind"}, false, false},
	}
	for _, readOnly := range []bool{true, false} {
		count := 0
		h := Handler(Access{ReadOnly: readOnly}, func(ctx context.Context, g, a string, args Object) (any, error) {
			count++
			return stub(ctx, g, a, args)
		})
		_, out := post(t, h, frame("tools/list", Object{}), nil)
		list := out["result"].(Object)["tools"].([]any)
		if len(list) != 9 {
			t.Fatal("tool count", len(list))
		}
		for i, tc := range checks {
			meta := list[i].(Object)
			ann := meta["annotations"].(Object)
			if meta["name"] != tc.name || ann["readOnlyHint"] != tc.read || ann["idempotentHint"] != tc.idempotent || ann["destructiveHint"] == nil || meta["description"] == "" {
				t.Fatal("invalid descriptor", tc.name)
			}
			if tc.name == "seenzus_gateway_configure_connector" {
				desc := meta["description"].(string)
				if !strings.Contains(desc, "production relay") || !strings.Contains(desc, "authorization_url") ||
					!strings.Contains(desc, "LAN claims require the operator to review and approve locally") {
					t.Fatal("missing relay or local LAN approval guidance")
				}
			}
			before := count
			res := invoke(t, h, tc.name, tc.args)
			expectError := readOnly && !tc.read
			if res["isError"] != expectError {
				t.Fatal(tc.name, res)
			}
			data := res["structuredContent"].(Object)
			if expectError {
				problem := data["error"].(Object)
				if before != count || problem["code"] != "read_only" || problem["suggestion"] == nil {
					t.Fatal("read-only enforcement", tc.name)
				}
				continue
			}
			switch tc.name {
			case "seenzus_gateway_list_devices":
				if data["next_offset"] != 2.0 || data["items"].([]any)[0].(Object)["id"] != "b" {
					t.Fatal("paging", data)
				}
			case "seenzus_gateway_get_device_history":
				stat := data["statistics"].([]any)[0].(Object)
				if data["total"] != 3.0 || data["next_offset"] != 2.0 || stat["numeric_count"] != 2.0 || stat["mean"] != 20.0 || stat["min"] != 17.0 || stat["max"] != 23.0 {
					t.Fatal("statistics", data)
				}
			case "seenzus_gateway_connect_integration", "seenzus_gateway_configure_connector":
				if data["status"] != "action_required" || data["auth_url"] == nil {
					t.Fatal("handoff", data)
				}
			case "seenzus_gateway_set_service":
				if data["action"] != "enable" {
					t.Fatal(data)
				}
			}
		}
	}
}
func TestToolRestrictions(t *testing.T) {
	for _, tc := range []struct {
		name string
		args Object
	}{
		{"seenzus_gateway_control_device", Object{"id": "sample", "service": "lock.unlock", "data": Object{"code": "omitted"}}},
		{"seenzus_gateway_control_device", Object{"id": "sample", "service": "switch.turn_on", "data": Object{"entity_id": "other"}}},
		{"seenzus_gateway_connect_integration", Object{"domain": "mqtt", "password": "omitted"}},
		{"seenzus_gateway_configure_connector", Object{"action": "bind", "broker": "omitted"}},
		{"seenzus_gateway_list_devices", Object{"fields": []string{"entities"}}},
		{"seenzus_gateway_get_device_history", Object{"id": "unit", "start": "2025-01-01T00:00:00Z", "end": "2025-02-01T00:00:00Z"}},
		{"seenzus_gateway_list_devices", Object{"limit": 101}},
		{"seenzus_gateway_search_integrations", Object{"limit": 0}},
		{"backup_restore", Object{}},
	} {
		h := Handler(Access{}, func(context.Context, string, string, Object) (any, error) {
			t.Fatal("unexpected dispatch", tc.name)
			return nil, nil
		})
		result := invoke(t, h, tc.name, tc.args)
		raw, _ := json.Marshal(result)
		if result["isError"] != true || bytes.Contains(raw, []byte("omitted")) {
			t.Fatal("invalid error", tc.name)
		}
	}
	for _, access := range []Access{{}, {ReadOnly: true, AllowDestructive: true}, {AllowDestructive: true}} {
		h := Handler(access, stub)
		_, out := post(t, h, frame("tools/list", Object{}), nil)
		list := out["result"].(Object)["tools"].([]any)
		visible := access.AllowDestructive && !access.ReadOnly
		if (len(list) == 10) != visible {
			t.Fatal("visibility")
		}
		r := invoke(t, h, "seenzus_gateway_remove_integration", Object{"id": "owned", "confirm": true})
		if r["isError"] == visible {
			t.Fatal("remove", r)
		}
		if invoke(t, h, "seenzus_gateway_remove_integration", Object{"id": "owned", "confirm": false})["isError"] != true {
			t.Fatal("missing confirmation")
		}
	}
}
func TestURLModeNegotiationAndRetry(t *testing.T) {
	var starts, polls int
	h := Handler(Access{}, func(ctx context.Context, g, a string, args Object) (any, error) {
		if a == "start" {
			starts++
		}
		if a == "status" {
			polls++
		}
		return stub(ctx, g, a, args)
	})
	headers := http.Header{"Authorization": []string{"Bearer unit"}}
	w, out := post(t, h, frame("initialize", Object{"protocolVersion": Version, "capabilities": Object{"elicitation": Object{"url": Object{}}}}), headers)
	receipt := w.Header().Get("Mcp-Session-Id")
	if out["result"].(Object)["protocolVersion"] != Version || receipt == "" {
		t.Fatal("initialize")
	}
	headers.Set("Mcp-Session-Id", receipt)
	headers.Set("MCP-Protocol-Version", Version)
	request := frame("tools/call", Object{"name": "seenzus_gateway_connect_integration", "arguments": Object{"domain": "mqtt"}})
	_, out = post(t, h, request, headers)
	p := out["error"].(Object)
	el := p["data"].(Object)["elicitations"].([]any)[0].(Object)
	if p["code"] != -32042.0 || el["mode"] != "url" || el["elicitationId"] != "owned" || el["url"] != "http://localhost/auth/owned" {
		t.Fatal(out)
	}
	_, out = post(t, h, request, headers)
	if out["result"].(Object)["structuredContent"].(Object)["status"] != "completed" || polls != 1 || starts != 1 {
		t.Fatal("retry did not resolve same session")
	}
	headers.Set("Authorization", "Bearer different")
	w, _ = post(t, h, request, headers)
	if w.Code != 404 {
		t.Fatal("mixed principals")
	}
}
func TestFraming(t *testing.T) {
	h := Handler(Access{}, stub)
	r, _ := post(t, h, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if r.Code != 202 || r.Body.Len() != 0 {
		t.Fatal("notification")
	}
	r, _ = post(t, h, strings.Repeat(" ", MaxFrame+1), nil)
	if r.Code != 413 {
		t.Fatal("size limit")
	}
	_, reply := post(t, h, `{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`, nil)
	if reply["error"] != nil {
		t.Fatal("ping")
	}
	if !bytes.Contains(func() []byte {
		w, _ := post(t, h, `{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`, nil)
		return w.Body.Bytes()
	}(), []byte("9007199254740993")) {
		t.Fatal("id precision lost")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-seenzus-gateway-Read-Only") != "1" || r.Header.Get("X-seenzus-gateway-Allow-Destructive") != "" || r.Header.Get("Authorization") != "Bearer unit" {
			t.Error("stdio policy")
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	input := strings.Join([]string{frame("initialize", Object{"protocolVersion": Version}), `{"jsonrpc":"2.0","method":"notifications/initialized"}`, frame("tools/list", nil)}, "\n")
	var output bytes.Buffer
	if err := ServeStdio(t.Context(), strings.NewReader(input), &output, srv.URL, "unit", Access{ReadOnly: true, AllowDestructive: true}); err != nil {
		t.Fatal(err)
	}
	s := bufio.NewScanner(&output)
	lines := 0
	for s.Scan() {
		lines++
		if !json.Valid(s.Bytes()) {
			t.Fatal("stdout contains non-protocol text")
		}
	}
	if lines != 2 {
		t.Fatal("stdio replies", lines)
	}
}
func TestStdioNeverFollowsRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("credential followed redirect") }))
	defer other.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, 307) }))
	defer source.Close()
	if e := ServeStdio(t.Context(), strings.NewReader(frame("ping", nil)), io.Discard, source.URL, "sample", Access{}); e != nil {
		t.Fatal(e)
	}
}
