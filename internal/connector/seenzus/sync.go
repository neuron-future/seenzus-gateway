package seenzus

import (
	"context"
	"encoding/json"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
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

type poolView struct {
	pool.Snapshot
	revision        <-chan struct{}
	capturedAt      string
	capturedAtMilli int64
	capturedSeq     uint64
}

func captureView(p devicePool) poolView {
	at := time.Now().UTC()
	v, changed := p.View()
	return poolView{Snapshot: v, revision: changed, capturedAt: at.Format(time.RFC3339Nano), capturedAtMilli: at.UnixMilli()}
}

func (p *sessionPublisher) captureView() poolView {
	seq := p.stateSeq.Load()
	v := captureView(p.connector.pool)
	v.capturedSeq = seq
	return v
}

type stateSnapshot struct {
	entities        []pool.Entity
	generation      uint64
	revision        <-chan struct{}
	capturedAt      string
	capturedAtMilli int64
	capturedSeq     uint64
	live            map[string]pool.Entity
}

func (v poolView) states(entities []pool.Entity) stateSnapshot {
	return stateSnapshot{entities: entities, generation: v.Generation, revision: v.revision, capturedAt: v.capturedAt, capturedAtMilli: v.capturedAtMilli, capturedSeq: v.capturedSeq}
}

type committedState struct {
	seq     uint64
	entity  pool.Entity
	source  string
	tsMilli int64
}

type sessionPublisher struct {
	sessionCancel  context.CancelFunc
	disconnectOnce sync.Once
	abandoned      atomic.Bool

	connector *Connector
	client    mqtt.Client
	binding   Binding
	topics    topics
	stateGate chan struct{}
	// Writers hold stateGate. Capture can sample the sequence without blocking on MQTT.
	stateSeq  atomic.Uint64
	committed map[string]committedState

	catalogMu         sync.Mutex
	lastCatalogDigest string
	lastGeneration    uint64
	catalogCleared    bool
}

// Serialize both writers through PUBACK. Recheck the revision inside the lock:
// a slow command result must never restore an invalidated retained catalog.
// Return the same view to the state loop, including its next wakeup.
func (p *sessionPublisher) retainCatalog(ctx context.Context, snap poolView, source, msgID string, force bool, payload object) (poolView, bool) {
	p.catalogMu.Lock()
	defer p.catalogMu.Unlock()
	if ctx.Err() != nil {
		return snap, false
	}
	select {
	case <-snap.revision:
		next := p.captureView()
		if next.Ready && next.Generation != snap.Generation {
			force = true
			if source != "command" {
				source = "startup_snapshot"
			}
		}
		snap, payload = next, nil
	default:
	}
	topic := p.topics.path("catalog")
	if !snap.Ready {
		if force || !p.catalogCleared {
			if !p.publishBytes(ctx, topic, true, []byte{}) {
				return snap, false
			}
			p.lastCatalogDigest = ""
			p.catalogCleared = true
			p.connector.synced.Store(0)
		}
		return snap, true
	}
	digest := catalogStructureDigest(snap.Snapshot)
	if !force && snap.Generation == p.lastGeneration && digest != "" && digest == p.lastCatalogDigest {
		return snap, true
	}
	if payload == nil {
		payload = catalog(p.binding, snap.Snapshot, source, msgID)
	}
	if !p.publish(ctx, topic, true, payload) {
		return snap, false
	}
	p.lastCatalogDigest = digest
	p.lastGeneration = snap.Generation
	p.catalogCleared = false
	p.connector.synced.Store(int64(len(snap.Devices)))
	return snap, true
}

// View coalesces intervening updates. Always confirm topology before publishing
// its states, and discard the baseline whenever the pool loses readiness.
func (p *sessionPublisher) syncPool(ctx context.Context) {
	var previous map[string]pool.Entity
	var lastGeneration uint64
	for ctx.Err() == nil {
		v := p.captureView()
		restart := previous != nil && v.Ready && v.Generation != lastGeneration
		source := "registry_update"
		if previous == nil || restart || !v.Ready {
			source = "startup_snapshot"
		}
		v, ok := p.retainCatalog(ctx, v, source, "", restart, nil)
		if !ok {
			return
		}
		if !v.Ready || (previous != nil && v.Generation != lastGeneration) {
			previous = nil
			// The tombstone or replacement catalog is already confirmed. Do not
			// delay invalidation behind another state publisher.
			if !p.lockState(ctx) {
				return
			}
			if !v.Ready || p.stateSeq.Load() == v.capturedSeq {
				p.committed = nil
			} else {
				// A command may have confirmed a new value while the replacement
				// catalog waited for PUBACK. Retire only the pre-capture records.
				for id, prev := range p.committed {
					if prev.seq <= v.capturedSeq {
						delete(p.committed, id)
					}
				}
			}
			<-p.stateGate
		}
		lastGeneration = v.Generation
		if v.Ready {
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
				p.snapshot(ctx, v.states(diffs), "startup_snapshot", "")
				if ctx.Err() != nil || !p.client.IsConnectionOpen() {
					return
				}
			} else if !p.publishDiffs(ctx, diffs) {
				return
			}
		}
		// The stream advances its own revision. Keep the original here: if it
		// saw any change this channel is closed and we immediately run the diff.
		select {
		case <-ctx.Done():
			return
		case <-v.revision:
		}
	}
}

