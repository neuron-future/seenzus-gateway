package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func bridgeRequest(t *testing.T, b *stdioBridge, frame string) Object {
	t.Helper()
	var msg request
	if err := json.Unmarshal([]byte(frame), &msg); err != nil {
		t.Fatal(err)
	}
	raw, err := b.send(t.Context(), msg, []byte(frame))
	if err != nil {
		t.Fatal(err)
	}
	var reply Object
	if err = json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}
func TestStdioCollectsExplicitTerminalHandoffsAndServerReceipts(t *testing.T) {
	starts := 0
	terminal := "completed"
	core := func(_ context.Context, group, action string, args Object) (any, error) {
		if group != "auth" {
			t.Errorf("unexpected group %s", group)
		}
		sid, _ := args["session_id"].(string)
		if action == "start" {
			starts++
			sid = fmt.Sprintf("session-%d", starts)
			return Object{"status": "action_required", "session_id": sid, "auth_url": "http://localhost/auth/" + sid, "expires_at": time.Now().Add(time.Minute)}, nil
		}
		if terminal == "action_required" {
			return Object{"status": terminal, "session_id": sid, "auth_url": "http://localhost/auth/" + sid, "expires_at": time.Now().Add(time.Minute)}, nil
		}
		return Object{"status": terminal, "session_id": sid}, nil
	}
	server := httptest.NewServer(Handler(Access{}, core))
	defer server.Close()
	b := &stdioBridge{client: server.Client(), url: server.URL, token: "test-lifecycle", pending: map[[32]byte]handoff{}}
	bridgeRequest(t, b, nativeInit)
	for i := 0; i < maxHandoffs+5; i++ {
		name := "seenzus_gateway_connect_integration"
		args := Object{"domain": fmt.Sprintf("fixture_%d", i)}
		if i%4 == 0 {
			name = "seenzus_gateway_configure_connector"
			args = Object{"action": "bind"}
		}
		req := toolFrame(name, args)
		r := bridgeRequest(t, b, req)
		if r["error"] == nil || len(b.pending) != 1 {
			t.Fatal("did not open fresh handoff", i)
		}
		data := r["error"].(Object)["data"].(Object)["handoff"].(Object)
		poll := Object{"session_id": data["session_id"]}
		if name == "seenzus_gateway_connect_integration" {
			poll["operation"] = "status"
		} else {
			poll["action"] = "status"
		}
		if i == 0 {
			terminal = "action_required"
			bridgeRequest(t, b, toolFrame(name, poll))
			if len(b.pending) != 1 {
				t.Fatal("pending status closed a live handoff")
			}
		}
		terminal = []string{"completed", "failed", "expired"}[i%3]
		r = bridgeRequest(t, b, toolFrame(name, poll))
		if r["result"].(Object)["structuredContent"].(Object)["status"] != terminal || len(b.pending) != 0 {
			t.Fatal("terminal association was retained", i)
		}
	}
	if starts != maxHandoffs+5 {
		t.Fatal("completed server handoffs were reused", starts)
	}
}
func TestStdioExpiryAndOldestEvictionAtCapacity(t *testing.T) {
	server := httptest.NewServer(Handler(Access{}, stub))
	defer server.Close()
	for _, uncertain := range []bool{true, false} {
		b := &stdioBridge{client: server.Client(), url: server.URL, token: "fixture", pending: map[[32]byte]handoff{}}
		bridgeRequest(t, b, nativeInit)
		expired := sha256.Sum256([]byte("expired"))
		b.remember(expired, handoff{expires: time.Now().Add(-time.Minute)})
		bridgeRequest(t, b, frame("ping", nil))
		if len(b.pending) != 0 {
			t.Fatal("expired unrelated handoff was retained")
		}
		forgotten := toolFrame("seenzus_gateway_connect_integration", Object{"domain": "forgotten"})
		var msg request
		if e := json.Unmarshal([]byte(forgotten), &msg); e != nil {
			t.Fatal(e)
		}
		oldest, _, _, _ := authorizationKey(msg)
		for i := 0; i < maxHandoffs; i++ {
			key := sha256.Sum256([]byte(fmt.Sprint(i)))
			if i == 0 {
				key = oldest
			}
			id := ""
			if !uncertain {
				id = fmt.Sprintf("active-%d", i)
			}
			b.remember(key, handoff{id: id, generation: b.generation, expires: time.Now().Add(time.Minute)})
		}
		r := bridgeRequest(t, b, toolFrame("seenzus_gateway_connect_integration", Object{"domain": "fresh"}))
		if r["error"].(Object)["code"] != -32042.0 || len(b.pending) != maxHandoffs {
			t.Fatal("full bridge rejected fresh operation")
		}
		if _, ok := b.pending[oldest]; ok {
			t.Fatal("oldest entry retained")
		}
		if !b.renew(t.Context()) {
			t.Fatal("could not renew receipt")
		}
		retry := bridgeRequest(t, b, forgotten)
		if retry["result"].(Object)["structuredContent"].(Object)["error"].(Object)["code"] != "authorization_recovery_required" {
			t.Fatal("reissued an evicted operation on a new receipt")
		}
		if b.previouslyEvicted(oldest, time.Now().Add(2*time.Minute)) {
			t.Fatal("expired eviction guard prevented new authorization")
		}
		if _, ok := b.pending[sha256.Sum256([]byte("1"))]; !ok {
			t.Fatal("younger entry evicted")
		}
	}
}
