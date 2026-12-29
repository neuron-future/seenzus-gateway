package engine

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var ErrUnknownCommand = errors.New("engine WebSocket command unavailable")

type frame struct {
	ID      int    `json:"id"`
	Type    string `json:"type"`
	Success bool   `json:"success"`
	Result  any    `json:"result"`
	Event   any    `json:"event"`
	Error   struct {
		Code string `json:"code"`
	} `json:"error"`
}

func (c *Client) dial(ctx context.Context, token string) (*websocket.Conn, func(), error) {
	dialer := websocket.Dialer{HandshakeTimeout: 8 * time.Second}
	if config.ExternalEngine(c.Root) {
		dialer.NetDialContext = config.SocketDial
	}
	ws, res, err := dialer.DialContext(ctx, "ws"+strings.TrimPrefix(c.base, "http")+"/api/websocket", nil)
	if err != nil {
		if res != nil {
			res.Body.Close()
		}
		return nil, nil, errors.New("engine WebSocket unavailable")
	}
	ws.SetReadLimit(64 << 20)
	stop := context.AfterFunc(ctx, func() { ws.Close() })
	closeSocket := func() { stop(); ws.Close() }
	deadline := time.Now().Add(15 * time.Second)
	ws.SetReadDeadline(deadline)
	ws.SetWriteDeadline(deadline)
	var f frame
	if ws.ReadJSON(&f) != nil || f.Type != "auth_required" || ws.WriteJSON(map[string]any{"type": "auth", "access_token": token}) != nil || ws.ReadJSON(&f) != nil || f.Type != "auth_ok" {
		closeSocket()
		return nil, nil, errors.New("engine WebSocket authentication failed")
	}
	return ws, closeSocket, nil
}
func (c *Client) WS(ctx context.Context, typ string, fields map[string]any) (any, error) {
	token, err := c.credentials()
	if err != nil {
		return nil, err
	}
	return c.wsToken(ctx, token, typ, fields)
}
func (c *Client) wsToken(ctx context.Context, token, typ string, fields map[string]any) (any, error) {
	ws, closeSocket, err := c.dial(ctx, token)
	if err != nil {
		return nil, err
	}
	defer closeSocket()
	msg := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		msg[k] = v
	}
	msg["type"] = typ
	msg["id"] = 1
	ws.SetReadDeadline(time.Now().Add(time.Minute))
	if err = ws.WriteJSON(msg); err != nil {
		return nil, errors.New("engine WebSocket request failed")
	}
	var f frame
	if ws.ReadJSON(&f) != nil || f.Type != "result" || f.ID != 1 {
		return nil, errors.New("engine WebSocket command failed")
	}
	if !f.Success {
		if f.Error.Code == "unknown_command" {
			return nil, ErrUnknownCommand
		}
		return nil, errors.New("engine WebSocket command failed")
	}
	return f.Result, nil
}

// Watch recreates all subscriptions after every disconnect. The connected callback
// is a resnapshot barrier; no callback uses previously authenticated connections.
func (c *Client) Watch(ctx context.Context, event func(string, map[string]any)) {
	delay := 250 * time.Millisecond
	for ctx.Err() == nil {
		connected := false
		t, err := c.credentials()
		if err == nil {
			c.watchOnce(ctx, t, func(kind string, data map[string]any) {
				if kind == "connected" {
					connected = true
					delay = 250 * time.Millisecond
				}
				event(kind, data)
			})
		}
		if connected {
			event("disconnected", nil)
		}
		if wait(ctx, delay) != nil {
			return
		}
		delay = min(8*time.Second, delay*2)
	}
}

func (c *Client) watchOnce(ctx context.Context, token string, event func(string, map[string]any)) {
	ws, closeSocket, err := c.dial(ctx, token)
	if err != nil {
		return
	}
	defer closeSocket()
	// Config entry transitions and reauth requests use dedicated WS subscriptions.
	topics := []string{"state_changed", "device_registry_updated", "entity_registry_updated", "config_entries/subscribe", "config_entries/flow/subscribe"}
	for i, t := range topics {
		msg := map[string]any{"id": i + 1, "type": "subscribe_events", "event_type": t}
		if strings.HasPrefix(t, "config_entries/") {
			msg = map[string]any{"id": i + 1, "type": t}
		}
		if ws.WriteJSON(msg) != nil {
			return
		}
		for {
			var f frame
			if ws.ReadJSON(&f) != nil {
				return
			}
			if f.Type == "event" {
				continue
			} // The following complete snapshot includes earlier updates.
			if f.ID != i+1 || f.Type != "result" || !f.Success {
				return
			}
			break
		}
	}
	refresh := func() error { return ws.SetReadDeadline(time.Now().Add(90 * time.Second)) }
	ws.SetPongHandler(func(string) error { return refresh() })
	if refresh() != nil {
		return
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
					ws.Close()
					return
				}
			}
		}
	}()
	event("connected", nil)
	for {
		var f frame
		if ws.ReadJSON(&f) != nil {
			return
		}
		if refresh() != nil {
			return
		}
		if f.Type != "event" || f.ID < 1 || f.ID > len(topics) {
			continue
		}
		switch topics[f.ID-1] {
		case "config_entries/subscribe", "config_entries/flow/subscribe":
			event("config_entry_updated", map[string]any{"changes": f.Event})
		default:
			envelope, _ := f.Event.(map[string]any)
			data, _ := envelope["data"].(map[string]any)
			event(topics[f.ID-1], data)
		}
	}
}
