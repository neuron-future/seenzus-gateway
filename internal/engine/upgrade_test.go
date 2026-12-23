package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var originalID = "sha256:" + strings.Repeat("1", 64)
var candidateID = "sha256:" + strings.Repeat("2", 64)

func testOps() imageOps {
	return imageOps{
		journal: config.WritePrivate, configure: setImage,
		verify:  func(_ context.Context, _ string, confirm func() error) error { return confirm() },
		running: func(context.Context) (string, error) { return originalID, nil },
		local: func(_ context.Context, ref string) (string, error) {
			if ref == originalID {
				return ref, nil
			}
			if strings.Contains(ref, "@sha256:") {
				return candidateID, nil
			}
			return "", errors.New("tag unavailable")
		},
		pull: func(context.Context, string) error { return nil },
	}
}
func TestSwitchImage(t *testing.T) {
	pin := config.EngineRepository + "@sha256:" + strings.Repeat("b", 64)
	old := config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	if verifyDigest(pin, []string{old}) == nil || verifyDigest(pin, []string{old, pin}) != nil {
		t.Fatal("digest mismatch")
	}
	for _, step := range []string{"success", "pull", "start", "health", "rollback"} {
		t.Run(step, func(t *testing.T) {
			root := t.TempDir()
			if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9831", EnginePort: 2, BrokerPort: 3, EngineImage: old}); err != nil {
				t.Fatal(err)
			}
			before, _ := config.Load(root)
			fail := errors.New("fixture")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			starts := 0
			op := testOps()
			op.pull = func(context.Context, string) error {
				if step == "pull" {
					return fail
				}
				return nil
			}
			op.restart = func(ctx context.Context, v string) error {
				starts++
				cfg, _ := config.Load(root)
				if starts == 1 && (v != "2.0.0" || cfg.EngineImage != pin) || starts == 2 && (v != "1.0.0" || cfg.EngineImage != originalID) {
					t.Fatal("wrong config")
				}
				if starts == 1 && step == "health" {
					cancel()
					return ctx.Err()
				}
				if starts == 2 && ctx.Err() != nil {
					t.Fatal("rollback inherited cancelled health context")
				}
				if step == "rollback" || starts == 1 && step == "start" {
					return fail
				}
				return nil
			}
			op.running = func(context.Context) (string, error) {
				if starts == 1 {
					return candidateID, nil
				}
				return originalID, nil
			}
			err := switchImage(ctx, root, pin, "2.0.0", "1.0.0", op)
			if starts > 0 {
				before.EngineImage = originalID
			}
			after, e := config.Load(root)
			switch step {
			case "success":
				before.EngineImage = pin
				if err != nil || starts != 1 {
					t.Fatal(err)
				}
			case "pull":
				if err == nil || starts != 0 {
					t.Fatal("changed engine")
				}
			case "rollback":
				if !errors.Is(err, ErrRollbackFailed) {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, ErrRolledBack) || starts != 2 {
					t.Fatal(err)
				}
			}
			if e != nil || !reflect.DeepEqual(after, before) {
				t.Fatal("settings changed")
			}
		})
	}
}

func interrupt(t *testing.T, work func()) {
	t.Helper()
	defer func() {
		if recover() != "power loss" {
			t.Fatal("expected simulated interruption")
		}
	}()
	work()
}

func TestTrialCrashRecovery(t *testing.T) {
	pin := config.EngineRepository + "@sha256:" + strings.Repeat("b", 64)
	for _, scenario := range []string{"default", "tag missing", "tag drift"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			old := config.EngineRepository + ":1.0.0"
			if scenario == "default" {
				old = ""
			}
			if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9831", EnginePort: 2, BrokerPort: 3, EngineImage: old}); err != nil {
				t.Fatal(err)
			}
			before, _ := config.Load(root)
			op := testOps()
			local := op.local
			op.local = func(ctx context.Context, ref string) (string, error) {
				if ref == old || ref == config.BuiltinEngine {
					if scenario == "tag drift" {
						return candidateID, nil
					}
					return "", errors.New("missing old tag")
				}
				return local(ctx, ref)
			}
			active := originalID
			op.running = func(context.Context) (string, error) { return active, nil }
			op.restart = func(context.Context, string) error {
				if scenario == "tag missing" {
					active = ""
				}
				if scenario == "tag drift" {
					active = candidateID
				}
				panic("power loss")
			}
			interrupt(t, func() { switchImage(t.Context(), root, pin, "2.0.0", "1.0.0", op) })
			load := func(want string) Trial {
				t.Helper()
				cfg, err := config.Load(root)
				before.EngineImage = want
				if err != nil || !reflect.DeepEqual(cfg, before) {
					t.Fatal("incorrect recovered settings", err)
				}
				trial, err := ReadTrial(root)
				if err != nil || trial.Pending == nil || trial.Pending.Previous != old || trial.Pending.PreviousID != originalID || trial.Pending.Target != pin || !trial.Blocked(pin) {
					t.Fatal("lost journal", err)
				}
				return trial
			}
			first := load(pin)
			interrupt(t, func() { restoreTrial(t.Context(), root, first, op) })
			retry := load(originalID)
			op.restart = func(ctx context.Context, version string) error {
				if version != "1.0.0" {
					t.Fatal("wrong health check")
				}
				active = candidateID
				return nil
			}
			if restoreTrial(t.Context(), root, retry, op) == nil {
				t.Fatal("wrong runtime identity accepted")
			}
			retry = load(originalID)
			op.restart = func(context.Context, string) error { active = originalID; return nil }
			if err := restoreTrial(t.Context(), root, retry, op); err != nil {
				t.Fatal(err)
			}
			result, err := ReadTrial(root)
			if err != nil || result.Result != "update_engine_rolled_back" || result.Pending != nil || !result.Blocked(pin) || result.Blocked(config.EngineRepository+"@sha256:"+strings.Repeat("f", 64)) {
				t.Fatal("bad terminal status", err)
			}
			if cfg, err := config.Load(root); err != nil || !reflect.DeepEqual(before, cfg) || config.ValidEngineImage(originalID) {
				t.Fatal("local recovery ID leaked into update policy")
			}
		})
	}
}

