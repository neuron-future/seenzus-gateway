package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/neuron-future/seenzus-gateway"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/daemon"
	"github.com/neuron-future/seenzus-gateway/internal/installer"

	"golang.org/x/term"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
)

func target(root string, v invocation) (any, error) {
	a := v.args
	name := control.Str(a, "name")
	if v.cmd.Action == "list" {
		t, e := config.LoadTargets(root)
		if e != nil {
			return nil, e
		}
		return map[string]any{"active": t.Active, "targets": t.Entries, "local": "local"}, nil
	}
	raw := control.Str(a, "url")
	if v.cmd.Action == "add" {
		if e := config.ValidateURL(raw); e != nil {
			return nil, usage("Choose a gateway HTTPS URL, or HTTP on loopback.")
		}
	}
	if control.Bool(a, "dry_run") {
		return map[string]any{"dry_run": true, "target": name}, nil
	}
	if e := config.ChangeTarget(root, v.cmd.Action, name, raw, control.Str(a, "token")); e != nil {
		return nil, e
	}
	return map[string]string{"target": name, "action": v.cmd.Action}, nil
}

func confirm(in io.Reader, progress io.Writer, description string) bool {
	fmt.Fprint(progress, description, " [y/N] ")
	line, _ := bufio.NewReader(in).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y") || strings.EqualFold(strings.TrimSpace(line), "yes")
}

// The override belongs to this local invocation, never the daemon environment.
func setPairingLabel(v invocation, local bool) {
	if !local || v.readOnly || v.cmd.Group != "connector" || v.cmd.Action != "bind" ||
		v.args["mode"] != "relay" || v.args["environment"] != "custom" || control.Str(v.args, "api_base") == "" ||
		(v.args["operation"] != nil && v.args["operation"] != "start") {
		return
	}
	if label, ok := os.LookupEnv("SEENZUS_GATEWAY_CUSTOM_ENVIRONMENT"); ok {
		v.args["custom_environment"] = label
	}
}

