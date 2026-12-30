// Package agentcfg registers seenzus-gateway in explicitly selected, per-user clients.
package agentcfg

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const (
	skillPath   = ".agents/skills/seenzus-gateway/SKILL.md"
	receiptPath = ".agents/.seenzus-gateway.json"
	lockPath    = ".agents/.seenzus-gateway.lock"
)

var clients = map[string]string{
	"codex":  ".codex/config.toml",
	"claude": ".claude.json",
	"agy":    ".gemini/config/mcp_config.json",
	"cursor": ".cursor/mcp.json",
}

type Options struct {
	Client, Sandbox                  string
	Uninstall, DryRun, Yes, ReadOnly bool
}

type receipt struct {
	SkillSHA256 string
	Clients     map[string]*registration
	Pending     *transaction `json:",omitempty"`
}

// Only store identities and hashes. A client file may contain unrelated secrets.
// An absent file uses "", distinct from the digest of an empty file.
type transaction struct {
	Previous      map[string]*registration
	PreviousSkill string
	Files         map[string][2]string
}

func fingerprint(b []byte) string {
	if b == nil {
		return ""
	}
	return digest(b)
}

// Reconstruct exactly the subset that reached disk under the installer lock.
// Never claim a registration or Skill edited by someone else during downtime.
func (r *receipt) reconcile(root *os.Root) error {
	tx := r.Pending
	if tx == nil {
		return nil
	}
	if tx.Previous == nil || len(tx.Files) == 0 {
		return errConflict
	}
	for key, pair := range tx.Files {
		path := clients[key]
		if key == "skill" {
			path = skillPath
		}
		if path == "" || pair[0] == pair[1] {
			return errConflict
		}
		b, err := read(root, path)
		if err != nil {
			return err
		}
		current := fingerprint(b)
		if current == pair[1] {
			continue
		}
		// A client can save unrelated preferences while we are down.
		// Only the managed member can establish which side was published.
		if current != pair[0] {
			if key == "skill" {
				return errConflict
			}
			matches, err := registrationMatcher(key, b)
			if err != nil {
				return errConflict
			}
			if matches(r.Clients[key]) {
				continue
			}
			if !matches(tx.Previous[key]) {
				return errConflict
			}
		}
		if key == "skill" {
			r.SkillSHA256 = tx.PreviousSkill
		} else if prev := tx.Previous[key]; prev != nil {
			r.Clients[key] = prev
		} else {
			delete(r.Clients, key)
		}
	}
	r.Pending = nil
	return nil
}

func paths(sandbox string) (string, []string, error) {
	if sandbox != "" {
		if !filepath.IsAbs(sandbox) || filepath.Clean(sandbox) != sandbox || !strings.HasPrefix(filepath.Base(sandbox), "seenzus-gateway-m3-") {
			return "", nil, errPath
		}
		actual, err := filepath.EvalSymlinks(sandbox)
		if err != nil || filepath.Clean(sandbox) != actual {
			return "", nil, errPath
		}
		root, err := os.OpenRoot(sandbox)
		if err != nil {
			return "", nil, err
		}
		defer root.Close()
		marker, err := read(root, ".seenzus-gateway-sandbox")
		if err != nil || strings.TrimRight(string(marker), "\r\n") != "isolated-seenzus-gateway-install" || checkPath(root, "user") != nil || checkPath(root, "bin/seenzus-gateway.exe") != nil {
			return "", nil, errPath
		}
		return filepath.Join(sandbox, "user"), []string{filepath.Join(sandbox, "bin", "seenzus-gateway.exe")}, nil
	}
	return userPaths()
}

func digest(b []byte) string {
	hash := sha256.Sum256(b)
	return hex.EncodeToString(hash[:])
}

// Do not make a user's Agent execute a stray file merely because it lives
// under a conventional installation directory.
func validBinary(path string, sandbox bool) bool {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || linked(info) || current == path && !info.Mode().IsRegular() {
			return false
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	if sandbox {
		return true
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return false
	}
	defer root.Close()
	receipt, err := read(root, filepath.Base(path)+".install.json")
	var installed struct{ Binary, SHA256 string }
	if err != nil || json.Unmarshal(receipt, &installed) != nil || installed.Binary != path {
		return false
	}
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return false
	}
	defer f.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, f)
	return err == nil && hex.EncodeToString(hash.Sum(nil)) == installed.SHA256
}

