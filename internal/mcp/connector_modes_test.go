package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestNativePairOnlyStartUsesAuthorizationReceipt(t *testing.T) {
	for _, operation := range []string{"start", "poll", "cancel", "rename"} {
		args := Object{"name": "seenzus_gateway_configure_connector", "arguments": Object{"action": "bind", "mode": "lan", "operation": operation}}
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		_, _, tracked, _ := authorizationKey(request{Method: "tools/call", ID: json.RawMessage("1"), Params: raw})
		if tracked != (operation == "start") {
			t.Fatal("unexpected receipt handling", operation)
		}
	}
}

func TestConnectorModesUseAdminKernel(t *testing.T) {
	calls := 0
	core := func(_ context.Context, g, a string, args Object) (any, error) {
		calls++
		if args["mode"] == "relay" && args["environment"] != "cn" {
			t.Fatal("missing domestic preset")
		}
		if g != "connector" || a != "bind" || args["kind"] != "seenzus" {
			t.Fatal("wrong native route", g, a)
		}
		return Object{"status": "waiting", "mode": args["mode"]}, nil
	}
	for _, mode := range []string{"lan", "relay"} {
		args := Object{"action": "bind", "mode": mode}
		if mode == "relay" {
			args["environment"] = "cn"
		}
		result := invoke(t, Handler(Access{}, core), "seenzus_gateway_configure_connector", args)
		if result["isError"] != false || result["structuredContent"].(Object)["mode"] != mode {
			t.Fatal(mode, "invitation missing")
		}
		if invoke(t, Handler(Access{ReadOnly: true}, core), "seenzus_gateway_configure_connector", args)["isError"] != true {
			t.Fatal("read-only native bind")
		}
	}
	for _, args := range []Object{{"action": "bind", "mode": "relay", "link": "synthetic"}, {"action": "bind", "mode": "relay", "operation": "paste"}, {"action": "unbind", "mode": "lan"}, {"action": "status", "mode": "lan"}} {
		if invoke(t, Handler(Access{}, core), "seenzus_gateway_configure_connector", args)["isError"] != true {
			t.Fatal("unexpected native dispatch")
		}
	}
	if calls != 2 {
		t.Fatal(calls, "native operations reached the kernel")
	}
}

func TestRelayPresetAndCustomHandoff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input Object
		group string
		want  Object
	}{
		{"China", Object{"environment": "cn", "callback_scope": "local"}, "connector", Object{"kind": "seenzus", "mode": "relay", "environment": "cn", "callback_scope": "local"}},
		{"custom", Object{"environment": "custom"}, "auth", Object{"kind": "connector", "operation": "bind"}},
		{"address only", Object{"api_base": "https://untrusted.invalid/api"}, "auth", Object{"kind": "connector", "operation": "bind"}},
		{"preset with address", Object{"environment": "cn", "api_base": "https://untrusted.invalid/api", "operation": "start"}, "auth", Object{"kind": "connector", "operation": "bind"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			core := func(_ context.Context, group, action string, args Object) (any, error) {
				calls++
				if group != tc.group || action != map[string]string{"connector": "bind", "auth": "start"}[group] || !reflect.DeepEqual(args, tc.want) {
					t.Errorf("unexpected dispatch %s %s or unfiltered arguments", group, action)
				}
				return Object{"status": "waiting"}, nil
			}
			tc.input["action"], tc.input["mode"] = "bind", "relay"
			result := invoke(t, Handler(Access{}, core), "seenzus_gateway_configure_connector", tc.input)
			if result["isError"] != false || calls != 1 {
				t.Fatal("expected one successful handoff")
			}
		})
	}
}

func TestDirectCloudInvitation(t *testing.T) {
	for _, env := range []string{"cn", "global"} {
		core := func(ctx context.Context, g, a string, args Object) (any, error) {
			if g != "connector" || a != "bind" || args["environment"] != env || args["mode"] != "relay" || args["operation"] != "start" {
				t.Fatal("wrong invitation route")
			}
			return Object{"authorization_url": "https://example.invalid/approve"}, nil
		}
		result := invoke(t, Handler(Access{}, core), "seenzus_gateway_configure_connector", Object{"action": "bind", "environment": env, "mode": "relay", "operation": "start"})
		if result["isError"] != false || result["structuredContent"].(Object)["authorization_url"] != "https://example.invalid/approve" {
			t.Fatal("missing invitation")
		}
	}
}
