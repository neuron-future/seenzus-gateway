// Package backup creates authenticated local snapshots of the gateway's durable state.
package backup

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type Manager struct {
	root, deploy string
	stop, start  func(context.Context) error
	// PrepareRestore adjusts authenticated staged data after the gateway stops
	// and before any live paths move or a committed marker can exist.
	PrepareRestore func(stagingRoot string) error
	mu             sync.Mutex
}

func New(root, deploy string, stop, start func(context.Context) error) *Manager {
	return &Manager{root: root, deploy: deploy, stop: stop, start: start}
}

type Info struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Bytes   int64     `json:"bytes"`
	File    string    `json:"file"`
}

const stamp = "20060102T150405Z"
const recoveryTimeout = 5 * time.Minute

var namePattern = regexp.MustCompile(`^([0-9]{8}T[0-9]{6}Z-[0-9a-f]{16})\.([0-9a-f]{64})\.tar\.gz$`)
var idPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{16}$`)

// Do serializes operations for a gateway. The daemon additionally quiesces other
// configuration writers while it calls create or restore.
func (m *Manager) Do(ctx context.Context, action string, args map[string]any) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if filepath.Clean(m.deploy) != filepath.Join(m.root, "deploy") {
		return nil, errors.New("backup requires the active deployment in the data directory")
	}
	dir := filepath.Join(m.root, "backups")
	if _, err := os.Lstat(dir); err == nil {
		if err = plainDir(dir); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	switch action {
	case "list":
		return m.list()
	case "create":
		if dry, _ := args["dry_run"].(bool); dry {
			return map[string]any{"dry_run": true, "includes": managed}, nil
		}
		return m.create(ctx)
	case "restore":
		id, _ := args["id"].(string)
		if !idPattern.MatchString(id) {
			return nil, config.NewError(2, "invalid_backup", "provide an ID from backup list")
		}
		dry, _ := args["dry_run"].(bool)
		if yes, _ := args["yes"].(bool); !dry && !yes {
			return nil, config.NewError(2, "confirmation_required", "restore replaces gateway data; use --yes to confirm")
		}
		if dry {
			return m.restore(ctx, id, true)
		}
		var result any
		err := config.WithOwnerLock(m.root, func() error {
			var e error
			result, e = m.restore(ctx, id, false)
			return e
		})
		return result, err
	default:
		return nil, config.NewError(2, "invalid_action", "unknown backup action")
	}
}

func plainDir(p string) error {
	st, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return errors.New("expected a local directory")
	}
	return nil
}

func regular(p string) (*os.File, error) {
	before, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("expected a regular backup file")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		f.Close()
		return nil, errors.New("backup file changed during open")
	}
	return f, nil
}

func (m *Manager) list() ([]Info, error) {
	items := []Info{}
	entries, err := os.ReadDir(filepath.Join(m.root, "backups"))
	if errors.Is(err, os.ErrNotExist) {
		return items, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		match := namePattern.FindStringSubmatch(e.Name())
		if match == nil || !e.Type().IsRegular() {
			continue
		}
		date, err := time.Parse(stamp, strings.Split(match[1], "-")[0])
		if err != nil {
			continue
		}
		st, err := e.Info()
		if err != nil {
			return nil, err
		}
		items = append(items, Info{match[1], date, st.Size(), e.Name()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID > items[j].ID })
	return items, nil
}

func key(dir string, create bool) ([]byte, error) {
	p := filepath.Join(dir, ".signing-key")
	f, err := regular(p)
	if err == nil {
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 33))
		if err != nil || len(b) != 32 {
			return nil, errors.New("backup signing key is invalid")
		}
		return b, nil
	}
	if !create || !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("backup signing key unavailable; migrate the entire private backups directory")
	}
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return nil, err
	}
	// Publish after the entire key is durable. There is only one writer (daemon).
	tmp, err := os.CreateTemp(dir, ".new-key-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Sync()
	}
	err = errors.Join(err, tmp.Close())
	if err != nil {
		return nil, err
	}
	if err = os.Link(tmp.Name(), p); err != nil {
		if errors.Is(err, os.ErrExist) {
			return key(dir, false)
		}
		return nil, err
	}
	return b, nil
}

func (m *Manager) create(ctx context.Context) (Info, error) {
	var result Info
	dir := filepath.Join(m.root, "backups")
	if err := config.RestrictDir(dir); err != nil {
		return result, err
	}
	signing, err := key(dir, true)
	if err != nil {
		return result, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	var nonce [8]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return result, err
	}
	id := now.Format(stamp) + "-" + hex.EncodeToString(nonce[:])
	mac := hmac.New(sha256.New, signing)
	fmt.Fprintln(mac, id)
	tmp, err := os.CreateTemp(dir, ".snapshot-")
	if err != nil {
		return result, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err = m.stop(ctx); err != nil {
		return result, errors.Join(err, m.restart(ctx))
	}
	packErr := pack(ctx, m.root, io.MultiWriter(tmp, mac))
	restartErr := m.restart(ctx)
	if err = errors.Join(packErr, restartErr); err != nil {
		return result, err
	}
	if err = tmp.Sync(); err != nil {
		return result, err
	}
	st, err := tmp.Stat()
	if err != nil {
		return result, err
	}
	if err = tmp.Close(); err != nil {
		return result, err
	}
	name := id + "." + hex.EncodeToString(mac.Sum(nil)) + ".tar.gz"
	if err = os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return result, err
	}
	return Info{id, now, st.Size(), name}, nil
}

func (m *Manager) restart(ctx context.Context) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryTimeout)
	defer cancel()
	return m.start(recovery)
}
