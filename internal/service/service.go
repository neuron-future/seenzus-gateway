// Package service coordinates companion containers and the configuration
// entries that connect them to the engine.
package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

var names = []string{"mosquitto", "zigbee2mqtt", "matter-server"}
var domains = map[string]string{"mosquitto": "mqtt", "matter-server": "matter"}

// ForIntegration lists local companion services that connect this domain to the engine.
func ForIntegration(domain string) []string {
	var services []string
	for _, name := range names {
		if domains[name] == domain && domain != "" {
			services = append(services, name)
		}
	}
	return services
}

const matterURL = "ws://host.docker.internal:5580/ws"

func Run(ctx context.Context, c *engine.Client, action string, args map[string]any) (result any, err error) {
	if config.ExternalEngine(c.Root) {
		if action == "list" {
			return []map[string]any{}, nil
		}
		return nil, config.NewError(2, "external_lifecycle", "Manage companion profiles through Docker Compose.")
	}
	if action == "list" {
		// Config writes are atomic. Never hold ServiceMu across a Docker query.
		states, err := c.Services()
		if err != nil {
			return nil, err
		}
		var running map[string]bool
		var stale bool
		if c.Companions != nil {
			running, stale = c.Companions.Snapshot()
		} else {
			running, err = c.RunningCompanions(ctx)
			if err != nil {
				return nil, err
			}
		}
		var out []map[string]any
		for _, s := range names {
			active, known := running[s]
			row := map[string]any{"name": s, "running": active, "enabled": states[s].Enabled, "entry_id": states[s].EntryID, "disable_pending": states[s].DisablePending}
			if !known || stale {
				row["running_unknown"] = true
			}
			out = append(out, row)
		}
		return out, nil
	}
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	states, err := c.Services()
	if err != nil {
		return nil, err
	}
	var s string
	for _, key := range []string{"name", "id", "service"} {
		if val, _ := args[key].(string); val != "" {
			s = val
			break
		}
	}
	if s != "mosquitto" && s != "zigbee2mqtt" && s != "matter-server" {
		return nil, config.NewError(2, "unknown_service", "Choose mosquitto, zigbee2mqtt or matter-server")
	}
	if action == "logs" {
		limit := 100
		if n, ok := args["limit"]; ok {
			v, e := strconv.Atoi(fmt.Sprint(n))
			if e != nil || v < 1 || v > 500 {
				return nil, config.NewError(2, "invalid_limit", "Log limit must be between 1 and 500")
			}
			limit = v
		}
		raw, e := c.Compose(ctx, []string{s}, "logs", "--no-color", "--no-log-prefix", "--timestamps", "--tail", strconv.Itoa(limit), s)
		if e != nil {
			return nil, e
		}
		return logSummary(raw), nil
	}
	if action != "enable" && action != "disable" {
		return nil, config.NewError(2, "invalid_service_action", "Unknown service action")
	}
	if args["dry_run"] == true {
		return map[string]any{"name": s, "action": action, "dry_run": true}, nil
	}
	defer func() {
		if err != nil {
			c.Companions.Changed(nil)
		}
	}()
	if err = recoverBroker(ctx, c, inspectBroker); err != nil {
		return nil, err
	}
	if err = recoverLocked(ctx, c, states); err != nil {
		return nil, err
	}
	if domains[s] != "" && (states[s].EntryID == "" || action == "disable") {
		var verifyPending func() (map[string]any, error)
		if action == "disable" {
			verifyPending = func() (map[string]any, error) {
				if s == "matter-server" {
					return map[string]any{"url": matterURL}, nil
				}
				var auth brokerAuth
				if e := config.ReadPrivate(c.Root, "mqtt.json", &auth); e != nil || !userName.MatchString(auth.Username) || auth.Password == "" {
					return nil, config.NewError(3, "service_ownership_unconfirmed", "Existing broker credentials are required to identify the pending entry")
				}
				return map[string]any{"username": auth.Username, "password": auth.Password}, nil
			}
		}
		id, e := flow.RequestEntry(ctx, c, domains[s], "service-"+s, verifyPending)
		if e != nil {
			return nil, e
		}
		if id != "" {
			st := states[s]
			if st.EntryID != "" && st.EntryID != id {
				old, e := flow.Find(ctx, c, st.EntryID)
				if e != nil {
					return nil, e
				}
				if old != nil {
					return nil, config.NewError(3, "ambiguous_service", "The service records identify two different live entries; review the integration list")
				}
			}
			st.EntryID = id
			states[s] = st
		}
	}
	if action == "disable" && s == "mosquitto" && states["zigbee2mqtt"].Enabled {
		return nil, config.NewError(2, "service_in_use", "Disable zigbee2mqtt before disabling its broker")
	}
	if action == "enable" {
		if s == "zigbee2mqtt" {
			err = enableZigbee(ctx, c, states)
		} else {
			err = enable(ctx, c, s, states)
		}
	} else {
		err = disable(ctx, c, s, states)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"name": s, "enabled": states[s].Enabled, "entry_id": states[s].EntryID}, nil
}

func enableZigbee(ctx context.Context, c *engine.Client, states engine.ServiceStates) (err error) {
	previous := states["mosquitto"]
	wasRunning, e := c.ServiceRunning(ctx, "mosquitto")
	if e != nil {
		return e
	}
	if e = enable(ctx, c, "mosquitto", states); e != nil {
		return e
	}
	defer func() {
		if err != nil && !previous.Enabled && !wasRunning {
			rollback, done := context.WithTimeout(context.Background(), 30*time.Second)
			defer done()
			if e := disable(rollback, c, "mosquitto", states); e != nil {
				err = config.NewError(4, "service_rollback", "Zigbee activation and broker rollback did not finish; verify both companion states")
			}
		}
	}()
	if err = prepareZigbee(c); err != nil {
		return err
	}
	return enable(ctx, c, "zigbee2mqtt", states)
}

