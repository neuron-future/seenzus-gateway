package engine

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type authState struct {
	Username string          `json:"username,omitempty"`
	Password string          `json:"password,omitempty"`
	Token    string          `json:"token,omitempty"`
	Cleanup  map[string]bool `json:"onboarding_cleanup,omitempty"`
}

func randomSecret() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (c *Client) Onboard(ctx context.Context) error {
	c.onboardMu.Lock()
	defer c.onboardMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	language, err := config.EngineLanguage(c.Root)
	if err != nil {
		return err
	}
	var s authState
	if err := config.ReadPrivate(c.Root, "engine.json", &s); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if config.MachineGateway(c.Root) {
		if err := c.importOwner(&s); err != nil {
			return err
		}
	}
	var steps []any
	authenticated := false
	for {
		if s.Token != "" {
			_, err := c.request(ctx, "GET", "/api/", nil, s.Token)
			if err == nil {
				authenticated = true
				break
			}
			if StatusIs(err, http.StatusUnauthorized) {
				c.setToken("")
			}
		}
		result, err := c.request(ctx, "GET", "/api/onboarding", nil, "")
		if err == nil {
			var ok bool
			steps, ok = result.([]any)
			if ok {
				break
			}
		}
		if StatusIs(err, http.StatusUnauthorized) || StatusIs(err, http.StatusNotFound) {
			// Onboarding routes are removed after completion. A functioning API
			// differentiates an owned engine from an HTTP server still starting.
			_, stateErr := os.Stat(filepath.Join(c.Root, "engine", ".storage", "onboarding"))
			if _, e := c.request(ctx, "GET", "/api/", nil, ""); StatusIs(e, http.StatusUnauthorized) && (s.Password != "" || stateErr == nil) {
				break
			}
		}
		if wait(ctx, 300*time.Millisecond) != nil {
			return config.NewError(4, "engine_timeout", "Timed out waiting for the local engine")
		}
	}
	if !authenticated {
		if err := c.initialize(ctx, &s, steps, language); err != nil {
			return err
		}
	}
	c.setToken(s.Token)
	for {
		obj, err := c.REST(ctx, "GET", "/api/config", nil)
		m, _ := obj.(map[string]any)
		if err == nil && m["state"] == "RUNNING" {
			if m["recovery_mode"] == true || m["safe_mode"] == true {
				return config.NewError(4, "engine_recovery", "The engine is in recovery or safe mode")
			}
			if m["language"] != language {
				if _, err := c.WS(ctx, "config/core/update", map[string]any{"language": language}); err != nil {
					return config.NewError(4, "engine_language", "Could not apply the gateway language to the engine.")
				}
			}
			break
		}
		if wait(ctx, 300*time.Millisecond) != nil {
			return config.NewError(4, "engine_timeout", "Timed out waiting for engine startup")
		}
	}
	return c.cleanupOnboarding(ctx, &s)
}

func (c *Client) initialize(ctx context.Context, s *authState, steps []any, language string) error {
	userPending := false
	for _, step := range steps {
		m, _ := step.(map[string]any)
		if m["step"] == "user" && m["done"] == false {
			userPending = true
		}
	}
	clientID := c.base + "/"
	var code string
	if userPending {
		if config.MachineGateway(c.Root) {
			return config.NewError(4, "owner_missing", "The isolated engine owner is missing.")
		}
		if s.Password == "" {
			s.Username = "seenzus-gateway"
			s.Password = randomSecret()
			s.Cleanup = map[string]bool{}
			// Save the account before creating it. If the response is lost, login
			// can resume even after the user step is marked complete.
			if err := config.WritePrivate(c.Root, "engine.json", s); err != nil {
				return err
			}
		}
		resp, err := c.request(ctx, "POST", "/api/onboarding/users", map[string]any{"name": "seenzus-gateway", "username": s.Username, "password": s.Password, "language": language, "client_id": clientID}, "")
		if err != nil {
			return err
		}
		code = stringField(resp, "auth_code")
	} else {
		if s.Password == "" {
			return config.NewError(3, "engine_owned", "Existing engine requires a locally provisioned engine credential")
		}
		resp, err := c.request(ctx, "POST", "/auth/login_flow", map[string]any{"client_id": clientID, "redirect_uri": clientID, "handler": []any{"homeassistant", nil}}, "")
		if err != nil {
			return err
		}
		id := stringField(resp, "flow_id")
		if id == "" {
			return errors.New("engine login initialization failed")
		}
		resp, err = c.request(ctx, "POST", "/auth/login_flow/"+url.PathEscape(id), map[string]any{"client_id": clientID, "username": s.Username, "password": s.Password}, "")
		if err != nil {
			return err
		}
		code = stringField(resp, "result")
	}
	if code == "" {
		return config.NewError(3, "engine_auth", "Local engine authorization is required")
	}
	result, err := c.request(ctx, "POST", "/auth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}}, "")
	if err != nil {
		return err
	}
	access := stringField(result, "access_token")
	if access == "" {
		return errors.New("engine authorization did not return a token")
	}
	for _, item := range steps {
		step, _ := item.(map[string]any)
		key, _ := step["step"].(string)
		if step["done"] == true || key == "user" {
			continue
		}
		var body = map[string]any{}
		switch key {
		case "core_config", "analytics":
		case "integration":
			body = map[string]any{"client_id": clientID, "redirect_uri": clientID}
		default:
			return errors.New("unsupported onboarding step")
		}
		if _, err = c.request(ctx, "POST", "/api/onboarding/"+key, body, access); err != nil {
			return err
		}
	}
	value, err := c.wsToken(ctx, access, "auth/long_lived_access_token", map[string]any{"client_name": "seenzus-gateway " + randomSecret()[:8], "lifespan": 3650})
	if err != nil {
		return err
	}
	s.Token, _ = value.(string)
	if s.Token == "" {
		return errors.New("engine long-lived authorization failed")
	}
	return config.WritePrivate(c.Root, "engine.json", s)
}

func (c *Client) cleanupOnboarding(ctx context.Context, s *authState) error {
	targets := map[string]bool{"shopping_list": true, "google_translate": true, "radio_browser": true}
	if s.Cleanup == nil {
		s.Cleanup = map[string]bool{}
	}
	for {
		rows, err := c.REST(ctx, "GET", "/api/config/config_entries/entry", nil)
		if err != nil {
			return err
		}
		entries, ok := rows.([]any)
		if !ok {
			return errors.New("unexpected config entry list")
		}
		removed := false
		for _, entry := range entries {
			m, _ := entry.(map[string]any)
			domain, _ := m["domain"].(string)
			id, _ := m["entry_id"].(string)
			if !targets[domain] || m["source"] != "onboarding" || id == "" {
				continue
			}
			// Remember which asynchronous entries have appeared before deleting them.
			// A retry still deletes a present entry if the earlier delete was interrupted.
			s.Cleanup[domain] = true
			if err = config.WritePrivate(c.Root, "engine.json", s); err != nil {
				return err
			}
			if _, err = c.REST(ctx, "DELETE", "/api/config/config_entries/entry/"+url.PathEscape(id), nil); err != nil && !StatusIs(err, 404) {
				return err
			}
			removed = true
		}
		if !removed && ((s.Cleanup["shopping_list"] && s.Cleanup["google_translate"] && s.Cleanup["radio_browser"]) || s.Password == "") {
			return nil
		}
		if wait(ctx, 400*time.Millisecond) != nil {
			return config.NewError(4, "onboarding_timeout", "Timed out waiting for onboarding entries")
		}
	}
}
