package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestRuntimeRecoveryPlanPrecedesDesiredState(t *testing.T) {
	root := t.TempDir()
	wanted := []string{"mosquitto"}
	if err := rememberRuntime(root, wanted); err != nil {
		t.Fatal(err)
	}
	s := config.Settings{Desired: true}
	plan, err := loadRuntime(root)
	if err != nil || plan == nil || !slices.Equal(plan.Services, wanted) {
		t.Fatal("lost captured service set")
	}
	desiredRuntime(&s, plan.Services)
	if s.Desired || !slices.Equal(s.ResumeServices, wanted) {
		t.Fatal("stale desired state would restart the engine")
	}
	if err = forgetRuntime(root); err != nil {
		t.Fatal(err)
	}
	if plan, err = loadRuntime(root); err != nil || plan != nil {
		t.Fatal("completed plan still pending")
	}
	if err = rememberRuntime(root, nil); err != nil {
		t.Fatal(err)
	}
	if plan, err = loadRuntime(root); err != nil || plan == nil || len(plan.Services) != 0 {
		t.Fatal("stopped gateway lost its plan")
	}
	if err = config.WritePrivate(filepath.Join(root, "runtime"), runtimePlanFile, runtimePlan{Services: []string{"unexpected"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = loadRuntime(root); err == nil {
		t.Fatal("accepted unknown service")
	}
}

func TestInterruptedRestoreSelectsRuntimeAcrossRestarts(t *testing.T) {
	engineOnly := []string{"seenzus-gateway-engine"}
	target := []string{"mosquitto", "seenzus-gateway-engine"}
	for _, tc := range []struct {
		name              string
		committed, legacy bool
		want              []string
	}{
		{"before-commit-rolls-back", false, false, engineOnly},
		{"after-commit-restores-enabled-broker", true, false, target},
		{"old-single-list-after-commit", true, true, target},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3, Desired: true}); err != nil {
				t.Fatal(err)
			}
			client := engine.New(root, filepath.Join(root, "deploy"), 0, 0)
			if err := client.SaveServices(engine.ServiceStates{"mosquitto": {Enabled: true}}); err != nil {
				t.Fatal(err)
			}
			stagedTarget, err := restoreTarget(root)
			if err != nil || !slices.Equal(stagedTarget, target) {
				t.Fatal("snapshot did not select the enabled broker", err)
			}
			plan := runtimePlan{RollbackServices: engineOnly, TargetServices: stagedTarget}
			if tc.legacy {
				plan = runtimePlan{Services: engineOnly}
			}
			if err = writeRuntime(root, plan); err != nil {
				t.Fatal(err)
			}
			txn := filepath.Join(root, ".seenzus-gateway-restore")
			if err = os.Mkdir(txn, 0700); err != nil {
				t.Fatal(err)
			}
			if tc.committed {
				if err = os.WriteFile(filepath.Join(txn, "committed"), []byte("1"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				// The second process no longer has a filesystem marker. It must
				// still choose the same services if the first never started Docker.
				if err = recoverBackupFiles(root); err != nil {
					t.Fatal(err)
				}
				pending, err := loadRuntime(root)
				if err != nil || pending == nil || !slices.Equal(pending.Services, tc.want) {
					t.Fatal("service decision lost across startup", err)
				}
			}
			if _, err = os.Stat(txn); !os.IsNotExist(err) {
				t.Fatal("restore filesystem transaction not finalized", err)
			}
		})
	}
}

func TestCommittedBrokerOnlyRestoreHonorsDisabledSnapshot(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	client := engine.New(root, filepath.Join(root, "deploy"), 0, 0)
	if err := client.SaveServices(engine.ServiceStates{"mosquitto": {Enabled: false, EntryID: "retained"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "mosquitto"), 0700); err != nil {
		t.Fatal(err)
	}
	target, err := restoreTarget(root)
	if err != nil || target == nil || len(target) != 0 {
		t.Fatal("disabled snapshot selected runtime services", target, err)
	}
	if err = writeRuntime(root, runtimePlan{RollbackServices: []string{"mosquitto"}, TargetServices: target}); err != nil {
		t.Fatal(err)
	}
	txn := filepath.Join(root, ".seenzus-gateway-restore")
	if err = os.Mkdir(txn, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(txn, "committed"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = recoverBackupFiles(root); err != nil {
		t.Fatal(err)
	}
	plan, err := loadRuntime(root)
	if err != nil || plan == nil || plan.Services == nil || len(plan.Services) != 0 {
		t.Fatal("committed restore resurrected broker", plan, err)
	}
}

func TestReadOnlyStartupRefusesUnverifiedTrial(t *testing.T) {
	root := t.TempDir()
	candidate := config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:0", EnginePort: 2, BrokerPort: 3, EngineImage: candidate, Desired: true}); err != nil {
		t.Fatal(err)
	}
	pending := map[string]string{"Target": candidate, "TargetID": "sha256:" + strings.Repeat("c", 64), "PreviousID": "sha256:" + strings.Repeat("b", 64), "PreviousVersion": "2026.12.1"}
	if err := config.WritePrivate(root, "engine-update.json", map[string]any{"Result": "trial", "Version": "2026.12.2", "Pending": pending}); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), root, true); !errors.Is(err, engine.ErrRollbackFailed) {
		t.Fatal(err)
	}
}
