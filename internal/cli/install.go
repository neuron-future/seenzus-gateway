package cli

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/agentcfg"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

// InstallPackage is the in-process entry for trusted graphical and unattended
// installers. No package location or launch hook is exposed over HTTP or MCP.
func InstallPackage(ctx context.Context, opts installer.Options, desktop bool) (any, error) {
	return installPackage(ctx, opts, desktop, installer.Run, waitLocalDoctor, openBrowser)
}

func installPackage(ctx context.Context, opts installer.Options, desktop bool, run func(context.Context, installer.Options) (any, error), doctor installer.Doctor, open func(string) error) (any, error) {
	if opts.Uninstall || opts.Sandbox != "" && engine.ReleaseRuntime == "" {
		return nil, usage("Expected a local install.")
	}
	// Marked sandboxes use the same doctor and post-commit callback, but
	// report the local destination instead of opening a host application.
	var destination string
	if opts.Sandbox != "" {
		open = func(target string) error { destination = target; return nil }
	}
	opts.Doctor = doctor
	opts.ResumeWeb = open
	opts.OpenWeb = nil
	if desktop {
		opts.OpenWeb = open
	}
	result, err := run(ctx, opts)
	if report, ok := result.(map[string]any); err == nil && ok && destination != "" {
		report["sandbox_web"] = destination
	}
	return result, err
}

func waitLocalDoctor(ctx context.Context, root string) (any, error) {
	cfg, err := config.Load(root)
	if err != nil {
		return nil, err
	}
	ep, err := resolve(root, "local", true)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(ep.url)
	if err != nil || !config.Loopback(u.Hostname()) {
		return nil, usage("Expected a loopback control endpoint.")
	}
	cmd, ok := control.Lookup("", "doctor")
	if !ok {
		return nil, errors.New("missing doctor command")
	}
	for {
		probe, cancel := context.WithTimeout(ctx, 6*time.Second)
		res, code := ep.request(probe, cmd, map[string]any{}, true)
		cancel()
		if code == 0 && installer.ReadyFor(res.Data, cfg) {
			return res.Data, nil
		}
		if code != 0 && code != 4 {
			return nil, errors.New("local doctor rejected the request")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// These actions are deliberately absent from the HTTP and MCP registries.
var localCommands = []control.Command{
	{Action: "lan-ca", Description: "Read the local public LAN root certificate as Base64 DER."},
	{Action: "owner-prepare", Writes: true, Description: "Prepare a one-device setup file in a new absolute directory before first boot."},
	{Action: "owner-code", Writes: true, Description: "Show a single-use local password setup code on this host terminal."},
	{Action: "install", Writes: true, Description: "Install the local gateway and enable automatic startup. For personal Docker installs --yes permits pulling a missing pinned engine. --dry-run never pulls."},
	{Action: "uninstall", Writes: true, Description: "Remove local startup and binaries. Use --yes to confirm."},
	{Group: "agent", Action: "install", Writes: true, Description: "Register the gateway skill and stdio MCP for --client."},
	{Group: "agent", Action: "uninstall", Writes: true, Description: "Remove managed Agent entries for --client with --yes."},
}

func commandList() []control.Command {
	commands := append(append([]control.Command{}, control.Commands...), localCommands...)
	return append(commands, control.Command{Action: "notices", Description: "Print bundled licenses and third-party notices."})
}
func parseLocal(v *invocation, opts map[string]string, pos []string) error {
	if v.cmd.Action == "lan-ca" {
		if len(pos) != 0 {
			return usage("Run lan-ca --json on the gateway host.")
		}
		for name := range opts {
			if name != "json" && name != "read-only" {
				return usage("Run lan-ca --json on the gateway host.")
			}
		}
		return nil
	}
	if v.cmd.Action == "owner-prepare" {
		if len(opts) != 0 || len(pos) != 1 {
			return usage("Run owner-prepare with a new absolute staging directory.")
		}
		v.args["directory"] = pos[0]
		return nil
	}
	if v.cmd.Action == "owner-code" && (len(opts) != 0 || len(pos) != 0) {
		return usage("Run owner-code without arguments on the gateway host.")
	}
	if len(pos) != 0 {
		return usage("Unexpected installer argument.")
	}
	allowed := map[string]bool{"dry-run": true, "yes": true, "json": true, "sandbox": true}
	if v.cmd.Group == "agent" {
		allowed["client"] = true
		allowed["read-only"] = v.cmd.Action == "install"
		if opts["client"] == "" {
			return usage("Choose --client codex, claude, agy, cursor or all.")
		}
	} else {
		allowed["no-hosts"] = true
		allowed["mode"] = true
		allowed["scope"] = true
		allowed["purge-data"] = v.cmd.Action == "uninstall"
		allowed["open"] = v.cmd.Action == "install" && (opts["sandbox"] == "" || engine.ReleaseRuntime != "")
	}
	for k, val := range opts {
		if !allowed[k] || val == "" {
			return usage("Unsupported or empty installer option.")
		}
		if boolFlags[k] {
			v.args[k] = true
		} else {
			v.args[k] = val
		}
	}
	return nil
}
func runLocal(ctx context.Context, v invocation) (control.Envelope, int) {
	a := v.args
	remove := v.cmd.Action == "uninstall"
	dry, yes := control.Bool(a, "dry-run"), control.Bool(a, "yes")
	if remove && !dry && !yes {
		return control.Failure(3, "confirmation_required", "Pass --yes to confirm uninstallation.")
	}
	sandbox := control.Str(a, "sandbox")
	if v.cmd.Group == "agent" {
		return control.Result(agentcfg.Run(ctx, agentcfg.Options{Client: control.Str(a, "client"), Sandbox: sandbox, Uninstall: remove, DryRun: dry, Yes: yes, ReadOnly: v.readOnly}))
	}
	opts := installer.Options{Sandbox: sandbox, Uninstall: remove, DryRun: dry, Yes: yes, PurgeData: control.Bool(a, "purge-data"), NoHosts: control.Bool(a, "no-hosts"), Mode: control.Str(a, "mode"), Scope: control.Str(a, "scope")}
	var data any
	var err error
	if !remove && (engine.ReleaseRuntime != "" || control.Bool(a, "open")) {
		data, err = InstallPackage(ctx, opts, control.Bool(a, "open"))
	} else {
		data, err = installer.Run(ctx, opts)
	}
	res, exit := control.Result(data, err)
	var missing *engine.MissingImage
	var pull *engine.InstallPullError
	if errors.As(err, &pull) {
		res.Error.Message = pull.Error()
	}
	if dry && errors.As(err, &missing) {
		res.Error.Message = missing.Error()
		res.Error.Suggestion = missing.Suggestion()
	}
	return res, exit
}
