// Package control defines the shared CLI and local JSON API contract.
package control

import (
	"context"
	"errors"
	"regexp"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type Problem struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion"`
}
type Envelope struct {
	OK       bool     `json:"ok"`
	Data     any      `json:"data"`
	Warnings []string `json:"warnings,omitempty"`
	Next     string   `json:"next,omitempty"`
	Error    *Problem `json:"error,omitempty"`
}

const UnconfirmedControl = "The action may already have taken effect. Read the current device state and timestamp first. Never automatically retry or resend the command."

// ProtectDeviceWrite applies only to an actual device call, including
// transport failures and replies from an older daemon. Preserve the code.
func (env *Envelope) ProtectDeviceWrite(exit int) {
	if env.Error == nil || env.Error.Code == pool.ManualCode {
		return
	}
	switch env.Error.Code {
	case "engine_unavailable", "unavailable", "timeout", "readback_timeout", "control_outcome_unknown", "outcome_unknown", "operation_failed":
		env.Error.Suggestion = UnconfirmedControl
	default:
		if exit == 4 {
			env.Error.Suggestion = UnconfirmedControl
		}
	}
}

func (cmd Command) DeviceWrite(args map[string]any) bool {
	return cmd.Group == "device" && cmd.Action == "call" && !Bool(args, "dry_run")
}

func Failure(exit int, code, message string) (Envelope, int) {
	suggestion := map[int]string{1: "Run seenzus-gateway doctor to inspect local service health.", 2: "Consult seenzus-gateway --help --json for valid inputs.", 3: "Complete the requested confirmation or authorization.", 4: "Check the target and retry when the gateway is ready."}[exit]
	switch code {
	case "runtime_restart_required":
		suggestion = "Restart Windows, then sign in with this account. If setup does not resume, launch the original installer."
	case "runtime_integrity":
		suggestion = "Keep the gateway data. Restore the verified runtime package before retrying."
	case "readback_timeout", "control_outcome_unknown", "outcome_unknown":
		suggestion = UnconfirmedControl
	case "unbind_operator_required":
		suggestion = "Ask the user to verify the gateway and confirm removal locally. Do not retry through MCP."
	case availability.Code:
		suggestion = "Choose another integration from seenzus-gateway integration search."
	case pool.ManualCode:
		suggestion = "Tell the user to do this on the device or in its original app. Do not retry or use another command."
	}
	return Envelope{Error: &Problem{code, message, suggestion}}, exit
}
func Result(data any, err error) (Envelope, int) {
	if err == nil {
		return Envelope{OK: true, Data: data}, 0
	}
	var f *config.Fault
	if errors.As(err, &f) {
		res, n := Failure(f.Exit, f.Code, f.Message)
		res.Data = data
		return res, n
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return Failure(4, "timeout", "The operation did not finish before its deadline.")
	}
	return Failure(1, "operation_failed", "The gateway could not complete the operation.")
}

type Command struct {
	Group       string   `json:"group,omitempty"`
	Action      string   `json:"action"`
	Writes      bool     `json:"writes"`
	Positional  []string `json:"positional,omitempty"`
	Description string   `json:"description"`
}

var Commands = []Command{
	{"gateway", "status", false, nil, "Show gateway status or one --section, including update."},
	{"update", "status", false, nil, "Show the installed version, signed update status and recovery notices."},
	{"update", "check", true, nil, "Check the configured channel now. Use --download to stage a verified release."},
	{"update", "apply", true, nil, "Apply a verified release with --yes or preview with --dry-run. Use --engine for the managed image only."},
	{"update", "rollback", true, nil, "Restore the previous gateway binary and receipt. Confirm with --yes."},
	{"update", "config", true, nil, "Set --enabled, --channel, --auto-download, --auto-apply or --check-interval-minutes."},
	{"update", "dismiss", true, []string{"version"}, "Hide the notice for this version only."},
	{"", "ui", false, nil, "Print a dashboard link for the selected gateway. Use --open to launch it."},
	{"mcp", "serve", false, nil, "Serve MCP over stdio using the selected gateway."}, {"mcp", "config", false, nil, "Print a paste-ready MCP client configuration."},
	{"auth", "status", false, []string{"session_id"}, "Check a gateway authorization session."}, {"auth", "wait", false, []string{"session_id"}, "Wait for an authorization session to advance or finish."},
	{"", "up", true, nil, "Start the gateway and initialize its engine."}, {"", "down", true, nil, "Stop this gateway and its managed containers."}, {"", "status", false, nil, "Report engine, device pool and connector status."}, {"", "doctor", false, nil, "Inspect readiness and integration alerts."}, {"", "daemon", true, nil, "Run the authenticated control server in the foreground."},
	{"integration", "search", false, []string{"query"}, "Search built-in and configured community integrations."}, {"integration", "install", true, []string{"domain"}, "Install a confirmed integration from its licensed upstream repository."}, {"integration", "connect", true, []string{"domain"}, "Start or continue a configuration flow."}, {"integration", "list", false, nil, "List integration instances."}, {"integration", "reauth", true, []string{"id"}, "Reauthorize an existing instance."}, {"integration", "remove", true, []string{"id"}, "Remove a confirmed integration instance."},
	{"service", "list", false, nil, "Show companion services."}, {"service", "enable", true, []string{"id"}, "Start and connect a companion service."}, {"service", "disable", true, []string{"id"}, "Stop a companion service."}, {"service", "logs", false, []string{"id"}, "Show sanitized service diagnostics."},
	{"device", "list", false, nil, "List third-party devices in the synchronized pool."}, {"device", "get", false, []string{"id"}, "Read a device and its entities."}, {"device", "history", false, []string{"id"}, "Read recorder history for a pool member."}, {"device", "call", true, []string{"id", "service"}, "Call an allowed entity service and verify the resulting state."},
	{"connector", "bind", true, []string{"kind"}, "Bind seenzus with --mode relay --environment cn|global. Omit --callback-scope for Device Flow."}, {"connector", "status", false, nil, "Report connector transport and health."}, {"connector", "unbind", true, nil, "Unbind and remove the cloud source for supported pairings. Use --force --yes offline for local removal only. Remove the source manually in the seenzus app. Preview with --dry-run."}, {"connector", "dismiss", true, nil, "Remember that the user does not want suggestions to connect seenzus."},
	{"backup", "create", true, nil, "Create a consistent, authenticated gateway archive."}, {"backup", "list", false, nil, "List local backups."}, {"backup", "restore", true, []string{"id"}, "Restore a confirmed local archive."},
	{"target", "add", true, []string{"name", "url"}, "Save a gateway address and protected bearer credential."}, {"target", "use", true, []string{"name"}, "Select the active CLI target."}, {"target", "list", false, nil, "List CLI targets."}, {"target", "remove", true, []string{"name"}, "Remove a saved target."},
}

