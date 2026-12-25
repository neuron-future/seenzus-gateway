package service

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestBrokerScopeOffline(t *testing.T) {
	option := engine.BrokerEndpoint{Interface: "home", Address: "192.168.40.5", Port: 1883}
	opts := []engine.BrokerEndpoint{option}
	var none engine.BrokerEndpoint
	password, err := config.Random()
	if err != nil {
		t.Fatal("fixture")
	}
	in := map[string]any{"action": "apply", "address": option.Address, "interface": option.Interface, "confirm": "192.168.40.5:1883", "password": password}
	revoke := map[string]any{"action": "revoke", "confirm": "loopback"}
	for _, key := range []string{"address", "interface", "confirm", "password", "action", "extra"} {
		t.Run(key, func(t *testing.T) {
			bad := maps.Clone(in)
			bad[key] = ""
			// Empty backend panics on any attempted side effect.
			if (brokerBackend{}).change(t.Context(), none, opts, 1883, bad) == nil {
				t.Fatal("unsafe change")
			}
		})
	}
	for _, mode := range []string{"apply-and-revoke", "port-conflict", "stop-failed"} {
		t.Run(mode, func(t *testing.T) {
			var saved engine.BrokerEndpoint
			var events []string
			var record string
			b := brokerBackend{
				save: func(e engine.BrokerEndpoint) error { saved = e; return nil },
				account: func(_ context.Context, p string) error {
					events = append(events, "account")
					var e error
					record, e = passwordRecord(brokerAuth{"fixture", p})
					return e
				},
				stop: func(context.Context) error {
					events = append(events, "stop")
					if mode == "stop-failed" {
						return errors.New("failed")
					}
					return nil
				},
				start: func(_ context.Context, host string) error {
					if host == option.Address && !saved.Pending {
						t.Error("choice committed before mapping verified")
					}
					events = append(events, host)
					if mode == "port-conflict" && host == option.Address {
						return errors.New("in use")
					}
					return nil
				},
			}
			matches := func(input string) bool {
				fields := strings.Split(record, "$")
				if len(fields) != 5 || fields[1] != "7" || fields[2] != "20000" || strings.Contains(record, password) {
					t.Fatal("invalid verifier shape")
				}
				salt, e := base64.StdEncoding.DecodeString(fields[3])
				if e != nil {
					t.Fatal("salt")
				}
				expected, e := base64.StdEncoding.DecodeString(strings.TrimSpace(fields[4]))
				if e != nil {
					t.Fatal("verifier")
				}
				key, e := pbkdf2.Key(sha512.New, input, salt, 20000, 64)
				return e == nil && subtle.ConstantTimeCompare(key, expected) == 1
			}
			err := b.change(t.Context(), none, opts, 1883, in)
			if mode == "port-conflict" {
				var fault *config.Fault
				if !errors.As(err, &fault) || fault.Code != "broker_reverted" || saved != none || matches(password) {
					t.Fatal("rollback")
				}
			} else {
				if err != nil || saved != option || !matches(password) || matches(password+"x") {
					t.Fatal("apply or verifier")
				}
				if (brokerBackend{}).change(t.Context(), saved, opts, 1883, in) == nil {
					t.Fatal("silently replaced")
				}
				err = b.change(t.Context(), saved, nil, 1883, revoke)
				if mode == "stop-failed" {
					if err == nil || !saved.Pending {
						t.Fatal("false withdrawal")
					}
					return
				}
				if err != nil || saved != none || matches(password) {
					t.Fatal("revoke")
				}
			}
			if !slices.Equal(events, []string{"account", option.Address, "stop", "account", "127.0.0.1"}) {
				t.Fatal("wrong transition")
			}
		})
	}
}
