package seenzus

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

const (
	publishTimeout     = 10 * time.Second
	snapshotBatchSize  = 12
	snapshotBatchBytes = 16 << 10
	snapshotBatchPause = 75 * time.Millisecond
	statePublishWindow = 4
)

type poolView struct {
	pool.Snapshot
	revision        <-chan struct{}
	capturedAt      string
	capturedAtMilli int64
	capturedSeq     uint64
	hasSeq          bool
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
	v.hasSeq = true
	return v
}

type stateSnapshot struct {
	sequence        uint64
	entities        []pool.Entity
	generation      uint64
	revision        <-chan struct{}
	capturedAt      string
	capturedAtMilli int64
	capturedSeq     uint64
	hasSeq          bool
	live            map[string]pool.Entity
	baseline        map[string]pool.Entity // only the sync producer may amend its next diff baseline
	invalid         bool
}

func (v poolView) states(entities []pool.Entity) stateSnapshot {
	return stateSnapshot{entities: entities, generation: v.Generation, revision: v.revision, capturedAt: v.capturedAt, capturedAtMilli: v.capturedAtMilli, capturedSeq: v.capturedSeq, hasSeq: v.hasSeq}
}

type committedState struct {
	generation uint64
	seq        uint64
	entity     pool.Entity
	source     string
	tsMilli    int64
	// Keep HA ordering separate from the last published observation. An
	// undated observation advances seq without acquiring an invented date.
	priorUpdated string
}

func (s committedState) latestUpdated() string {
	if _, err := time.Parse(time.RFC3339Nano, s.entity.LastUpdated); err == nil {
		return s.entity.LastUpdated
	}
	return s.priorUpdated
}

