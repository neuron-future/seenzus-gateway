package seenzus

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestNamedRelayCallback(t *testing.T) {
	const origin, label = "https://relay.example.invalid", "staging-lab"
	for _, version := range []string{"legacy", "legacy-null", "legacy-echo", "v2"} {
		t.Run(version, func(t *testing.T) {
			c := testPairConnector(t)
			old := http.DefaultTransport
			defer func() { http.DefaultTransport = old }()
			starts, exchanges := 0, 0
			var state string
			http.DefaultTransport = customRelayTransport(func(r *http.Request) object {
				var body object
				if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Fatal("invalid relay request")
				}
				switch r.URL.Path {
				case prefixV2 + "session":
					starts++
					state = str(body["state"])
					if body["environment"] != label || state == "" {
						t.Fatal("missing operator label or state")
					}
					reply := object{"sessionId": "fixture", "pairingPageUrl": origin + "/approve"}
					switch version {
					case "legacy-null":
						reply["environment"] = nil
					case "legacy-echo", "v2":
						reply["environment"] = label
					}
					if version == "v2" {
						reply["protocolVersion"] = 2
					}
					return reply
				case prefixV2 + "callback/exchange":
					exchanges++
					if body["state"] != state || body["sessionId"] != "fixture" || body["code"] != "fixture-code" {
						t.Fatal("incorrect exchange")
					}
					return object{"sessionId": "fixture", "mqtt": testPayload(nil)["mqtt"]}
				default:
					t.Fatal("unexpected relay endpoint")
					return nil
				}
			})
			out, err := c.Do(t.Context(), "bind", object{"mode": "relay", "environment": "custom", "custom_environment": label, "api_base": origin + "/api/seenzus", "callback_scope": "local"})
			if err != nil || obj(out)["environment"] != label || starts != 1 {
				t.Fatal("named invitation failed", err)
			}
			link := str(obj(out)["redirect_uri"]) + "?state=" + state + "&code=fixture-code"
			if receive(c, link+"&environment=custom").Code != 400 {
				t.Fatal("unexpected environment accepted")
			}
			if version == "v2" {
				if receive(c, link).Code != 400 {
					t.Fatal("V2 callback accepted without an environment")
				}
			}
			if version == "legacy-echo" || version == "v2" {
				link += "&environment=" + label
			}
			if receive(c, link).Code != 200 || exchanges != 1 {
				t.Fatal("callback did not complete exactly once")
			}
			b, err := c.load()
			if err != nil || b.Environment != label || b.Broker == "" || b.Pending != nil {
				t.Fatal("operator label did not survive binding", err)
			}
		})
	}
}

func TestRelayAPIHostname(t *testing.T) {
	const label = "staging-lab"
	for _, tc := range []struct {
		host    string
		allowed bool
	}{
		{"\uff53eenzus.ai", false},
		{"\uff53eenzus.ai:443", false},
		{"%EF%BD%93eenzus.ai", false},
		{"app\u3002seenzus.cn", false},
		{"bücher.example.invalid", false},
		{"xn--bcher-kva.example.invalid", true},
		{"relay.example.invalid", true},
	} {
		t.Run(tc.host, func(t *testing.T) {
			c := testPairConnector(t)
			origin := "https://" + tc.host
			base := origin + "/api/seenzus"
			args := object{"mode": "relay", "environment": "custom", "custom_environment": label, "api_base": base}
			old := http.DefaultTransport
			defer func() { http.DefaultTransport = old }()
			calls := 0
			http.DefaultTransport = customRelayTransport(func(r *http.Request) object {
				calls++
				var body object
				if !tc.allowed || r.URL.Hostname() != tc.host || json.NewDecoder(r.Body).Decode(&body) != nil || body["environment"] != label {
					t.Error("unexpected session request")
				}
				reply := deviceReply(origin, "wps_fixture")
				reply["environment"] = label
				return reply
			})
			api, apiErr := apiBase(base)
			env, endpoint, presetErr := preset(args)
			out, bindErr := c.Do(t.Context(), "bind", args)
			if tc.allowed {
				if apiErr != nil || api != base || presetErr != nil || env != label || endpoint != base ||
					bindErr != nil || obj(out)["environment"] != label || calls != 1 {
					t.Fatal("valid ASCII relay rejected")
				}
				c.ClosePairing()
				return
			}
			if apiErr == nil || presetErr == nil || bindErr == nil || out != nil || c.pairing != nil {
				t.Fatal("non-ASCII relay admitted")
			}
			p := &directPair{environment: label}
			_, retried, err := p.requestSession(t.Context(), base, object{"protocolVersion": 2})
			if err == nil || retried || calls != 0 {
				t.Fatal("non-ASCII hostname reached the transport or retry path")
			}
		})
	}
}

