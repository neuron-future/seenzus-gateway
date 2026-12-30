package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

func TestDeviceFailureGuidance(t *testing.T) {
	for _, tc := range []struct {
		code    string
		failure error
		advice  string
	}{
		{"readback_timeout", config.NewError(4, "readback_timeout", "not confirmed"), control.UnconfirmedControl},
		{"control_outcome_unknown", config.NewError(4, "control_outcome_unknown", "unknown"), control.UnconfirmedControl},
		{"timeout", context.DeadlineExceeded, control.UnconfirmedControl},
		{"engine_unavailable", config.NewError(4, "engine_unavailable", "no response"), control.UnconfirmedControl},
		{"unavailable", config.NewError(4, "unavailable", "no response"), control.UnconfirmedControl},
		{"manual_action_required", config.NewError(3, "manual_action_required", "use the original app"), "Do not retry or use another command"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			calls := 0
			h := Handler(Access{}, func(_ context.Context, g, a string, args Object) (any, error) {
				calls++
				return nil, tc.failure
			})
			r := invoke(t, h, "seenzus_gateway_control_device", Object{"id": "sample", "service": "switch.turn_on"})
			problem := r["structuredContent"].(Object)["error"].(Object)
			advice := problem["suggestion"].(string)
			if calls != 1 || r["isError"] != true || problem["code"] != tc.code || !strings.Contains(advice, tc.advice) || strings.Contains(advice, "retry when") {
				t.Fatal(calls, problem)
			}
			if tc.code == "manual_action_required" || tc.code == "readback_timeout" || tc.code == "control_outcome_unknown" {
				env, _ := control.Result(nil, tc.failure)
				if !strings.Contains(env.Error.Suggestion, tc.advice) {
					t.Fatal(env.Error)
				}
			}
		})
	}
}

func TestUnbindOnlyHandsOff(t *testing.T) {
	h := Handler(Access{}, func(_ context.Context, g, a string, args Object) (any, error) {
		t.Error("unbind reached the kernel")
		return nil, nil
	})
	r := invoke(t, h, "seenzus_gateway_configure_connector", Object{"action": "unbind"})
	problem := r["structuredContent"].(Object)["error"].(Object)
	msg := problem["message"].(string)
	if r["isError"] != true || problem["code"] != "unbind_operator_required" || !strings.Contains(msg, "loopback") || !strings.Contains(msg, "seenzus-gateway unbind --target local") || strings.Contains(msg, "binding_id") || strings.Contains(msg, "force") {
		t.Fatal(problem)
	}
}

func TestBridgeSceneScopeDisclosure(t *testing.T) {
	_, out := post(t, Handler(Access{}, stub), frame("tools/list", Object{}), nil)
	for _, item := range out["result"].(Object)["tools"].([]any) {
		tool := item.(Object)
		if tool["name"] == "seenzus_gateway_control_device" {
			desc := tool["description"].(string)
			if !strings.Contains(desc, "scene.turn_on") || !strings.Contains(desc, "members") {
				t.Fatal("tool does not disclose bridge scene scope")
			}
			return
		}
	}
	t.Fatal("control tool missing")
}

func TestMCPDeviceSettingsSchema(t *testing.T) {
	h := Handler(Access{}, stub)
	_, out := post(t, h, frame("tools/list", Object{}), nil)
	for _, item := range out["result"].(Object)["tools"].([]any) {
		tool := item.(Object)
		if tool["name"] != "seenzus_gateway_control_device" {
			continue
		}
		data := tool["inputSchema"].(Object)["properties"].(Object)["data"].(Object)
		fields := data["properties"].(Object)
		for _, key := range []string{"fan_speed", "operation_mode", "away_mode"} {
			if fields[key] == nil {
				t.Errorf("missing %s", key)
			}
		}
		if data["additionalProperties"] != false || fields["code"] != nil || !strings.Contains(tool["description"].(string), "PIN") {
			t.Error("missing device PIN boundary")
		}
		for _, bad := range []Object{{"fan_speed": true}, {"operation_mode": 42}, {"away_mode": "maybe"}, {"away_mode": 1}, {"code": "omitted"}} {
			r := invoke(t, h, "seenzus_gateway_control_device", Object{"id": "fixture", "service": "water_heater.set_away_mode", "data": bad})
			if r["isError"] != true {
				t.Error("invalid tool arguments accepted")
			}
		}
		return
	}
	t.Fatal("control tool missing")
}