func Lookup(group, action string) (Command, bool) {
	for _, c := range Commands {
		if c.Group == group && c.Action == action {
			return c, true
		}
	}
	return Command{}, false
}
func Bool(a map[string]any, k string) bool  { v, _ := a[k].(bool); return v }
func Str(a map[string]any, k string) string { v, _ := a[k].(string); return v }

// Unbind preconditions use the exact canonical ID returned by status.
var bridgeID = regexp.MustCompile(`^[a-z0-9._]+(-[a-z0-9._]+)*$`)
var bindingID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func ValidUnbindOption(key string, value any) bool {
	switch key {
	case "force", "yes":
		_, ok := value.(bool)
		return ok
	case "bridge_id":
		id, ok := value.(string)
		return ok && len(id) <= 160 && bridgeID.MatchString(id)
	case "binding_id":
		id, ok := value.(string)
		return ok && bindingID.MatchString(id)
	}
	return false
}

// Validate checks required arguments at both public entry points.
func (cmd Command) Validate(args map[string]any) error {
	if cmd.Group == "connector" && cmd.Action == "unbind" {
		for key, value := range args {
			if key == "kind" && value == "seenzus" || ValidUnbindOption(key, value) {
				continue
			}
			if _, ok := value.(bool); !ok || key != "dry_run" {
				return config.NewError(2, "invalid_request", "Invalid connector unbind arguments.")
			}
		}
	}
	if cmd.Group == "gateway" && len(args) != 0 {
		valid := false
		switch Str(args, "section") {
		case "all", "services", "audit", "integrations", "connectors", "update":
			valid = true
		}
		if !valid || len(args) != 1 {
			return config.NewError(2, "invalid_request", "Supply only a valid status section.")
		}
	}
	if cmd.Group == "update" && !validUpdate(cmd.Action, args) {
		return config.NewError(2, "invalid_request", "Invalid update arguments. See seenzus-gateway --help --json.")
	}
	for _, key := range cmd.Positional {
		if key == "query" || (key == "domain" && cmd.Action == "connect" && Str(args, "flow_id") != "") {
			continue
		}
		if cmd.Group == "device" && key == "id" && Str(args, "entity_id") != "" {
			continue
		}
		if Str(args, key) == "" {
			return config.NewError(2, "missing_argument", "Missing command argument: "+key)
		}
	}
	return nil
}

// Both CLI input and JSON requests use a closed set of update options. In
// particular, neither can redirect a check or replace the trust anchor.
func validUpdate(action string, args map[string]any) bool {
	if action == "config" && len(args) == 0 {
		return false
	}
	for key, value := range args {
		_, isBool := value.(bool)
		allowed := false
		switch key {
		case "download":
			allowed = action == "check" && isBool
		case "engine_version":
			allowed = action == "apply" && args["engine"] == true && config.ReleaseVersion(Str(args, key))
		case "engine":
			allowed = action == "apply" && isBool
		case "yes", "dry_run":
			allowed = (action == "apply" || action == "rollback") && isBool
		case "version":
			allowed = (action == "apply" || action == "dismiss") && config.ReleaseVersion(Str(args, key))
		case "auto_download", "enabled", "auto_apply":
			allowed = action == "config" && isBool
		case "channel":
			allowed = action == "config" && (value == "stable" || value == "beta")
		case "check_interval_minutes":
			if action == "config" {
				switch n := value.(type) {
				case int:
					allowed = n >= 15 && n <= 10080
				case float64:
					allowed = n >= 15 && n <= 10080 && float64(int(n)) == n
				}
			}
		}
		if !allowed {
			return false
		}
	}
	return true
}
