// Package daemon runs the single authenticated control plane shared by CLI and future clients.
package daemon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/backup"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
	"github.com/neuron-future/seenzus-gateway/internal/service"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
	"github.com/neuron-future/seenzus-gateway/internal/webui"
)

type Server struct {
	root, templates, listen string
	publicURL, callbackURL  string
	lanOrigin, lanState     string
	lanTLS                  *localIdentity
	instance                atomic.Value // install ID, also read by concurrent icon requests
	ownerLimiter            ownerLimiter
	allowDestructive        bool
	agents                  *access.Store
	sessions                *authsession.Manager
	waiter                  atomic.Pointer[authsession.Manager]
	browsers                browserStore
	site                    http.Handler
	icons                   *webui.IconStore
	audit                   auditLog
	ctx                     context.Context
	quit                    context.CancelFunc
	readOnly                bool
	startupReady            atomic.Bool
	gate                    sync.RWMutex
	client                  *engine.Client
	runtime                 engine.Runtime
	bootIdentity            string
	bootGeneration          string
	bootBackend             string
	companions              *engine.CompanionView
	pool                    *pool.Pool
	connector               *seenzus.Connector
	updates                 *updater.Manager
	workers                 context.CancelFunc
	wg                      sync.WaitGroup
}

func (s *Server) reset() error {
	settings, err := config.Load(s.root)
	if err != nil {
		return err
	}
	if settings.Language == "" {
		settings.Language, err = config.EngineLanguage(s.root)
		if err != nil {
			return err
		}
	}
	if settings.InstallID == "" {
		if err = config.EnsureInstallID(s.root); err != nil {
			return err
		}
		if settings, err = config.Load(s.root); err != nil {
			return err
		}
	}
	if previous := s.instance.Swap(settings.InstallID); previous != nil && previous != settings.InstallID {
		s.browsers.mu.Lock()
		clear(s.browsers.sessions)
		clear(s.browsers.tickets)
		s.browsers.mu.Unlock()
	}
	if s.sessions != nil {
		s.waiter.Store(nil)
		s.sessions.Close()
	}
	s.client = engine.New(s.root, s.templates, settings.EnginePort, settings.BrokerPort)
	if s.bootIdentity == "" {
		s.bootIdentity, s.bootGeneration, s.bootBackend = settings.InstallID, settings.Generation, settings.Backend
	}
	s.runtime, err = engine.ResolveRuntime(s.client, s.bootBackend)
	if err != nil {
		return err
	}
	s.client.Companions = s.companions
	s.companions.Changed(nil)
	s.pool = pool.New(s.client)
	if s.connector != nil {
		s.connector.ClosePairing()
	}
	// Keep the scheduler and its wake cooldown across an engine reset.
	if s.updates == nil {
		s.updates = updater.New(s.root, s.quit)
		s.updates.SetApplyGuard(func() func() { s.gate.Lock(); return s.gate.Unlock })
		// Only an explicit administrator action can run this callback under gate.
		s.updates.SetEngine(func(ctx context.Context, image, version, previous string) error {
			if !engine.IsDocker(s.bootBackend) {
				return errors.ErrUnsupported
			}
			return s.client.UpgradeImage(ctx, image, version, previous, s.pool)
		})
	}
	s.updates.SetEngineVersion(s.pool.EngineVersion)
	if s.agents == nil {
		s.agents = access.New(s.root)
	}
	s.connector = seenzus.NewWithAgentsAndUpdates(s.root, s.pool, s.agents, s.updates)
	if s.readOnly {
		// The pool also runs without the connector in read-only mode.
		s.pool.OnRegistry = nil
	} else {
		s.client.BeforeFlowWrite = s.connector.BeforeFlowWrite
	}
	if s.callbackURL != "" {
		s.connector.SetPublicURL(s.callbackURL)
	} else {
		s.connector.SetPublicURL(s.publicURL)
	}
	if err := config.DiscardPrompts(s.root); err != nil {
		return err
	}
	s.sessions = authsession.New(s.root, settings.EnginePort, s.coreCall, &s.gate)
	s.sessions.DefaultLanguage = settings.Language
	s.sessions.Translations = s.client.ConfigTranslations
	s.sessions.Engine = s.client
	s.sessions.OnRemoteComplete = s.pool.RequestRefresh
	s.connector.SetGateway(remoteGateway{s, s.sessions})
	s.waiter.Store(s.sessions)
	if s.site == nil {
		s.site = webui.New()
		s.icons = webui.NewIconStore(s.root)
	}
	return nil
}