func plan(root *os.Root, opts Options, list []string, server entry) ([]change, error) {
	raw, err := read(root, receiptPath)
	if err != nil {
		return nil, err
	}
	r := receipt{Clients: map[string]*registration{}}
	if raw != nil {
		if json.Unmarshal(raw, &r) != nil || r.Clients == nil || r.Pending == nil && r.SkillSHA256 == "" || r.reconcile(root) != nil {
			return nil, errConflict
		}
		for client, reg := range r.Clients {
			if clients[client] == "" || reg == nil || !filepath.IsAbs(reg.Entry.Command) {
				return nil, errConflict
			}
		}
	}
	var changes []change
	tx := &transaction{Previous: map[string]*registration{}, PreviousSkill: r.SkillSHA256, Files: map[string][2]string{}}
	for _, client := range list {
		prev := r.Clients[client]
		if prev != nil {
			tx.Previous[client] = prev
		}
		if prev == nil && opts.Uninstall {
			continue
		}
		path := clients[client]
		before, err := read(root, path)
		if err != nil {
			return nil, err
		}
		var next *registration
		if !opts.Uninstall {
			next = &registration{Entry: server, NewFile: before == nil || prev != nil && prev.NewFile}
		}
		var result []byte
		if client == "codex" {
			result, err = codex(before, prev, next)
		} else {
			input := before
			if len(bytes.TrimSpace(input)) == 0 {
				input = []byte("{}")
			}
			result, err = editJSON(input, prev, next)
			if err == nil && !json.Valid(result) {
				return nil, errConfig
			}
		}
		if err != nil {
			return nil, err
		}
		if next == nil {
			delete(r.Clients, client)
			if prev.NewFile && (len(result) == 0 || client != "codex" && bytes.Equal(result, []byte("{}"))) {
				result = nil
			}
		} else {
			r.Clients[client] = next
		}
		if !same(before, result) {
			tx.Files[client] = [2]string{fingerprint(before), fingerprint(result)}
			changes = append(changes, change{path: path, before: before, after: result, backup: result != nil})
		}
	}
	if opts.Uninstall && raw == nil {
		return nil, nil
	}
	skill, err := read(root, skillPath)
	if err != nil {
		return nil, err
	}
	if skill != nil && digest(skill) != r.SkillSHA256 {
		return nil, errConflict
	}
	var newSkill, newReceipt []byte
	if len(r.Clients) > 0 {
		newSkill = []byte(gateway.GatewaySkill)
		if opts.Uninstall && skill != nil {
			newSkill = skill
		}
		if newSkill != nil {
			r.SkillSHA256 = digest(newSkill)
		}
		newReceipt, err = json.MarshalIndent(r, "", "  ")
		if err != nil {
			return nil, err
		}
	}
	if !same(skill, newSkill) {
		tx.Files["skill"] = [2]string{fingerprint(skill), fingerprint(newSkill)}
		changes = append(changes, change{path: skillPath, before: skill, after: newSkill})
	}
	if len(changes) > 0 {
		r.Pending = tx
		pending, err := json.Marshal(r)
		if err != nil {
			return nil, err
		}
		changes = append([]change{{path: receiptPath, before: raw, after: pending}}, changes...)
		raw = pending
	}
	if !same(raw, newReceipt) {
		changes = append(changes, change{path: receiptPath, before: raw, after: newReceipt})
	}
	return changes, nil
}

func Run(ctx context.Context, opts Options) (any, error) {
	return run(ctx, opts, commit)
}

func run(ctx context.Context, opts Options, publish func(*os.Root, []change) error) (any, error) {
	list := []string{opts.Client}
	if opts.Client == "all" {
		list = []string{"codex", "claude", "agy", "cursor"}
	} else if clients[opts.Client] == "" {
		return nil, config.NewError(2, "agent_client", "Choose --client codex, claude, agy, cursor or all.")
	}
	if opts.Uninstall && !opts.DryRun && !opts.Yes {
		return nil, config.NewError(2, "confirmation_required", "Use --yes to remove the selected Agent registrations.")
	}
	home, bins, err := paths(opts.Sandbox)
	if err != nil {
		return nil, errPath
	}
	var files []string
	for _, client := range list {
		files = append(files, filepath.Join(home, clients[client]))
	}
	files = append(files, filepath.Join(home, skillPath))
	result := map[string]any{"clients": list, "files": files, "dry_run": opts.DryRun, "uninstall": opts.Uninstall, "changed": false}
	server := entry{Command: bins[0], Args: []string{"mcp", "serve", "--target", "local"}}
	if opts.ReadOnly {
		server.Args = append(server.Args, "--read-only")
	}
	if !opts.Uninstall {
		result["access_mode"] = "configurable"
		if opts.ReadOnly {
			result["access_mode"] = "read_only"
		}
		result["device_control"] = !opts.ReadOnly
		found := false
		for _, bin := range bins {
			if validBinary(bin, opts.Sandbox != "") {
				server.Command = bin
				found = true
				break
			}
		}
		if !found && !opts.DryRun {
			return nil, config.NewError(2, "not_installed", "Run seenzus-gateway install first.")
		}
		result["command"] = server.Command
		result["args"] = server.Args
	}
	if opts.Sandbox != "" {
		if _, e := os.Lstat(home); errors.Is(e, os.ErrNotExist) {
			if opts.Uninstall || opts.DryRun {
				result["changed"] = !opts.Uninstall
				return result, nil
			}
			if err = os.Mkdir(home, 0700); err != nil {
				return nil, err
			}
		}
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, errPath
	}
	defer root.Close()
	if err = checkPath(root, lockPath); err != nil {
		return nil, err
	}
	if !opts.DryRun {
		if err = root.MkdirAll(".agents", 0700); err != nil {
			return nil, errPath
		}
		lock := flock.New(filepath.Join(home, lockPath))
		wait, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		ok, err := lock.TryLockContext(wait, 50*time.Millisecond)
		if err != nil || !ok {
			return nil, config.NewError(4, "agent_busy", "Could not lock Agent registration.")
		}
		defer lock.Unlock()
	}
	changes, err := plan(root, opts, list, server)
	if err != nil {
		return nil, config.NewError(2, "agent_conflict", "Check the selected client files and Skill for invalid syntax, linked paths, or an existing or modified registration.")
	}
	result["changed"] = len(changes) > 0
	if !opts.DryRun {
		if err = publish(root, changes); err != nil {
			return nil, config.NewError(4, "agent_write", "Could not apply Agent configuration. Check file permissions and backups.")
		}
	}
	return result, nil
}
