package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"golang.org/x/sync/singleflight"
)

const stateFile = "state.json"
const pendingFile = "pending.json"
const ServiceHint = `& { $ErrorActionPreference='Stop'; .\scripts\install.ps1 -Mode service -DryRun; .\seenzus-gateway.exe uninstall --mode service --yes; if ($LASTEXITCODE -eq 0) { .\scripts\install.ps1 -Mode service } }`

func ServiceUpdateError() error {
	return config.NewError(4, "update_notify_only", "Windows Service only checks for updates. Back up data before the service reinstall. In administrator PowerShell, run this from the verified release directory under Program Files: "+ServiceHint)
}

const adminHint = "请联系安装管理员使用新版安装包升级。"

func containerHint(version string) string {
	if !config.ReleaseVersion(version) {
		return ""
	}
	return "export SEENZUS_GATEWAY_IMAGE=ghcr.io/neuron-future/seenzus-gateway:" + version + " && docker compose -f deploy/compose.full.yml pull && docker compose -f deploy/compose.full.yml up -d"
}

type state struct {
	Phase             string          `json:"state"`
	Signed            proof           `json:"proof"`
	Checked           string          `json:"checked_at"`
	Error             string          `json:"last_error,omitempty"`
	Transaction       string          `json:"transaction,omitempty"`
	LastGood          string          `json:"last_successful_version,omitempty"`
	Failed            []string        `json:"failed_versions,omitempty"`
	Previous          *transaction    `json:"previous,omitempty"`
	TrialTemplates    *templateBackup `json:"trial_templates,omitempty"`
	PreviousTemplates *templateBackup `json:"previous_templates,omitempty"`
}
type Manager struct {
	dlDone, dlTotal                      atomic.Int64
	lookup                               func(context.Context, string) ([]net.IPAddr, error)
	service, unsafeHome                  bool
	root, exe, current, mode, runningSHA string
	key                                  ed25519.PublicKey
	transport                            *http.Transport
	quit                                 context.CancelFunc
	guard                                func() func()
	engine                               func(context.Context, string, string, string) error
	engineVersion                        func() string
	op                                   sync.Mutex
	group                                singleflight.Group
	mu                                   sync.RWMutex
	st                                   state
	cfg                                  config.UpdateSettings
	image                                string
	wake, reset, healthy                 chan struct{}
	lastWake                             time.Time
	window                               time.Duration
	startArgs                            []string
}

func New(root string, quit context.CancelFunc) *Manager {
	exe, _ := os.Executable()
	key := verificationKey(publicKeyHex)
	m := &Manager{root: root, exe: exe, service: serviceIdentity(root, exe), current: config.BuildVersion, key: key, transport: transport(), quit: quit, mode: "notify_only", window: time.Minute, startArgs: []string{"daemon"}, wake: make(chan struct{}, 1), reset: make(chan struct{}, 1), healthy: make(chan struct{}, 1)}
	for _, arg := range os.Args[1:] {
		if arg == "--allow-destructive" {
			m.startArgs = append(m.startArgs, arg)
			break
		}
	}
	m.init()
	return m
}
func projectedImage(image string) string {
	if engine.ReleaseEngine != "" {
		return engine.ReleaseEngine
	}
	if image == "" {
		return config.BuiltinEngine
	}
	return image
}