// Only serialize state admission, never PUBACKs. This closes the gap between
// checking a snapshot revision and handing its state to Paho, even when a
// newer diff is ready in the same millisecond.
func (p *sessionPublisher) lockState(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case p.stateGate <- struct{}{}:
		return true
	}
}

func (p *sessionPublisher) sendState(ctx context.Context, e pool.Entity, source, id string) pendingPublish {
	if local := p.connector.local.Load(); id == "" && local != nil && local.commandStateContext(ctx, e.ID, e.State, e.LastUpdated) {
		source = "command"
	}
	if !p.lockState(ctx) {
		return pendingPublish{}
	}
	defer func() { <-p.stateGate }()
	at := time.Now().UTC()
	sent := p.sendLocked(ctx, e, source, id, at.Format(time.RFC3339Nano), 1, nil)
	if sent.token != nil && sent.token.Error() == nil {
		if p.committed == nil {
			p.committed = make(map[string]committedState)
		}
		p.committed[e.ID] = committedState{seq: p.stateSeq.Add(1), entity: e, source: source, tsMilli: at.UnixMilli()}
	}
	return sent
}

func (p *sessionPublisher) sendLocked(ctx context.Context, e pool.Entity, source, id, ts string, qos byte, revision <-chan struct{}) pendingPublish {
	if ctx.Err() != nil || !p.client.IsConnectionOpen() {
		return pendingPublish{}
	}
	raw, err := json.Marshal(stateAt(p.binding, e, source, id, ts))
	if err != nil {
		return pendingPublish{}
	}
	topic := p.topics.path("state/" + e.ID)
	return p.admit(ctx, revision, func() mqtt.Token {
		return p.client.Publish(topic, qos, false, raw)
	})
}

// A REST readback may precede its WebSocket event. The consumer compares
// timestamps at millisecond precision, so equality cannot break that tie.
func (p *sessionPublisher) superseded(s *stateSnapshot, e pool.Entity) bool {
	prev, ok := p.committed[e.ID]
	return ok && (prev.source == "command" || prev.tsMilli >= s.capturedAtMilli ||
		(s.capturedSeq > 0 && prev.seq > s.capturedSeq)) && !reflect.DeepEqual(prev.entity, e)
}

// Refresh only after a revision signal. Invalidation retires the entire
// stream, even if the next view is already ready with identical topology.
func (s *stateSnapshot) refresh(p devicePool) bool {
	v, changed := p.View()
	if !v.Ready || v.Generation != s.generation {
		return false
	}
	s.revision = changed
	s.live = make(map[string]pool.Entity, len(s.entities))
	for _, d := range v.Devices {
		for _, e := range d.Entities {
			s.live[e.ID] = e
		}
	}
	return true
}

