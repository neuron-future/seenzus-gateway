package engine

import (
	"context"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// RunningCompanions is for display only. Backup and restore must reject
// unexpected containers and lifecycle states using RunningServices instead.
func (c *Client) RunningCompanions(ctx context.Context) (map[string]bool, error) {
	return runningCompanions(ctx, c.Project())
}

func runningCompanions(ctx context.Context, project string) (map[string]bool, error) {
	bin, err := DockerPath()
	if err != nil {
		return nil, err
	}
	cmd, err := DockerCommand(ctx, bin, "ps", "--filter", "label=com.docker.compose.project="+project,
		"--filter", "status=running", "--format", `{{.Label "com.docker.compose.service"}}`)
	if err != nil {
		return nil, err
	}
	config.HideWindow(cmd)
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, config.NewError(4, "docker_unavailable", "Cannot inspect companion containers")
	}
	return companionSet(strings.Split(string(out), "\n")), nil
}

func companionSet(names []string) map[string]bool {
	m := make(map[string]bool, len(companions))
	for _, s := range companions {
		m[s] = false
	}
	for _, s := range names {
		s = strings.TrimSpace(s)
		if _, ok := overlay[s]; ok {
			m[s] = true
		}
	}
	return m
}

// CompanionView belongs to a daemon project, not to the replaceable engine
// session. Its worker only needs the immutable project selector.
type CompanionView struct {
	mu         sync.Mutex
	running    map[string]bool
	generation uint64
	next       time.Time
	stale      bool
	pending    bool
	wake       chan struct{}
	first      chan struct{}
	coldRetry  chan struct{}
	done       chan struct{}
	cancel     context.CancelFunc
}

func (c *Client) WatchCompanions(ctx context.Context) *CompanionView {
	project := c.Project()
	c.Companions = newCompanionView(ctx, func(ctx context.Context) (map[string]bool, error) {
		return runningCompanions(ctx, project)
	})
	return c.Companions
}

func newCompanionView(parent context.Context, query func(context.Context) (map[string]bool, error)) *CompanionView {
	ctx, cancel := context.WithCancel(parent)
	v := &CompanionView{wake: make(chan struct{}, 1), first: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	go v.run(ctx, query)
	v.Snapshot()
	return v
}

func (v *CompanionView) Close() {
	v.cancel()
	<-v.done
}

// Only the direct service-list CLI may wait for a cold first observation,
// before acquiring the daemon gate. Dashboard and MCP reads never wait.
func (v *CompanionView) WaitFirst(ctx context.Context) {
	if v == nil {
		return
	}
	select {
	case <-ctx.Done():
	case <-v.first:
	case <-v.done:
	}
}

// WaitCLI shares one retry after a failed warm-up. Only a never-populated
// view has nil running. Changed(nil) deliberately publishes an empty map.
func (v *CompanionView) WaitCLI(ctx context.Context) error {
	if v == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second) // two bounded ps attempts
	defer cancel()
	v.WaitFirst(ctx)
	v.mu.Lock()
	if v.running != nil {
		v.mu.Unlock()
		return nil
	}
	if ctx.Err() == nil && v.stale {
		if v.coldRetry == nil {
			v.coldRetry = make(chan struct{})
		}
		retry := v.coldRetry
		v.requestLocked()
		v.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-v.done:
		case <-retry:
		}
		v.mu.Lock()
	}
	ok := v.running != nil
	v.mu.Unlock()
	if !ok {
		return config.NewError(4, "docker_unavailable", "Cannot inspect companion containers")
	}
	return nil
}

// Both an accepted observation and a published mutation end the initial
// wait. In particular, a discarded pre-Up query need never complete first.
func (v *CompanionView) notifyReadersLocked() {
	select {
	case <-v.first:
	default:
		close(v.first)
	}
	if v.coldRetry != nil {
		close(v.coldRetry)
		v.coldRetry = nil
	}
}

func (v *CompanionView) requestLocked() {
	if !v.pending {
		v.pending = true
		v.wake <- struct{}{}
	}
}

func (v *CompanionView) Snapshot() (map[string]bool, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !time.Now().Before(v.next) {
		v.requestLocked()
	}
	return maps.Clone(v.running), v.stale
}

// Changed publishes verified write results immediately. A nil change
// invalidates all observations after an uncertain outcome or client reset.
func (v *CompanionView) Changed(changes map[string]bool) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.generation++
	if changes == nil || v.running == nil || v.stale {
		v.stale = false
		v.running = make(map[string]bool)
	}
	maps.Copy(v.running, changes)
	v.notifyReadersLocked()
	v.requestLocked()
}

func (v *CompanionView) run(ctx context.Context, query func(context.Context) (map[string]bool, error)) {
	defer close(v.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-v.wake:
		}
		if ctx.Err() != nil {
			return
		}
		v.mu.Lock()
		generation := v.generation
		v.mu.Unlock()
		op, cancel := context.WithTimeout(ctx, 15*time.Second)
		state, err := query(op)
		cancel()
		v.mu.Lock()
		v.pending = false
		if generation != v.generation {
			// A write overlapped the observation. Discard it and sample again.
			v.requestLocked()
		} else {
			v.stale = err != nil
			if err == nil {
				v.running = state
				v.next = time.Now().Add(10 * time.Second)
			} else {
				v.next = time.Now().Add(2 * time.Second)
			}
			v.notifyReadersLocked()
		}
		v.mu.Unlock()
	}
}