func (m *Manager) init() {
	m.mode, m.unsafeHome, m.runningSHA = "notify_only", false, ""
	settings, e := config.Load(m.root)
	if e != nil {
		m.st = state{Phase: "error", Error: "settings"}
		return
	}
	m.cfg = settings.Update
	m.image = projectedImage(settings.EngineImage)
	m.st = state{Phase: "idle"}
	if !m.cfg.Enabled {
		return
	}
	if d, err := directory(m.root); err != nil {
		m.unsafeHome = true
		m.st.Error = "unsafe_home"
		return
	} else {
		d.Close()
	}
	if !m.service && os.Getenv("SEENZUS_GATEWAY_CONTAINER") != "1" && !config.ExternalEngine(m.root) {
		if hash := nativeHash(m.exe); hash != "" {
			m.runningSHA = hash
			m.mode = "native"
		}
	}
	m.st = state{Phase: "idle"}
	if s, e := m.loadState(); e == nil {
		if s.Phase == "checking" || s.Phase == "downloading" {
			s.Phase = "idle"
		}
		if s.Phase == "ready" || s.Phase == "available" {
			doc, e := m.verify(s.Signed, m.cfg.Channel)
			if e != nil || !newer(doc.Version, m.current) || !m.cfg.Enabled {
				s.Phase = "idle"
				s.Signed = proof{}
			} else if m.mode == "notify_only" || manualInstall(doc) {
				s.Phase = "available"
			} else if s.Phase == "ready" && m.staged(doc) != nil {
				s.Phase = "error"
				s.Error = "verification"
			}
		}
		m.st = s
	} else if !errors.Is(e, os.ErrNotExist) {
		m.st = state{Phase: "error", Error: "storage"}
	}
}

func nativeHash(exe string) string {
	d, e := directory(filepath.Dir(exe))
	if e != nil {
		return ""
	}
	defer d.Close()
	if !writable(d) {
		return ""
	}
	hash, _ := fingerprint(d, filepath.Base(exe))
	return hash
}
func (m *Manager) staged(doc manifest) error {
	d, e := m.stage(doc.Version, false)
	if e != nil {
		return e
	}
	defer d.Close()
	return verifyFile(d, "payload", doc.Targets[target])
}
func (m *Manager) loadState() (state, error) {
	var s state
	d, e := m.storage(false)
	if e != nil {
		return s, e
	}
	defer d.Close()
	data, e := readFile(d, stateFile, 256<<10)
	if e != nil {
		return s, e
	}
	if json.Unmarshal(data, &s) != nil {
		return s, unsafe
	}
	return s, nil
}
func (m *Manager) save(s state) error {
	d, e := m.storage(true)
	if e != nil {
		return e
	}
	defer d.Close()
	data, e := json.Marshal(s)
	if e != nil || len(data) > 256<<10 {
		return unsafe
	}
	if e = atomicBytes(d, stateFile, data); e == nil {
		m.show(s)
	}
	return e
}
func (m *Manager) show(s state) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.st.Phase == "downloading" && s.Phase != "downloading" {
		m.dlDone.Store(0)
		m.dlTotal.Store(0)
	}
	m.st = s
}
func (m *Manager) snapshot() (state, config.UpdateSettings) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.st, m.cfg
}
func (m *Manager) SetApplyGuard(f func() func())                                   { m.guard = f }
func (m *Manager) SetEngine(f func(context.Context, string, string, string) error) { m.engine = f }
func (m *Manager) SetEngineVersion(f func() string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.engineVersion = f
}
func (m *Manager) runtimeVersion() string {
	m.mu.RLock()
	read := m.engineVersion
	m.mu.RUnlock()
	if read != nil {
		if v := read(); config.ReleaseVersion(v) {
			return v
		}
	}
	return ""
}

func (m *Manager) canUpgradeEngine(doc manifest, s state, current, image string) bool {
	trial, err := engine.ReadTrial(m.root)
	return err == nil && !trial.Blocked(doc.EngineImage) && m.mode == "native" && !m.service && engine.ReleaseEngine == "" && m.engine != nil &&
		(s.Phase == "idle" || s.Phase == "available" || s.Phase == "ready") && s.Error == "" &&
		!s.blocked(doc.Version) && (doc.Version == m.current || newer(doc.Version, m.current)) &&
		image != doc.EngineImage && newer(doc.EngineVersion, current)
}

const manualInstallHint = "The engine digest changed. Verify the matching release ZIP and follow docs/INSTALL.md to replace the gateway while keeping data."

