package installer

// Ready checks the doctor's single snapshot (status plus engine API checks).
// Require explicit booleans so incomplete or older replies cannot signal success.
func Ready(data any) bool {
	status, _ := data.(map[string]any)
	engine, _ := status["engine"].(map[string]any)
	pool, _ := status["pool"].(map[string]any)
	checks, _ := status["checks"].(map[string]any)
	return engine["managed"] == true && pool["ready"] == true &&
		status["runtime_recovery_pending"] == false && checks["engine_api"] == "ready" &&
		checks["control_api"] == "ready" && checks["safe_mode"] == false && checks["recovery_mode"] == false
}