func TestMissingOriginalImageRejectsTrial(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9831", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	op := testOps()
	op.local = func(context.Context, string) (string, error) { return "", errors.New("missing") }
	op.pull = func(context.Context, string) error { t.Fatal("pull before original image check"); return nil }
	if switchImage(t.Context(), root, config.EngineRepository+"@sha256:"+strings.Repeat("b", 64), "2.0.0", "1.0.0", op) == nil {
		t.Fatal("missing image accepted")
	}
}

func TestDurableTrialOrder(t *testing.T) {
	const start = "trial target-config target-compose target-id target-subscribe"
	const restore = " update_engine_rollback_failed old-config old-compose old-id old-subscribe"
	for _, tc := range []struct {
		name, failAt, want string
		pending            bool
		outcome            error
	}{
		{"commit", "", start + " target-id success", false, nil},
		{"pending sync", "trial", "trial", true, nil},
		{"candidate config sync", "target-config", "trial target-config" + restore + " old-id update_engine_rolled_back", false, ErrRolledBack},
		{"no new subscription", "target-subscribe", start + restore + " old-id update_engine_rolled_back", false, ErrRolledBack},
		{"no rollback subscription", "old-subscribe", start + restore, true, ErrRollbackFailed},
		{"recovery pending sync", "update_engine_rollback_failed", start + " update_engine_rollback_failed", true, ErrRollbackFailed},
		{"recovery config sync", "old-config", start + " update_engine_rollback_failed old-config", true, ErrRollbackFailed},
		{"commit sync", "success", start + " target-id success" + restore + " old-id update_engine_rolled_back", false, ErrRolledBack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9831", EnginePort: 2, BrokerPort: 3}); err != nil {
				t.Fatal(err)
			}
			pin := config.EngineRepository + "@sha256:" + strings.Repeat("b", 64)
			var events []string
			failure := errors.New("injected post-replacement sync error")
			record := func(step string) error {
				events = append(events, step)
				if tc.failAt == step {
					return failure
				}
				return nil
			}
			op := testOps()
			op.journal = func(root, name string, v any) error {
				if err := config.WritePrivate(root, name, v); err != nil {
					return err
				}
				return record(v.(Trial).Result)
			}
			op.configure = func(root, ref string) error {
				trial, e := ReadTrial(root)
				if e != nil || trial.Pending == nil {
					t.Fatal("configuration before journal", e)
				}
				if err := setImage(root, ref); err != nil {
					return err
				}
				if ref == originalID {
					return record("old-config")
				}
				return record("target-config")
			}
			phase := ""
			op.restart = func(_ context.Context, v string) error {
				phase = "target"
				if v == "1.0.0" {
					phase = "old"
				}
				return record(phase + "-compose")
			}
			op.running = func(context.Context) (string, error) {
				if phase == "" {
					return originalID, nil
				}
				if phase == "target" {
					return candidateID, record("target-id")
				}
				return originalID, record("old-id")
			}
			op.verify = func(_ context.Context, version string, confirm func() error) error {
				if err := record(phase + "-subscribe"); err != nil {
					return err
				}
				if phase == "target" && (strings.HasPrefix(tc.failAt, "old-") || tc.failAt == "update_engine_rollback_failed") {
					return context.DeadlineExceeded
				}
				return confirm()
			}
			err := switchImage(t.Context(), root, pin, "2.0.0", "1.0.0", op)
			expected := tc.outcome
			if tc.failAt == "trial" {
				expected = failure
			}
			if !errors.Is(err, expected) || strings.Join(events, " ") != tc.want {
				t.Fatal(events, err)
			}
			trial, err := ReadTrial(root)
			if err != nil || (trial.Pending != nil) != tc.pending {
				t.Fatal("unexpected durable state", err)
			}
		})
	}
}
