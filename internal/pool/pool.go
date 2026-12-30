// Package pool projects three engine registries and live states into device-scoped records.
package pool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type object = map[string]any
type backend interface {
	REST(context.Context, string, string, any) (any, error)
	WS(context.Context, string, map[string]any) (any, error)
	Watch(context.Context, func(string, map[string]any))
}
type Source struct {
	ID     string `json:"id"`
	Domain string `json:"domain"`
	Title  string `json:"title"`
}
type Entity struct {
	InstanceID  string `json:"-"`
	ID          string `json:"id"`
	StableID    string `json:"stable_id,omitempty"`
	MainFeature bool   `json:"main_feature,omitempty"`
	DeviceID    string `json:"device_id"`
	Name        string `json:"name"`
	Domain      string `json:"domain"`
	State       string `json:"state"`
	Available   bool   `json:"available"`
	Source      Source `json:"source"`
	AreaID      string `json:"area_id,omitempty"`
	Attributes  object `json:"attributes"`
	LastChanged string `json:"last_changed,omitempty"`
	LastUpdated string `json:"last_updated,omitempty"`
	registryID  string
	indirect    bool
	track       string
}
type Device struct {
	InstanceID            string   `json:"-"`
	ID                    string   `json:"id"`
	Name                  string   `json:"name"`
	Manufacturer          string   `json:"manufacturer,omitempty"`
	Model                 string   `json:"model,omitempty"`
	ModelID               string   `json:"model_id,omitempty"`
	ViaDeviceID           string   `json:"via_device_id,omitempty"`
	AreaID                string   `json:"area_id,omitempty"`
	Online                bool     `json:"online"`
	Sources               []Source `json:"sources"`
	IntegrationInstanceID string   `json:"integration_instance_id,omitempty"`
	IntegrationDomain     string   `json:"integration_domain,omitempty"`
	IntegrationTitle      string   `json:"integration_title,omitempty"`
	Entities              []Entity `json:"entities"`
}
type Alert struct {
	Source
	State string `json:"state"`
}
type dataset struct {
	owners   DeviceOwners
	devices  map[string]Device
	entities map[string]Entity
	alerts   []Alert
	version  string
}
type Snapshot struct {
	Owners        DeviceOwners `json:"-"`
	Generation    uint64       `json:"-"` // Changes on invalidation, not ordinary state updates.
	Ready         bool
	Devices       []Device
	EngineVersion string
}
type Pool struct {
	// OnRegistry runs once per complete refresh, outside mu. Install before Run.
	OnRegistry     func(DeviceOwners)
	controlMu      sync.Mutex
	controlling    map[string]bool
	controlChanged chan struct{}
	engine         backend
	mu             sync.RWMutex
	data           dataset
	ready          bool
	changes        chan struct{}
	generation     uint64
	dirty          chan struct{}
	connected      bool
	connection     uint64
	snapshotConn   uint64
	watchEpoch     uint64
	cancelWatch    context.CancelFunc
	pending        map[string]object
}

