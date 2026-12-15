package cli

import (
	"context"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/control"
)

const defaultAuthWaitSeconds = 600

func waitAuth(ctx context.Context, ep endpoint, v invocation) (control.Envelope, int) {
	seconds := defaultAuthWaitSeconds
	if n, ok := v.args["timeout"].(int); ok && n > 0 {
		seconds = n
	}
	args := map[string]any{"session_id": v.args["session_id"]}
	return pollAuthWait(ctx, time.Duration(seconds)*time.Second, time.Second, func(callCtx context.Context) (control.Envelope, int) {
		deadline, _ := callCtx.Deadline()
		args["timeout_seconds"] = min(45, max(1, int((time.Until(deadline)+time.Second-1)/time.Second)))
		return ep.request(callCtx, control.Command{Group: "auth", Action: "wait"}, args, v.readOnly)
	})
}

func pollAuthWait(ctx context.Context, timeout, interval time.Duration, check func(context.Context) (control.Envelope, int)) (control.Envelope, int) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		res, code := check(waitCtx)
		if !res.OK {
			if ctx.Err() == nil && waitCtx.Err() != nil {
				return control.Failure(4, "auth_wait_timeout", "Timed out waiting for authorization to advance.")
			}
			return res, code
		}
		if data, ok := res.Data.(map[string]any); ok {
			status := control.Str(data, "status")
			state := control.Str(data, "state")
			if status != "action_required" || (state != "pending" && state != "waiting_user") {
				return res, code
			}
			if data["timed_out"] == true && waitCtx.Err() == nil {
				continue
			}
		} else {
			return res, code
		}
		// Back off only for an immediate, non-waiting legacy response.
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return control.Failure(4, "cancelled", "Wait was cancelled.")
			}
			return control.Failure(4, "auth_wait_timeout", "Timed out waiting for authorization to advance.")
		case <-time.After(interval):
		}
	}
}