func enable(ctx context.Context, c *engine.Client, s string, states engine.ServiceStates) (err error) {
	var auth brokerAuth
	if s == "mosquitto" {
		auth, err = prepareBroker(ctx, c)
		if err != nil {
			return err
		}
	}
	previous := states[s]
	running, err := c.ServiceRunning(ctx, s)
	if err != nil {
		return err
	}
	enabledEntry := ""
	// Roll back only resources this operation activated. A gateway that was
	// already running retains its container and entry when verification fails.
	defer func() {
		if err == nil {
			return
		}
		rollback, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		var undo error
		if enabledEntry != "" {
			undo = setEntry(rollback, c, enabledEntry, "user")
		}
		if !running {
			_, e := c.Compose(rollback, []string{s}, "rm", "--stop", "--force", s)
			undo = errors.Join(undo, e)
		}
		if undo != nil {
			err = config.NewError(4, "service_rollback", "Companion activation and rollback did not finish; retry the service operation")
		}
	}()
	if _, err = c.Compose(ctx, []string{s}, "up", "--detach", s); err != nil {
		return err
	}
	if s == "mosquitto" {
		if err = WaitBroker(ctx, c); err != nil {
			return err
		}
	}
	id := previous.EntryID
	if id != "" {
		existing, e := flow.Find(ctx, c, id)
		if e != nil {
			return e
		}
		if existing == nil {
			id = ""
		} else if existing["disabled_by"] != nil {
			if e = setEntry(ctx, c, id, nil); e != nil {
				return e
			}
			enabledEntry = id
		}
	}
	if s != "zigbee2mqtt" {
		var domain, step string
		var data map[string]any
		if s == "mosquitto" {
			domain = "mqtt"
			step = "broker"
			data = map[string]any{"broker": "mosquitto", "port": 1883, "username": auth.Username, "password": auth.Password, "protocol": "5", "other_settings": map[string]any{"set_client_cert": false, "set_ca_cert": "off", "transport": "tcp"}}
		} else {
			domain = "matter"
			step = "manual"
			data = map[string]any{"url": matterURL}
		}
		if id == "" {
			// The request ID ties a retry after a crash to the same upstream flow.
			var value any
			value, err = flow.ManagedConnect(ctx, c, s, domain, step, data)
			m, _ := value.(map[string]any)
			id, _ = m["entry_id"].(string)
			if !previous.Enabled {
				enabledEntry = id
			}
			if err != nil {
				return err
			}
			if id == "" {
				return errors.New("service configuration entry ID missing")
			}
		} else if _, err = flow.WaitLoaded(ctx, c, id); err != nil {
			return err
		}
	}
	after := engine.ServiceState{Enabled: true, EntryID: id}
	if ok, e := c.ServiceRunning(ctx, s); e != nil {
		return e
	} else if !ok {
		return config.NewError(4, "service_stopped", "Companion service exited during activation")
	}
	states[s] = after
	if err = c.SaveServices(states); err == nil {
		c.Companions.Changed(map[string]bool{s: true})
	}
	return err
}

func setEntry(ctx context.Context, c *engine.Client, id string, disabled any) error {
	v, err := c.WS(ctx, "config_entries/disable", map[string]any{"entry_id": id, "disabled_by": disabled})
	if err != nil {
		return err
	}
	if obj, ok := v.(map[string]any); ok && obj["require_restart"] == true {
		return config.NewError(4, "restart_required", "Engine restart required to apply this service change")
	}
	return nil
}
func waitPort(ctx context.Context, host string, port int) error {
	ctx, done := context.WithTimeout(ctx, 25*time.Second)
	defer done()
	d := net.Dialer{Timeout: time.Second}
	for {
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			conn.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return config.NewError(4, "broker_timeout", "Local broker did not accept connections")
		case <-time.After(200 * time.Millisecond):
		}
	}
}
func WaitBroker(ctx context.Context, c *engine.Client) error {
	return waitPort(ctx, c.BrokerHost(), c.BrokerPort)
}

// Companion logs may contain credentials, serial numbers or full payloads.
// Return timestamps and lifecycle events without forwarding arbitrary text.
func logSummary(raw string) []map[string]string {
	out := []map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		stamp, msg, _ := strings.Cut(line, " ")
		entry := map[string]string{"event": "service_message"}
		if _, e := time.Parse(time.RFC3339Nano, stamp); e == nil {
			entry["time"] = stamp
		}
		msg = strings.ToLower(msg)
		switch {
		case strings.Contains(msg, "error"):
			entry["event"] = "error"
		case strings.Contains(msg, "warning"):
			entry["event"] = "warning"
		case strings.Contains(msg, "disconnected"):
			entry["event"] = "client_disconnected"
		case strings.Contains(msg, "connected"):
			entry["event"] = "client_connected"
		case strings.Contains(msg, "listen"):
			entry["event"] = "listening"
		case strings.Contains(msg, "starting"):
			entry["event"] = "starting"
		case strings.Contains(msg, "terminating"):
			entry["event"] = "stopping"
		}
		out = append(out, entry)
	}
	return out
}
