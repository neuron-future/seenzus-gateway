package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/mcp"
)

func mcpInvocation(argv []string) bool {
	for i := 0; i < len(argv); i++ {
		s := argv[i]
		if !strings.HasPrefix(s, "-") {
			return s == "mcp"
		}
		if strings.HasPrefix(s, "--") {
			flag, _, with := strings.Cut(strings.TrimPrefix(s, "--"), "=")
			if acceptsFlag(flag) && !with {
				i++
			}
		}
	}
	return false
}
func mcpAddress(root, target string) (string, error) {
	if raw := os.Getenv("SEENZUS_GATEWAY_MCP_URL"); raw != "" {
		if target != "" {
			return "", usage("Choose a configured target or SEENZUS_GATEWAY_MCP_URL.")
		}
		base, ok := strings.CutSuffix(raw, "/mcp")
		if !ok || strings.HasSuffix(base, "/") || config.ValidateURL(base) != nil {
			return "", usage("SEENZUS_GATEWAY_MCP_URL requires a gateway HTTPS URL or loopback HTTP ending in /mcp.")
		}
		return raw, nil
	}
	targets, e := config.LoadTargets(root)
	if e != nil {
		return "", e
	}
	if target == "" {
		target = targets.Active
	}
	var base string
	if target == "local" {
		settings, e := config.Load(root)
		if errors.Is(e, os.ErrNotExist) {
			settings, e = config.Defaults()
		}
		if e != nil {
			return "", e
		}
		host, port, e := net.SplitHostPort(settings.Listen)
		if e != nil {
			return "", e
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
			host = "127.0.0.1"
		}
		scheme := "http"
		if os.Getenv("SEENZUS_GATEWAY_TLS_CERT") != "" {
			scheme = "https"
		}
		base = scheme + "://" + net.JoinHostPort(host, port)
	} else {
		t, ok := targets.Entries[target]
		if !ok {
			return "", usage("Unknown target.")
		}
		base = t.URL
	}
	if config.ValidateURL(base) != nil {
		return "", usage("Invalid configured gateway address.")
	}
	return strings.TrimRight(base, "/") + "/mcp", nil
}
func mcpCommand(ctx context.Context, v invocation, in io.Reader, out, progress io.Writer) error {
	root, e := config.Home()
	if e != nil {
		return e
	}
	if v.cmd.Action == "config" {
		return printMCPConfig(root, v, out, progress)
	}
	var addr, token string
	local := false
	if os.Getenv("SEENZUS_GATEWAY_MCP_URL") != "" || os.Getenv("SEENZUS_GATEWAY_AGENT_TOKEN") != "" {
		if os.Getenv("SEENZUS_GATEWAY_MCP_URL") == "" || os.Getenv("SEENZUS_GATEWAY_AGENT_TOKEN") == "" {
			return usage("Set both SEENZUS_GATEWAY_MCP_URL and SEENZUS_GATEWAY_AGENT_TOKEN for an environment-bound agent credential.")
		}
		addr, e = mcpAddress(root, v.target)
		if e != nil {
			return e
		}
		token = os.Getenv("SEENZUS_GATEWAY_AGENT_TOKEN")
	} else {
		ep, e := resolve(root, v.target, v.readOnly)
		if e != nil {
			return e
		}
		addr, token, local = ep.url+"/mcp", ep.token, ep.local
	}
	return mcp.ServeStdio(ctx, in, out, addr, token, mcp.Access{ReadOnly: v.readOnly || !local, AllowDestructive: v.allowDestructive, RemoteTarget: !local})
}
func printMCPConfig(root string, v invocation, out, progress io.Writer) error {
	client := control.Str(v.args, "client")
	if client == "" {
		client = "generic"
	}
	switch client {
	case "codex", "claude", "cursor", "generic":
	default:
		return usage("Choose codex, claude, cursor or generic.")
	}
	transport := control.Str(v.args, "transport")
	if transport == "" {
		transport = "stdio"
	}
	args := []string{"mcp", "serve"}
	if v.target != "" {
		args = append(args, "--target", v.target)
	}
	if v.readOnly {
		args = append(args, "--read-only")
	}
	fields := map[string]any{}
	switch transport {
	case "stdio":
		fields["command"] = "seenzus-gateway"
		fields["args"] = args
	case "http":
		addr, e := mcpAddress(root, v.target)
		if e != nil {
			return e
		}
		fields["url"] = addr
		fmt.Fprintln(progress, "Issue an agent token in the seenzus-gateway dashboard and set SEENZUS_GATEWAY_AGENT_TOKEN in the client environment.")
	default:
		return usage("Choose stdio or http.")
	}
	if client == "codex" {
		if transport == "http" {
			_, e := fmt.Fprintf(out, "[mcp_servers.seenzus-gateway]\nurl = %s\nbearer_token_env_var = \"SEENZUS_GATEWAY_AGENT_TOKEN\"\n", strconv.Quote(fields["url"].(string)))
			if e != nil {
				return e
			}
			if v.readOnly {
				_, e = fmt.Fprintln(out, "http_headers = { \"X-seenzus-gateway-Read-Only\" = \"1\" }")
			}
			return e
		}
		raw, _ := json.Marshal(args)
		_, e := fmt.Fprintf(out, "[mcp_servers.seenzus-gateway]\ncommand = \"seenzus-gateway\"\nargs = %s\n", raw)
		return e
	}
	if transport == "http" {
		variable := "${SEENZUS_GATEWAY_AGENT_TOKEN}"
		if client == "cursor" {
			variable = "${env:SEENZUS_GATEWAY_AGENT_TOKEN}"
		}
		headers := map[string]string{"Authorization": "Bearer " + variable}
		if v.readOnly {
			headers["X-seenzus-gateway-Read-Only"] = "1"
		}
		fields["headers"] = headers
		if client != "cursor" {
			fields["type"] = "http"
		}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{"mcpServers": map[string]any{"seenzus-gateway": fields}})
}