// This short-lived pool starts only after the previous container is up.
// It reads existing credentials and never runs onboarding or binding workers.
type recoveryMonitor struct {
	*pool.Pool
	done chan struct{}
}

func (m *recoveryMonitor) VerifyRestart(ctx context.Context, want string, confirm func() error) error {
	m.done = make(chan struct{})
	go func() { defer close(m.done); m.Run(ctx) }()
	return m.Pool.VerifyRestart(ctx, want, confirm)
}
func recoverEngine(parent context.Context, c *engine.Client) error {
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	monitor := &recoveryMonitor{Pool: pool.New(c)}
	defer func() {
		cancel()
		if monitor.done != nil {
			<-monitor.done
		}
	}()
	return c.RecoverTrial(ctx, monitor)
}

func (s *Server) start(ctx context.Context) error {
	if err := s.runtime.Start(ctx); err != nil {
		return err
	}
	if err := s.client.Onboard(ctx); err != nil {
		return err
	}
	s.sessions.CleanupOrphans(ctx)
	if engine.IsDocker(s.bootBackend) {
		if err := service.Recover(ctx, s.client); err != nil {
			return err
		}
	}
	s.startWorkers()
	return nil
}

// CLI and web confirmations already hold gate exclusively. Once published,
// finish activation even if the browser disconnects, bounded by daemon lifetime.
func (s *Server) beginIntegrationActivation() (context.Context, func()) {
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Minute)
	mu := &s.client.ServiceMu
	mu.Lock()
	return ctx, func() {
		mu.Unlock()
		cancel()
	}
}

func (s *Server) restartIntegrationEngine(ctx context.Context) error {
	if err := s.client.RefreshDiscovery(); err != nil {
		return config.NewError(4, "activation_pending", "Integration not activated. Check the managed discovery helper before retrying.")
	}
	if err := s.runtime.Restart(ctx); err != nil {
		return err
	}
	if err := s.client.Onboard(ctx); err != nil {
		return err
	}
	return s.pool.VerifyRestart(ctx, "", nil)
}

func (s *Server) workerContext() context.Context {
	worker, stop := access.WithBindingLifetime(s.ctx)
	s.workers = stop
	return worker
}

func (s *Server) startWorkers() {
	if s.workers == nil {
		worker := s.workerContext()
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.pool.Run(worker) }()
		if !s.readOnly {
			s.wg.Add(1)
			go func() { defer s.wg.Done(); s.connector.Run(worker) }()
		}
	}
}
func (s *Server) stopWorkers() {
	if s.connector != nil {
		s.connector.ClosePairing()
	}
	if s.workers != nil {
		// The worker lifetime synchronously drains all registered
		// connector bindings before canceling the workers' context.
		s.workers()
		s.wg.Wait()
		s.workers = nil
	}
}
func (s *Server) stop(ctx context.Context) error { s.stopWorkers(); return s.runtime.Stop(ctx) }
func (s *Server) info(ctx context.Context) (any, error) {
	health, e := s.pool.Do(ctx, "health", nil)
	if e != nil {
		return nil, e
	}
	con, e := s.connector.Do(ctx, "status", nil)
	if e != nil {
		return nil, e
	}
	plan, err := loadRuntime(s.root)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"dashboard": s.dashboardInfo(), "engine": map[string]any{"managed": s.workers != nil}, "pool": health, "connector": con, "pid": os.Getpid(), "runtime_recovery_pending": plan != nil}
	if s.runtime != nil {
		result["runtime"] = engine.Diagnostics(ctx, s.runtime)
	}
	return result, nil
}