func New(c *engine.Client) *Pool { return newPool(c) }
func newPool(c backend) *Pool {
	return &Pool{engine: c, controlling: map[string]bool{}, controlChanged: make(chan struct{}), changes: make(chan struct{}), dirty: make(chan struct{}, 1)}
}
func obj(v any) object { m, _ := v.(map[string]any); return m }
func str(v any) string { s, _ := v.(string); return s }
func first(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

var system = words("homeassistant backup conversation person zone sun hassio system_health homeassistant_alerts persistent_notification cloud default_config frontend onboarding config webhook recorder shopping_list google_translate radio_browser go2rtc bluetooth ssdp zeroconf dhcp usb network analytics automation group template universal helpers input_datetime input_text timer counter schedule update core integrations repairs supervisor met weather")
var validID = regexp.MustCompile(`^[a-z0-9_]+\.[a-z0-9_]+$`)
var attributes = words("friendly_name device_class unit_of_measurement icon supported_features brightness effect color_mode supported_color_modes rgb_color hs_color xy_color color_temp_kelvin min_color_temp_kelvin max_color_temp_kelvin temperature current_temperature target_temp_high target_temp_low min_temp max_temp target_temp_step hvac_mode hvac_modes hvac_action fan_mode fan_modes preset_mode preset_modes swing_mode swing_modes fan_speed fan_speed_list operation_mode operation_list away_mode humidity current_humidity min_humidity max_humidity current_position current_tilt_position percentage percentage_step oscillating direction volume_level is_volume_muted battery_level min max step mode options editable assumed_state state_class")

func cleanAttrs(m object) object {
	out := object{}
	for k, v := range m {
		if attributes[k] && publicValue(v) {
			out[k] = v
		}
	}
	return out
}
func publicValue(v any) bool {
	switch x := v.(type) {
	case nil, string, bool, float64, int:
		return true
	case []any:
		for _, item := range x {
			switch item.(type) {
			case string, float64, bool, int:
			default:
				return false
			}
		}
		return true
	}
	return false
}
func internalEntity(id string) bool {
	if !validID.MatchString(id) {
		return true
	}
	dom, key, _ := strings.Cut(id, ".")
	if system[dom] || strings.HasPrefix(key, "backup_") {
		return true
	}
	for _, prefix := range []string{"seenzus_mqtt_bridge_", "seenzusai_mqtt_bridge_", "savanai_bridge_"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}
func entries(v any) []object {
	a, _ := v.([]any)
	out := make([]object, 0, len(a))
	for _, raw := range a {
		if m := obj(raw); m != nil {
			out = append(out, m)
		}
	}
	return out
}
func contains(raw any, id string) bool {
	a, _ := raw.([]any)
	for _, v := range a {
		if str(v) == id {
			return true
		}
	}
	return false
}
func index(rows []object, key string) map[string]object {
	m := make(map[string]object, len(rows))
	for _, v := range rows {
		if id := str(v[key]); id != "" {
			m[id] = v
		}
	}
	return m
}

// A text state is safe to export only when the producer explicitly supplies its
// public mode. Recorder and transient events may omit attributes.
func privateText(id string, state object) bool {
	return strings.HasPrefix(id, "text.") && obj(state["attributes"])["mode"] != "text"
}

// AccountVisible applies the same source exclusions to the account overview
// and to device membership. Disabled accounts remain visible for repair.
func AccountVisible(domain, source string) bool {
	return domain != "" && !system[domain] && domain != "seenzus_bridge" && source != "onboarding" && source != "system" && source != "ignore"
}

func build(registry, devices, configs, states any, version string) dataset {
	data := dataset{devices: map[string]Device{}, entities: map[string]Entity{}, alerts: []Alert{}, version: version}
	data.owners = deviceOwners(devices, registry)
	dr := index(entries(devices), "id")
	cr := index(entries(configs), "entry_id")
	sr := index(entries(states), "entity_id")
	sources := map[string]Source{}
	for id, c := range cr {
		domain := str(c["domain"])
		if !AccountVisible(domain, str(c["source"])) || c["disabled_by"] != nil {
			continue
		}
		src := Source{id, domain, str(c["title"])}
		state := str(c["state"])
		if state != "loaded" {
			if state != "" {
				data.alerts = append(data.alerts, Alert{src, state})
			}
			continue
		}
		sources[id] = src
	}
	sort.Slice(data.alerts, func(i, j int) bool { return data.alerts[i].ID < data.alerts[j].ID })
	for _, r := range entries(registry) {
		id, did, cid := str(r["entity_id"]), str(r["device_id"]), str(r["config_entry_id"])
		d, s, src := dr[did], sr[id], sources[cid]
		if privateText(id, s) || (strings.HasPrefix(id, "text.") && obj(r["capabilities"])["mode"] == "password") {
			continue
		}
		if internalEntity(id) || d == nil || s == nil || src.ID == "" || !contains(d["config_entries"], cid) || str(r["platform"]) != src.Domain || r["entity_category"] != nil || r["hidden_by"] != nil || r["disabled_by"] != nil || d["disabled_by"] != nil || d["entry_type"] == "service" {
			continue
		}
		e := Entity{ID: id, registryID: str(r["id"]), StableID: first(str(r["id"]), str(r["unique_id"])), DeviceID: did, Domain: strings.SplitN(id, ".", 2)[0], Source: src, AreaID: first(str(r["area_id"]), str(d["area_id"]))}
		e.MainFeature = r["has_entity_name"] == true && r["name"] == nil
		e = withState(e, s)
		e.Name = first(str(r["name"]), str(r["original_name"]), str(e.Attributes["friendly_name"]), id)
		data.entities[id] = e
		dev, ok := data.devices[did]
		if !ok {
			dev = Device{ID: did, Name: first(str(d["name_by_user"]), str(d["name"]), did), Manufacturer: str(d["manufacturer"]), Model: str(d["model"]), ModelID: str(d["model_id"]), AreaID: str(d["area_id"])}
		}
		dev.Entities = append(dev.Entities, e)
		data.devices[did] = dev
	}
	for id, d := range data.devices {
		if via := str(dr[id]["via_device_id"]); via != "" {
			if _, ok := data.devices[via]; ok {
				d.ViaDeviceID = via
			}
		}
		groups := map[string]Source{}
		for _, e := range d.Entities {
			groups[e.Source.ID] = e.Source
			d.Online = d.Online || e.Available
		}
		for _, g := range groups {
			d.Sources = append(d.Sources, g)
		}
		sort.Slice(d.Sources, func(i, j int) bool { return d.Sources[i].ID < d.Sources[j].ID })
		if len(d.Sources) == 1 {
			g := d.Sources[0]
			d.IntegrationInstanceID, d.IntegrationDomain, d.IntegrationTitle = g.ID, g.Domain, g.Title
		}
		sort.Slice(d.Entities, func(i, j int) bool { return d.Entities[i].ID < d.Entities[j].ID })
		data.devices[id] = d
	}
	return data
}
func withState(e Entity, s object) Entity {
	e.State = str(s["state"])
	e.Available = e.State != "unavailable"
	raw := obj(s["attributes"])
	e.Attributes = cleanAttrs(raw)
	// Only explicit membership is detectable here. A bridge-defined scene
	// may expose no member fields even when it operates multiple devices.
	e.indirect = false
	for _, key := range []string{"entity_id", "entity_ids", "children", "group_members", "members"} {
		if _, present := raw[key]; present {
			e.indirect = true
			break
		}
	}
	e.track = ""
	if track := str(raw["media_content_id"]); track != "" {
		sum := sha256.Sum256([]byte(track))
		e.track = hex.EncodeToString(sum[:])
	}
	e.LastChanged = str(s["last_changed"])
	e.LastUpdated = str(s["last_updated"])
	return e
}
func (p *Pool) signal() { close(p.changes); p.changes = make(chan struct{}) }

// RequestRefresh coalesces discovery after an integration connects. The
// existing snapshot remains usable until the registry has been read.
func (p *Pool) RequestRefresh() {
	select {
	case p.dirty <- struct{}{}:
	default:
	}
}

// AfterRemoval fences both the old view and any refresh begun before DELETE.
func (p *Pool) AfterRemoval() { p.invalidate(true) }

// ProjectionChanged fences queued MQTT observations when the connector
// rotates device instance IDs without an engine registry change.
func (p *Pool) ProjectionChanged() {
	p.mu.Lock()
	p.generation++
	p.signal()
	p.mu.Unlock()
	// A concurrent refresh may have lost the publication race.
	p.RequestRefresh()
}

func (p *Pool) invalidate(refresh bool) {
	p.mu.Lock()
	p.generation++
	p.ready = false
	p.signal()
	p.mu.Unlock()
	if refresh {
		p.RequestRefresh()
	}
}
func (p *Pool) watchEvent(epoch uint64, kind string, data object) {
	if kind != "state_changed" {
		p.mu.Lock()
		if epoch != p.watchEpoch {
			p.mu.Unlock()
			return
		}
		switch kind {
		case "connected":
			p.connected = true
			p.connection++
		case "disconnected":
			p.connected = false
		}
		p.generation++
		p.ready = false
		p.pending = make(map[string]object)
		p.signal()
		online := p.connected
		p.mu.Unlock()
		if online {
			select {
			case p.dirty <- struct{}{}:
			default:
			}
		}
		return
	}
	if d := obj(data["data"]); d != nil {
		data = d
	}
	id := str(data["entity_id"])
	s := obj(data["new_state"])
	hidden := privateText(id, s)
	if hidden {
		s = nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if epoch != p.watchEpoch {
		return
	}
	if !p.ready {
		if p.connected && validID.MatchString(id) {
			if len(p.pending) >= 1024 {
				p.generation++
				clear(p.pending)
				select {
				case p.dirty <- struct{}{}:
				default:
				}
			}
			p.pending[id] = s
		}
		return
	}
	e, ok := p.data.entities[id]
	if !ok || s == nil {
		// Discovery can deliver the first state after the registry update.
		// Unregistered noise is excluded during the ensuing snapshot.
		wasPrivate := privateText(id, obj(data["old_state"]))
		if !internalEntity(id) && (ok || (!hidden && (data["old_state"] == nil || wasPrivate))) {
			p.generation++
			p.ready = false
			p.signal()
			select {
			case p.dirty <- struct{}{}:
			default:
			}
		}
		return
	}
	e = withState(e, s)
	p.data.entities[id] = e
	d := p.data.devices[e.DeviceID]
	d.Entities = append([]Entity(nil), d.Entities...)
	d.Online = false
	for i, v := range d.Entities {
		if v.ID == id {
			d.Entities[i] = e
		}
		d.Online = d.Online || d.Entities[i].Available
	}
	p.data.devices[d.ID] = d
	p.signal()
}
func (p *Pool) registries(ctx context.Context) (devices, registry, configsData any, err error) {
	gather := func(typ string) (any, error) { return p.engine.WS(ctx, typ, nil) }
	d, e := gather("config/device_registry/list")
	if e != nil {
		return nil, nil, nil, e
	}
	c, e := gather("config_entries/get")
	if e != nil {
		return nil, nil, nil, e
	}
	flows, e := gather("config_entries/flow/progress")
	if e != nil {
		return nil, nil, nil, e
	}
	configs := index(entries(c), "entry_id")
	for _, flow := range entries(flows) {
		fc := obj(flow["context"])
		entry := configs[str(fc["entry_id"])]
		if fc["source"] == "reauth" && entry != nil && entry["domain"] == flow["handler"] {
			entry["state"] = "reauth_required"
		}
	}
	r, e := gather("config/entity_registry/list")
	if e != nil {
		return nil, nil, nil, e
	}
	for _, rows := range []any{d, r, c, flows} {
		if _, ok := rows.([]any); !ok {
			return nil, nil, nil, notReady()
		}
	}
	return d, r, c, nil
}

func (p *Pool) refresh(ctx context.Context) error {
	p.mu.Lock()
	generation, conn := p.generation, p.connection
	online := p.connected
	clear(p.pending)
	p.mu.Unlock()
	if !online {
		return nil
	}
	d, r, c, e := p.registries(ctx)
	if e != nil {
		return e
	}
	cfg, e := p.engine.REST(ctx, "GET", "/api/config", nil)
	if e != nil {
		return e
	}
	s, e := p.engine.REST(ctx, "GET", "/api/states", nil)
	if e != nil {
		return e
	}
	if _, ok := s.([]any); !ok {
		return notReady()
	}
	data := build(r, d, c, s, str(obj(cfg)["version"]))
	p.mu.Lock()
	if p.generation == generation && p.connected && p.connection == conn {
		if len(p.pending) > 0 {
			states := index(entries(s), "entity_id")
			for id, state := range p.pending {
				if state == nil {
					delete(states, id)
				} else {
					old := states[id]
					if old == nil || str(state["last_updated"]) >= str(old["last_updated"]) {
						states[id] = state
					}
				}
			}
			merged := make([]any, 0, len(states))
			for _, row := range states {
				merged = append(merged, row)
			}
			data = build(r, d, c, merged, str(obj(cfg)["version"]))
			clear(p.pending)
		}
		p.data = data
		p.snapshotConn = conn
		p.ready = true
		p.signal()
		p.mu.Unlock()
		if p.OnRegistry != nil {
			p.OnRegistry(data.owners)
		}
		return nil
	}
	p.mu.Unlock()
	return nil
}

// Each watcher owns its callback epoch. Cancel and join it before starting
// the next Watch so even a late authenticated callback cannot cross a reset.
func (p *Pool) watch(ctx context.Context) {
	for ctx.Err() == nil {
		worker, cancel := context.WithCancel(ctx)
		p.mu.Lock()
		p.watchEpoch++
		epoch := p.watchEpoch
		p.cancelWatch = cancel
		p.mu.Unlock()
		p.engine.Watch(worker, func(kind string, data object) { p.watchEvent(epoch, kind, data) })
		cancel()
		p.mu.Lock()
		p.cancelWatch = nil
		reset := p.watchEpoch != epoch
		if !reset {
			p.resetSubscriptionLocked()
		}
		p.mu.Unlock()
		if !reset {
			return
		}
	}
}

func (p *Pool) resetSubscriptionLocked() {
	p.watchEpoch++
	p.generation++
	p.ready, p.connected = false, false
	p.snapshotConn = 0
	clear(p.pending)
	p.signal()
}

func (p *Pool) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() { defer close(done); p.watch(ctx) }()
	defer func() { <-done }()
	for {
		select {
		case <-ctx.Done():
			p.invalidate(false)
			return
		case <-p.dirty:
			// Coalesce device, entity and configuration updates from one discovery.
			select {
			case <-ctx.Done():
				return
			case <-time.After(35 * time.Millisecond):
			}
			attempt, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := p.refresh(attempt)
			cancel()
			if err != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				p.invalidate(true)
			}
		}
	}
}

// EngineVersion only reports a synchronized runtime, never a configured tag.
func (p *Pool) EngineVersion() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.ready || !p.connected || p.snapshotConn != p.connection {
		return ""
	}
	return p.data.version
}

