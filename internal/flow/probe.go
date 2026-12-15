package flow

import "context"

type probeKey struct{}

// ProgressCheck requests a single readback of an existing flow. It cannot
// start a flow, submit data or wait for the engine to become ready.
func ProgressCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, probeKey{}, true)
}
func IsProgressCheck(ctx context.Context) bool { return ctx.Value(probeKey{}) == true }
