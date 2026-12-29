package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const trialEnv = "SEENZUS_GATEWAY_UPDATE_TRIAL"

// This is an existence probe only. Never read an unverified journal.
// Ordinary installations may have a symlink ancestor outside their data root.
func HasPending(root string) bool {
	_, err := os.Lstat(filepath.Join(root, "updates", pendingFile))
	return !errors.Is(err, os.ErrNotExist)
}

// Recover runs with the daemon lock. A trial without its initiating guardian
// is an interrupted transaction, not authority to activate an arbitrary file.
func Recover(root string) error {
	if os.Getenv("SEENZUS_GATEWAY_CONTAINER") == "1" || config.ExternalEngine(root) {
		return nil
	}
	exe, e := os.Executable()
	if e != nil {
		return failure("recovery")
	}
	if serviceIdentity(root, exe) {
		return nil
	}
	m := &Manager{root: root, exe: exe, current: config.BuildVersion}
	t, e := m.pending()
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return failure("recovery")
	}
	i, e := m.installation(true)
	if e != nil {
		return failure("recovery")
	}
	defer i.close()
	s, e := m.loadState()
	if e != nil {
		return failure("recovery")
	}
	if os.Getenv(trialEnv) == t.ID {
		// A mismatched build must exit and let its sole guardian roll back.
		if t.Version != m.current || !match(i.Root, i.name, t.SHA) || s.Transaction != "pending" {
			return failure("recovery")
		}
		return nil
	}
	if m.current != t.Version && m.current != t.Old {
		return failure("recovery")
	}
	if match(i.Root, i.name, t.SHA) {
		if s.Transaction == "committed" && s.Previous != nil && *s.Previous == t {
			return m.clearPending(t)
		}
	}
	if m.restoreImage(i, t, s, m.current == t.Version) != nil {
		return failure("recovery")
	}
	if m.current != t.Old {
		m.startArgs = []string{"daemon"}
		handoffs.Store(root, handoff{m, t, true})
		return failure("recovery")
	}
	return nil
}