// VerifyRestart is called only after replacement. Fence callbacks under the
// same lock that publishes events and snapshots, then force a new dial. A
// refresh from the previous connection can no longer publish its result.
func (p *Pool) VerifyRestart(ctx context.Context, want string, confirm func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	before := p.connection
	p.resetSubscriptionLocked()
	cancel := p.cancelWatch
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for {
		p.mu.RLock()
		conn := p.connection
		ready := conn > before && p.syncedLocked(conn)
		version, changed := p.data.version, p.changes
		p.mu.RUnlock()
		if ready {
			if want != "" && version != want {
				return errors.New("unexpected engine version")
			}
			if confirm != nil {
				if err := confirm(); err != nil {
					return err
				}
			}
			// The final Docker identity check may have yielded to a disconnect,
			// another subscription or a registry change.
			p.mu.RLock()
			valid := p.syncedLocked(conn) && p.data.version == version
			p.mu.RUnlock()
			if !valid {
				return errors.New("engine subscription changed during verification")
			}
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (p *Pool) syncedLocked(conn uint64) bool {
	return p.connected && p.ready && p.connection == conn && p.snapshotConn == conn
}

func (p *Pool) View() (Snapshot, <-chan struct{}) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	v := Snapshot{Generation: p.generation, Ready: p.ready, EngineVersion: p.data.version, Devices: []Device{}}
	if p.ready {
		v.Owners = p.data.owners
		for _, d := range p.data.devices {
			v.Devices = append(v.Devices, d)
		}
		sort.Slice(v.Devices, func(i, j int) bool { return v.Devices[i].ID < v.Devices[j].ID })
	}
	return v, p.changes
}
func (p *Pool) entity(id string) (Entity, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.data.entities[id]
	return e, ok && p.ready
}
func notReady() error {
	return config.NewError(4, "engine_not_ready", "device registries are synchronizing")
}
func invalid() error {
	return config.NewError(2, "invalid_argument", "invalid device, entity or service parameters")
}
