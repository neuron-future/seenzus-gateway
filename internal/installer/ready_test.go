package installer

import "testing"

func TestReady(t *testing.T) {
	for _, bad := range []string{"", "managed", "ready", "engine_api", "control_api", "safe_mode", "recovery_mode", "pending", "missing", "string", "missing_safe", "invalid_recovery"} {
		t.Run("bad_"+bad, func(t *testing.T) {
			engine := map[string]any{"managed": bad != "managed"}
			pool := map[string]any{"ready": bad != "ready"}
			checks := map[string]any{"engine_api": "ready", "control_api": "ready", "safe_mode": bad == "safe_mode", "recovery_mode": bad == "recovery_mode"}
			data := map[string]any{"engine": engine, "pool": pool, "checks": checks, "runtime_recovery_pending": bad == "pending"}
			switch bad {
			case "missing_safe":
				delete(checks, "safe_mode")
			case "invalid_recovery":
				checks["recovery_mode"] = "false"
			case "missing":
				delete(data, "runtime_recovery_pending")
			case "string":
				pool["ready"] = "true"
			case "engine_api", "control_api":
				checks[bad] = "offline"
			}
			if Ready(data) != (bad == "") || Ready(nil) {
				t.Fatal("unexpected readiness")
			}
		})
	}
}
