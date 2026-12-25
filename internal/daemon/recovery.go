package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/neuron-future/seenzus-gateway/internal/backup"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/service"
)

const runtimePlanFile = "backup-runtime.json"

type runtimePlan struct {
	// A simple plan is also the format written before dual restore plans.
	Services         []string `json:"services"`
	RollbackServices []string `json:"rollback_services"`
	TargetServices   []string `json:"target_services"`
}

func rememberRuntime(root string, names []string) error {
	// This directory is outside both the archive and the restore swap.
	return writeRuntime(root, runtimePlan{Services: append([]string{}, names...)})
}

func writeRuntime(root string, plan runtimePlan) error {
	return config.WritePrivate(filepath.Join(root, "runtime"), runtimePlanFile, plan)
}

func loadRuntime(root string) (*runtimePlan, error) {
	var plan runtimePlan
	err := config.ReadPrivate(filepath.Join(root, "runtime"), runtimePlanFile, &plan)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	simple := plan.Services != nil && plan.RollbackServices == nil && plan.TargetServices == nil
	restore := plan.Services == nil && plan.RollbackServices != nil && plan.TargetServices != nil
	if !simple && !restore {
		return nil, errors.New("invalid backup runtime plan")
	}
	for _, set := range [][]string{plan.Services, plan.RollbackServices, plan.TargetServices} {
		if !validServices(set) {
			return nil, errors.New("invalid service in backup runtime plan")
		}
	}
	return &plan, nil
}

func validServices(names []string) bool {
	allowed := []string{"seenzus-gateway-engine", "mosquitto", "zigbee2mqtt", "matter-server"}
	for i, name := range names {
		if !slices.Contains(allowed, name) || slices.Contains(names[:i], name) {
			return false
		}
	}
	return true
}

func restoreTarget(root string) ([]string, error) {
	settings, err := config.Load(root)
	if err != nil {
		return nil, err
	}
	states, err := engine.New(root, filepath.Join(root, "deploy"), 0, 0).Services()
	if err != nil {
		return nil, err
	}
	names := []string{}
	if settings.Desired {
		names = append(names, "seenzus-gateway-engine")
	}
	for _, name := range []string{"mosquitto", "zigbee2mqtt", "matter-server"} {
		if states[name].Enabled && !states[name].DisablePending {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

func (p *runtimePlan) selected(root string) ([]string, error) {
	committed, err := backup.RestoreCommitted(root)
	if err != nil {
		return nil, err
	}
	if p.TargetServices != nil {
		if committed {
			return p.TargetServices, nil
		}
		return p.RollbackServices, nil
	}
	if committed {
		// Upgrade an interrupted restore from a gateway with a single-list
		// journal. At the commit boundary live data is the authenticated target.
		return restoreTarget(root)
	}
	return p.Services, nil
}

func recoverBackupFiles(root string) error {
	plan, err := loadRuntime(root)
	if err != nil {
		return err
	}
	if plan != nil {
		names, err := plan.selected(root)
		if err != nil {
			return err
		}
		// Decide durably before Recover removes the disk commit marker.
		if err = rememberRuntime(root, names); err != nil {
			return err
		}
	}
	return backup.Recover(root)
}

func forgetRuntime(root string) error {
	err := os.Remove(filepath.Join(root, "runtime", "private", runtimePlanFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func desiredRuntime(c *config.Settings, names []string) {
	c.Desired = slices.Contains(names, "seenzus-gateway-engine")
	c.ResumeServices = nil
	if !c.Desired {
		c.ResumeServices = slices.Clone(names)
	}
}

// The journal stays authoritative until the exact observed set is back online
// and the next normal startup's desired state has been saved.
func (s *Server) resumeExact(ctx context.Context, names []string) (err error) {
	if e := service.RecoverBroker(ctx, s.client); e != nil {
		return e
	}
	states, err := s.client.Services()
	if err != nil {
		return err
	}
	filtered := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return states[name].DisablePending })
	if len(filtered) != len(names) {
		// A crash after the service transaction commits must not resurrect
		// the old companion set from a backup or startup recovery plan.
		if err = rememberRuntime(s.root, filtered); err != nil {
			return err
		}
		names = filtered
	}
	current, err := s.client.RunningServices(ctx)
	if err != nil {
		return err
	}
	for _, name := range current {
		if !slices.Contains(names, name) {
			if err = s.client.Down(ctx); err != nil {
				return err
			}
			break
		}
	}
	if err = seenzus.SyncOperations(s.root); err != nil {
		return err
	}
	// A partially started project may differ from the snapshot taken at reset.
	defer func() {
		if err != nil {
			s.client.Companions.Changed(nil)
		}
	}()
	if err = s.client.StartOnly(ctx, names); err != nil {
		return err
	}
	if slices.Contains(names, "seenzus-gateway-engine") {
		if err = s.client.Onboard(ctx); err != nil {
			return err
		}
		s.sessions.CleanupOrphans(ctx)
	}
	if err = service.Recover(ctx, s.client); err != nil {
		// A stopped-engine topology can complete its backup transaction
		// while a separate service intent awaits the next explicit engine boot.
		var fault *config.Fault
		if slices.Contains(names, "seenzus-gateway-engine") || !errors.As(err, &fault) || fault.Code != "engine_required" {
			return err
		}
	}
	if slices.Contains(names, "mosquitto") {
		if err = service.WaitBroker(ctx, s.client); err != nil {
			return err
		}
	}
	current, err = s.client.RunningServices(ctx)
	if err != nil {
		return err
	}
	if len(names) != len(current) || !validServices(current) {
		return config.NewError(4, "runtime_not_ready", "The restored container set is not running.")
	}
	for _, name := range names {
		if !slices.Contains(current, name) {
			return config.NewError(4, "runtime_not_ready", "The restored container set is not running.")
		}
	}
	s.client.Companions.Changed(map[string]bool{
		"mosquitto":     slices.Contains(current, "mosquitto"),
		"matter-server": slices.Contains(current, "matter-server"),
		"zigbee2mqtt":   slices.Contains(current, "zigbee2mqtt"),
	})
	if slices.Contains(names, "seenzus-gateway-engine") {
		s.startWorkers()
	}
	if err = config.Update(s.root, func(c *config.Settings) { desiredRuntime(c, names) }); err != nil {
		return err
	}
	return forgetRuntime(s.root)
}
