//go:build windows

package installer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/daemon"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const serviceName = "SeenzusGateway"
const serviceAccount = `NT SERVICE\` + serviceName
const serviceArg = "__seenzus_gateway_scm"

// config.Init normally protects user data for the installing account. A
// machine service must never consume executable configuration from a directory
// writable by that user's non-elevated token.
func (p plan) protectServiceData() error {
	sd, err := windows.SecurityDescriptorFromString("O:BA" + config.GatewayServiceACL)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	for _, dir := range []string{p.data, filepath.Join(p.data, "private")} {
		if err = checkPath(dir); err != nil {
			return err
		}
		err = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, acl, nil)
		if err != nil {
			return err
		}
	}
	return nil
}

func (p plan) verifyService(service *mgr.Service) error {
	cfg, err := service.Config()
	if err != nil {
		return err
	}
	if !strings.EqualFold(cfg.BinaryPathName, syscall.EscapeArg(p.binary)+" "+serviceArg) || cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || !strings.EqualFold(cfg.ServiceStartName, serviceAccount) {
		return errors.New("a different service uses the seenzus-gateway service name")
	}
	return nil
}

// Only a confirmed missing service permits creation on replay. The caller
// validates even a successfully opened handle before changing the service.
func acquireService(installed bool, open, create func() (*mgr.Service, error)) (*mgr.Service, bool, error) {
	if installed {
		service, err := open()
		if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return service, false, err
		}
	}
	s, err := create()
	return s, err == nil, err
}

func (p plan) startService(installed bool) error {
	if err := engine.CheckAdminExecutable(p.binary); err != nil {
		return err
	}
	ref := os.Getenv("SEENZUS_GATEWAY_SERVICE_ENGINE")
	if !engine.IsDocker(p.backend) {
		ref = ""
	}
	if ref != "" && !serviceImage.MatchString(ref) {
		return errors.New("expected a digest-pinned service engine")
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	service, created, err := acquireService(installed, func() (*mgr.Service, error) { return m.OpenService(serviceName) }, func() (*mgr.Service, error) {
		return m.CreateService(serviceName, p.binary, mgr.Config{
			ServiceStartName: serviceAccount,
			DisplayName:      "seenzus-gateway", Description: "Local seenzus-gateway",
			StartType: mgr.StartAutomatic, DelayedAutoStart: true, ErrorControl: mgr.ErrorNormal,
		}, serviceArg)
	})
	if err != nil {
		return err
	}
	defer service.Close()
	if err = p.verifyService(service); err != nil {
		return err
	}
	err = p.protectServiceData()
	if err == nil {
		err = service.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: 5 * time.Second}}, 86400)
	}
	if err == nil {
		err = service.SetRecoveryActionsOnNonCrashFailures(true)
	}
	if err == nil {
		if ref == "" {
			err = service.Start()
		} else {
			err = service.Start(ref)
		}
	}
	if errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return nil
	}
	if err == nil {
		deadline := time.Now().Add(6 * time.Minute)
		for {
			state, e := service.Query()
			if e != nil {
				err = e
				break
			}
			if state.State == svc.Running {
				return nil
			}
			if state.State == svc.Stopped || time.Now().After(deadline) {
				err = errors.New("service startup failed: verify NT SERVICE\\SeenzusGateway access to system Docker, protected Docker and Compose binaries in Program Files, and a preloaded engine image or trusted -EngineImage")
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	if err != nil && created {
		_ = service.Delete()
	}
	return err
}

func (p plan) removeService(ctx context.Context) error { return p.stopService(ctx, true) }
func (p plan) stopService(ctx context.Context, remove bool) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	service, err := m.OpenService(serviceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil
	}
	if err != nil {
		return err
	}
	defer service.Close()
	if err = p.verifyService(service); err != nil {
		return err
	}
	timeout, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		state, e := service.Query()
		if e != nil {
			return e
		}
		if state.State == svc.Stopped {
			if !remove {
				return nil
			}
			return service.Delete()
		}
		if state.State == svc.Running {
			if _, e = service.Control(svc.Stop); e != nil && !errors.Is(e, windows.ERROR_SERVICE_NOT_ACTIVE) {
				return e
			}
		}
		select {
		case <-timeout.Done():
			return timeout.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

type serviceHandler struct{ data string }

var serviceImage = regexp.MustCompile(`^ghcr\.io/[a-z0-9_-]+/seenzus-gateway-engine@sha256:[a-f0-9]{64}$`)

func prepareServiceEngine(ctx context.Context, root string, args []string) error {
	if engine.ReleaseEngine != "" {
		if len(args) > 2 || len(args) == 2 && args[1] != engine.ReleaseEngine {
			return errors.New("service engine conflict")
		}
		return engine.VerifyReleaseEngine(ctx, root, engine.ReleaseEngine, true)
	}
	const image = "seenzus-gateway-engine:2026.12.2"
	docker, err := engine.DockerPath()
	if err != nil {
		return err
	}
	run := func(argv ...string) (string, error) {
		cmd, e := engine.DockerCommand(ctx, docker, argv...)
		if e != nil {
			return "", e
		}
		config.HideWindow(cmd)
		out, e := cmd.Output()
		return strings.TrimSpace(string(out)), e
	}
	if _, err = run("version", "--format", "{{.Server.Version}}"); err != nil {
		return err
	}
	if _, err = run("compose", "version"); err != nil {
		return err
	}
	if _, err = run("image", "inspect", image, "--format", "{{.Id}}"); err == nil {
		return nil
	}
	if len(args) != 2 || !serviceImage.MatchString(args[1]) {
		return errors.New("preload the service engine or provide a pinned digest")
	}
	ref := args[1]
	if _, err = run("pull", ref); err != nil {
		return err
	}
	refs, err := run("image", "inspect", "--format", "{{range .RepoDigests}}{{println .}}{{end}}", ref)
	if err != nil {
		return err
	}
	for _, line := range strings.Fields(refs) {
		if line == ref {
			_, err = run("image", "tag", ref, image)
			return err
		}
	}
	return errors.New("engine digest mismatch")
}

func (h serviceHandler) Execute(args []string, requests <-chan svc.ChangeRequest, states chan<- svc.Status) (bool, uint32) {
	states <- svc.Status{State: svc.StartPending, WaitHint: 320000}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// An elevated installer may see an engine the virtual account cannot
	// access. Probe as the actual service identity before reporting Running.
	if checkPath(h.data) != nil || config.ValidateControlData(h.data) != nil {
		return true, 1
	}
	var auth config.Auth
	if err := config.ReadPrivate(h.data, "daemon.json", &auth); err != nil || auth.Admin == "" {
		return true, 1
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user.User.Sid.String() != config.GatewayServiceSID {
		return true, 1
	}
	probe, stop := context.WithTimeout(ctx, 5*time.Minute)
	defer stop()
	cfg, err := config.Load(h.data)
	if err != nil {
		return true, 1
	}
	if engine.IsDocker(cfg.Backend) && prepareServiceEngine(probe, h.data, args) != nil {
		return true, 1
	}
	stop()
	done := make(chan error, 1)
	go func() { done <- daemon.Run(ctx, h.data, false) }()
	status := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	states <- status
	for {
		select {
		case signal := <-requests:
			switch signal.Cmd {
			case svc.Interrogate:
				states <- status
			case svc.Stop, svc.Shutdown:
				status = svc.Status{State: svc.StopPending, WaitHint: 45000}
				states <- status
				cancel()
			}
		case err := <-done:
			if err != nil && ctx.Err() == nil {
				return true, 1
			}
			return false, 0
		}
	}
}

// ServiceMain is entered only for the SCM's exact command and service context.
func ServiceMain() (bool, error) {
	if len(os.Args) != 2 || os.Args[1] != serviceArg {
		return false, nil
	}
	isService, err := svc.IsWindowsService()
	if err != nil || !isService {
		return true, errors.New("the service entry is reserved for the service manager")
	}
	root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return true, err
	}
	return true, svc.Run(serviceName, serviceHandler{data: filepath.Join(root, "seenzus-gateway", "data")})
}

func (p plan) queryHost(ctx context.Context) (hostState, error) {
	if p.Mode == "task" {
		if err := p.checkTask(ctx); errors.Is(err, errTaskMissing) {
			return hostState{}, nil
		} else if err != nil {
			return hostState{}, err
		}
		// Use the same scheduler account and task identifier as checkTask.
		cmd := exec.CommandContext(ctx, filepath.Join(filepath.Dir(p.wscript), "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NoLogo", "-NonInteractive", "-Command", `$ErrorActionPreference='Stop'; $s=New-Object -ComObject Schedule.Service; $s.Connect(); $s.GetFolder('\').GetTask($env:SEENZUS_GATEWAY_TASK_NAME).State`)
		cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_TASK_NAME="+strings.TrimPrefix(p.taskName(), `\`), "PSModuleAnalysisCachePath=NUL")
		config.HideWindow(cmd)
		out, err := cmd.Output()
		if err != nil {
			return hostState{}, err
		}
		state := strings.TrimSpace(string(out))
		if state != "3" && state != "4" {
			return hostState{}, errors.New("task is disabled or transitioning")
		}
		return hostState{Registered: true, Enabled: true, Running: state == "4"}, nil
	}
	m, err := mgr.Connect()
	if err != nil {
		return hostState{}, err
	}
	defer m.Disconnect()
	service, err := m.OpenService(serviceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return hostState{}, nil
	}
	if err != nil {
		return hostState{}, err
	}
	defer service.Close()
	if err = p.verifyService(service); err != nil {
		return hostState{}, err
	}
	state, err := service.Query()
	if err != nil {
		return hostState{}, err
	}
	if state.State != svc.Running && state.State != svc.Stopped {
		return hostState{}, errors.New("service is transitioning")
	}
	return hostState{Registered: true, Enabled: true, Running: state.State == svc.Running}, nil
}

func (p plan) pauseHost(ctx context.Context, cur hostState, remove bool) error {
	if p.Mode == "service" {
		return p.stopService(ctx, remove)
	}
	if cur.Running {
		if err := p.down(ctx); err != nil {
			return err
		}
	}
	if remove {
		return p.deactivate(ctx)
	}
	return nil
}

func (p plan) resumeHost(ctx context.Context, prior hostState) error {
	if prior.Running {
		return p.activate(ctx, true)
	}
	return nil
}