func manualInstall(doc manifest) bool {
	return engine.ReleaseEngine != "" && doc.EngineImage != engine.ReleaseEngine
}

func (m *Manager) Status() map[string]any {
	// Sample the phase and its attempt together. The stream never takes mu.
	m.mu.RLock()
	s, c := m.st, m.cfg
	done, total := m.dlDone.Load(), max(m.dlTotal.Load(), 0)
	image, mode, isService := projectedImage(m.image), m.mode, m.service
	m.mu.RUnlock()
	out := map[string]any{"mode": mode, "state": "idle", "current_version": m.current, "channel": c.Channel, "enabled": c.Enabled, "auto_download": c.AutoDownload, "auto_apply": c.AutoApply, "check_interval_minutes": c.CheckIntervalMinutes, "latest_version": "", "dismissed_version": c.DismissedVersion, "notes_url": "", "notes_summary": "", "checked_at": "", "staged_sha256": "", "last_error": "", "upgrade_hint": "", "current_engine_image": image}
	current := m.runtimeVersion()
	if trial, err := engine.ReadTrial(m.root); err != nil {
		out["engine_result"] = "update_engine_rollback_failed"
	} else if trial.Result != "" {
		out["engine_result"] = trial.Result
		out["engine_result_version"] = trial.Version
	}
	out["current_engine_version"] = current
	out["engine_locked"] = engine.ReleaseEngine != ""
	out["signing_key_configured"] = m.configured()
	if !m.configured() && s.Error != "unsafe_home" && s.Error != "settings" && s.Error != "storage" {
		out["last_error"] = "signing_key_unconfigured"
		if c.Enabled {
			out["state"] = "error"
		}
		return out
	}
	if mode == "notify_only" {
		out["upgrade_hint"] = adminHint
		if isService {
			out["upgrade_hint"] = ServiceHint
		}
	}
	switch s.Phase {
	case "idle", "checking", "downloading", "available", "ready", "applying", "rolled_back", "error":
		out["state"] = s.Phase
	}
	if s.Phase == "downloading" {
		done = min(max(done, 0), total)
		pct := 0
		if total > 0 {
			pct = int(done * 100 / total) // signed sizes are bounded by maxArtifact
		}
		out["download_bytes"], out["download_total"], out["download_percent"] = done, total, pct
	}
	switch s.Error {
	case "unsafe_home", "settings", "storage", "manifest", "verification", "download", "apply", "health", "version_blocked", "rollback":
		out["last_error"] = s.Error
	}
	if _, e := time.Parse(time.RFC3339, s.Checked); e == nil {
		out["checked_at"] = s.Checked
	}
	if config.ReleaseVersion(s.LastGood) {
		out["last_successful_version"] = s.LastGood
	}
	if n := len(s.Failed); n > 0 && config.ReleaseVersion(s.Failed[n-1]) {
		out["failed_version"] = s.Failed[n-1]
	}
	if doc, e := m.verify(s.Signed, c.Channel); e == nil {
		out["latest_version"] = doc.Version
		if !isService && (config.ExternalEngine(m.root) || os.Getenv("SEENZUS_GATEWAY_CONTAINER") == "1") {
			out["upgrade_hint"] = containerHint(doc.Version)
		}
		out["notes_url"] = doc.NotesURL
		out["notes_summary"] = doc.NotesSummary
		if mode == "native" && (s.Phase == "available" || s.Phase == "ready") && manualInstall(doc) {
			out["state"] = "available"
			out["manual_install_required"] = true
			out["upgrade_hint"] = manualInstallHint
		} else if s.Phase == "ready" {
			out["staged_sha256"] = doc.Targets[target].SHA
		}
		if doc.EngineImage != "" {
			out["engine_image"] = doc.EngineImage
			out["latest_engine_version"] = doc.EngineVersion
			out["engine_update_available"] = newer(doc.EngineVersion, current) && image != doc.EngineImage
			out["engine_apply_allowed"] = c.Enabled && m.canUpgradeEngine(doc, s, current, image)
		}
	}
	return out
}
func failure(code string) error {
	return config.NewError(4, "update_"+code, "Update unavailable. Check update status and retry.")
}
func invalid() error {
	return config.NewError(2, "invalid_update", "Review the update options and version.")
}
func (m *Manager) fail(s state, code string) error {
	s.Phase = "error"
	s.Error = code
	if m.unsafeHome {
		m.show(s)
		return failure(code)
	}
	if m.save(s) != nil {
		s.Error = "storage"
		m.show(s)
	}
	return failure(s.Error)
}
func (s state) blocked(version string) bool {
	for _, v := range s.Failed {
		if v == version {
			return true
		}
	}
	return false
}
func (m *Manager) check(ctx context.Context, download bool) error {
	if !m.configured() {
		return missingKey()
	}
	key := "check"
	if _, c := m.snapshot(); download && !c.AutoDownload {
		key = "download"
	}
	_, err, _ := m.group.Do(key, func() (any, error) {
		m.op.Lock()
		defer m.op.Unlock()
		s, c := m.snapshot()
		if !c.Enabled || s.Phase == "applying" {
			return nil, failure("disabled")
		}
		s.Checked = time.Now().UTC().Format(time.RFC3339)
		s.Error = ""
		s.Phase = "checking"
		s.Signed = proof{}
		m.show(s)
		p, e := m.fetch(ctx, c)
		if e != nil {
			return nil, m.fail(s, "manifest")
		}
		doc, e := m.verify(p, c.Channel)
		if e != nil {
			return nil, m.fail(s, "verification")
		}
		s.Phase = "idle"
		if s.blocked(doc.Version) {
			s.Phase = "rolled_back"
			s.Error = "version_blocked"
		} else if newer(doc.Version, m.current) {
			s.Signed = p
			s.Phase = "available"
			if m.mode == "native" && !manualInstall(doc) && (c.AutoDownload || download) {
				m.dlTotal.Store(doc.Targets[target].Size)
				m.dlDone.Store(0)
				s.Phase = "downloading"
				m.show(s)
				if e = m.download(ctx, doc); e != nil {
					return nil, m.fail(s, "download")
				}
				s.Phase = "ready"
			}
		} else if doc.Version == m.current {
			s.Signed = p
		}
		if m.unsafeHome {
			s.Error = "unsafe_home"
			m.show(s)
			return nil, nil
		}
		if m.save(s) != nil {
			return nil, m.fail(s, "storage")
		}
		return nil, nil
	})
	return err
}
func (m *Manager) Check(ctx context.Context) error { return m.check(ctx, false) }
func (m *Manager) configure(action string, args map[string]any) error {
	s, c := m.snapshot()
	if s.Phase == "applying" || len(args) == 0 {
		return invalid()
	}
	if action == "dismiss" {
		doc, e := m.verify(s.Signed, c.Channel)
		if e != nil || doc.Version != args["version"] || !newer(doc.Version, m.current) || len(args) != 1 {
			return invalid()
		}
		c.DismissedVersion = doc.Version
	} else {
		for k, v := range args {
			switch k {
			case "enabled", "auto_download", "auto_apply":
				b, ok := v.(bool)
				if !ok {
					return invalid()
				}
				switch k {
				case "enabled":
					c.Enabled = b
				case "auto_download":
					c.AutoDownload = b
				case "auto_apply":
					c.AutoApply = b
				}
			case "channel":
				if v != "stable" && v != "beta" {
					return invalid()
				}
				c.Channel = v.(string)
			case "check_interval_minutes":
				n, ok := v.(int)
				if !ok {
					f, ok := v.(float64)
					if !ok || float64(int(f)) != f {
						return invalid()
					}
					n = int(f)
				}
				if n < 15 || n > 10080 {
					return invalid()
				}
				c.CheckIntervalMinutes = n
			default:
				return invalid()
			}
		}
	}
	if err := config.Update(m.root, func(set *config.Settings) { set.Update = c }); err != nil {
		return failure("settings")
	}
	m.mu.Lock()
	if c.Enabled && !m.cfg.Enabled {
		m.init()
		s = m.st
	}
	if !c.Enabled || m.cfg.Channel != c.Channel {
		s.Signed = proof{}
		s.Phase = "idle"
		s.Error = ""
	}
	m.cfg = c
	m.st = s
	m.mu.Unlock()
	select {
	case m.reset <- struct{}{}:
	default:
	}
	if !c.Enabled || m.unsafeHome {
		return nil
	}
	if m.save(s) != nil {
		return failure("storage")
	}
	return nil
}
func (m *Manager) Do(ctx context.Context, action string, args map[string]any) (any, error) {
	if m.service && (action == "apply" || action == "rollback") {
		return nil, ServiceUpdateError()
	}
	switch action {
	case "status":
		return m.Status(), nil
	case "check":
		for k, v := range args {
			if _, ok := v.(bool); k != "download" || !ok {
				return nil, invalid()
			}
		}
		if err := m.check(ctx, args["download"] == true); err != nil {
			return nil, err
		}
		return m.Status(), nil
	}
	if !m.op.TryLock() {
		return nil, failure("busy")
	}
	defer m.op.Unlock()
	switch action {
	case "dismiss", "config":
		if e := m.configure(action, args); e != nil {
			return nil, e
		}
		return m.Status(), nil
	case "apply", "rollback":
		for k, v := range args {
			if (k == "version" || k == "engine_version" && args["engine"] == true) && action == "apply" {
				if _, ok := v.(string); !ok {
					return nil, invalid()
				}
				continue
			}
			if _, ok := v.(bool); !ok || k != "yes" && k != "dry_run" && !(k == "engine" && action == "apply") {
				return nil, invalid()
			}
		}
		if args["yes"] != true && args["dry_run"] != true {
			return nil, config.NewError(3, "confirmation_required", "Confirm the update with --yes or preview it with --dry-run.")
		}
		return m.apply(ctx, args, action == "rollback")
	}
	return nil, invalid()
}
func (m *Manager) Wake() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.cfg.Enabled || time.Since(m.lastWake) < time.Minute {
		return
	}
	m.lastWake = time.Now()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *Manager) Healthy() {
	select {
	case m.healthy <- struct{}{}:
	default:
	}
}
func (m *Manager) Run(ctx context.Context) {
	defer m.transport.CloseIdleConnections()
	if !m.service && HasPending(m.root) && !m.confirm(ctx) {
		return
	}
	for ctx.Err() == nil {
		s, c := m.snapshot()
		if !c.Enabled || !m.configured() {
			select {
			case <-ctx.Done():
				return
			case <-m.reset:
				continue
			}
		}
		interval := time.Duration(c.CheckIntervalMinutes) * time.Minute
		if interval < 15*time.Minute {
			interval = 6 * time.Hour
		}
		wait := interval - interval/10 + rand.N(interval/5)
		if t, e := time.Parse(time.RFC3339, s.Checked); e != nil || time.Since(t) >= interval {
			wait = 30*time.Second + rand.N(60*time.Second)
		} else if elapsed := time.Since(t); elapsed > 0 {
			wait -= elapsed
			if wait < time.Second {
				wait = time.Second
			}
		}
		timer := time.NewTimer(wait)
		automatic := false
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-m.reset:
			timer.Stop()
			continue
		case <-m.wake:
			timer.Stop()
		case <-timer.C:
			automatic = true
		}
		if m.Check(ctx) != nil || m.service || !automatic || !c.AutoApply || !c.AutoDownload {
			continue
		}
		func() {
			if m.guard != nil {
				unlock := m.guard()
				defer unlock()
			}
			if ctx.Err() != nil {
				return
			}
			s, c = m.snapshot()
			if c.AutoApply && c.AutoDownload && c.Enabled && s.Phase == "ready" {
				_, _ = m.Do(ctx, "apply", map[string]any{"yes": true})
			}
		}()
	}
}