type sessionPublisher struct {
	queue          sendQueue
	acks           sync.WaitGroup
	handoffs       sync.WaitGroup
	ws             bool
	sessionCtx     context.Context
	transport      *transportFence
	attempt        *mqttAttempt
	sessionCancel  context.CancelFunc
	fenceTransport func()
	abandonOnce    sync.Once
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
retry:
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
			j := p.job(ctx, "catalog_clear", topic, true, []byte{})
			if p.send(ctx, j) != admitted || !j.wait(ctx) {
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
	raw, err := json.Marshal(payload)
	if err != nil {
		p.attempt.trigger("publish:catalog:encode", "queue", "catalog", err, nil)
		return snap, false
	}
	j := p.job(ctx, "catalog", topic, true, raw)
	j.watch = &stateWatch{view: snap.states(nil)}
	state := p.send(ctx, j)
	if state == invalidated {
		goto retry
	}
	if state != admitted || !j.wait(ctx) {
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
		// The first catalog can follow a command commit. Check the sequence
		// after PUBACK: with no commits, do not block revision handling on
		// an empty map. Earlier generations can no longer enter the sender.
		firstWithCommits := previous == nil && p.stateSeq.Load() != 0
		if !v.Ready || firstWithCommits || (previous != nil && v.Generation != lastGeneration) {
			previous = nil
			// The tombstone or replacement catalog is already confirmed. Do not
			// delay invalidation behind another state publisher.
			if !p.lockState(ctx) {
				return
			}
			// A command from the replacement generation may already have
			// committed before we captured its catalog. A tombstone must also
			// preserve readbacks committed while waiting for its PUBACK.
			for id, prev := range p.committed {
				if (v.Ready && prev.generation < v.Generation) ||
					(!v.Ready && prev.generation <= v.Generation && prev.seq <= v.capturedSeq) {
					delete(p.committed, id)
				}
			}
			<-p.stateGate
		}
		lastGeneration = v.Generation
		if v.Ready {
			current := make(map[string]pool.Entity, len(previous))
			var initial []pool.Entity
			var diffs []stateDiff
			for _, d := range v.Devices {
				for _, e := range d.Entities {
					if previous == nil {
						initial = append(initial, e)
						continue
					}
					current[e.ID] = e
					if old, exists := previous[e.ID]; !exists || !reflect.DeepEqual(old, e) {
						stateChanged := !exists || old.State != e.State || old.Available != e.Available || old.LastUpdated != e.LastUpdated || !reflect.DeepEqual(old.Attributes, e.Attributes)
						diffs = append(diffs, stateDiff{e, stateChanged})
					}
				}
			}
			startup := previous == nil
			previous = current
			if startup {
				s := v.states(initial)
				s.baseline = current
				p.snapshot(ctx, s, "startup_snapshot", "")
				if ctx.Err() != nil || !p.client.IsConnectionOpen() {
					return
				}
			} else if !p.publishDiffs(ctx, v, diffs, current) {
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

func (p *sessionPublisher) sendState(ctx context.Context, e pool.Entity, source, id string) *mqttJob {
	return p.sendStateInGeneration(ctx, e, source, id, nil)
}

func snapshotMember(v pool.Snapshot, id string) (pool.Entity, bool) {
	if id == "" {
		return pool.Entity{}, false
	}
	for _, device := range v.Devices {
		for _, e := range device.Entities {
			if e.ID == id {
				return e, true
			}
		}
	}
	return pool.Entity{}, false
}

func (p *sessionPublisher) sendStateInGeneration(ctx context.Context, e pool.Entity, source, id string, expected *uint64) *mqttJob {
	if p.connector != nil && id == "" {
		if local := p.connector.local.Load(); local != nil && local.commandStateContext(ctx, e.ID, e.State, e.LastUpdated) {
			source = "command"
		}
	}
	var view stateSnapshot
	if p.connector != nil && p.connector.pool != nil {
		v, changed := p.connector.pool.View()
		if expected != nil {
			if !v.Ready || v.Generation != *expected {
				return nil
			}
			if _, ok := snapshotMember(v, e.ID); !ok {
				return nil
			}
		}
		view.generation, view.revision = v.Generation, changed
	} else if expected != nil {
		return nil
	}
	j := p.stateJob(ctx, "readback", view, stateDiff{entity: e}, source, id)
	if j == nil || p.send(ctx, j) != admitted {
		return nil
	}
	return j
}

func (p *sessionPublisher) stateJob(ctx context.Context, op string, s stateSnapshot, d stateDiff, source, id string) *mqttJob {
	ts := s.capturedAt
	if op == "diff" || op == "readback" {
		// Measure the invariant part of the payload once. The timestamp
		// changes width as the job waits, including on a revoked grant.
		ts = "2006-01-02T15:04:05.000000000Z"
	}
	raw, err := json.Marshal(stateAt(p.binding, d.entity, source, id, ts))
	if err != nil {
		return nil
	}
	j := p.job(ctx, op, p.topics.path("state/"+d.entity.ID), false, raw)
	j.watch = &stateWatch{view: s, entity: d.entity, source: source, id: id, stateChanged: d.stateChanged}
	if j.qos == 1 {
		j.unstampedBytes = len(raw) - len(ts)
		// Only frames straddling the window threshold need a clock wakeup.
		// At whole seconds UTC has no fraction. A tenth adds ".1" or
		// similar. Bound the cadence even if shorter fractions also fit.
		if j.large() {
			short := j.unstampedBytes + len("2006-01-02T15:04:05Z")
			switch {
			case mqttFrameBytes(j.topic, short+2, j.qos) <= 64<<10:
				j.widthStep = 100 * time.Millisecond
			case mqttFrameBytes(j.topic, short, j.qos) <= 64<<10:
				j.widthStep = time.Second
			}
		}
	}
	if op == "full" {
		j.fullSeq = s.sequence
	}
	return j
}

func compareUpdated(candidate, committed string) (int, bool) {
	if candidate == "" || committed == "" {
		return 0, false
	}
	c, err := time.Parse(time.RFC3339Nano, candidate)
	if err != nil {
		return 0, false
	}
	prev, err := time.Parse(time.RFC3339Nano, committed)
	if err != nil {
		return 0, false
	}
	return c.Compare(prev), true
}

// A REST readback may precede its WebSocket event. The consumer compares
// timestamps at millisecond precision, so equality cannot break that tie.
func (p *sessionPublisher) superseded(s *stateSnapshot, d stateDiff, diff bool) bool {
	prev, ok := p.committed[d.entity.ID]
	if !ok || prev.generation != s.generation || reflect.DeepEqual(prev.entity, d.entity) {
		return false
	}
	// REST and WebSocket observations can arrive in either order. Prefer
	// HA's clock whenever it establishes a strict ordering.
	if cmp, valid := compareUpdated(d.entity.LastUpdated, prev.latestUpdated()); valid && cmp != 0 {
		return cmp < 0
	}
	if s.hasSeq && prev.seq > s.capturedSeq {
		return true
	}
	if diff {
		// Metadata-only changes cannot confirm an earlier REST readback.
		return !d.stateChanged && prev.source == "command"
	}
	return prev.source == "command" || prev.tsMilli >= s.capturedAtMilli
}

// Refresh only after a revision signal. Invalidation retires the entire
// stream, even if the next view is already ready with identical topology.
func (s *stateSnapshot) refresh(p devicePool) bool {
	v, changed := p.View()
	if !v.Ready || v.Generation != s.generation {
		s.invalid = true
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

func (s *stateSnapshot) unchanged(e pool.Entity) bool {
	if s.live == nil {
		return true
	}
	live, ok := s.live[e.ID]
	return ok && reflect.DeepEqual(live, e)
}

type stateWatch struct {
	view         stateSnapshot
	entity       pool.Entity
	source, id   string
	stateChanged bool
}

type stateDiff struct {
	entity       pool.Entity
	stateChanged bool
}

func (p *sessionPublisher) submitObserved(ctx context.Context, s *stateSnapshot, d stateDiff, op, source, id string) (*mqttJob, sendDecision) {
	e := d.entity
	for ctx.Err() == nil {
		select {
		case <-s.revision:
			if !s.refresh(p.connector.pool) {
				return nil, invalidated
			}
		default:
		}
		if !s.unchanged(e) {
			return nil, obsolete
		}
		if local := p.connector.local.Load(); op != "full" && local != nil {
			matched, woke := local.commandStateAbort(ctx, s.revision, e.ID, e.State, e.LastUpdated)
			if woke {
				continue
			}
			if matched {
				source = "command"
			}
		}
		j := p.stateJob(ctx, op, *s, d, source, id)
		if j == nil {
			return nil, stopped
		}
		return j, p.send(ctx, j)
	}
	return nil, stopped
}

func (p *sessionPublisher) snapshot(ctx context.Context, s stateSnapshot, source, id string) {
	op := "startup"
	if source == "full_snapshot" {
		op = "full"
	}
	// Only a completed write or an already committed replacement can
	// establish the startup baseline. Unattempted tail entries stay absent.
	for i := 0; i < len(s.entities); {
		e := s.entities[i]
		j, state := p.submitObserved(ctx, &s, stateDiff{entity: e}, op, source, id)
		switch state {
		case obsolete:
			i++
			continue
		case skipped:
			// A newer committed state already covers this entity.
		case admitted:
			if !j.wait(ctx) {
				return
			}
		case retryStartup:
			if ctx.Err() != nil || p.abandoned.Load() || !p.client.IsConnectionOpen() {
				return
			}
			// This state never reached Paho's outbound queue.
			// Retry the unsent tail at QoS 0 after a pause. If the view
			// changes first, let syncPool reconcile against the partial baseline.
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.revision:
				timer.Stop()
				return
			case <-timer.C:
				continue
			}
		default:
			return
		}
		if s.baseline != nil {
			s.baseline[e.ID] = e
		}
		i++
	}
}

func (p *sessionPublisher) publishDiffs(ctx context.Context, v poolView, diffs []stateDiff, baseline map[string]pool.Entity) bool {
	view := v.states(nil)
	view.baseline = baseline
	for wave := range slices.Chunk(diffs, statePublishWindow) {
		var jobs [statePublishWindow]*mqttJob
		n := 0
		for _, d := range wave {
			j, state := p.submitObserved(ctx, &view, d, "diff", "ha_state_changed", "")
			switch state {
			case obsolete:
				delete(view.baseline, d.entity.ID)
			case skipped:
				continue
			case invalidated:
				return ctx.Err() == nil && !p.abandoned.Load()
			case admitted:
				jobs[n] = j
				n++
			default:
				return false
			}
		}
		for _, j := range jobs[:n] {
			if !j.wait(ctx) {
				return false
			}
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
	snapshot.sequence = sequence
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

// Sending is a session-wide turnstile. Producers wait outside Paho and
// outside stateGate. Only the selected producer can cross into Publish;
// bounded token monitors retain ownership after the turn is released.
type sendDecision uint8

const (
	queued sendDecision = iota
	handingOff
	admitted
	obsolete
	skipped
	invalidated
	retryStartup
	stopped
)

type mqttJob struct {
	op, topic                   string
	raw                         []byte
	qos                         byte
	retained                    bool
	resultSeq, fullSeq          uint64
	queued, handoff, admitted   time.Time
	queueDeadline, wireDeadline time.Time
	wireTimeout                 time.Duration
	size                        int
	unstampedBytes              int
	widthStep                   time.Duration
	watch                       *stateWatch
	done                        chan bool
	ack                         func()
	stamp                       time.Time
	token                       mqtt.Token
	hardReason                  string
}

func (j *mqttJob) wait(_ context.Context) bool {
	return j != nil && <-j.done
}

func (j *mqttJob) large() bool { return j.qos == 1 && j.size > 64<<10 }

func (j *mqttJob) stateSizeAt(now time.Time) int {
	n := j.unstampedBytes + len(now.UTC().Format(time.RFC3339Nano))
	return mqttFrameBytes(j.topic, n, j.qos)
}

// Admission for a frame that can fit the small window is bounded by
// the small queue budget even if every timer wakes just after a short
// RFC3339Nano boundary. Never extend this bound on recheck. Actual wire
// size still controls the large slot and the ACK budget.
func (j *mqttJob) admitBy() time.Time {
	if j.widthStep != 0 {
		if limit := j.queued.Add(20 * time.Second); limit.Before(j.queueDeadline) {
			return limit
		}
	}
	return j.queueDeadline
}

// Use the existing wait timer. A wake only prompts a fresh measurement:
// an OS timer may fire late, so never use its target as the send timestamp.
func (j *mqttJob) queueDelay(now time.Time) time.Duration {
	deadline := j.admitBy()
	if j.widthStep != 0 && j.large() {
		next := now.Add(j.widthStep - time.Duration(now.Nanosecond())%j.widthStep)
		if next.Before(deadline) {
			deadline = next
		}
	}
	return time.Until(deadline)
}

func (j *mqttJob) urgent() bool {
	switch j.op {
	case "heartbeat", "online", "offline", "result", "refusal":
		return true
	}
	return false
}

func mqttFrameBytes(topic string, payload int, qos byte) int {
	remaining := 2 + len(topic) + payload
	if qos > 0 {
		remaining += 2
	}
	size := 2 + remaining
	for remaining >= 128 {
		size++
		remaining /= 128
	}
	return size
}

type sendQueue struct {
	mu                          sync.Mutex
	waiting                     []*mqttJob
	changed                     chan struct{}
	busy, large, snapshot, full bool
	barrier                     uint64
	urgentRun, refusals, diffs  int
	batchFrames, batchBytes     int
	lastFrame                   time.Time
}

func (q *sendQueue) notify() {
	if q.changed != nil {
		close(q.changed)
	}
	q.changed = make(chan struct{})
}

func (q *sendQueue) remove(j *mqttJob) {
	for i, v := range q.waiting {
		if v == j {
			q.waiting = slices.Delete(q.waiting, i, i+1)
			break
		}
	}
	q.notify()
}

// Skip blocked large frames so small results and heartbeats can pass.
// Give an eligible catalog or diff a turn after eight urgent publications.
func (q *sendQueue) next(now time.Time) (*mqttJob, time.Duration) {
	if q.busy {
		return nil, 0
	}
	var high, normal, low *mqttJob
	urgentWaiting := false
	for _, j := range q.waiting {
		if j.urgent() {
			urgentWaiting = true
		}
		if q.large {
			// Compare all candidates at the same instant. Timer wake order
			// must not reorder two frames that just became eligible together.
			large := j.large()
			if j.widthStep != 0 {
				large = j.stateSizeAt(now) > 64<<10
			}
			if large {
				continue
			}
		}
		if j.op == "refusal" && q.refusals >= 8 || j.op == "diff" && q.diffs >= statePublishWindow {
			continue
		}
		if j.resultSeq != 0 && q.full {
			continue
		}
		switch {
		case j.urgent():
			if high == nil || j.op == "heartbeat" {
				high = j
			}
		case j.qos == 0:
			if low == nil && !q.snapshot {
				low = j
			}
		default:
			if normal == nil {
				normal = j
			}
		}
	}
	if normal != nil && (high == nil || q.urgentRun >= 8) {
		return normal, 0
	}
	if high != nil {
		return high, 0
	}
	if low == nil || urgentWaiting {
		return nil, 0
	}
	rest := time.Until(q.lastFrame.Add(snapshotBatchPause))
	if rest <= 0 {
		q.batchFrames, q.batchBytes = 0, 0
	}
	if q.batchFrames > 0 && (q.batchFrames >= snapshotBatchSize || q.batchBytes+low.size > snapshotBatchBytes) {
		return low, rest
	}
	return low, 0
}

func (q *sendQueue) release(j *mqttJob, accepted bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.busy = false
	if accepted {
		if j.urgent() {
			q.urgentRun = min(8, q.urgentRun+1)
		} else {
			q.urgentRun = 0
		}
		if j.large() {
			q.large = true
		}
		switch j.op {
		case "refusal":
			q.refusals++
		case "diff":
			q.diffs++
		}
		if j.qos == 0 {
			q.snapshot = true
			q.full = j.op == "full"
			q.batchBytes += j.size
			q.batchFrames++
			q.lastFrame = time.Now()
		}
	}
	q.remove(j)
}

func (q *sendQueue) complete(j *mqttJob) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if j.large() {
		q.large = false
	}
	if j.op == "refusal" {
		q.refusals--
	}
	if j.op == "diff" {
		q.diffs--
	}
	if j.qos == 0 {
		q.snapshot, q.full = false, false
		q.lastFrame = time.Now()
	}
	q.notify()
}

func (p *sessionPublisher) job(ctx context.Context, op, topic string, retained bool, raw []byte) *mqttJob {
	now := time.Now()
	qos := byte(1)
	if op == "full" || op == "startup" {
		qos = 0
	}
	j := &mqttJob{op: op, topic: topic, retained: retained, raw: raw, qos: qos, queued: now, size: mqttFrameBytes(topic, len(raw), qos), done: make(chan bool, 1)}
	p.setBudget(ctx, j)
	return j
}

func (p *sessionPublisher) setBudget(ctx context.Context, j *mqttJob) {
	// A zero wireTimeout keeps one absolute budget for snapshots and shutdown.
	var queueTimeout time.Duration
	switch {
	case j.op == "offline":
		queueTimeout = time.Second
	case j.qos == 0:
		queueTimeout = publishTimeout
		if p.ws {
			queueTimeout = 12 * time.Second
		}
	case !p.ws:
		queueTimeout, j.wireTimeout = 15*time.Second, publishTimeout
	case j.large():
		queueTimeout, j.wireTimeout = 45*time.Second, 20*time.Second
	default:
		queueTimeout, j.wireTimeout = 20*time.Second, 12*time.Second
	}
	j.queueDeadline = j.queued.Add(queueTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(j.admitBy()) {
		j.queueDeadline = d
	}
}

func (p *sessionPublisher) hardContext(ctx context.Context, j *mqttJob) context.Context {
	if j.op == "offline" {
		return ctx
	}
	if p.sessionCtx != nil {
		return p.sessionCtx
	}
	if j.op == "full" {
		return context.WithoutCancel(ctx)
	}
	return ctx
}

func (j *mqttJob) revision() <-chan struct{} {
	if j.watch != nil {
		return j.watch.view.revision
	}
	return nil
}

// A revision before the handoff can revoke an obsolete candidate. After
// handoff, only an invalid generation or membership can revoke this packet.
func (j *mqttJob) recheck(p *sessionPublisher, stage sendDecision) (sendDecision, string) {
	w := j.watch
	for w != nil {
		select {
		case <-w.view.revision:
			v, next := p.connector.pool.View()
			w.view.revision = next
			if !v.Ready {
				return invalidated, "pool_unready"
			}
			if v.Generation != w.view.generation {
				return invalidated, "pool_generation"
			}
			if w.entity.ID != "" {
				e, found := snapshotMember(v, w.entity.ID)
				if !found {
					if stage == queued {
						return obsolete, ""
					}
					return invalidated, "pool_membership"
				}
				if stage == queued && j.op != "readback" && !reflect.DeepEqual(e, w.entity) {
					return obsolete, ""
				}
			}
		default:
			return stage, ""
		}
	}
	return stage, ""
}

func (p *sessionPublisher) stopJob(j *mqttJob, reason, phase string, err error, unsafe bool) {
	p.attempt.trigger(reason, phase, j.op, err, j)
	if unsafe {
		p.abandon()
	} else if p.sessionCancel != nil {
		p.sessionCancel()
	}
}

// Only the owner updates the job, under the queue lock or during its turn.
func (p *sessionPublisher) sizeQueuedState(ctx context.Context, j *mqttJob, now time.Time) {
	if j.unstampedBytes == 0 {
		return
	}
	j.size = j.stateSizeAt(now)
	p.setBudget(ctx, j)
}

func (p *sessionPublisher) send(ctx context.Context, j *mqttJob) sendDecision {
	q := &p.queue
	q.mu.Lock()
	if len(q.waiting) >= 32 {
		q.mu.Unlock()
		p.stopJob(j, "publish:"+j.op+":queue_full", "queue", nil, false)
		return stopped
	}
	if j.resultSeq > q.barrier {
		q.barrier = j.resultSeq
	}
	p.sizeQueuedState(ctx, j, time.Now())
	q.waiting = append(q.waiting, j)
	q.notify()
	q.mu.Unlock()
	for {
		if state := p.turn(ctx, j); state != queued {
			return state
		}
		state := p.sendTurn(ctx, j)
		if state != queued {
			// The gate has already been released and the transport fenced.
			// Offline cleanup joins outside its one-second send budget.
			if p.abandoned.Load() && j.op != "offline" {
				p.handoffs.Wait()
			}
			q.release(j, state == admitted)
			if state == admitted {
				p.acks.Go(func() { p.confirm(ctx, j) })
			}
			return state
		}
		// The live timestamp grew across the window boundary. Keep
		// our original FIFO position and queue clock, but yield the turn.
		q.mu.Lock()
		q.busy = false
		q.notify()
		q.mu.Unlock()
	}
}

func (p *sessionPublisher) turn(ctx context.Context, j *mqttJob) sendDecision {
	q := &p.queue
	hard := p.hardContext(ctx, j)
	timer := time.NewTimer(time.Until(j.admitBy()))
	defer timer.Stop()
	for {
		state, _ := j.recheck(p, queued)
		q.mu.Lock()
		if state != queued || ctx.Err() != nil || hard.Err() != nil || p.abandoned.Load() || j.op == "full" && j.fullSeq < q.barrier {
			q.remove(j)
			q.mu.Unlock()
			if state != queued {
				return state
			}
			return stopped
		}
		now := time.Now()
		if now.Before(j.admitBy()) {
			p.sizeQueuedState(ctx, j, now)
		}
		if !now.Before(j.admitBy()) {
			q.remove(j)
			q.mu.Unlock()
			if j.op == "startup" {
				return retryStartup
			}
			if j.qos != 0 {
				p.stopJob(j, "publish:"+j.op+":queue_timeout", "queue", context.DeadlineExceeded, false)
			}
			return stopped
		}
		next, pause := q.next(now)
		if next == j && pause == 0 {
			q.busy = true
			// Only a live state competing with a large frame can need
			// its place back. While busy, next never inspects that job.
			if q.large && j.widthStep != 0 {
				q.notify()
			} else {
				q.remove(j)
			}
			q.mu.Unlock()
			return queued
		}
		delay := j.queueDelay(now)
		if next == j {
			delay = min(delay, pause)
		}
		change := q.changed
		q.mu.Unlock()
		timer.Reset(delay)
		select {
		case <-ctx.Done():
		case <-hard.Done():
		case <-j.revision():
		case <-change:
		case <-timer.C:
		}
	}
}

// Once a result enters the queue an older full stream can no longer
// claim a handoff, including a candidate already waiting on stateGate.
func (q *sendQueue) superseded(j *mqttJob) (bool, <-chan struct{}) {
	if j.op != "full" {
		return false, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return j.fullSeq < q.barrier, q.changed
}

func (p *sessionPublisher) sendTurn(ctx context.Context, j *mqttJob) sendDecision {
	hard := p.hardContext(ctx, j)
	if w := j.watch; w != nil && w.entity.ID != "" {
		timer := time.NewTimer(j.queueDelay(time.Now()))
		defer timer.Stop()
	gate:
		for {
			stale, change := p.queue.superseded(j)
			if stale {
				return stopped
			}
			select {
			case <-change:
			case <-ctx.Done():
				return stopped
			case <-hard.Done():
				return stopped
			case <-timer.C:
				p.queue.mu.Lock()
				now := time.Now()
				if now.Before(j.admitBy()) {
					p.sizeQueuedState(ctx, j, now)
				}
				p.queue.mu.Unlock()
				if now.Before(j.admitBy()) {
					timer.Reset(j.queueDelay(now))
					continue
				}
				p.stopJob(j, "publish:"+j.op+":queue_timeout", "queue", context.DeadlineExceeded, false)
				return stopped
			case <-j.revision():
				if state, _ := j.recheck(p, queued); state != queued {
					return state
				}
			case p.stateGate <- struct{}{}:
				break gate
			}
		}
		defer func() { <-p.stateGate }()
		if j.op == "readback" {
			if prev, ok := p.committed[w.entity.ID]; ok && prev.generation == w.view.generation {
				if cmp, valid := compareUpdated(w.entity.LastUpdated, prev.latestUpdated()); valid && cmp < 0 {
					return skipped
				}
			}
		} else if p.superseded(&w.view, stateDiff{w.entity, w.stateChanged}, j.op == "diff") {
			return skipped
		}
	}
	for {
		if state, _ := j.recheck(p, queued); state != queued {
			return state
		}
		if stale, _ := p.queue.superseded(j); stale || ctx.Err() != nil || hard.Err() != nil || p.abandoned.Load() {
			return stopped
		}
		if !time.Now().Before(j.admitBy()) {
			p.stopJob(j, "publish:"+j.op+":queue_timeout", "queue", context.DeadlineExceeded, false)
			return stopped
		}
		if w := j.watch; w != nil && w.entity.ID != "" && j.qos == 1 {
			j.stamp = time.Now().UTC()
			var err error
			j.raw, err = json.Marshal(stateAt(p.binding, w.entity, w.source, w.id, j.stamp.Format(time.RFC3339Nano)))
			if err != nil {
				p.stopJob(j, "publish:"+j.op+":encode", "queue", err, false)
				return stopped
			}
			j.size = mqttFrameBytes(j.topic, len(j.raw), 1)
			p.setBudget(ctx, j)
			if !time.Now().Before(j.admitBy()) {
				continue // Enforce the shorter deadline before another attempt.
			}
			if j.large() {
				p.queue.mu.Lock()
				blocked := p.queue.large
				p.queue.mu.Unlock()
				if blocked {
					return queued
				}
			}
		}
		state := p.handoff(ctx, hard, j)
		if state == queued {
			continue
		}
		if state != admitted {
			return state
		}
		if w := j.watch; w != nil && w.entity.ID != "" && j.qos == 1 {
			if p.committed == nil {
				p.committed = make(map[string]committedState)
			}
			next := committedState{generation: w.view.generation, seq: p.stateSeq.Add(1), entity: w.entity, source: w.source, tsMilli: j.stamp.UnixMilli()}
			if prev, ok := p.committed[w.entity.ID]; ok && prev.generation == next.generation {
				next.priorUpdated = prev.latestUpdated()
			}
			p.committed[w.entity.ID] = next
		}
		return admitted
	}
}

func (p *sessionPublisher) handoff(ctx, hard context.Context, j *mqttJob) sendDecision {
	// Atomic ownership distinguishes a canceled queue item from a Publish
	// already inside Paho. The latter has its own bounded write timeout.
	var phase atomic.Uint32
	result := make(chan mqtt.Token, 1)
	decided := make(chan struct{})
	grantBy := j.admitBy()
	callerDeadline, bounded := ctx.Deadline()
	revision := j.revision()
	p.handoffs.Go(func() {
		// Linearize the last revocable point with the result sequence barrier.
		p.queue.mu.Lock()
		select {
		case <-revision:
			p.queue.mu.Unlock()
			close(decided)
			return
		default:
		}
		eligible := (j.op != "full" || j.fullSeq >= p.queue.barrier) && ctx.Err() == nil && hard.Err() == nil && !p.abandoned.Load()
		now := time.Now()
		granted := eligible && now.Before(grantBy) && phase.CompareAndSwap(uint32(queued), uint32(handingOff))
		if granted {
			j.handoff = now
			j.wireDeadline = grantBy
			if j.wireTimeout != 0 {
				j.wireDeadline = now.Add(j.wireTimeout)
				if bounded && callerDeadline.Before(j.wireDeadline) {
					j.wireDeadline = callerDeadline
				}
			}
		}
		p.queue.mu.Unlock()
		close(decided)
		if !granted {
			return
		}
		token := p.client.Publish(j.topic, j.qos, j.retained, j.raw)
		phase.Store(uint32(admitted))
		result <- token
	})
	timer := time.NewTimer(time.Until(grantBy))
	defer timer.Stop()
	// Only the winner of the grant can write the timestamps. A revoked
	// attempt leaves both untouched, even if it is still waiting for mu.
	select {
	case <-decided:
	case <-revision:
	case <-timer.C:
	case <-hard.Done():
	case <-ctx.Done():
	}
	if phase.CompareAndSwap(uint32(queued), uint32(stopped)) {
		return queued
	}
	<-decided
	timer.Reset(time.Until(j.wireDeadline))
	soft := ctx.Done()
	for {
		var reason string
		select {
		case tok := <-result:
			return p.admissionResult(j, tok)
		case <-j.revision():
		case <-timer.C:
		case <-hard.Done():
		case <-soft:
			soft = nil
		}
		if _, reason = j.recheck(p, handingOff); reason == "" {
			if hard.Err() != nil || (j.qos == 1 && ctx.Err() != nil) {
				reason = "shutdown"
			} else if !time.Now().Before(j.wireDeadline) {
				reason = "publish_deadline"
			} else {
				continue
			}
		}
		switch sendDecision(phase.Swap(uint32(stopped))) {
		case admitted:
			j.hardReason = reason
			return p.admissionResult(j, <-result)
		case handingOff:
			if j.op == "offline" {
				p.stopJob(j, "abandon:offline:deadline", "admit", context.DeadlineExceeded, true)
			} else {
				p.stopJob(j, "abandon:"+reason+":admit", "admit", nil, true)
			}
			return stopped
		}
	}
}

func (p *sessionPublisher) admissionResult(j *mqttJob, token mqtt.Token) sendDecision {
	j.admitted = time.Now()
	if token == nil || token.Error() != nil {
		var err error
		if token != nil {
			err = token.Error()
		}
		if j.qos != 0 || !p.client.IsConnectionOpen() {
			p.stopJob(j, "publish:"+j.op+":admit_error", "admit", err, false)
		} else if j.op == "startup" && (j.hardReason == "" || j.hardReason == "publish_deadline") {
			// Paho's obound timeout explicitly rejects the packet before
			// enqueueing. Never retry an admitted write with unknown outcome.
			if class, _ := mqttError(err); class == "admission_timeout" {
				return retryStartup
			}
		}
		return stopped
	}
	j.token = token
	return admitted
}

func (p *sessionPublisher) confirm(ctx context.Context, j *mqttJob) {
	ok := false
	defer func() { p.queue.complete(j); j.done <- ok }()
	hard := p.hardContext(ctx, j)
	timer := time.NewTimer(time.Until(j.wireDeadline))
	defer timer.Stop()
	phase := "qos1_unconfirmed"
	caller := ctx.Done()
	if j.qos == 0 {
		phase = "qos0_write"
		caller = nil // Superseding a full snapshot lets its admitted packet finish.
	}
	for {
		reason := j.hardReason
		if reason == "" {
			select {
			case <-hard.Done():
			case <-caller:
			case <-j.revision():
			case <-j.token.Done():
			case <-timer.C:
			}
			_, reason = j.recheck(p, admitted)
		}
		if reason == "" {
			if hard.Err() != nil || (j.qos == 1 && ctx.Err() != nil) {
				reason = "shutdown"
			} else if !time.Now().Before(j.wireDeadline) {
				reason = "publish_deadline"
			}
		}
		select {
		case <-j.token.Done():
			if err := j.token.Error(); err != nil {
				p.stopJob(j, "publish:"+j.op+":token_error", phase, err, false)
				return
			}
			ok = true
			return
		default:
		}
		if reason == "" {
			continue
		}
		if j.op == "offline" {
			if p.transport != nil && p.transport.offlineWritten.Load() {
				p.stopJob(j, "publish:offline:unconfirmed", phase, context.DeadlineExceeded, false)
			} else {
				p.stopJob(j, "abandon:offline:deadline", phase, context.DeadlineExceeded, true)
			}
			return
		}
		p.stopJob(j, "abandon:"+reason+":write_pending", phase, nil, true)
		return
	}
}

func (p *sessionPublisher) publish(ctx context.Context, op, topic string, retained bool, v any, sequence uint64) bool {
	raw, err := json.Marshal(v)
	if err != nil {
		p.attempt.trigger("publish:"+op+":encode", "queue", op, err, nil)
		return false
	}
	j := p.job(ctx, op, topic, retained, raw)
	j.resultSeq = sequence
	return p.send(ctx, j) == admitted && j.wait(ctx)
}
