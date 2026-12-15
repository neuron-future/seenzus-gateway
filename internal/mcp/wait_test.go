package mcp

import (
	"context"
	"encoding/json"
	"testing"
)

func TestWaitStrictSchemaAndNativeTimeout(t *testing.T) {
	called := 0
	call := func(ctx context.Context, g, a string, args Object) (any, error) {
		called++
		if g != "auth" || a != "wait" || args["session_id"] != "owned" || len(args) > 2 {
			t.Fatal("wrong action")
		}
		return Object{"status": "action_required", "session_id": "owned", "auth_url": "http://localhost/auth/owned", "timed_out": true, "next": "wait again"}, nil
	}
	for _, extra := range []Object{{"domain": "x"}, {"entry_id": "x"}, {"timeout_seconds": 0.0}, {"timeout_seconds": 46.0}, {"timeout_seconds": 1.5}, {"timeout_seconds": "2"}, {"timeout_seconds": nil}, {"unknown": true}, {"session_id": ""}, {"operation": "status", "timeout_seconds": 1.0}} {
		args := Object{"operation": "wait", "session_id": "owned"}
		for k, v := range extra {
			args[k] = v
		}
		if _, e := run(t.Context(), call, Access{}, "seenzus_gateway_connect_integration", args); e == nil {
			t.Fatalf("accepted %v", extra)
		}
	}
	if _, e := run(t.Context(), call, Access{}, "seenzus_gateway_connect_integration", Object{"operation": "wait"}); e == nil || called != 0 {
		t.Fatal("wait without ID")
	}
	for _, n := range []int{0, 1, 45} {
		args := Object{"operation": "wait", "session_id": "owned"}
		if n != 0 {
			args["timeout_seconds"] = n
		}
		body, _ := json.Marshal(Object{"name": "seenzus_gateway_connect_integration", "arguments": args})
		value, problem := handleTool(t.Context(), call, Access{}, body, true)
		if problem != nil || value.(Object)["structuredContent"].(Object)["timed_out"] != true {
			t.Fatal("native timeout incorrectly requested another elicitation")
		}
	}
	if called != 3 {
		t.Fatal(called)
	}
}
