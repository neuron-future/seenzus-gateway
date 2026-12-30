// Package config owns the gateway's local state and credential storage.
package config

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

type Fault struct {
	Exit          int
	Code, Message string
}

func (f *Fault) Error() string                      { return f.Message }
func NewError(exit int, code, message string) error { return &Fault{exit, code, message} }

// BuildVersion is shared by the CLI, pairing requests and MQTT presence.
var BuildVersion = "0.4.0"

type Settings struct {
	Backend      string         `json:"runtime_backend,omitempty"`
	Generation   string         `json:"runtime_generation,omitempty"`
	Initializing bool           `json:"initializing,omitempty"`
	DaemonInitID string         `json:"daemon_init_id,omitempty"`
	InstallID    string         `json:"install_id"`
	Update       UpdateSettings `json:"update"`
	EngineImage  string         `json:"engine_image,omitempty"`
	DockerTarget string         `json:"docker_target,omitempty"` // Digest of the approved local endpoint and daemon ID.
	Language     string         `json:"language,omitempty"`
	MachineName  string         `json:"machine_name,omitempty"`
	// UI hint only. Both fresh and legacy roots require the same host approval.
	OwnerSetup bool     `json:"owner_setup,omitempty"`
	Listen     string   `json:"listen"`
	EnginePort int      `json:"engine_port"`
	BrokerPort int      `json:"broker_port"`
	Connectors []string `json:"connectors"`
	Desired    bool     `json:"desired_running"`
	// Only a local edit of config.json sets this. No API, agent, remote
	// command or restored backup can.
	OfferDeferred bool `json:"offer_deferred_integrations,omitempty"`
	// SeenzusTip records that the one-time suggestion to connect seenzus was
	// shown, or that the user declined it.
	SeenzusTip string `json:"seenzus_tip,omitempty"`
	// A restored gateway can have companions running with the engine stopped.
	ResumeServices []string `json:"resume_services,omitempty"`
}

func Home() (string, error) {
	if v := os.Getenv("SEENZUS_GATEWAY_HOME"); v != "" {
		return filepath.Abs(v)
	}
	dir, e := os.UserConfigDir()
	if e != nil {
		return "", e
	}
	return filepath.Join(dir, "seenzus-gateway"), nil
}
func Random() (string, error) {
	var b [32]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", e
	}
	return hex.EncodeToString(b[:]), nil
}

func RestrictDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	s, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !s.IsDir() || s.Mode()&os.ModeSymlink != 0 {
		return errors.New("private directory must be a real directory")
	}
	return protect(dir)
}

