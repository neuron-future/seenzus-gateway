package authsession

import (
	"context"
	"errors"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Neither engine messages nor abort reasons are safe to interpolate.
var remoteDetails = map[string]string{
	"unsupported_step":   "This step is not supported by remote setup.",
	"invalid_auth":       "Authentication failed. Check your credentials.",
	"cannot_connect":     "Could not connect to the service.",
	"device_not_found":   "The device was not found.",
	"already_configured": "This integration is already configured.",
	"engine_abort":       "The engine ended setup.",
	"timeout":            "Setup timed out. Try again.",
	"expired":            "This setup session has expired.",
	"internal_error":     "Setup failed. Try again.",
}

func remoteCode(reason, fallback string) string {
	if _, ok := remoteDetails[reason]; ok {
		return reason
	}
	switch reason {
	case "invalid_credentials", "authentication_failed", "invalid_password", "auth_failed":
		return "invalid_auth"
	case "engine_unavailable", "engine_required", "connection_error", "cannot_connect_to_host":
		return "cannot_connect"
	case "flow_expired", "session_unavailable":
		return "expired"
	case "entry_timeout", "flow_timeout", "connect_timeout", "engine_timeout":
		return "timeout"
	case "flow_aborted", "oauth_aborted", "already_in_progress":
		return "engine_abort"
	}
	return fallback
}

func remoteErrorCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var fault *config.Fault
	if errors.As(err, &fault) {
		return remoteCode(fault.Code, "internal_error")
	}
	return "internal_error"
}

func remoteFailure(reason string) object {
	code := remoteCode(reason, "internal_error")
	return object{"kind": "failed", "code": code, "detail": remoteDetails[code]}
}
