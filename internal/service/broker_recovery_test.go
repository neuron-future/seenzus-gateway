package service

import (
	"context"
	"errors"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestBrokerRecoveryAfterInterruptedWithdrawal(t *testing.T) {
	root := t.TempDir()
	client := engine.New(root, "", 8123, 1883)
	if err := config.WritePrivate(root, "seenzus-binding.json", map[string]string{"source": "fixture"}); err != nil {
		t.Fatal(err)
	}
	approved := engine.BrokerEndpoint{Interface: "fixture", Address: "192.168.40.5", Port: 1883}
	if err := client.SaveBrokerSelection(approved); err != nil {
		t.Fatal(err)
	}
	if err := client.SaveServices(engine.ServiceStates{"mosquitto": {Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	oldListener := true
	b := brokerBackend{
		save:    client.SaveBrokerSelection,
		stop:    func(context.Context) error { return errors.New("synthetic stop failure") },
		account: func(context.Context, string) error { t.Fatal("unexpected account update"); return nil },
		start:   func(context.Context, string) error { oldListener = false; return nil },
	}
	err := b.change(t.Context(), approved, nil, 1883, map[string]any{"action": "revoke", "confirm": "loopback"})
	var fault *config.Fault
	if !errors.As(err, &fault) || fault.Code != "broker_recovery" {
		t.Fatal("expected unverified withdrawal")
	}
	restarted := engine.New(root, "", 8123, 1883)
	rotations := 0
	b.save = restarted.SaveBrokerSelection
	b.stop = func(context.Context) error { oldListener = false; return nil }
	b.account = func(context.Context, string) error { rotations++; return nil }
	b.start = func(_ context.Context, host string) error {
		if host != "127.0.0.1" || oldListener {
			t.Fatal("unsafe restart")
		}
		return nil
	}
	inspect := func(_ context.Context, _ *engine.Client, e engine.BrokerEndpoint) (brokerBackend, bool, error) {
		return b, true, nil
	}
	if err = recoverServices(t.Context(), restarted, inspect); err != nil {
		t.Fatal(err)
	}
	if err = Recover(t.Context(), restarted); err != nil {
		t.Fatal(err)
	}
	persisted, err := restarted.BrokerSelection()
	if err != nil || persisted != (engine.BrokerEndpoint{}) || oldListener || rotations != 1 {
		t.Fatal("withdrawal incomplete")
	}
	defer func() {
		var binding map[string]string
		if err := config.ReadPrivate(root, "seenzus-binding.json", &binding); err != nil || binding["source"] != "fixture" || len(binding) != 1 {
			t.Error("cloud binding changed")
		}
	}()
	t.Run("unreadable service plan", func(t *testing.T) {
		if err := restarted.SaveBrokerSelection(engine.BrokerEndpoint{Pending: true}); err != nil {
			t.Fatal(err)
		}
		if err := config.WritePrivate(root, "services.json", "invalid fixture"); err != nil {
			t.Fatal(err)
		}
		if err := recoverServices(t.Context(), restarted, inspect); err == nil {
			t.Fatal("ignored invalid plan")
		}
		if scope, err := restarted.BrokerSelection(); err != nil || scope != (engine.BrokerEndpoint{}) || rotations != 2 {
			t.Fatal("withdrawal delayed by invalid plan")
		}
		if err := restarted.SaveServices(engine.ServiceStates{}); err != nil {
			t.Fatal(err)
		}
	})
	for _, mode := range []string{"valid", "inspection", "drift", "staged", "rotate", "restart"} {
		t.Run(mode, func(t *testing.T) {
			scope := approved
			scope.Pending = mode == "staged"
			if e := restarted.SaveBrokerSelection(scope); e != nil {
				t.Fatal(e)
			}
			stopped := false
			action := b
			action.stop = func(context.Context) error { stopped = true; return nil }
			fail := errors.New("fixture")
			if mode == "rotate" {
				action.account = func(context.Context, string) error { return fail }
			}
			if mode == "restart" {
				action.start = func(context.Context, string) error { return fail }
			}
			e := recoverBroker(t.Context(), restarted, func(context.Context, *engine.Client, engine.BrokerEndpoint) (brokerBackend, bool, error) {
				if mode == "inspection" {
					return brokerBackend{}, false, fail
				}
				return action, mode == "valid" || mode == "staged", nil
			})
			got, readErr := restarted.BrokerSelection()
			if readErr != nil {
				t.Fatal(readErr)
			}
			switch mode {
			case "valid":
				if e != nil || stopped || got != approved {
					t.Fatal("lost approved scope")
				}
			case "drift", "staged":
				if e != nil || !stopped || got != (engine.BrokerEndpoint{}) {
					t.Fatal("did not withdraw")
				}
			default:
				if e == nil || !got.Pending || restarted.BrokerHost() != "127.0.0.1" {
					t.Fatal("failure not fenced")
				}
				if e = recoverBroker(t.Context(), restarted, inspect); e != nil {
					t.Fatal(e)
				}
			}
		})
	}
}
