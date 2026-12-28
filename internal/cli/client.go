package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

type endpoint struct {
	url, token string
	local      bool
}

func resolve(root, requested string, readonly bool) (endpoint, error) {
	t, e := config.LoadTargets(root)
	if e != nil {
		return endpoint{}, e
	}
	if requested == "" {
		requested = t.Active
	}
	if requested == "local" {
		s, e := config.Load(root)
		if e != nil {
			return endpoint{}, e
		}
		host, port, e := net.SplitHostPort(s.Listen)
		if e != nil {
			return endpoint{}, e
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
			host = "127.0.0.1"
		}
		scheme := "http"
		if os.Getenv("SEENZUS_GATEWAY_TLS_CERT") != "" {
			scheme = "https"
		}
		address := scheme + "://" + net.JoinHostPort(host, port)
		if e = config.ValidateURL(address); e != nil {
			return endpoint{}, e
		}
		var a config.Auth
		if e = config.ReadPrivate(root, "daemon.json", &a); e != nil {
			return endpoint{}, e
		}
		token := a.Admin
		if readonly {
			token = a.Read
		}
		return endpoint{address, token, true}, nil
	}
	return remoteEndpoint(root, requested, t)
}

// Resolution checks the same saved URL and credential identity before any HTTP
// request can be constructed, even when this target view predates a mutation.
func remoteEndpoint(root, requested string, t config.Targets) (endpoint, error) {
	item, ok := t.Entries[requested]
	if !ok {
		return endpoint{}, usage("Unknown target.")
	}
	if e := config.ValidateURL(item.URL); e != nil {
		return endpoint{}, usage("Invalid saved target address.")
	}
	token, e := config.TargetToken(root, requested, t)
	if e != nil {
		return endpoint{}, e
	}
	return endpoint{strings.TrimRight(item.URL, "/"), token, false}, nil
}

func (ep endpoint) request(ctx context.Context, cmd control.Command, args map[string]any, ro bool) (control.Envelope, int) {
	result, exit := ep.sendRequest(ctx, cmd, args, ro)
	if cmd.DeviceWrite(args) {
		result.ProtectDeviceWrite(exit)
	}
	return result, exit
}

func (ep endpoint) sendRequest(ctx context.Context, cmd control.Command, args map[string]any, ro bool) (control.Envelope, int) {
	b, e := json.Marshal(args)
	if e != nil {
		return control.Failure(2, "json", "Invalid request data.")
	}
	path := "/v1/"
	if cmd.Group != "" {
		path += url.PathEscape(cmd.Group) + "/"
	}
	path += url.PathEscape(cmd.Action)
	req, e := http.NewRequestWithContext(ctx, "POST", ep.url+path, bytes.NewReader(b))
	if e != nil {
		return control.Failure(2, "target", "Invalid target address.")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ep.token)
	if ro {
		req.Header.Set("X-seenzus-gateway-Read-Only", "1")
	}
	client := &http.Client{Timeout: 11 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := client.Do(req)
	if e != nil {
		return control.Failure(4, "unavailable", "Gateway is unreachable. Check the target address and daemon.")
	}
	defer resp.Body.Close()
	var env control.Envelope
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&env) != nil {
		return control.Failure(4, "invalid_response", "Target did not return a gateway response.")
	}
	if env.OK && env.Error == nil && resp.StatusCode/100 == 2 {
		if cmd.Group == "auth" {
			result, _ := env.Data.(map[string]any)
			if control.Str(result, "status") == "input_required" {
				return env, 3
			}
		}
		return env, 0
	}
	if env.Error == nil {
		return control.Failure(4, "invalid_response", "Target did not return a gateway error.")
	}
	switch resp.Header.Get("X-seenzus-gateway-Exit") {
	case "1":
		return env, 1
	case "2":
		return env, 2
	case "3":
		return env, 3
	case "4":
		return env, 4
	}
	return control.Failure(4, "invalid_response", "Target returned an unknown response.")
}
func ensureDaemon(ctx context.Context, root string, ep endpoint) error {
	cmd, _ := control.Lookup("", "status")
	probe := func() int {
		p, c := context.WithTimeout(ctx, 2*time.Second)
		defer c()
		_, n := ep.request(p, cmd, map[string]any{}, false)
		return n
	}
	n := probe()
	if n == 0 {
		return nil
	}
	if n != 4 {
		return config.NewError(n, "gateway_auth", "Cannot authenticate to the local gateway.")
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	child := exec.Command(exe, "daemon")
	child.Dir = root
	child.Env = append(os.Environ(), "SEENZUS_GATEWAY_HOME="+root)
	detach(child)
	if e = child.Start(); e != nil {
		return config.NewError(4, "daemon_start", "Could not start the local daemon.")
	}
	_ = child.Process.Release()
	timeout, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-timeout.Done():
			return config.NewError(4, "daemon_start", "Local daemon did not become ready.")
		case <-tick.C:
			if probe() == 0 {
				return nil
			}
		}
	}
}