// Probe the actual control listener. Only the handler in this process can
// signal healthy; a foreign listener cannot acknowledge a transaction.
// Resolve once and pin the dial to that exact set. A single non-local
// answer invalidates the whole name, including mixed A/AAAA responses.
func (m *Manager) probeIPs(ctx context.Context, host string) ([]net.IPAddr, error) {
	ip := net.ParseIP(host)
	ips := []net.IPAddr{{IP: ip}}
	if ip == nil {
		name := strings.TrimSuffix(host, ".")
		if len(name) > 253 {
			return nil, unsafe
		}
		for _, label := range strings.Split(name, ".") {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return nil, unsafe
			}
			for _, c := range label {
				if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
					return nil, unsafe
				}
			}
		}
		lookup := m.lookup
		if lookup == nil {
			lookup = net.DefaultResolver.LookupIPAddr
		}
		var err error
		ips, err = lookup(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, unsafe
		}
	}
	var local []net.Addr
	for _, a := range ips {
		if a.Zone != "" || a.IP.IsUnspecified() || a.IP.IsMulticast() {
			return nil, unsafe
		}
		if a.IP.IsLoopback() {
			continue
		}
		if os.Getenv("SEENZUS_GATEWAY_TLS_CERT") == "" {
			return nil, unsafe
		}
		if local == nil {
			var err error
			local, err = net.InterfaceAddrs()
			if err != nil {
				return nil, unsafe
			}
		}
		found := false
		for _, addr := range local {
			if n, ok := addr.(*net.IPNet); ok && n.IP.Equal(a.IP) {
				found = true
				break
			}
		}
		if !found {
			return nil, unsafe
		}
	}
	return ips, nil
}