func TestProductionRelayOrigin(t *testing.T) {
	for base, env := range map[string]string{
		"https://app.seenzus.cn:443/api/seenzus": "cn",
		"https://seenzus.ai:443/api/seenzus":     "global",
		"HTTPS://APP.SEENZUS.CN:443/other":       "cn",
		"HTTPS://SEENZUS.AI:0443/other":          "global",
		"https://app.seenzus.cn:8443":            "custom",
		"http://seenzus.ai:443":                  "custom",
	} {
		t.Run(base, func(t *testing.T) {
			if environmentFor(base) != env {
				t.Fatal("incorrect origin classification")
			}
			if env == "custom" {
				return
			}
			args := object{"environment": "custom", "api_base": base, "custom_environment": "staging-lab"}
			if _, _, err := preset(args); err == nil || matchesEnvironment(base, "staging-lab") {
				t.Fatal("production origin accepted a custom label")
			}
			// Verify the retry guard independently of the CLI and preset checks.
			old := http.DefaultTransport
			defer func() { http.DefaultTransport = old }()
			calls := 0
			http.DefaultTransport = sessionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"ok":false,"error":"pairing_origin_mismatch"}`))}, nil
			})
			p := &directPair{environment: env}
			_, retried, err := p.requestSession(t.Context(), base, object{"protocolVersion": 2})
			if err == nil || retried || calls != 1 {
				t.Fatal("production origin retried")
			}
		})
	}
}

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
				if gateway.trustedGateway(b) != (tc.status == 200) || advertised != (tc.status == 200) || gateway.dispatch(t.Context(), b, read).Status != tc.status {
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
	failure := func(reason string) object { return object{"ok": false, "error": reason} }
	for _, flow := range []string{"device", "callback"} {
		for _, tc := range []struct {
			name, env  string
			status     int
			response   object
			attempts   int
			deviceCode string
		}{
			{"invalid context", label, 400, failure("invalid_pairing_context"), 1, unsupported},
			{"missing redirect", label, 400, failure("missing_redirect_or_state"), 1, unsupported},
			{"other reason", label, 400, failure(mismatch + "_other"), 1, unavailableCode},
			{"missing endpoint", label, 404, failure(mismatch), 1, unsupported},
			{"server error", label, 500, failure(mismatch), 1, unavailableCode},
			{"network error", label, 0, nil, 1, unavailableCode},
			{"cn", "cn", 400, failure(mismatch), 1, unavailableCode},
			{"global", "global", 400, failure(mismatch), 1, unavailableCode},
			{"generic", "custom", 400, failure(mismatch), 1, unavailableCode},
			{"repeat mismatch", label, 400, failure(mismatch), 2, unavailableCode},
			{"unsupported on retry", label, 404, failure(""), 2, unsupported},
			{"legacy wrong echo", label, 200, object{"environment": "custom"}, 1, unsupported},
			{"null initial echo", label, 200, object{"protocolVersion": 2, "environment": nil}, 1, "invalid_binding"},
			{"missing initial echo", label, 200, object{"protocolVersion": 2}, 1, "invalid_binding"},
			{"generic missing echo", "custom", 200, object{"protocolVersion": 2}, 1, "invalid_binding"},
			{"missing version", label, 200, object{"environment": "custom"}, 2, unsupported},
			{"null version", label, 200, object{"protocolVersion": nil, "environment": "custom"}, 2, unsupported},
			{"missing echo", label, 200, object{"protocolVersion": 2}, 2, "invalid_binding"},
			{"null echo", label, 200, object{"protocolVersion": 2, "environment": nil}, 2, "invalid_binding"},
			{"wrong echo", label, 200, object{"protocolVersion": 2, "environment": label}, 2, "invalid_binding"},
			{"unsolicited custom", label, 200, object{"protocolVersion": 2, "environment": "custom"}, 1, "invalid_binding"},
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
					status, reply := tc.status, tc.response
					if calls < tc.attempts {
						status, reply = 400, failure(mismatch)
					}
					if status == 0 {
						return nil, errors.New("offline")
					}
					if status == 200 {
						reply = deviceReply(origin, "wps_fixture")
						delete(reply, "protocolVersion")
						delete(reply, "environment")
						maps.Copy(reply, tc.response)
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
