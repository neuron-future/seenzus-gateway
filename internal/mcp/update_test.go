package mcp

import (
	"context"
	"testing"
)

func TestUpdateIsStatusOnly(t *testing.T) {
	calls := 0
	call := func(_ context.Context, group, action string, args Object) (any, error) {
		calls++
		if group != "gateway" || action != "status" || len(args) > 1 {
			t.Errorf("unexpected operation %s %s %v", group, action, args)
		}
		return args, nil
	}
	for _, section := range []string{"update", "all"} {
		got, err := run(t.Context(), call, Access{ReadOnly: true}, "seenzus_gateway_get_status", Object{"section": section})
		if err != nil || got.(Object)["section"] != section {
			t.Fatalf("section %s: %v", section, err)
		}
	}
	admin := Access{AllowDestructive: true}
	for _, args := range []Object{{"section": "apply"}, {"section": "update", "yes": true}, {"section": "update", "url": "https://example.invalid"}} {
		if _, err := run(t.Context(), call, admin, "seenzus_gateway_get_status", args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if _, err := run(t.Context(), call, admin, "seenzus_gateway_update_apply", Object{"yes": true}); err == nil || calls != 2 {
		t.Fatal("unexpected MCP update access")
	}
}
