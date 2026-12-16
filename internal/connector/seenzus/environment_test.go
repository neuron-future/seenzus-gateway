package seenzus

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestRelayEnvironmentFallback(t *testing.T) {
	const label = "staging-lab"
	for _, flow := range []string{"device", "callback", "paste"} {
		t.Run(flow, func(t *testing.T) {
			c := testPairConnector(t)
			f := v2Server(t, c, 1)
			f.result.Store("fallback")
			args := object{"mode": "relay", "environment": "custom", "api_base": f.server.URL + "/api/seenzus", "custom_environment": label}
			if flow != "device" {
				args["callback_scope"] = "local"
			}
			out, err := c.Do(t.Context(), "bind", args)
			if err != nil || obj(out)["environment"] != label || obj(out)["status"] != "waiting" {
				t.Fatal("invitation lost the operator label", err)
			}
			f.mu.Lock()
			labels := slices.Clone(f.sessionLabels)
			f.mu.Unlock()
			if !slices.Equal(labels, []string{label, "custom"}) {
				t.Fatal("unexpected session attempts", labels)
			}
			c.life.Lock()
			p := c.pairing
			c.life.Unlock()
			if p == nil || p.environment != label || p.wireEnvironment != "custom" {
				t.Fatal("session labels not pinned")
			}
			if flow == "device" {
				waitDevice(t, c, "bound")
			} else {
				q := url.Values{"state": {p.cloud.State}, "session_id": {p.cloud.ID}, "code": {"fixture-return-code"}}
				paste := func() (any, error) {
					return c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "paste", "link": p.redirect + "?" + q.Encode()})
				}
				for _, wrong := range []string{"", label, "cn", "global"} {
					if wrong != "" {
						q.Set("environment", wrong)
					}
					if p.matches(q) || receive(c, p.redirect+"?"+q.Encode()).Code != 400 {
						t.Fatal("accepted incorrect callback label", wrong)
					}
					if _, err := paste(); err == nil || f.exchanges.Load() != 0 {
						t.Fatal("accepted incorrect pasted label", wrong)
					}
				}
				q.Set("environment", "custom")
				if !p.matches(q) {
					t.Fatal("negotiated label rejected")
				}
				if flow == "callback" {
					if receive(c, p.redirect+"?"+q.Encode()).Code != 200 {
						t.Fatal("callback rejected")
					}
				} else if out, err = paste(); err != nil || obj(out)["environment"] != label {
					t.Fatal("paste failed", err)
				}
			}
			b, err := c.load()
			if err != nil || b.Environment != label || b.Pending != nil || f.exchanges.Load() != 1 || f.commits.Load() != 1 {
				t.Fatal("binding did not commit with its local label", err)
			}
			if out, err := c.Do(t.Context(), "status", nil); err != nil || obj(out)["environment"] != label || obj(out)["bound"] != true {
				t.Fatal("bound status lost the local label", err)
			}

			// Exercise management with the reloaded binding, independently of MQTT.
			gateway := &Connector{bindingCtx: t.Context()}
			gateway.SetGateway(&fakeGateway{})
			read := command{Method: "GET", Path: gatewayPrefix + "integrations", Body: object{"owner": strings.Repeat("a", 64)}}
			for _, tc := range []struct {
				list, environment string
				status            int
			}{{"", label, 403}, {label, label, 200}, {label, "custom", 403}} {
				t.Setenv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS", tc.list)
				b.Environment = tc.environment
				advertised := obj(gateway.presence(b, "online")["capabilities"])["integration_pairing"] == true
				if trustedGateway(b) != (tc.status == 200) || advertised != (tc.status == 200) || gateway.dispatch(t.Context(), b, read).Status != tc.status {
					t.Fatal("incorrect management policy", tc)
				}
			}
		})
	}
}

type sessionTransport func(*http.Request) (*http.Response, error)

func (fn sessionTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	return fn(r)
}

func TestRelayEnvironmentFailure(t *testing.T) {
	const (
		label           = "staging-lab"
		origin          = "https://relay.example.invalid"
		mismatch        = "pairing_origin_mismatch"
		unavailableCode = "connector_unavailable"
		unsupported     = "device_flow_unsupported"
	)
	for _, flow := range []string{"device", "callback"} {
		for _, tc := range []struct {
			name, env  string
			status     int
			reason     string
			attempts   int
			deviceCode string
		}{
			{"invalid context", label, 400, "invalid_pairing_context", 1, unsupported},
			{"missing redirect", label, 400, "missing_redirect_or_state", 1, unsupported},
			{"other reason", label, 400, mismatch + "_other", 1, unavailableCode},
			{"missing endpoint", label, 404, mismatch, 1, unsupported},
			{"server error", label, 500, mismatch, 1, unavailableCode},
			{"network error", label, 0, "", 1, unavailableCode},
			{"cn", "cn", 400, mismatch, 1, unavailableCode},
			{"global", "global", 400, mismatch, 1, unavailableCode},
			{"generic", "custom", 400, mismatch, 1, unavailableCode},
			{"repeat mismatch", label, 400, mismatch, 2, unavailableCode},
			{"unsupported on retry", label, 404, "", 2, unsupported},
			{"missing initial echo", label, 200, "", 1, "invalid_binding"},
			{"missing echo", label, 200, "", 2, "invalid_binding"},
			{"wrong echo", label, 200, label, 2, "invalid_binding"},
			{"unsolicited custom", label, 200, "custom", 1, "invalid_binding"},
		} {
			t.Run(flow+"/"+tc.name, func(t *testing.T) {
				c := testPairConnector(t)
				args := object{"mode": "relay", "environment": tc.env}
				base := environments[tc.env]
				if base == "" {
					base = origin + "/api/seenzus"
					args["environment"], args["api_base"] = "custom", base
					if tc.env != "custom" {
						args["custom_environment"] = tc.env
					}
				}
				want := tc.deviceCode
				if flow == "callback" {
					args["callback_scope"] = "local"
					want = unavailableCode
				}
				old := http.DefaultTransport
				defer func() { http.DefaultTransport = old }()
				calls := 0
				http.DefaultTransport = sessionTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					var body object
					env := tc.env
					if calls > 1 {
						env = "custom"
					}
					if r.Method != "POST" || r.URL.String() != base+"/integrations/ha/web-pairing/session" ||
						json.NewDecoder(r.Body).Decode(&body) != nil || body["environment"] != env {
						t.Error("unexpected request")
					}
					status, reason := tc.status, tc.reason
					if calls < tc.attempts {
						status, reason = 400, mismatch
					}
					if status == 0 {
						return nil, errors.New("offline")
					}
					reply := object{"ok": false, "error": reason}
					if status == 200 {
						reply = deviceReply(origin, "wps_fixture")
						if reason == "" {
							delete(reply, "environment")
						} else {
							reply["environment"] = reason
						}
					}
					raw, _ := json.Marshal(reply)
					return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(raw))}, nil
				})
				result, err := c.Do(t.Context(), "bind", args)
				var fault *config.Fault
				if !errors.As(err, &fault) || fault.Code != want || result != nil || c.pairing != nil || calls != tc.attempts {
					t.Fatalf("got %d requests and %v, want %d requests and %s without invitation", calls, err, tc.attempts, want)
				}
			})
		}
	}
}