func execute(ctx context.Context, v invocation, in io.Reader, progress io.Writer, interactive bool) (control.Envelope, int) {
	if v.help {
		return control.Result(schema(), nil)
	}
	if v.cmd.Group == "" && v.cmd.Action == "lan-ca" {
		root, err := config.Home()
		if err != nil {
			return control.Failure(4, "lan_ca_unavailable", "Check the gateway data directory.")
		}
		der, err := daemon.LocalLANCA(root)
		if err != nil {
			return control.Failure(4, "lan_ca_unavailable", "Check the local automatic LAN identity.")
		}
		return control.Result(map[string]string{"ca_der_base64": base64.StdEncoding.EncodeToString(der), "ca_sha256": fmt.Sprintf("%X", sha256.Sum256(der))}, nil)
	}
	if v.cmd.Action == "owner-code" || v.cmd.Action == "owner-prepare" {
		if !interactive {
			return control.Failure(3, "terminal_required", "Use a trusted interactive installer or host terminal.")
		}
		if v.cmd.Action == "owner-prepare" {
			dir := control.Str(v.args, "directory")
			code, err := config.PrepareOwner(dir)
			if err != nil {
				return control.Result(nil, err)
			}
			return control.Result(map[string]string{"owner_setup_code": code, "valid_for": "24 hours after first initialization, once", "copy_before_first_boot": filepath.Join(dir, "local-owner.json")}, nil)
		}
		root, err := config.Home()
		if err != nil || config.ValidateControlData(root) != nil {
			return control.Failure(4, "owner_unavailable", "Check the gateway data directory.")
		}
		code, err := config.IssueOwnerCode(root)
		if err != nil {
			return control.Result(nil, err)
		}
		return control.Result(map[string]string{"owner_setup_code": code, "valid_for": "5 minutes, once", "data": root}, nil)
	}
	if v.cmd.Group == "agent" || v.cmd.Group == "" && (v.cmd.Action == "install" || v.cmd.Action == "uninstall") {
		return runLocal(ctx, v)
	}
	if v.readOnly && v.cmd.Writes && v.cmd.Action != "daemon" {
		return control.Failure(3, "read_only", "This client is read-only.")
	}
	if e := v.cmd.Validate(v.args); e != nil {
		return control.Result(nil, e)
	}
	root, e := config.Home()
	if e != nil {
		return control.Result(nil, e)
	}
	if v.cmd.Group == "update" && (v.cmd.Action == "apply" || v.cmd.Action == "rollback") && (v.target == "" || v.target == "local") {
		targets, err := config.LoadTargets(root)
		if err != nil {
			return control.Result(nil, err)
		}
		if v.target == "local" || targets.Active == "local" {
			if result, ok, err := installer.LocalUpdate(root, v.cmd.Action, v.args); ok {
				return control.Result(result, err)
			}
		}
	}
	defaults, e := config.Defaults()
	if e != nil {
		return control.Result(nil, e)
	}
	// An interrupted restore can temporarily move the configuration aside.
	// Only a daemon holding the instance lock may recover it.
	if _, err := os.Stat(filepath.Join(root, ".seenzus-gateway-restore")); err == nil {
		if v.cmd.Action != "daemon" {
			return control.Failure(4, "restore_pending", "Run seenzus-gateway daemon to recover the interrupted restore.")
		}
	} else if v.cmd.Action == "daemon" && config.ValidateControlData(root) != nil {
		return control.Failure(4, "unsafe_system_data", "Check system data ownership and migration approval.")
	} else if e = config.Init(root, defaults); e != nil {
		return control.Result(nil, e)
	}
	if v.cmd.Action == "daemon" {
		if v.target != "" {
			return control.Failure(2, "local_only", "The daemon runs locally.")
		}
		if control.Bool(v.args, "dry_run") {
			return control.Result(map[string]bool{"dry_run": true}, nil)
		}
		e = daemon.RunWithOptions(ctx, root, v.readOnly, v.allowDestructive)
		return control.Result(map[string]bool{"stopped": e == nil}, e)
	}
	dry := control.Bool(v.args, "dry_run")
	destructive := v.cmd.Group == "update" && (v.cmd.Action == "apply" || v.cmd.Action == "rollback") || v.cmd.Action == "restore" || v.cmd.Action == "remove" && v.cmd.Group == "integration"
	if v.cmd.Group == "connector" && v.cmd.Action == "unbind" && !dry {
		return unbind(ctx, root, v, in, progress, interactive)
	}
	if destructive && !dry && !control.Bool(v.args, "yes") {
		prompt := "Confirm " + v.cmd.Group + " " + v.cmd.Action + "?"
		if !interactive || !confirm(in, progress, prompt) {
			return control.Failure(3, "confirmation_required", "Pass --yes to confirm this operation.")
		}
		v.args["yes"] = true
	}
	if v.cmd.Group == "target" {
		data, e := target(root, v)
		return control.Result(data, e)
	}
	ep, e := resolve(root, v.target, v.readOnly)
	if e != nil {
		return control.Result(nil, e)
	}
	if v.cmd.Group == "" && v.cmd.Action == "ui" {
		return dashboardLink(ctx, ep, v, openBrowser)
	}
	if v.cmd.Group == "auth" && v.cmd.Action == "wait" {
		return waitAuth(ctx, ep, v)
	}
	if v.outOfBand {
		args := map[string]any{"kind": v.cmd.Group, "operation": v.cmd.Action}
		switch v.cmd.Group {
		case "integration":
			for _, key := range []string{"language", "cloud_server"} {
				if value, ok := v.args[key]; ok {
					args[key] = value
				}
			}
			if v.cmd.Action == "reauth" {
				args["entry_id"] = v.args["id"]
			} else {
				args["domain"] = v.args["domain"]
			}
		case "connector":
			if v.args["kind"] != "seenzus" {
				return control.Failure(2, "invalid_connector", "Select the seenzus connector.")
			}
		}
		return ep.request(ctx, control.Command{Group: "auth", Action: "start"}, args, v.readOnly)
	}
	setPairingLabel(v, ep.local)
	if ep.local && v.cmd.Action == "up" {
		if dry {
			return control.Result(map[string]bool{"dry_run": true}, nil)
		}
		if e = ensureDaemon(ctx, root, ep); e != nil {
			return control.Result(nil, e)
		}
	}
	if v.cmd.Group == "integration" && v.cmd.Action == "install" && !dry {
		preview := make(map[string]any, len(v.args)+1)
		for k, value := range v.args {
			preview[k] = value
		}
		preview["dry_run"] = true
		res, n := ep.request(ctx, v.cmd, preview, v.readOnly)
		if n != 0 {
			return res, n
		}
		plan, _ := res.Data.(map[string]any)
		commit, license := control.Str(plan, "commit"), control.Str(plan, "license_sha256")
		original := control.Str(plan, "license_text")
		if archive := control.Str(plan, "archive_sha256"); archive != "" {
			v.args["approved_archive_sha256"] = archive
			fmt.Fprintln(progress, "Archive SHA-256:", cell(archive), "Source:", cell(plan["download_source"]), "Integrity:", cell(plan["integrity"]))
		}
		if commit == "" || license == "" || original == "" {
			return control.Failure(4, "invalid_preview", "Gateway did not return a pinned commit and its original license.")
		}
		if notice := control.Str(plan, "notice"); notice != "" {
			fmt.Fprintln(progress, notice)
		}
		if link := control.Str(plan, "license_url"); link != "" {
			fmt.Fprintln(progress, "License:", link)
		}
		fmt.Fprintln(progress, strings.Map(func(r rune) rune {
			if r == '\n' || r == '\t' || unicode.IsPrint(r) {
				return r
			}
			return -1
		}, original))
		if !control.Bool(v.args, "yes") {
			if !interactive || !confirm(in, progress, "Accept the license and install?") {
				res, n := control.Failure(3, "license_confirmation", "Review the upstream license, then confirm with --yes.")
				res.Data = plan
				return res, n
			}
			v.args["yes"] = true
		}
		v.args["approved_commit"] = commit
		v.args["approved_license_sha256"] = license
	}
	if v.requireReady {
		probe, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		res, code := ep.request(probe, v.cmd, v.args, v.readOnly)
		if code == 0 && !installer.Ready(res.Data) {
			failure, exit := control.Failure(4, "startup_pending", "The managed engine and device pool are not ready. Keep the installation and inspect status and doctor.")
			failure.Data = res.Data
			return failure, exit
		}
		return res, code
	}
	return ep.request(ctx, v.cmd, v.args, v.readOnly)
}

