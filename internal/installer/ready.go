package installer

import "github.com/neuron-future/seenzus-gateway/internal/config"

// ReadyFor binds a trial to the process that booted the selected generation.
func ReadyFor(data any, expected config.Settings) bool {
	if !Ready(data) {
		return false
	}
	if expected.Generation == "" {
		return true
	}
	status := data.(map[string]any)
	backend := expected.Backend
	if backend == "" {
		backend = "docker"
	}
	return expected.InstallID != "" && status["install_id"] == expected.InstallID && status["runtime_generation"] == expected.Generation && status["runtime_backend"] == backend
}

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