func (s *Server) dispatch(ctx context.Context, cmd control.Command, args map[string]any) (any, error) {
	if !engine.IsDocker(s.bootBackend) && (cmd.Group == "service" || cmd.Group == "backup" && cmd.Writes) {
		return nil, errors.ErrUnsupported
	}
	if config.ExternalEngine(s.root) && (cmd.Group == "backup" && cmd.Writes || cmd.Group == "" && cmd.Action == "down") {
		return nil, config.NewError(2, "external_lifecycle", "Manage the stack and take offline snapshots through Docker Compose.")
	}
	if cmd.Group == "target" || cmd.Action == "daemon" {
		return nil, config.NewError(2, "local_only", "This operation runs in the local CLI.")
	}
	if cmd.Writes && !control.Bool(args, "dry_run") {
		plan, err := loadRuntime(s.root)
		if err != nil {
			return nil, err
		}
		if plan != nil {
			switch cmd.Action {
			case "up":
				if err = recoverBackupFiles(s.root); err != nil {
					return nil, err
				}
				s.stopWorkers()
				if err = s.reset(); err != nil {
					return nil, err
				}
				plan, err = loadRuntime(s.root)
				if err != nil {
					return nil, err
				}
				if err = s.resumeExact(ctx, plan.Services); err != nil {
					return nil, err
				}
			case "down": // An explicit shutdown supersedes the recovery plan.
			default:
				return nil, config.NewError(4, "runtime_recovery_pending", "Restart the daemon or run seenzus-gateway up to finish the interrupted backup.")
			}
		}
	}
	if control.Bool(args, "dry_run") && cmd.Writes && !(cmd.Group == "device" && cmd.Action == "call") && !(cmd.Group == "integration" && (cmd.Action == "install" || cmd.Action == "connect")) && cmd.Group != "backup" && cmd.Group != "update" {
		if cmd.Group == "connector" && cmd.Action == "unbind" {
			return map[string]any{"dry_run": true, "group": cmd.Group, "action": cmd.Action, "local_only": control.Bool(args, "force")}, nil
		}
		return map[string]any{"dry_run": true, "group": cmd.Group, "action": cmd.Action}, nil
	}
	switch cmd.Group {
	case "gateway":
		return s.gateway(ctx, control.Str(args, "section"))
	case "update":
		if cmd.Writes && s.readOnly {
			return nil, forbidden()
		}
		if (cmd.Action == "apply" || cmd.Action == "rollback") && !control.Bool(args, "yes") && !control.Bool(args, "dry_run") {
			return nil, config.NewError(3, "confirmation_required", "Confirm this operation with --yes.")
		}
		return s.updates.Do(ctx, cmd.Action, args)
	case "":
		switch cmd.Action {
		case "up":
			if e := s.start(ctx); e != nil {
				return nil, e
			}
			if e := config.Update(s.root, func(c *config.Settings) { c.Desired = true; c.ResumeServices = nil }); e != nil {
				return nil, e
			}
			s.startupReady.Store(true)
			return s.info(ctx)
		case "down":
			if e := s.stop(ctx); e != nil {
				return nil, e
			}
			if e := config.Update(s.root, func(c *config.Settings) { c.Desired = false; c.ResumeServices = nil }); e != nil {
				return nil, e
			}
			if e := forgetRuntime(s.root); e != nil {
				return nil, e
			}
			return map[string]bool{"stopped": true}, nil
		case "status":
			return s.info(ctx)
		case "doctor":
			info, err := s.info(ctx)
			if err != nil {
				return nil, err
			}
			result := info.(map[string]any)
			checks := map[string]any{"control_api": "ready", "engine_api": "offline"}
			if s.workers != nil {
				probe, end := context.WithTimeout(ctx, 3*time.Second)
				defer end()
				if health, err := s.runtime.Health(probe); err == nil {
					checks["engine_api"] = "ready"
					checks["recovery_mode"] = health.RecoveryMode
					checks["safe_mode"] = health.SafeMode
					checks["engine_version"] = health.Version
				}
			}
			result["install_id"], result["runtime_generation"], result["runtime_backend"] = s.bootIdentity, s.bootGeneration, s.runtime.Info().Backend
			result["checks"] = checks
			return result, nil
		}
	case "integration":
		if cmd.Action == "remove" {
			return flow.Remove(ctx, s.client, args, s.connector.PrepareRemoval)
		}
		if cmd.Action == "search" || cmd.Action == "install" {
			c := catalog.New(s.root)
			if cmd.Action == "install" {
				domain, err := availability.Target(args)
				if err != nil {
					return nil, err
				}
				if domain == availability.XiaomiHome && availability.TrialRequested() {
					c.CheckEntries = func(ctx context.Context) error { return flow.CheckTrialEntries(ctx, s.client) }
				}
			}
			if cmd.Action == "install" && s.workers != nil && !config.ExternalEngine(s.root) {
				c.BeginActivation = s.beginIntegrationActivation
				c.Activate = func(a catalog.Activation) error {
					return activatePublished(a.Context, a, s.client, s.restartIntegrationEngine)
				}
			}
			return c.Do(ctx, cmd.Action, args)
		}
		return flow.RunWithPackageCheck(ctx, s.client, cmd.Action, args, catalog.VerifyXiaomiHome)
	case "device":
		return s.pool.Do(ctx, cmd.Action, args)
	case "service":
		return service.Run(ctx, s.client, cmd.Action, args)
	case "connector":
		if cmd.Action == "unbind" {
			// Validate has checked the command envelope. Only pass connector options.
			options := map[string]any{"force": control.Bool(args, "force"), "yes": control.Bool(args, "yes")}
			for _, key := range []string{"bridge_id", "binding_id"} {
				if id, ok := args[key]; ok {
					options[key] = id
				}
			}
			args = options
		}
		if cmd.Action == "bind" && control.Str(args, "kind") != "seenzus" {
			return nil, config.NewError(2, "kind", "Select the seenzus connector.")
		}
		return s.connector.Do(ctx, cmd.Action, args)
	case "backup":
		var running []string
		observed := false
		stop := func(ctx context.Context) error {
			if !observed {
				var err error
				running, err = s.client.RunningServices(ctx)
				if err != nil {
					return err
				}
				if err = rememberRuntime(s.root, running); err != nil {
					return err
				}
				observed = true
			}
			s.stopWorkers()
			if s.sessions != nil {
				s.sessions.Close()
			}
			if err := s.runtime.Stop(ctx); err != nil {
				return err
			}
			if active, err := s.client.ProjectRunning(ctx); err != nil {
				return err
			} else if active {
				return config.NewError(4, "project_busy", "Managed containers are still running.")
			}
			if err := s.client.EnsureReadableData(ctx); err != nil {
				return err
			}
			return seenzus.SyncOperations(s.root)
		}
		start := func(ctx context.Context) error {
			if !observed {
				return nil
			}
			if err := updater.PrepareTemplates(s.root); err != nil {
				return err
			}
			if err := s.reset(); err != nil {
				return err
			}
			plan, err := loadRuntime(s.root)
			if err != nil {
				return err
			}
			if plan == nil {
				return errors.New("missing backup runtime plan")
			}
			names, err := plan.selected(s.root)
			if err != nil {
				return err
			}
			return s.resumeExact(ctx, names)
		}
		mgr := backup.New(s.root, s.templates, stop, start)
		mgr.PrepareRestore = func(staging string) error {
			if err := seenzus.PreserveCloudBinding(s.root, staging); err != nil {
				return err
			}
			current, err := config.Load(s.root)
			if err != nil {
				return err
			}
			target, err := restoreTarget(staging)
			if err != nil {
				return err
			}
			if err = config.Update(staging, func(c *config.Settings) {
				c.Listen = s.listen
				keepOperatorChoices(c, current)
				desiredRuntime(c, target)
			}); err != nil {
				return err
			}
			return writeRuntime(s.root, runtimePlan{RollbackServices: append([]string{}, running...), TargetServices: target})
		}
		if cmd.Action == "list" {
			return mgr.Do(ctx, cmd.Action, args)
		}
		var result any
		e := config.WithTargetLock(s.root, func() error { var err error; result, err = mgr.Do(ctx, cmd.Action, args); return err })
		return result, e
	}
	return nil, config.NewError(2, "unknown_command", "Unknown gateway operation.")
}