func cell(v any) string {
	switch x := v.(type) {
	case string:
		return strings.Map(func(r rune) rune {
			if r < 32 || r == 127 {
				return ' '
			}
			return r
		}, x)
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}
func table(w io.Writer, data any) {
	raw, _ := json.Marshal(data)
	var normal any
	_ = json.Unmarshal(raw, &normal)
	t := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	defer t.Flush()
	switch x := normal.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(t, "%s\t%s\n", k, cell(x[k]))
		}
	case []any:
		keys := map[string]bool{}
		for _, row := range x {
			if m, ok := row.(map[string]any); ok {
				for k := range m {
					keys[k] = true
				}
			}
		}
		cols := make([]string, 0, len(keys))
		for k := range keys {
			cols = append(cols, k)
		}
		sort.Strings(cols)
		if len(cols) > 0 {
			fmt.Fprintln(t, strings.Join(cols, "\t"))
		}
		for _, row := range x {
			m, ok := row.(map[string]any)
			if !ok {
				fmt.Fprintln(t, cell(row))
				continue
			}
			vals := make([]string, len(cols))
			for i, k := range cols {
				if v, ok := m[k]; ok {
					vals[i] = cell(v)
				}
			}
			fmt.Fprintln(t, strings.Join(vals, "\t"))
		}
	default:
		fmt.Fprintln(t, cell(x))
	}
}
func Run(ctx context.Context, argv []string, in *os.File, out, progress *os.File) int {

	if len(argv) == 1 && argv[0] == "notices" {
		for _, name := range []string{"LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.txt"} {
			data, err := gateway.Notices.ReadFile(name)
			if err != nil {
				return 1
			}
			if _, err = fmt.Fprintf(out, "== %s ==\n%s\n", name, data); err != nil {
				return 1
			}
		}
		return 0
	}
	if len(argv) == 2 && argv[0] == cleanupDashboardArg {
		return cleanDashboardFile(ctx, argv[1])
	}
	v, e := parse(argv, in)
	if !v.help && (v.cmd.Group == "mcp" || mcpInvocation(argv)) {
		if e == nil {
			e = mcpCommand(ctx, v, in, out, progress)
		}
		if e != nil {
			res, n := control.Result(nil, e)
			fmt.Fprintln(progress, res.Error.Message)
			return n
		}
		return 0
	}
	interactive := term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd())) && !v.jsonOut
	var res control.Envelope
	var n int
	if e != nil {
		res, n = control.Result(nil, e)
	} else {
		res, n = execute(ctx, v, in, progress, interactive)
	}
	if !term.IsTerminal(int(out.Fd())) || v.jsonOut || n != 0 {
		_ = json.NewEncoder(out).Encode(res)
	} else if v.help {
		fmt.Fprintln(out, "seenzus-gateway <command> [options]")
		t := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		for _, c := range commandList() {
			fmt.Fprintf(t, "  %s\t%s\n", strings.TrimSpace(c.Group+" "+c.Action), c.Description)
		}
		t.Flush()
	} else {
		table(out, res.Data)
	}
	return n
}