func acquire(root, name string, fn func() error) error {
	lock := flock.New(filepath.Join(root, "."+name+".lock"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ok, e := lock.TryLockContext(ctx, 30*time.Millisecond)
	if e != nil {
		return e
	}
	if !ok {
		return errors.New("configuration busy")
	}
	defer lock.Unlock()
	return fn()
}

func load(path string, dst any) error {
	data, e := ReadManagedFile(path)
	if e != nil {
		return e
	}
	return json.Unmarshal(data, dst)
}
func atomicJSON(path string, v any) error {
	return atomicJSONWithSync(path, v, syncDirectory)
}

// The caller may publish a dependent file in a different directory only
// after this returns successfully. A sync error after replacement does not
// imply that the old contents are still visible.
func atomicJSONWithSync(path string, v any, syncDir func(string) error) error {
	return atomicJSONWithBarriers(path, v, (*os.File).Sync, syncDir)
}

func atomicJSONWithBarriers(path string, v any, syncFile func(*os.File) error, syncDir func(string) error) error {
	return publishJSON(path, v, syncFile, syncDir, replaceJSON)
}

func publishJSON(path string, v any, syncFile func(*os.File) error, syncDir func(string) error, replace func(string, string) error) error {
	data, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	tmp, e := os.CreateTemp(filepath.Dir(path), ".write-")
	if e != nil {
		return e
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, e = tmp.Write(append(data, '\n')); e == nil {
		e = syncFile(tmp)
	}
	ce := tmp.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	if e = replace(name, path); e != nil {
		return e
	}
	return syncDir(filepath.Dir(path))
}

func privatePath(root, name string) (string, error) {
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, "/\\:") || name == "." || name == ".." {
		return "", errors.New("invalid credential name")
	}
	return filepath.Join(root, "private", name), nil
}
func ReadPrivate(root, name string, dst any) error {
	path, e := privatePath(root, name)
	if e != nil {
		return e
	}
	return load(path, dst)
}
func WritePrivate(root, name string, v any) error {
	return writePrivate(root, name, v, syncDirectory)
}

// SyncPrivate re-establishes both publication barriers after reading a
// private record. A failed directory sync can leave the rename visible
// even to a restarted process. Callers must serialize reads and writes.
func SyncPrivate(root string) error {
	if err := syncDirectory(filepath.Join(root, "private")); err != nil {
		return err
	}
	return syncDirectory(root)
}

func writePrivate(root, name string, v any, syncDir func(string) error) error {
	path, e := privatePath(root, name)
	if e != nil {
		return e
	}
	if e = RestrictDir(filepath.Dir(path)); e != nil {
		return e
	}
	if e = atomicJSONWithSync(path, v, syncDir); e != nil {
		return e
	}
	// Persist the private/ entry itself, including when another caller just
	// created it or a previous attempt failed before syncing its parent.
	return syncDir(filepath.Dir(filepath.Dir(path)))
}
func Load(root string) (Settings, error) {
	s := Settings{Update: DefaultUpdate()}
	e := load(filepath.Join(root, "config.json"), &s)
	if e == nil {
		e = validateUpdates(s)
	}
	if e == nil && s.Language != "" {
		language, ok := NormalizeLanguage(s.Language)
		if !ok {
			return s, errors.New("unsupported gateway language")
		}
		s.Language = language
	}
	if e == nil && (s.Listen == "" || s.EnginePort < 1 || s.EnginePort > 65535 || s.BrokerPort < 1 || s.BrokerPort > 65535) {
		return s, errors.New("invalid gateway settings")
	}
	return s, e
}
func Update(root string, edit func(*Settings)) error {
	return acquire(root, "settings", func() error {
		s, e := Load(root)
		if e != nil {
			return e
		}
		edit(&s)
		if e = validateUpdates(s); e != nil {
			return e
		}
		return atomicJSON(filepath.Join(root, "config.json"), s)
	})
}

// EnsureInstallID migrates a restored pre-v2 gateway under the settings lock.
func EnsureInstallID(root string) error {
	return Update(root, func(s *Settings) {
		if s.InstallID == "" {
			s.InstallID = "seenzus-gateway-" + rand.Text()
		}
	})
}
func UpdateConnectors(root string, bindings []string) error {
	return Update(root, func(s *Settings) { s.Connectors = append([]string{}, bindings...) })
}

type Auth struct {
	Admin string `json:"admin"`
	Read  string `json:"read_only"`
}

func Init(root string, defaults Settings) error {
	return initialize(root, defaults, "", true)
}

// InitInstall can finish a partially published first install only when the
// installer holds the matching reservation. Completed roots never re-key.
func InitInstall(root string, defaults Settings, reservation string) error {
	return initialize(root, defaults, reservation, false)
}

// A direct daemon/Compose first boot publishes its own reservation together
// with settings. It cannot finish an installer's interrupted transaction.
func initialize(root string, defaults Settings, reservation string, direct bool) error {
	owns := func(s Settings) bool {
		if !s.Initializing || s.InstallID == "" {
			return false
		}
		if direct {
			return s.DaemonInitID == s.InstallID
		}
		return s.DaemonInitID == "" && reservation == s.InstallID
	}
	// Refuse broad or already populated directories before applying owner-only permissions.
	abs, e := filepath.Abs(root)
	if e != nil {
		return e
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return errors.New("select a dedicated seenzus-gateway data directory")
	}
	if state, err := os.Lstat(abs); err == nil && !state.IsDir() {
		return errors.New("select a real gateway directory")
	}
	if _, err := os.Stat(filepath.Join(abs, ".seenzus-gateway-restore")); err == nil {
		return NewError(4, "restore_pending", "Gateway restore is in progress.")
	}
	if existing, err := Load(abs); err == nil {
		if existing.Initializing && !owns(existing) {
			return errors.New("resume the original gateway installation")
		}
		var auth Auth
		if err = ReadPrivate(abs, "daemon.json", &auth); err == nil {
			if auth.Admin == "" || auth.Read == "" || auth.Admin == auth.Read {
				return errors.New("invalid daemon credential store")
			}
			if existing.Initializing || existing.Language == "" || existing.InstallID == "" {
				return Update(abs, func(s *Settings) {
					if owns(*s) {
						s.Initializing, s.DaemonInitID = false, ""
					}
					if s.InstallID == "" {
						s.InstallID = "seenzus-gateway-" + rand.Text()
					}
					if s.Language == "" {
						s.Language = defaultLanguage()
					}
				})
			}
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		} else if !owns(existing) {
			return errors.New("restore the original gateway authorization")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else {
		entries, e := os.ReadDir(abs)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		for _, v := range entries {
			// A trusted installer can provide one pending approval, never a password.
			if v.Name() == ownerFile {
				if _, err := provisionOwner(abs, ""); err != nil {
					return err
				}
				continue
			}
			if v.Name() == "web-lan.json" && v.Type().IsRegular() {
				continue
			}
			// The standalone Compose stack mounts only the engine's subdirectory
			// into the control volume before the first gateway initialization.
			if ExternalEngine(abs) && v.Name() == "engine" && v.IsDir() {
				continue
			}
			if v.Name() != ".settings.lock" && v.Name() != "config.json" {
				// A concurrent initializer may have published its settings since Load.
				if _, err := Load(abs); err == nil {
					break
				}
				return errors.New("select an empty seenzus-gateway data directory")
			}
		}
	}
	if e = RestrictDir(abs); e != nil {
		return e
	}
	return acquire(abs, "settings", func() error {
		if _, err := os.Stat(filepath.Join(abs, ".seenzus-gateway-restore")); err == nil {
			return NewError(4, "restore_pending", "Gateway restore is in progress.")
		}
		existing, e := Load(abs)
		fresh := errors.Is(e, os.ErrNotExist)
		if e == nil && !owns(existing) {
			// Another initializer may have completed while we waited for the lock.
			var auth Auth
			if ReadPrivate(abs, "daemon.json", &auth) == nil && auth.Admin != "" && auth.Read != "" && auth.Admin != auth.Read && !existing.Initializing {
				return nil
			}
			return errors.New("restore the original gateway authorization")
		}
		if fresh {
			defaults.InstallID = "seenzus-gateway-" + rand.Text()
			defaults.Initializing, defaults.DaemonInitID = true, ""
			if direct {
				defaults.DaemonInitID = defaults.InstallID
			} else if reservation != "" {
				defaults.InstallID = reservation
			} else {
				return errors.New("missing first-install reservation")
			}
			defaults.OwnerSetup = true
			if defaults.Language == "" {
				defaults.Language = defaultLanguage()
			} else if lang, ok := NormalizeLanguage(defaults.Language); ok {
				defaults.Language = lang
			} else {
				return errors.New("unsupported gateway language")
			}
			if defaults.Connectors == nil {
				defaults.Connectors = []string{}
			}
			if ExternalEngine(abs) {
				defaults.Desired = true
			}
			if defaults.Update == (UpdateSettings{}) {
				defaults.Update = DefaultUpdate()
			}
			if e = validateUpdates(defaults); e != nil {
				return e
			}
			id, err := provisionOwner(abs, defaults.InstallID)
			if err != nil {
				return err
			}
			if id != "" && id != defaults.InstallID {
				// A direct boot can resume a seed activated before config.json
				// was published. An installer must match its own receipt.
				if !direct {
					return errors.New("owner approval belongs to a different installation")
				}
				defaults.InstallID, defaults.DaemonInitID = id, id
			}
			e = atomicJSON(filepath.Join(abs, "config.json"), defaults)
		}
		if e != nil {
			return e
		}
		var auth Auth
		e = ReadPrivate(abs, "daemon.json", &auth)
		switch {
		case e == nil:
			if auth.Admin == "" || auth.Read == "" || auth.Admin == auth.Read {
				return errors.New("invalid daemon credential store")
			}
		case !errors.Is(e, os.ErrNotExist):
			return e
		default:
			if auth.Admin, e = Random(); e != nil {
				return e
			}
			if auth.Read, e = Random(); e != nil {
				return e
			}
			if e = WritePrivate(abs, "daemon.json", auth); e != nil {
				return e
			}
		}
		if fresh {
			existing = defaults
		}
		existing.Initializing, existing.DaemonInitID = false, ""
		return atomicJSON(filepath.Join(abs, "config.json"), existing)
	})
}

type Target struct {
	URL string `json:"url"`
	ID  string `json:"credential_id,omitempty"`
}
type targetCredential struct {
	Token string `json:"token"`
	URL   string `json:"url,omitempty"`
}

func targetFile(name string, t Target) (string, error) {
	if t.ID == "" {
		// Older stores named the credential after the target.
		return "target-" + name + ".json", nil
	}
	id, err := hex.DecodeString(t.ID)
	if err != nil || len(id) != 32 || t.ID != strings.ToLower(t.ID) {
		return "", errors.New("invalid target credential identifier")
	}
	return "remote-" + t.ID + ".json", nil
}

func TargetToken(root, name string, targets Targets) (string, error) {
	target, ok := targets.Entries[name]
	if !ok {
		return "", NewError(2, "unknown_target", "Target does not exist.")
	}
	// The caller may have read the list before another CLI changed a target.
	// Under the same lock as mutation, verify the exact URL/ID it will use.
	var token string
	err := WithTargetLock(root, func() error {
		current, e := LoadTargets(root)
		if e != nil {
			return e
		}
		saved, exists := current.Entries[name]
		if !exists || saved != target {
			return NewError(3, "target_changed", "The target changed. Select it again before sending credentials.")
		}
		if target.ID == "" {
			for key := range current.Entries {
				if key != name && strings.EqualFold(key, name) {
					return NewError(3, "ambiguous_credential", "Remove the conflicting legacy targets and add them again.")
				}
			}
		}
		file, e := targetFile(name, target)
		if e != nil {
			return e
		}
		var cred targetCredential
		if e = ReadPrivate(root, file, &cred); e != nil || cred.Token == "" || (target.ID != "" || cred.URL != "") && cred.URL != target.URL {
			return NewError(3, "authorization_required", "The saved target credential is unavailable. Remove and add the target again.")
		}
		token = cred.Token
		return nil
	})
	return token, err
}

type Targets struct {
	Active  string            `json:"active"`
	Entries map[string]Target `json:"targets"`
}

func LoadTargets(root string) (Targets, error) {
	t := Targets{Active: "local", Entries: map[string]Target{}}
	e := load(filepath.Join(root, "targets.json"), &t)
	if errors.Is(e, os.ErrNotExist) {
		e = nil
	}
	if t.Entries == nil {
		t.Entries = map[string]Target{}
	}
	return t, e
}

// Revoke all files with the removed target's legacy, case-insensitive name
// before publishing the new index. Until publication the old index still
// denies ambiguous lookups, even if this process stops midway through.
func revokeLegacyTargetNames(root, name string, t Targets) error {
	for key, other := range t.Entries {
		if other.ID != "" || !strings.EqualFold(key, name) {
			continue
		}
		file, err := targetFile(key, other)
		if err != nil {
			return err
		}
		if err = removeTargetFile(root, file); err != nil {
			return err
		}
		if key != name {
			// A survivor has no credential until the user binds it to its URL.
			// Restoring an old file under its name cannot authorize this ID.
			other.ID, err = Random()
			if err != nil {
				return err
			}
			t.Entries[key] = other
		}
	}
	return nil
}
func removeTargetFile(root, file string) error {
	p, err := privatePath(root, file)
	if err != nil {
		return err
	}
	if err = os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func ChangeTarget(root, action, name, address, token string) error {
	return changeTarget(root, action, name, address, token, func(t Targets) error { return atomicJSON(filepath.Join(root, "targets.json"), t) })
}

func changeTarget(root, action, name, address, token string, persist func(Targets) error) error {
	if name == "" || len(name) > 64 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		return NewError(2, "invalid_target", "Use a target name containing letters, digits, underscore or hyphen.")
	}
	return acquire(root, "targets", func() error {
		t, e := LoadTargets(root)
		if e != nil {
			return e
		}
		entry, exists := t.Entries[name]
		var file string
		switch action {
		case "add":
			conflict := strings.EqualFold(name, "local")
			for key := range t.Entries {
				if strings.EqualFold(key, name) {
					conflict = true
					break
				}
			}
			if conflict {
				return NewError(2, "target_exists", "Target name is already in use.")
			}
			if ValidateURL(address) != nil {
				return NewError(2, "invalid_target", "Invalid target address.")
			}
			if token == "" {
				return NewError(3, "authorization_required", "Supply the gateway bearer token through stdin or a protected data file.")
			}
			entry = Target{URL: address}
			if entry.ID, e = Random(); e != nil {
				return e
			}
			if file, e = targetFile(name, entry); e != nil {
				return e
			}
			if e = WritePrivate(root, file, targetCredential{Token: token, URL: address}); e != nil {
				return e
			}
			t.Entries[name] = entry
		case "use":
			if !exists && name != "local" {
				return NewError(2, "unknown_target", "Target does not exist.")
			}
			t.Active = name
		case "remove":
			if name == "local" || !exists {
				return NewError(2, "unknown_target", "Select an existing named target.")
			}
			if file, e = targetFile(name, entry); e != nil {
				return e
			}
			if e = revokeLegacyTargetNames(root, name, t); e != nil {
				return e
			}
			delete(t.Entries, name)
			if t.Active == name {
				t.Active = "local"
			}
		default:
			return fmt.Errorf("invalid target operation")
		}
		if e = persist(t); e != nil {
			if action == "add" {
				p, _ := privatePath(root, file)
				_ = os.Remove(p)
			}
			return e
		}
		if action == "remove" && entry.ID != "" {
			return removeTargetFile(root, file)
		}
		return nil
	})
}
