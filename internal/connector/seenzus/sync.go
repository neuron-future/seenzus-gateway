package seenzus

import (
	"context"
	"encoding/json"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

const (
	publishTimeout     = 10 * time.Second
	snapshotBatchSize  = 50
	snapshotBatchPause = 50 * time.Millisecond
	statePublishWindow = 16
)

type sessionPublisher struct {
	connector *Connector
	client    mqtt.Client
	binding   Binding
	topics    topics

	catalogMu         sync.Mutex
	lastCatalogDigest string
	catalogCleared    bool
}

// Serialize both writers through PUBACK. Recheck the revision inside the lock:
// a slow command result must never restore an invalidated retained catalog.
// Return the same view to the state loop, including its next wakeup.
func (p *sessionPublisher) retainCatalog(ctx context.Context, snap pool.Snapshot, revision <-chan struct{}, source, msgID string, force bool, payload object) (pool.Snapshot, <-chan struct{}, bool) {
	p.catalogMu.Lock()
	defer p.catalogMu.Unlock()
	if ctx.Err() != nil {
		return snap, revision, false
	}
	select {
	case <-revision:
		snap, revision = p.connector.pool.View()
		payload = nil
	default:
	}
	topic := p.topics.path("catalog")
	if !snap.Ready {
		if force || !p.catalogCleared {
			if !wait(ctx, p.client.Publish(topic, 1, true, []byte{})) {
				return snap, revision, false
			}
			p.lastCatalogDigest = ""
			p.catalogCleared = true
			p.connector.synced.Store(0)
		}
		return snap, revision, true
	}
	digest := catalogStructureDigest(snap)
	if !force && digest != "" && digest == p.lastCatalogDigest {
		return snap, revision, true
	}
	if payload == nil {
		payload = catalog(p.binding, snap, source, msgID)
	}
	if !publish(ctx, p.client, topic, true, payload) {
		return snap, revision, false
	}
	p.lastCatalogDigest = digest
	p.catalogCleared = false
	p.connector.synced.Store(int64(len(snap.Devices)))
	return snap, revision, true
}

// View coalesces intervening updates. Always confirm topology before publishing
// its states, and discard the baseline whenever the pool loses readiness.
func (p *sessionPublisher) syncPool(ctx context.Context) {
	var previous map[string]pool.Entity
	for ctx.Err() == nil {
		v, changed := p.connector.pool.View()
		source := "registry_update"
		if previous == nil {
			source = "startup_snapshot"
		}
		v, changed, ok := p.retainCatalog(ctx, v, changed, source, "", false, nil)
		if !ok {
			return
		}
		if !v.Ready {
			previous = nil
		} else {
			current := make(map[string]pool.Entity, len(previous))
			var diffs []pool.Entity
			for _, d := range v.Devices {
				for _, e := range d.Entities {
					current[e.ID] = e
					if old, exists := previous[e.ID]; !exists || !reflect.DeepEqual(old, e) {
						diffs = append(diffs, e)
					}
				}
			}
			startup := previous == nil
			previous = current
			if startup {
				p.snapshot(ctx, diffs, source, "")
				if ctx.Err() != nil || !p.client.IsConnectionOpen() {
					return
				}
			} else if !p.publishDiffs(ctx, diffs) {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

func (p *sessionPublisher) sendState(ctx context.Context, e pool.Entity, source, id string, qos byte) mqtt.Token {
	if ctx.Err() != nil || !p.client.IsConnectionOpen() {
		return nil
	}
	if local := p.connector.local.Load(); source != "full_snapshot" && local != nil && local.commandState(e.ID, e.State, e.LastUpdated) {
		source = "command"
	}
	raw, err := json.Marshal(state(p.binding, e, source, id))
	if err != nil || ctx.Err() != nil {
		return nil
	}
	return p.client.Publish(p.topics.path("state/"+e.ID), qos, false, raw)
}

// QoS 0 snapshots are best effort. A failed write stops this stream, not a
// healthy connection. No per-entity goroutines or unbounded writer backlog.
func (p *sessionPublisher) snapshot(ctx context.Context, entities []pool.Entity, source, id string) {
	for i, e := range entities {
		if i > 0 && i%snapshotBatchSize == 0 {
			timer := time.NewTimer(snapshotBatchPause)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		token := p.sendState(ctx, e, source, id, 0)
		if token == nil || !wait(ctx, token) {
			return
		}
	}
}

// Keep at most one window of unacknowledged state changes in flight.
func (p *sessionPublisher) publishDiffs(ctx context.Context, diffs []pool.Entity) bool {
	var tokens [statePublishWindow]mqtt.Token
	for wave := range slices.Chunk(diffs, statePublishWindow) {
		for i, e := range wave {
			tokens[i] = p.sendState(ctx, e, "ha_state_changed", "", 1)
			if tokens[i] == nil {
				return false
			}
		}
		for _, token := range tokens[:len(wave)] {
			if !wait(ctx, token) {
				return false
			}
		}
		if len(wave) == statePublishWindow {
			runtime.Gosched()
		}
	}
	return true
}

type snapshotJob struct {
	ctx      context.Context
	cancel   context.CancelFunc
	id       string
	entities []pool.Entity
}

type snapshotStream struct {
	mu      sync.Mutex
	latest  uint64
	cancel  context.CancelFunc
	pending chan snapshotJob
}

// Command workers may receive PUBACKs out of order. Only the newest request
// can preempt a stream. One consumer and one buffered slot bound the backlog.
func (s *snapshotStream) replace(ctx context.Context, sequence uint64, id string, entities []pool.Entity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || sequence <= s.latest {
		return
	}
	s.latest = sequence
	if s.cancel != nil {
		s.cancel()
	}
	select {
	case <-s.pending:
	default:
	}
	jobCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.pending <- snapshotJob{jobCtx, cancel, id, entities}
}