func sameToken(a, b string) bool {
	return a != "" && b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
func respond(w http.ResponseWriter, res control.Envelope, exit, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-seenzus-gateway-Exit", strconv.Itoa(exit))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}
func fail(w http.ResponseWriter, exit, status int, code, msg string) {
	res, n := control.Failure(exit, code, msg)
	respond(w, res, n, status)
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == seenzus.CallbackPath {
		s.gate.RLock()
		connector := s.connector
		s.gate.RUnlock()
		if connector == nil || s.readOnly {
			http.NotFound(w, r)
			return
		}
		connector.Callback(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/v1/auth/") || r.URL.Path == "/v1/ui" {
		s.serveClients(w, r)
		return
	}
	if r.Header.Get("Origin") != "" {
		fail(w, 3, 403, "origin", "Browser origins are not enabled for this API.")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	if !strings.HasPrefix(r.URL.Path, "/v1/") || len(parts) > 2 {
		fail(w, 2, 404, "route", "Unknown API operation.")
		return
	}
	group, action := "", parts[0]
	if len(parts) == 2 {
		group, action = parts[0], parts[1]
	}
	cmd, ok := control.Lookup(group, action)
	if !ok || group == "target" || action == "daemon" || group == "mcp" || group == "auth" {
		fail(w, 2, 404, "route", "Unknown API operation.")
		return
	}
	if r.Method != http.MethodPost && (r.Method != http.MethodGet || cmd.Writes) {
		fail(w, 2, 405, "method", "Unsupported HTTP method.")
		return
	}
	bearer, has := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var admin bool
	authorized := func() bool {
		var auth config.Auth
		if !has || config.ReadPrivate(s.root, "daemon.json", &auth) != nil || (!sameToken(bearer, auth.Admin) && !sameToken(bearer, auth.Read)) {
			fail(w, 3, 401, "authorization_required", "A valid gateway credential is required.")
			return false
		}
		admin = !s.readOnly && r.Header.Get("X-seenzus-gateway-Read-Only") != "1" && !sameToken(bearer, auth.Read)
		if cmd.Writes && !admin {
			fail(w, 3, 403, "read_only", "This client is read-only.")
			return false
		}
		return true
	}
	if !authorized() {
		return
	}
	if r.URL.RawQuery != "" {
		fail(w, 2, 400, "query", "Send arguments in the JSON request body.")
		return
	}
	args := map[string]any{}
	if r.Method == http.MethodPost {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if group == "device" && action == "call" {
			if !decodeCommand(w, d, &args) {
				return
			}
		} else if e := d.Decode(&args); e != nil || args == nil {
			fail(w, 2, 400, "request", "Expected a JSON object.")
			return
		} else if d.Decode(new(any)) != io.EOF {
			fail(w, 2, 400, "request", "Expected one JSON object.")
			return
		}
	}
	if err := cmd.Validate(args); err != nil {
		response, exit := control.Result(nil, err)
		respond(w, response, exit, http.StatusBadRequest)
		return
	}
	if _, ok := args["custom_environment"]; ok && (group != "connector" || action != "bind" || !s.localSocket(r)) {
		fail(w, 3, 403, "local_only", "Custom pairing labels require a local operator.")
		return
	}
	if group == "connector" && action == "bind" && args["operation"] == "wait" {
		s.gate.RLock()
		conn := s.connector
		ctx := s.pairingContext(r.Context(), principal{"local-admin", access.Admin}, "cli", "")
		s.gate.RUnlock()
		data, e := conn.Do(ctx, action, args)
		s.gate.RLock()
		defer s.gate.RUnlock()
		if !authorized() {
			return
		}
		if conn != s.connector {
			data, e = nil, forbidden()
		}
		res, n := control.Result(data, e)
		respond(w, res, n, map[int]int{0: 200, 1: 500, 2: 400, 3: 409, 4: 503}[n])
		return
	}
	var coldErr error
	if group == "service" && action == "list" {
		coldErr = s.companions.WaitCLI(r.Context())
	}
	// Checking a release does not mutate the gateway runtime. Concurrent checks
	// share one download in the manager, and readers can observe its progress.
	if cmd.Writes && !(group == "update" && action == "check") {
		s.gate.Lock()
		defer s.gate.Unlock()
	} else {
		s.gate.RLock()
		defer s.gate.RUnlock()
	}
	// A restore may replace the credentials while this request is waiting.
	if !authorized() {
		return
	}
	if coldErr != nil {
		// A concurrent up may have published an invalidation while we
		// waited for the gate. Even an empty, non-nil snapshot supersedes
		// the cold failure and must go through the normal list path.
		if running, _ := s.companions.Snapshot(); running == nil {
			res, exit := control.Result(nil, coldErr)
			respond(w, res, exit, http.StatusServiceUnavailable)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	if (group == "connector" || group == "") && action == "status" && s.localSocket(r) {
		ctx = seenzus.WithLocalDiagnostics(ctx)
	}
	if admin && action == "status" && (group == "connector" || group == "gateway" || group == "") && s.loopbackSocket(r, true) {
		ctx = seenzus.WithLocalBindingID(ctx)
	}
	if group == "connector" && action == "bind" {
		ctx = s.pairingContext(ctx, principal{"local-admin", access.Admin}, "cli", "")
	}
	data, e := s.dispatch(ctx, cmd, args)
	if cmd.Writes && !pairingRead(cmd, args, data) {
		s.audit.record("cli", cmd.Group, cmd.Action, e)
	}
	res, n := control.Result(data, e)
	if cmd.DeviceWrite(args) {
		res.ProtectDeviceWrite(n)
	}
	if note := s.searchNote(group, action, args, e); note != "" {
		res.Warnings = []string{note}
	}
	status := map[int]int{0: 200, 1: 500, 2: 400, 3: 409, 4: 503}[n]
	respond(w, res, n, status)
	if group == "" && action == "down" && e == nil && !control.Bool(args, "dry_run") {
		s.quit()
	}
}

// keepOperatorChoices never imports a backup's update source, unattended
// policy, engine image or choice of deferred integrations. It does not bring
// back a suggestion that the user has seen or declined.
func keepOperatorChoices(restored *config.Settings, current config.Settings) {
	restored.Backend, restored.Generation, restored.Initializing, restored.DaemonInitID = current.Backend, current.Generation, false, ""
	restored.OwnerSetup = current.OwnerSetup
	restored.Update, restored.EngineImage = current.Update, current.EngineImage
	restored.DockerTarget = current.DockerTarget
	restored.OfferDeferred = current.OfferDeferred
	if current.SeenzusTip != "" && restored.SeenzusTip != seenzus.TipDeclined {
		restored.SeenzusTip = current.SeenzusTip
	}
}

// searchNote explains a result list that leaves out a withheld integration.
func (s *Server) searchNote(group, action string, args map[string]any, err error) string {
	if err != nil || group != "integration" || action != "search" {
		return ""
	}
	if note := availability.Search(s.root, control.Str(args, "query")); note != nil {
		return note.Error()
	}
	return ""
}

func (s *Server) configurePublicURL() error {
	s.publicURL = strings.TrimRight(os.Getenv("SEENZUS_GATEWAY_PUBLIC_URL"), "/")
	if s.publicURL != "" && seenzus.ValidCallbackOrigin(s.publicURL) && config.ValidateURL(s.publicURL) != nil {
		// A private HTTP callback is not a trusted administrator origin.
		s.callbackURL, s.publicURL = s.publicURL, ""
	} else if s.publicURL != "" && (!seenzus.ValidCallbackOrigin(s.publicURL) || config.ValidateURL(s.publicURL) != nil) {
		return config.NewError(2, "invalid_public_url", "Configure a valid public gateway origin.")
	}
	return nil
}

// Package launchers can report success before the engine or registry is
// ready. Keep the old sample through both checks. Called with gate held;
// allow status and shutdown while waiting for the first synchronized view.
func (s *Server) finishPackageStartup(ctx context.Context) error {
	if !engine.IsDocker(s.bootBackend) || updater.HasPending(s.root) || !deploy.PendingFullRefresh(s.templates) {
		return nil
	}
	p := s.pool
	for ctx.Err() == nil && s.workers != nil && s.pool == p {
		view, changed := p.View()
		if view.Ready {
			if updater.HasPending(s.root) {
				return nil
			}
			return deploy.Materialize(s.templates)
		}
		s.gate.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		s.gate.Lock()
	}
	return ctx.Err()
}

// Run owns the root lock until all HTTP handlers and event workers have exited.
func Run(parent context.Context, root string, readOnly bool) error {
	return RunWithOptions(parent, root, readOnly, false)
}
func RunWithOptions(parent context.Context, root string, readOnly, allowDestructive bool) (result error) {
	if err := config.ValidateControlData(root); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(root, ".daemon.lock"))
	ok, e := lock.TryLock()
	if e != nil || !ok {
		return config.NewError(4, "daemon_busy", "A daemon already owns this gateway.")
	}
	if !readOnly {
		defer func() {
			if err := updater.AfterDaemon(parent, root); err != nil {
				result = err
			}
		}()
	}
	defer lock.Unlock()
	if _, err := os.Lstat(filepath.Join(root, ".seenzus-gateway-purging")); !errors.Is(err, os.ErrNotExist) {
		return config.NewError(4, "daemon_busy", "Gateway data is being removed.")
	}
	if !readOnly && updater.HasPending(root) {
		if e = updater.Recover(root); e != nil {
			return e
		}
	}
	if readOnly {
		if _, err := os.Lstat(filepath.Join(root, ".seenzus-gateway-restore")); err == nil {
			return config.NewError(4, "restore_pending", "Start a writable daemon to recover the interrupted restore.")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		if e = recoverBackupFiles(root); e != nil {
			return e
		}
		if e = backup.DiscardUnpublished(root); e != nil {
			return e
		}
	}
	defaults, e := config.Defaults()
	if e != nil {
		return e
	}
	if e = config.Init(root, defaults); e != nil {
		return e
	}
	cfg, e := config.Load(root)
	if e != nil {
		return e
	}
	pending, e := loadRuntime(root)
	if e != nil {
		return e
	}
	if pending != nil && readOnly {
		return config.NewError(4, "runtime_recovery_pending", "Start a writable daemon to recover the interrupted backup.")
	}
	// Route process signals through the same synchronous stop as quit,
	// updates and listener failure. Automatic parent cancellation would
	// publish Done to workers before their callback sockets are drained.
	ctx, cancel := access.WithBindingLifetime(context.WithoutCancel(parent))
	defer cancel()
	if parent.Err() != nil {
		return nil
	}
	s := &Server{root: root, templates: filepath.Join(root, "deploy"), listen: cfg.Listen, ctx: ctx, quit: cancel, readOnly: readOnly}
	// Pin the launch settings before recovery. Later resets in the same
	// process must never adopt an installer's newly published generation.
	s.bootIdentity, s.bootGeneration, s.bootBackend = cfg.InstallID, cfg.Generation, cfg.Backend
	s.instance.Store(cfg.InstallID)
	s.allowDestructive = allowDestructive && !readOnly
	if e = s.configurePublicURL(); e != nil {
		return e
	}
	if engine.IsDocker(cfg.Backend) {
		if e = updater.PrepareTemplates(s.root); e != nil {
			return e
		}
		// Recover before constructing the scheduler or starting any configured
		// service. No control listener is exposed while the trial is unresolved.
		trial, err := engine.ReadTrial(root)
		if err != nil {
			return err
		}
		if trial.Pending != nil {
			if readOnly {
				return engine.ErrRollbackFailed
			}
			client := engine.New(root, s.templates, cfg.EnginePort, cfg.BrokerPort)
			if e = recoverEngine(parent, client); e != nil {
				return e
			}
		}
	} else if pending != nil || len(cfg.ResumeServices) > 0 {
		return errors.ErrUnsupported
	}
	if e = s.reset(); e != nil {
		return e
	}
	if engine.IsDocker(s.bootBackend) && !config.ExternalEngine(root) {
		s.companions = s.client.WatchCompanions(ctx)
		defer s.companions.Close()
	}
	defer func() { s.gate.Lock(); defer s.gate.Unlock(); s.sessions.Close() }()
	host, _, e := net.SplitHostPort(cfg.Listen)
	if e != nil {
		return e
	}
	cert, key := os.Getenv("SEENZUS_GATEWAY_TLS_CERT"), os.Getenv("SEENZUS_GATEWAY_TLS_KEY")
	if (cert == "") != (key == "") || !config.Loopback(host) && cert == "" {
		return config.NewError(2, "tls_required", "Set a TLS certificate and key before listening remotely.")
	}
	listener, e := net.Listen("tcp", cfg.Listen)
	if e != nil {
		return config.NewError(4, "listen_failed", "The control address is unavailable.")
	}
	defer listener.Close()
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 3)
	var lanServer *http.Server
	lan := s.lanListener()
	if lan != nil {
		defer lan.Close()
		lanServer = &http.Server{Handler: http.HandlerFunc(s.serveLAN), ReadHeaderTimeout: srv.ReadHeaderTimeout, ReadTimeout: srv.ReadTimeout, IdleTimeout: srv.IdleTimeout, MaxHeaderBytes: srv.MaxHeaderBytes, BaseContext: srv.BaseContext}
	}
	// Acquire before serving so a queued startup cannot overtake a later down or restore.
	s.gate.Lock()
	if lanServer != nil {
		go func() { done <- lanServer.Serve(lan) }()
	}
	go func() {
		if cert != "" {
			done <- srv.ServeTLS(listener, cert, key)
		} else {
			done <- srv.Serve(listener)
		}
	}()
	if !readOnly {
		// The control plane remains available when the managed engine is stopped.
		// Join the scheduler without holding gate before relinquishing daemon ownership.
		updatesDone := make(chan struct{})
		go func() { defer close(updatesDone); s.updates.Run(ctx) }()
		defer func() { cancel(); <-updatesDone }()
	}
	if readOnly {
		s.startWorkers()
		s.startupReady.Store(true)
		s.gate.Unlock()
	} else {
		go func() {
			defer s.gate.Unlock()
			startCtx, end := context.WithTimeout(ctx, 7*time.Minute)
			defer end()
			var startupErr error
			switch {
			case pending != nil:
				startupErr = s.resumeExact(startCtx, pending.Services)
			case cfg.Desired:
				startupErr = s.start(startCtx)
			case len(cfg.ResumeServices) > 0:
				startupErr = s.resumeExact(startCtx, cfg.ResumeServices)
			case engine.IsDocker(s.bootBackend):
				startupErr = service.Recover(startCtx, s.client)
				// With the engine intentionally down a recorded disable must
				// wait for the next explicit up. Keep that control path live.
				var fault *config.Fault
				if errors.As(startupErr, &fault) && fault.Code == "engine_required" {
					startupErr = nil
				}
			}
			if startupErr == nil {
				startupErr = startCtx.Err()
			}
			if startupErr == nil {
				startupErr = s.finishPackageStartup(startCtx)
			}
			if startupErr == nil {
				s.startupReady.Store(true)
			} else if ctx.Err() == nil && fatalStartup(root, cfg, updater.HasPending(root)) {
				done <- startupErr
			}
		}()
	}
	select {
	case e = <-done:
		cancel()
	case <-parent.Done():
		cancel()
		e = nil
	case <-ctx.Done():
		e = nil
	}
	shutdown, end := context.WithTimeout(context.Background(), 30*time.Second)
	defer end()
	_ = srv.Shutdown(shutdown)
	if lanServer != nil {
		_ = lanServer.Shutdown(shutdown)
	}
	s.gate.Lock()
	s.sessions.Close()
	s.stopWorkers()
	s.gate.Unlock()
	if errors.Is(e, http.ErrServerClosed) {
		return nil
	}
	return e
}
