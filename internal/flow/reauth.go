package flow

import (
	"context"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type browserOwnerKey struct{}
type browserOwner struct{ entry, request string }

// BrowserReauth marks a call from the authorized browser-session manager.
// The manager permits only one live session for an entry. A new owner from
// that manager can therefore continue a browser flow left by a cancelled
// session or a previous daemon process. JSON command arguments cannot confer
// this authority on an ordinary CLI request.
func BrowserReauth(ctx context.Context, entryID, requestID string) context.Context {
	return context.WithValue(ctx, browserOwnerKey{}, browserOwner{entryID, requestID})
}
func browserReauth(ctx context.Context, entry, request string) bool {
	owner, ok := ctx.Value(browserOwnerKey{}).(browserOwner)
	return ok && request != "" && owner.entry == entry && owner.request == request
}

// Caller holds FlowMu. Reauthentication flows are created by the engine;
// claiming another key must never result in submitting the same form twice.
func claimReauth(ctx context.Context, state sessions, key, entry, id string) error {
	prefix := "reauth/" + entry
	for other, s := range state {
		if other == key || !(other == prefix || strings.HasPrefix(other, prefix+"/")) || s.FlowID != id || s.Abandoned {
			continue
		}
		if s.Completed {
			return config.NewError(3, "reauth_not_pending", "The previous reauthentication flow already completed")
		}
		request := strings.TrimPrefix(key, prefix+"/")
		if !s.BrowserReauth || !browserReauth(ctx, entry, request) {
			return config.NewError(3, "reauth_busy", "An authorization request already owns the pending reauthentication flow")
		}
		s.Abandoned = true
		state[other] = s
	}
	return nil
}