func (m *Manager) probe(ctx context.Context, addr, version string) bool {
	host, port, e := net.SplitHostPort(addr)
	if e != nil {
		return false
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	} else if host == "::" {
		host = "::1"
	}
	timeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return false
	}
	ips, err := m.probeIPs(timeout, host)
	if err != nil {
		return false
	}
	scheme := "http"
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		for _, a := range ips {
			conn, e := dialer.DialContext(ctx, "tcp", net.JoinHostPort(a.IP.String(), port))
			if e == nil {
				return conn, nil
			}
		}
		return nil, unsafe
	}}
	if file := os.Getenv("SEENZUS_GATEWAY_TLS_CERT"); file != "" {
		// Only for the gateway's own listener. A local certificate may have
		// the public DNS name rather than the loopback address in its SANs.
		raw, err := os.ReadFile(file)
		if err != nil {
			return false
		}
		block, _ := pem.Decode(raw)
		if block == nil {
			return false
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return false
		}
		scheme = "https"
		// The listener may present a DNS certificate on a numeric address.
		// Replace name/CA verification with an exact local leaf pin only.
		tr.TLSClientConfig = &tls.Config{
			ServerName:         host,
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // VerifyPeerCertificate always checks the leaf.
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				now := time.Now()
				if len(raw) == 0 || !bytes.Equal(raw[0], cert.Raw) || now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
					return unsafe
				}
				return nil
			},
		}
	}
	req, e := http.NewRequestWithContext(timeout, "GET", scheme+"://"+net.JoinHostPort(host, port)+"/api/v1/health", nil)
	if e != nil {
		return false
	}
	if res, e := (&http.Client{Timeout: 2 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req); e == nil {
		defer res.Body.Close()
		var h struct {
			Ready   bool
			Version string
		}
		return res.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&h) == nil && h.Ready && h.Version == version
	}
	return false
}