func (m *Manager) confirm(ctx context.Context) bool {
	t, e := m.pending()
	if errors.Is(e, os.ErrNotExist) {
		return true
	}
	if e != nil || t.Version != m.current || os.Getenv(trialEnv) != t.ID {
		return false
	}
	cfg, e := config.Load(m.root)
	if e != nil {
		return false
	}
	wait, cancel := context.WithTimeout(ctx, m.window)
	defer cancel()
	addr := cfg.Listen
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return false
	}
	for {
		if m.probe(wait, addr, t.Version) && wait.Err() == nil {
			select {
			case <-m.healthy:
				return m.commit(t) == nil
			default:
			}
		}
		select {
		case <-wait.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
}
func (m *Manager) commit(t transaction) error {
	m.op.Lock()
	defer m.op.Unlock()
	i, e := m.installation(true)
	if e != nil {
		return e
	}
	defer i.close()
	p, e := m.pending()
	if e != nil || p != t || !match(i.Root, i.name, t.SHA) {
		return unsafe
	}
	values, sha, e := i.receipt(m.root)
	if e != nil || (values != nil) != t.Receipt || t.Receipt && sha != t.SHA {
		return unsafe
	}
	s, e := m.loadState()
	if e != nil {
		return e
	}
	doc, e := m.verify(s.Signed, m.cfg.Channel)
	if e != nil || doc.Version != t.Version || doc.Targets[target].SHA != t.SHA || s.blocked(t.Version) {
		return unsafe
	}
	// A pre-upgrade guardian may predate template backups. Trials never
	// refresh in place, so we can capture the original tree here too.
	original, e := m.backupTemplates(t)
	if e != nil || s.TrialTemplates != nil && (s.TrialTemplates.SHA != original.SHA || s.TrialTemplates.digest() != original.SHA) {
		return unsafe
	}
	s.PreviousTemplates, s.TrialTemplates = original, nil
	s.Transaction = "committed"
	s.LastGood = t.Version
	s.Previous = &t
	s.Phase = "idle"
	s.Error = ""
	if e = m.save(s); e != nil {
		return e
	}
	if e = m.clearPending(t); e != nil {
		return e
	}
	m.clearStage(t.Version)
	// The old guardian can no longer undo a successful trial. A failed
	// refresh can be retried at startup with the rollback record intact.
	if e = deploy.Materialize(filepath.Join(m.root, "deploy")); e != nil {
		return m.fail(s, "storage")
	}
	return nil
}

// The service manager continues to track its original process. The guardian
// waits without the daemon or receipt lock, including during child startup.
const guardianEnv = "SEENZUS_GATEWAY_UPDATE_GUARDIAN"

// Further updates return to the original supervisor through the child's
// private stdout pipe. No paths or arguments cross the process boundary.
type restart struct {
	Tx       transaction
	Rollback bool
}
type report []byte

func (r *report) Write(b []byte) (int, error) {
	if len(*r) < 4096 {
		*r = append(*r, b[:min(len(b), 4096-len(*r))]...)
	}
	return len(b), nil
}

func AfterDaemon(parent context.Context, root string) error {
	value, ok := handoffs.LoadAndDelete(root)
	if !ok {
		return nil
	}
	h := value.(handoff)
	if os.Getenv(guardianEnv) == strconv.Itoa(os.Getppid()) {
		if err := json.NewEncoder(os.Stdout).Encode(restart{h.t, h.rollback}); err == nil {
			return nil
		}
	}
	for parent.Err() == nil {
		var output report
		err := h.run(parent, &output)
		if parent.Err() != nil {
			return nil
		}
		if err != nil {
			return failure("restart")
		}
		var next restart
		if json.Unmarshal(firstLine(output), &next) != nil || !next.Tx.valid() {
			return nil
		}
		pending, e := h.m.pending()
		state, loadErr := h.m.loadState()
		if loadErr != nil {
			return failure("recovery")
		}
		if next.Rollback {
			if !errors.Is(e, os.ErrNotExist) || state.Transaction != "rolled_back" || !state.blocked(next.Tx.Version) {
				return failure("recovery")
			}
		} else if e != nil || pending != next.Tx || state.Transaction != "pending" {
			return failure("recovery")
		}
		h = handoff{h.m, next.Tx, next.Rollback}
	}
	return nil
}

func firstLine(b []byte) []byte {
	line, _, _ := bytes.Cut(b, []byte("\n"))
	return line
}
func (h handoff) start(ctx context.Context, trial bool, output *report) (*exec.Cmd, <-chan error, error) {
	m := h.m
	hash, id := h.t.PreviousSHA, ""
	if trial {
		hash, id = h.t.SHA, h.t.ID
	}
	i, e := m.installation(true)
	if e != nil {
		return nil, nil, e
	}
	defer i.close()
	values, sha, e := i.receipt(m.root)
	if e != nil || (values != nil) != h.t.Receipt || h.t.Receipt && sha != hash || !match(i.Root, i.name, hash) {
		return nil, nil, unsafe
	}
	cmd := exec.CommandContext(ctx, m.exe, m.startArgs...)
	cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_HOME="+m.root, trialEnv+"="+id, guardianEnv+"="+strconv.Itoa(os.Getpid()))
	cmd.Stdout = output
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = filepath.Dir(m.exe)
	config.HideWindow(cmd)
	if e = cmd.Start(); e != nil {
		return nil, nil, e
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return cmd, done, nil
}
func (h handoff) committed() bool {
	s, e := h.m.loadState()
	return e == nil && s.Transaction == "committed" && s.Previous != nil && *s.Previous == h.t
}
func (h handoff) run(ctx context.Context, output *report) error {
	if !h.rollback {
		cmd, done, e := h.start(ctx, true, output)
		if e == nil {
			deadline := time.NewTimer(h.m.window)
			defer deadline.Stop()
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
		monitor:
			for {
				select {
				case <-tick.C:
					if h.committed() {
						return <-done
					}
				case err := <-done:
					if h.committed() || h.transferred(*output) {
						return err
					}
					break monitor
				case <-deadline.C:
					if h.committed() {
						return <-done
					}
					_ = cmd.Process.Kill()
					<-done
					break monitor
				}
			}
		}
		if e = h.revert(); e != nil {
			return e
		}
		*output = nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, done, e := h.start(ctx, false, output)
	if e != nil {
		return e
	}
	return <-done
}

// A second confirmed operation can complete between two monitor ticks.
func (h handoff) transferred(output report) bool {
	var next restart
	if json.Unmarshal(firstLine(output), &next) != nil || !next.Tx.valid() {
		return false
	}
	if next.Rollback {
		return next.Tx == h.t
	}
	return next.Tx.PreviousSHA == h.t.SHA && next.Tx.Old == h.t.Version
}
func (h handoff) revert() error {
	m := h.m
	i, e := m.installation(true)
	if e != nil {
		return e
	}
	defer i.close()
	p, e := m.pending()
	if e != nil || p != h.t {
		return unsafe
	}
	s, e := m.loadState()
	if e != nil {
		return e
	}
	return m.restore(i, h.t, s)
}
