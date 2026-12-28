package cli

import (
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

type invocation struct {
	cmd                                                  control.Command
	args                                                 map[string]any
	target                                               string
	openUI, requireReady                                 bool
	jsonOut, help, readOnly, allowDestructive, outOfBand bool
}

var boolFlags = map[string]bool{"require-ready": true, "engine": true, "download": true, "no-hosts": true, "purge-data": true, "json": true, "help": true, "open": true, "read-only": true, "dry-run": true, "yes": true, "force": true, "stdin": true, "manual": true, "allow-destructive": true, "out-of-band": true}
var valueFlags = strings.Fields("target data-file id domain name url query fields limit integration service entity-id bridge-id broker topic-root repository ref version flow-id step request-id start end kind client transport session-id step-id revision language cloud-server mode environment callback-scope api-base machine-name operation approval-id timeout enabled auto-download auto-apply channel check-interval-minutes section")

func usage(msg string) error { return config.NewError(2, "usage", msg) }
func acceptsFlag(s string) bool {
	for _, v := range valueFlags {
		if v == s {
			return true
		}
	}
	return false
}
func readObject(r io.Reader) (map[string]any, error) {
	b, e := io.ReadAll(io.LimitReader(r, (1<<20)+1))
	if e != nil || len(b) > 1<<20 {
		return nil, usage("JSON input is unavailable or too large.")
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil, usage("Supply one JSON object.")
	}
	return m, nil
}
func parse(argv []string, in io.Reader) (invocation, error) {
	v := invocation{args: map[string]any{}}
	var pos []string
	opts := map[string]string{}
	for i := 0; i < len(argv); i++ {
		word := argv[i]
		if word == "-h" {
			word = "--help"
		}
		if !strings.HasPrefix(word, "--") {
			pos = append(pos, word)
			continue
		}
		k, val, with := strings.Cut(strings.TrimPrefix(word, "--"), "=")
		if _, seen := opts[k]; seen {
			return v, usage("An option was supplied twice.")
		}
		if boolFlags[k] {
			if with {
				return v, usage("Boolean switches do not take a value.")
			}
			opts[k] = "true"
			continue
		}
		if k != "sandbox" && k != "scope" && !acceptsFlag(k) {
			return v, usage("Unknown option. Use stdin or a data file for credentials and forms.")
		}
		if !with {
			i++
			if i >= len(argv) || strings.HasPrefix(argv[i], "--") {
				return v, usage("Option requires a value.")
			}
			val = argv[i]
		}
		opts[k] = val
	}
	v.help = opts["help"] == "true" || len(pos) == 0
	v.jsonOut = opts["json"] == "true"
	v.target = opts["target"]
	v.readOnly = opts["read-only"] == "true"
	if v.help {
		return v, nil
	}
	group, action := "", pos[0]
	pos = pos[1:]
	switch action {
	case "unbind":
		if v.target != "local" {
			return v, usage("The unbind shortcut requires --target local.")
		}
		group = "connector"
	case "gateway", "update", "agent", "device", "integration", "service", "connector", "target", "backup", "mcp", "auth":
		group = action
		if len(pos) == 0 {
			return v, usage("Specify a command verb.")
		}
		action = pos[0]
		pos = pos[1:]
	}
	if action == "ls" {
		action = "list"
	}
	if action == "rm" {
		action = "remove"
	}
	unbind := group == "connector" && action == "unbind"
	if opts["force"] != "" && !unbind {
		return v, usage("--force applies only to connector unbind.")
	}
	if unbind && len(pos) == 1 && pos[0] == "seenzus" {
		pos = nil
	}
	for _, cmd := range localCommands {
		if cmd.Group == group && cmd.Action == action {
			v.cmd = cmd
			return v, parseLocal(&v, opts, pos)
		}
	}
	for _, key := range []string{"scope", "sandbox", "no-hosts", "purge-data"} {
		if _, ok := opts[key]; ok {
			return v, usage("Installer option on a gateway command.")
		}
	}
	cmd, ok := control.Lookup(group, action)
	if !ok {
		return v, usage("Unknown command.")
	}
	v.cmd = cmd
	v.requireReady = opts["require-ready"] != ""
	if v.requireReady && (group != "" || action != "doctor") {
		return v, usage("--require-ready applies to doctor.")
	}
	if v.requireReady {
		if v.target != "" && v.target != "local" {
			return v, usage("doctor --require-ready checks only --target local. Use doctor without --require-ready to inspect a remote target.")
		}
		v.target = "local"
	}
	for key := range opts {
		switch key {
		case "engine", "download", "enabled", "auto-download", "auto-apply", "channel", "check-interval-minutes":
			if group != "update" {
				return v, usage("This option requires an update command.")
			}
		case "section":
			if group != "gateway" {
				return v, usage("--section requires gateway status.")
			}
		}
	}
	v.openUI = opts["open"] != ""
	if v.openUI && (group != "" || action != "ui") {
		return v, usage("--open applies to ui.")
	}
	if group == "" && action == "ui" {
		for flag := range opts {
			if flag != "json" && flag != "open" && flag != "read-only" && flag != "target" {
				return v, usage("Unsupported option for ui.")
			}
		}
	}
	v.allowDestructive = opts["allow-destructive"] != ""
	v.outOfBand = opts["out-of-band"] != ""
	submit := group == "integration" && action == "connect" && opts["session-id"] != ""
	// A new connection uses the Agent session. Explicit low-level flow
	// operations keep their established M1 semantics.
	agentConnect := group == "integration" && action == "connect"
	for flag := range opts {
		switch flag {
		case "json", "target", "read-only", "domain", "language", "cloud-server", "out-of-band":
		default:
			agentConnect = false
		}
	}
	if submit || agentConnect || opts["language"] != "" || opts["cloud-server"] != "" {
		v.outOfBand = true
	}
	if !submit && (opts["revision"] != "" || opts["step-id"] != "") {
		return v, usage("A step revision applies only to an active integration session.")
	}
	if v.allowDestructive && !(group == "" && action == "daemon" || group == "mcp" && action == "serve") {
		return v, usage("--allow-destructive applies to daemon or mcp serve.")
	}
	if v.outOfBand && !(group == "integration" && (action == "connect" || action == "reauth" || action == "install") || group == "connector" && action == "bind") {
		return v, usage("--out-of-band requires an integration or connector authorization command.")
	}
	if group == "mcp" || v.outOfBand || group == "auth" {
		allowed := map[string]bool{"json": true, "read-only": true, "target": true}
		switch {
		case group == "mcp" && action == "config":
			allowed["client"], allowed["transport"] = true, true
		case group == "mcp" && action == "serve":
			allowed["allow-destructive"] = true
		case v.outOfBand:
			allowed["out-of-band"] = true
			if submit {
				for _, key := range []string{"session-id", "step-id", "revision", "stdin", "data-file"} {
					allowed[key] = true
				}
			} else if group == "connector" {
				allowed["kind"] = true
			} else if action == "reauth" {
				allowed["id"], allowed["language"] = true, true
			} else {
				allowed["domain"], allowed["language"] = true, true
				allowed["cloud-server"] = action == "connect"
			}
		case group == "auth":
			allowed["session-id"] = true
			if action == "wait" {
				allowed["timeout"] = true
			}
		}
		for flag := range opts {
			if !allowed[flag] {
				return v, usage("Unsupported option for this command.")
			}
		}
	}
	if opts["client"] != "" && !(group == "mcp" && action == "config") {
		return v, usage("--client applies to agent install, agent uninstall and mcp config.")
	}
	if opts["transport"] != "" && !(group == "mcp" && action == "config") {
		return v, usage("--transport applies to mcp config.")
	}
	if opts["timeout"] != "" && !(group == "auth" && action == "wait") {
		return v, usage("--timeout applies to auth wait.")
	}
	if opts["stdin"] != "" && opts["data-file"] != "" {
		return v, usage("Choose one JSON input source.")
	}
	if opts["stdin"] != "" || opts["data-file"] != "" {
		if file := opts["data-file"]; file != "" {
			f, e := os.Open(file)
			if e != nil {
				return v, usage("Data file is unavailable.")
			}
			defer f.Close()
			in = f
		}
		var e error
		v.args, e = readObject(in)
		if e != nil {
			return v, e
		}
	}
	if submit {
		if _, ok := v.args["data"].(map[string]any); !ok || len(v.args) != 1 || len(pos) != 0 || opts["step-id"] == "" || opts["revision"] == "" {
			return v, usage("Supply --session-id, --step-id, --revision and one JSON object containing data for the current step.")
		}
		v.outOfBand = false
		v.cmd = control.Command{Group: "auth", Action: "submit", Writes: true}
	}
	// Policy switches must be visible on the command line, never inherited from form data.
	if _, ok := v.args["force"]; unbind && ok {
		return v, usage("Use --force explicitly for local-only unbinding.")
	}
	for _, k := range []string{"yes", "dry_run", "read_only", "target", "allow_destructive", "out_of_band", "custom_environment"} {
		delete(v.args, k)
	}
	for k, val := range opts {
		switch k {
		case "require-ready", "json", "help", "target", "open", "read-only", "stdin", "data-file", "allow-destructive", "out-of-band":
			continue
		case "enabled", "auto-download", "auto-apply":
			if val != "true" && val != "false" {
				return v, usage("Supply true or false.")
			}
			v.args[strings.ReplaceAll(k, "-", "_")] = val == "true"
		case "engine", "download", "yes", "manual", "dry-run", "force":
			v.args[strings.ReplaceAll(k, "-", "_")] = true
		case "check-interval-minutes", "limit", "revision", "timeout":
			n, e := strconv.Atoi(val)
			if e != nil || n < 0 || (k == "revision" && n < 1) || (k == "timeout" && (n < 1 || n > 600)) {
				return v, usage("Expected a valid positive integer.")
			}
			v.args[strings.ReplaceAll(k, "-", "_")] = n
		default:
			v.args[strings.ReplaceAll(k, "-", "_")] = val
		}
	}
	if len(pos) > len(cmd.Positional) {
		return v, usage("Too many positional arguments.")
	}
	for i, val := range pos {
		k := cmd.Positional[i]
		if _, ok := v.args[k]; ok {
			return v, usage("An argument was specified twice.")
		}
		v.args[k] = val
	}
	if group == "update" || group == "gateway" || unbind {
		return v, cmd.Validate(v.args)
	}
	return v, nil
}
func schema() any {
	return map[string]any{"name": "seenzus-gateway", "version": 2, "build_version": config.BuildVersion, "commands": commandList(), "switches": []string{"--require-ready", "--engine", "--download", "--json", "--help", "--open", "--read-only", "--dry-run", "--yes", "--force", "--stdin", "--manual", "--out-of-band", "--allow-destructive", "--purge-data", "--no-hosts"}, "options": append(valueFlags, "scope", "sandbox"),
		"inputSchema": map[string]any{"type": "object", "additionalProperties": true}, "responseSchema": map[string]any{"type": "object", "required": []string{"ok", "data"}, "properties": map[string]any{"ok": map[string]string{"type": "boolean"}, "data": map[string]any{}, "warnings": map[string]string{"type": "array"}, "next": map[string]string{"type": "string"}, "error": map[string]string{"type": "object"}}},
		"exitCodes": map[int]string{0: "success", 1: "runtime error", 2: "invalid usage", 3: "authorization or confirmation required", 4: "unavailable or timed out"}}
}