// A nil token denotes a batch pause. Both pauses and in-flight QoS 0
// writes must wake on invalidation without resetting their original timer.
func (s *stateSnapshot) wait(ctx context.Context, p devicePool, token mqtt.Token, remaining time.Duration) bool {
	var done <-chan struct{}
	if token != nil {
		done = token.Done()
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-s.revision:
			if !s.refresh(p) {
				return false
			}
		case <-done:
			return token.Error() == nil && ctx.Err() == nil
		case <-timer.C:
			return token == nil
		}
	}
}

func (s *stateSnapshot) unchanged(e pool.Entity) bool {
	if s.live == nil {
		return true
	}
	live, ok := s.live[e.ID]
	return ok && reflect.DeepEqual(live, e)
}

// LAN matching and gate acquisition can both block. A revision interrupts
// either wait. Never hold the state gate while waiting for local attribution.
func (p *sessionPublisher) snapshotEntity(ctx context.Context, s *stateSnapshot, e pool.Entity, source, id string) bool {
	for ctx.Err() == nil {
		select {
		case <-s.revision:
			if !s.refresh(p.connector.pool) {
				return false
			}
		default:
		}
		if !s.unchanged(e) {
			return true
		}
		if local := p.connector.local.Load(); source == "startup_snapshot" && local != nil {
			matched, woke := local.commandStateAbort(ctx, s.revision, e.ID, e.State, e.LastUpdated)
			if woke {
				continue
			}
			if matched {
				source = "command"
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-s.revision:
			continue
		case p.stateGate <- struct{}{}:
		}
		select {
		case <-s.revision:
			<-p.stateGate
			continue
		default:
		}
		if p.superseded(s, e) {
			<-p.stateGate
			return true
		}
		sent := p.sendLocked(ctx, e, source, id, s.capturedAt, 0, s.revision)
		<-p.stateGate
		if sent.token == nil {
			// The pool may have changed while encoding, before entering Publish.
			select {
			case <-s.revision:
				continue
			default:
				return false
			}
		}
		return s.wait(ctx, p.connector.pool, sent.token, time.Until(sent.deadline))
	}
	return false
}

// QoS 0 snapshots are best effort. A failed write stops this stream, not a
// healthy connection. Updated entities are covered by the QoS 1 diff.
func (p *sessionPublisher) snapshot(ctx context.Context, s stateSnapshot, source, id string) {
	for i, e := range s.entities {
		if i > 0 && i%snapshotBatchSize == 0 && !s.wait(ctx, p.connector.pool, nil, snapshotBatchPause) {
			return
		}
		if !p.snapshotEntity(ctx, &s, e, source, id) {
			return
		}
	}
}

// Keep at most one window of unacknowledged state changes in flight.
func (p *sessionPublisher) publishDiffs(ctx context.Context, diffs []pool.Entity) bool {
	var tokens [statePublishWindow]pendingPublish
	for wave := range slices.Chunk(diffs, statePublishWindow) {
		for i, e := range wave {
			tokens[i] = p.sendState(ctx, e, "ha_state_changed", "")
			if tokens[i].token == nil {
				return false
			}
		}
		for _, token := range tokens[:len(wave)] {
			if !token.wait(ctx) {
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
	snapshot stateSnapshot
}

type snapshotStream struct {
	mu      sync.Mutex
	latest  uint64
	cancel  context.CancelFunc
	pending chan snapshotJob
}

// Command workers may receive PUBACKs out of order. Only the newest request
// can preempt a stream. One consumer and one buffered slot bound the backlog.
func (s *snapshotStream) replace(ctx context.Context, sequence uint64, id string, snapshot stateSnapshot) {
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
	if len(snapshot.entities) == 0 {
		s.cancel = nil
		return
	}
	jobCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.pending <- snapshotJob{jobCtx, cancel, id, snapshot}
}
