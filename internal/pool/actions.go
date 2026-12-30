package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Service parameters are device-local. Every call supplies explicit registry-owned
// entity IDs; selector expansion and forwarding arbitrary endpoints are disallowed.
// A scene is a registered upstream trigger. We verify the trigger's
// identity, source and visibility, not the bridge's internal members.
var services = map[string]map[string]string{
	"switch":              {"turn_on": "", "turn_off": "", "toggle": ""},
	"light":               {"turn_on": "brightness brightness_pct color_temp_kelvin color_temp rgb_color hs_color xy_color transition effect", "turn_off": "transition", "toggle": "transition"},
	"fan":                 {"turn_on": "percentage preset_mode", "turn_off": "", "toggle": "", "set_percentage": "percentage", "set_preset_mode": "preset_mode", "oscillate": "oscillating", "set_direction": "direction"},
	"cover":               {"open_cover": "", "close_cover": "", "stop_cover": "", "set_cover_position": "position", "open_cover_tilt": "", "close_cover_tilt": "", "stop_cover_tilt": "", "set_cover_tilt_position": "tilt_position"},
	"climate":             {"set_temperature": "temperature target_temp_high target_temp_low hvac_mode", "set_hvac_mode": "hvac_mode", "set_fan_mode": "fan_mode", "set_preset_mode": "preset_mode", "set_swing_mode": "swing_mode", "set_humidity": "humidity", "turn_on": "", "turn_off": "", "toggle": ""},
	"lock":                {"lock": "code", "unlock": "code", "open": "code"},
	"humidifier":          {"turn_on": "", "turn_off": "", "toggle": "", "set_humidity": "humidity", "set_mode": "mode"},
	"number":              {"set_value": "value"},
	"select":              {"select_option": "option", "select_next": "cycle", "select_previous": "cycle", "select_first": "", "select_last": ""},
	"button":              {"press": ""},
	"input_button":        {"press": ""},
	"input_boolean":       {"turn_on": "", "turn_off": "", "toggle": ""},
	"input_number":        {"set_value": "value", "increment": "", "decrement": ""},
	"input_select":        {"select_option": "option", "select_next": "cycle", "select_previous": "cycle", "select_first": "", "select_last": ""},
	"scene":               {"turn_on": "transition"},
	"script":              {"turn_on": "", "turn_off": "", "toggle": ""},
	"vacuum":              {"start": "", "stop": "", "pause": "", "return_to_base": "", "clean_spot": "", "set_fan_speed": "fan_speed"},
	"water_heater":        {"turn_on": "", "turn_off": "", "set_temperature": "temperature operation_mode", "set_operation_mode": "operation_mode", "set_away_mode": "away_mode"},
	"valve":               {"open_valve": "", "close_valve": "", "stop_valve": "", "set_valve_position": "position", "toggle": ""},
	"alarm_control_panel": {"alarm_disarm": "code", "alarm_arm_home": "code", "alarm_arm_away": "code", "alarm_arm_night": "code", "alarm_arm_vacation": "code", "alarm_arm_custom_bypass": "code", "alarm_trigger": "code"},
	"media_player":        {"turn_on": "", "turn_off": "", "toggle": "", "volume_set": "volume_level", "volume_mute": "is_volume_muted", "volume_up": "", "volume_down": "", "media_play": "", "media_pause": "", "media_stop": "", "media_next_track": "", "media_previous_track": ""},
}

func Services() object {
	out := object{}
	for domain, names := range services {
		items := object{}
		for name := range names {
			items[name] = object{}
		}
		out[domain] = items
	}
	return out
}
func safeMiss() error {
	return config.NewError(1, "not_found", "device or entity is outside the available pool")
}
func (p *Pool) Do(ctx context.Context, action string, args object) (any, error) {
	if action == "health" {
		p.mu.RLock()
		defer p.mu.RUnlock()
		alerts := []Alert{}
		if p.ready {
			alerts = append(alerts, p.data.alerts...)
		}
		return object{"ready": p.ready, "alerts": alerts}, nil
	}
	id := first(str(args["entity_id"]), str(args["id"]))
	if action == "get" {
		p.mu.RLock()
		defer p.mu.RUnlock()
		if !p.ready {
			return nil, notReady()
		}
		if d, ok := p.data.devices[id]; ok {
			return d, nil
		}
		if e, ok := p.data.entities[id]; ok {
			return e, nil
		}
		return nil, safeMiss()
	}
	snap, _ := p.View()
	if !snap.Ready {
		return nil, notReady()
	}
	switch action {
	case "list":
		return list(snap.Devices, args)
	case "history":
		return p.history(ctx, snap, id, args)
	case "call":
		// This API accepts one device/explicit entity pair. An invalid
		// selector must not silently fall back to the other selector.
		for key, value := range args {
			switch key {
			case "id", "entity_id":
				if str(value) == "" {
					return nil, invalid()
				}
			case "dry_run":
				if _, ok := value.(bool); !ok {
					return nil, invalid()
				}
			case "domain", "service":
				if str(value) == "" {
					return nil, invalid()
				}
			case "data":
				if obj(value) == nil {
					return nil, invalid()
				}
			default:
				// Never discard an additional selector or group metadata.
				return nil, invalid()
			}
		}
		domain, service := str(args["domain"]), str(args["service"])
		if l, r, ok := strings.Cut(service, "."); ok {
			if domain != "" && domain != l {
				return nil, invalid()
			}
			domain, service = l, r
		}
		body := object{}
		for k, v := range obj(args["data"]) {
			body[k] = v
		}
		if _, duplicate := body["entity_id"]; duplicate {
			return nil, invalid()
		}
		entity, ok := p.entity(id)
		if !ok {
			for _, d := range snap.Devices {
				if d.ID == id {
					var matches []Entity
					for _, e := range d.Entities {
						if domain == "" || domain == e.Domain {
							matches = append(matches, e)
						}
					}
					if len(matches) != 1 {
						return nil, invalid()
					}
					entity = matches[0]
					ok = true
					break
				}
			}
		}
		if !ok {
			return nil, safeMiss()
		}
		if deviceID, entityID := str(args["id"]), str(args["entity_id"]); deviceID != "" && entityID != "" && deviceID != entityID && entity.DeviceID != deviceID {
			return nil, safeMiss()
		}
		if domain == "" {
			domain = entity.Domain
		}
		body["entity_id"] = entity.ID
		dry, _ := args["dry_run"].(bool)
		return p.call(ctx, domain, service, body, dry, &entity)
	default:
		return nil, invalid()
	}
}
func list(devices []Device, args object) (any, error) {
	limit := len(devices)
	if n, ok := args["limit"]; ok {
		v, e := strconv.Atoi(fmt.Sprint(n))
		if e != nil || v < 0 {
			return nil, invalid()
		}
		limit = v
	}
	fields := []string{}
	switch value := args["fields"].(type) {
	case string:
		if value != "" {
			fields = strings.Split(value, ",")
		}
	case []string:
		fields = value
	case []any:
		for _, f := range value {
			fields = append(fields, str(f))
		}
	}
	allowed := words("id name manufacturer model model_id area_id online sources entities integration_instance_id integration_domain integration_title")
	for _, f := range fields {
		if !allowed[strings.TrimSpace(f)] {
			return nil, invalid()
		}
	}
	query := strings.ToLower(str(args["query"]))
	filter := str(args["integration"])
	out := []any{}
	for _, d := range devices {
		if len(out) >= limit {
			break
		}
		if !strings.Contains(strings.ToLower(d.Name+" "+d.ID), query) {
			continue
		}
		matched := filter == ""
		for _, s := range d.Sources {
			matched = matched || s.ID == filter || s.Domain == filter
		}
		if !matched {
			continue
		}
		if len(fields) == 0 {
			out = append(out, d)
			continue
		}
		// Project directly; listing IDs must not serialize the entire entity catalog.
		values := object{"id": d.ID, "name": d.Name, "manufacturer": d.Manufacturer, "model": d.Model, "model_id": d.ModelID, "area_id": d.AreaID, "online": d.Online, "sources": d.Sources, "entities": d.Entities, "integration_instance_id": d.IntegrationInstanceID, "integration_domain": d.IntegrationDomain, "integration_title": d.IntegrationTitle}
		subset := object{}
		for _, f := range fields {
			f = strings.TrimSpace(f)
			subset[f] = values[f]
		}
		out = append(out, subset)
	}
	return out, nil
}
func (e Entity) WireState() object {
	return object{"entity_id": e.ID, "state": e.State, "attributes": e.Attributes, "last_changed": e.LastChanged, "last_updated": e.LastUpdated}
}
func (p *Pool) history(ctx context.Context, v Snapshot, id string, args object) (any, error) {
	ids := map[string]bool{}
	for _, d := range v.Devices {
		for _, e := range d.Entities {
			if d.ID == id || e.ID == id {
				ids[e.ID] = true
			}
		}
	}
	if len(ids) == 0 {
		return nil, safeMiss()
	}
	begin := time.Now().UTC().Add(-24 * time.Hour)
	end := time.Now().UTC()
	var err error
	if s := str(args["start"]); s != "" {
		begin, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, invalid()
		}
	}
	if s := str(args["end"]); s != "" {
		end, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, invalid()
		}
	}
	if !end.After(begin) {
		return nil, invalid()
	}
	keys := make([]string, 0, len(ids))
	for k := range ids {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	q := url.Values{"filter_entity_id": {strings.Join(keys, ",")}, "end_time": {end.Format(time.RFC3339)}}
	raw, err := p.engine.REST(ctx, "GET", "/api/history/period/"+begin.Format(time.RFC3339)+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	out := [][]object{}
	groups, _ := raw.([]any)
	for _, group := range groups {
		items := []object{}
		for _, s := range entries(group) {
			entityID := str(s["entity_id"])
			if !ids[entityID] || privateText(entityID, s) {
				continue
			}
			e, ok := p.entity(entityID)
			if !ok {
				continue
			}
			items = append(items, withState(e, s).WireState())
		}
		if len(items) > 0 {
			out = append(out, items)
		}
	}
	return out, nil
}
func targetIDs(v any) []string {
	switch raw := v.(type) {
	case string:
		return []string{raw}
	case []any:
		ids := make([]string, 0, len(raw))
		for _, x := range raw {
			ids = append(ids, str(x))
		}
		return ids
	case []string:
		return raw
	}
	return nil
}

// SingleControlTarget screens the original service selector before any
// deduplication. Only the pool can verify registry ownership and group status.
func SingleControlTarget(domain string, target any) bool {
	ids := targetIDs(target)
	return len(ids) == 1 && validID.MatchString(ids[0]) && strings.HasPrefix(ids[0], domain+".")
}

func (p *Pool) Call(ctx context.Context, domain, service string, body object, dry bool) (any, error) {
	return p.call(ctx, domain, service, body, dry, nil)
}

func sameTarget(old, current Entity) bool {
	return old.registryID != "" && old.registryID == current.registryID && old.ID == current.ID && old.DeviceID == current.DeviceID && old.Source.ID == current.Source.ID && old.Source.Domain == current.Source.Domain && !current.indirect
}

// Reserve the whole set at once. Overlapping requests wait through readback.
func (p *Pool) lockTargets(ctx context.Context, ids []string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.controlMu.Lock()
		busy := false
		for _, id := range ids {
			if p.controlling[id] {
				busy = true
				break
			}
		}
		if !busy {
			for _, id := range ids {
				p.controlling[id] = true
			}
			p.controlMu.Unlock()
			return func() {
				p.controlMu.Lock()
				defer p.controlMu.Unlock()
				for _, id := range ids {
					delete(p.controlling, id)
				}
				close(p.controlChanged)
				p.controlChanged = make(chan struct{})
			}, nil
		}
		wait := p.controlChanged
		p.controlMu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *Pool) liveTargets(ctx context.Context, ids []string, expected map[string]Entity) (map[string]Entity, error) {
	states := make([]any, 0, len(ids))
	for _, id := range ids {
		state, err := p.engine.REST(ctx, "GET", "/api/states/"+id, nil)
		if err != nil {
			return nil, err
		}
		if str(obj(state)["entity_id"]) != id {
			return nil, safeMiss()
		}
		states = append(states, state)
	}
	// Read entity_registry last, immediately before control. Apply the same
	// source, device, visibility and group rules used to build the public pool.
	d, r, c, err := p.registries(ctx)
	if err != nil {
		return nil, err
	}
	live := build(r, d, c, states, "").entities
	for _, id := range ids {
		cached, ok := p.entity(id)
		if !ok || !sameTarget(expected[id], cached) || !sameTarget(expected[id], live[id]) {
			return nil, safeMiss()
		}

	}
	return live, nil
}

func (p *Pool) call(ctx context.Context, domain, service string, body object, dry bool, selected *Entity) (any, error) {
	plan, err := p.prepare(domain, service, body, selected)
	if err != nil {
		return nil, err
	}
	if dry {
		return object{"dry_run": true, "domain": domain, "service": service, "entity_ids": plan.ids}, nil
	}
	return plan.execute(ctx, nil)
}

// PrepareControl pins the selected registry records before the connector records
// its operation claim. A reassignment while claiming cannot select a new device.
// The legacy initiator bit has no effect on authorization or validation.
func (p *Pool) PrepareControl(domain, service string, body object, _ bool) (func(context.Context) (any, error), error) {
	plan, err := p.prepare(domain, service, body, nil)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (any, error) {
		// Keep service acceptance distinct from subsequent state confirmation.
		// A failed POST is ambiguous. Never infer acceptance from a later state.
		var receipt object
		result, err := plan.execute(ctx, &receipt)
		if err != nil {
			return receipt, err
		}
		obj(result)["service_changes"] = receipt["service_changes"]
		return result, nil
	}, nil
}

type controlPlan struct {
	pool            *Pool
	domain, service string
	ids             []string
	expected        map[string]Entity
	body            object
}

// CheckService only exposes fixed, entity-scoped endpoints. The initiator
// is legacy metadata and never changes the service or parameter contract.
func CheckService(domain, service string, body object, _ bool) error {
	fields, ok := services[domain][service]
	if !ok {
		return config.NewError(1, "forbidden", "unsupported device service")
	}
	allowed := words(fields)
	for k, v := range body {
		if k != "entity_id" && (!allowed[k] || !validParameter(k, v)) {
			return invalid()
		}
	}
	switch service {
	case "set_temperature":
		_, single := body["temperature"]
		lo, hasLo := body["target_temp_low"]
		hi, hasHi := body["target_temp_high"]
		if hasLo != hasHi || single == hasLo {
			return invalid()
		}
		if hasLo {
			a, _ := number(lo)
			b, _ := number(hi)
			if a > b {
				return invalid()
			}
		}
	case "set_cover_position", "set_valve_position", "set_cover_tilt_position", "set_percentage", "set_direction", "set_hvac_mode", "set_fan_mode", "set_preset_mode", "set_swing_mode", "set_humidity", "set_mode", "set_value", "select_option", "set_fan_speed", "set_operation_mode", "set_away_mode", "volume_set", "volume_mute", "oscillate":
		// Each of these services takes exactly one required setting.
		if _, ok := body[fields]; !ok {
			return invalid()
		}
		if integerPercent(domain, service) {
			n, _ := number(body[fields]) // Already validated as a percentage.
			if n != math.Trunc(n) {
				return invalid()
			}
		}
	}
	return nil
}

// Core coerces these percentages to integers before invoking the entity.
func integerPercent(domain, service string) bool {
	return domain == "valve" && service == "set_valve_position" ||
		domain == "climate" && service == "set_humidity"
}

func finiteNumber(v any) bool {
	switch n := v.(type) {
	case int:
		return true
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0)
	}
	return false
}

func validParameter(k string, v any) bool {
	switch k {
	case "is_volume_muted", "oscillating", "cycle":
		_, ok := v.(bool)
		return ok
	case "away_mode":
		_, ok := v.(bool)
		return ok || v == "on" || v == "off"
	case "rgb_color", "hs_color", "xy_color":
		values, ok := v.([]any)
		size := 2
		if k == "rgb_color" {
			size = 3
		}
		if !ok || len(values) != size {
			return false
		}
		for _, item := range values {
			if !finiteNumber(item) {
				return false
			}
		}
		return true
	case "humidity", "percentage", "brightness_pct", "position", "tilt_position":
		n, ok := number(v)
		return finiteNumber(v) && ok && n >= 0 && n <= 100
	case "temperature", "target_temp_low", "target_temp_high", "value", "brightness", "color_temp", "color_temp_kelvin", "transition", "volume_level":
		return finiteNumber(v)
	case "code", "option", "preset_mode", "mode", "hvac_mode", "fan_mode", "swing_mode", "direction", "effect", "fan_speed", "operation_mode":
		return strings.TrimSpace(str(v)) != "" && !strings.ContainsRune(str(v), 0)
	}
	return false
}

func (p *Pool) prepare(domain, service string, body object, selected *Entity) (*controlPlan, error) {
	if err := CheckService(domain, service, body, false); err != nil {
		return nil, err
	}
	ids := targetIDs(body["entity_id"])
	if len(ids) == 0 || len(ids) > 64 {
		return nil, invalid()
	}
	before := map[string]Entity{}
	targets := make([]string, 0, len(ids))
	for _, id := range ids {
		e, ok := p.entity(id)
		if !validID.MatchString(id) || !ok || e.indirect || e.Domain != domain || e.registryID == "" || (selected != nil && !sameTarget(*selected, e)) {
			return nil, safeMiss()
		}
		if _, already := before[id]; !already {
			targets = append(targets, id)
			before[id] = e
		}
	}
	ids = targets
	scopedBody := object{}
	for k, v := range body {
		scopedBody[k] = v
	}
	if integerPercent(domain, service) {
		key := services[domain][service]
		n, _ := number(scopedBody[key])
		scopedBody[key] = int(n) // Use the same value for dispatch and readback.
	}
	if mired, ok := scopedBody["color_temp"]; ok {
		n, valid := number(mired)
		kelvin := math.Round(1_000_000 / n)
		if _, both := scopedBody["color_temp_kelvin"]; both || !valid || n <= 0 || math.IsNaN(kelvin) || kelvin < 1 || kelvin > math.MaxInt32 {
			return nil, invalid()
		}
		delete(scopedBody, "color_temp")
		scopedBody["color_temp_kelvin"] = int(kelvin)
	}
	scopedBody["entity_id"] = ids
	return &controlPlan{pool: p, domain: domain, service: service, ids: ids, expected: before, body: scopedBody}, nil
}

func (plan *controlPlan) execute(ctx context.Context, receipt *object) (any, error) {
	if receipt != nil {
		*receipt = object{"rejected": true}
	}
	p, ids, domain, service, scopedBody := plan.pool, plan.ids, plan.domain, plan.service, plan.body
	release, err := p.lockTargets(ctx, ids)
	if err != nil {
		return nil, err
	}
	defer release()
	before, err := p.liveTargets(ctx, ids, plan.expected)
	if err != nil {
		return nil, err
	}
	if err := engine.CheckServiceGuard(ctx); err != nil {
		return nil, err
	}
	if receipt != nil {
		*receipt = nil
	}
	changed, err := p.engine.REST(ctx, "POST", "/api/services/"+domain+"/"+service, scopedBody)
	if err != nil {
		return nil, err
	}
	if receipt != nil {
		// Only report the requested entity and its timestamp. The engine response
		// may include unrelated state and attributes from the same service call.
		states := []object{}
		if rows, ok := changed.([]any); ok {
			for _, row := range rows {
				state := obj(row)
				if _, target := before[str(state["entity_id"])]; target {
					states = append(states, object{"entity_id": state["entity_id"], "state": state["state"], "last_updated": state["last_updated"]})
				}
			}
		}
		*receipt = object{"accepted": true, "service_changes": states}
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows := make([]object, 0, len(ids))
	for {
		rows = rows[:0]
		matched := true
		for _, id := range ids {
			old := before[id]
			e, ok := p.entity(id)
			if !ok || !sameTarget(old, e) {
				return nil, safeMiss()
			}
			raw, err := p.engine.REST(wait, "GET", "/api/states/"+id, nil)
			if err != nil {
				return nil, err
			}
			state := obj(raw)
			if str(state["entity_id"]) != id {
				return nil, safeMiss()
			}
			observed := withState(e, state)
			if observed.indirect {
				return nil, safeMiss()
			}
			matched = matched && confirmed(old, observed, service, scopedBody)
			rows = append(rows, observed.WireState())
		}
		if matched {
			return object{"confirmed": true, "states": rows}, nil
		}
		select {
		case <-wait.Done():
			return nil, config.NewError(4, "readback_timeout", "device state did not confirm the requested change")
		case <-time.After(100 * time.Millisecond):
		}
	}
}
func number(v any) (float64, bool) { n, e := strconv.ParseFloat(fmt.Sprint(v), 64); return n, e == nil }
func sameSetting(a, b any) bool {
	if a == nil || b == nil {
		return false
	}
	if x, ok := number(a); ok {
		if y, ok := number(b); ok {
			return math.Abs(x-y) < 0.001
		}
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
func confirmed(old, now Entity, service string, body object) bool {
	if !now.Available || now.State == "unknown" || now.State == "" {
		return false
	}
	// Validate every observable parameter, including those sent with turn_on.
	for k, v := range body {
		switch k {
		case "entity_id", "transition", "code", "cycle":
			continue
		case "operation_mode":
			if !sameSetting(now.State, v) && !sameSetting(now.Attributes[k], v) {
				return false
			}
			continue
		case "away_mode":
			got := now.Attributes[k]
			if !sameSetting(got, v) && !(got == true && v == "on" || got == false && v == "off" || got == "on" && v == true || got == "off" && v == false) {
				return false
			}
			continue
		case "option", "hvac_mode", "value":
			if !sameSetting(now.State, v) {
				return false
			}
			continue
		case "position":
			k = "current_position"
		case "tilt_position":
			k = "current_tilt_position"
		case "color_temp_kelvin":
			want, ok := number(v)
			got, ok2 := number(now.Attributes[k])
			if !ok || !ok2 || !(math.Abs(got-want) <= 1) {
				return false
			}
			continue
		case "brightness_pct":
			n, ok := number(v)
			actual, ok2 := number(now.Attributes["brightness"])
			if !ok || !ok2 || math.Abs(actual-n*2.55) > 1 {
				return false
			}
			continue
		}
		if !sameSetting(now.Attributes[k], v) {
			return false
		}
	}
	switch service {
	case "turn_on":
		if now.Domain == "scene" {
			return now.State != old.State
		}
		return PowerStateMatches(now.Domain, "on", now.State)
	case "turn_off":
		return now.State == "off"
	case "toggle":
		if now.Domain == "valve" {
			return old.State == "closed" && now.State == "open" || old.State == "open" && now.State == "closed"
		}
		return old.State == "off" && now.State != "off" || old.State != "off" && now.State == "off"
	case "lock":
		return now.State == "locked"
	case "unlock":
		return now.State == "unlocked"
	case "open":
		return now.State == "open" || now.State == "opening"
	case "open_cover", "open_valve":
		return now.State == "open" || now.State == "opening"
	case "close_cover", "close_valve":
		return now.State == "closed" || now.State == "closing"
	case "stop_cover", "stop_cover_tilt", "stop_valve":
		return now.State != "opening" && now.State != "closing"
	case "open_cover_tilt":
		return sameSetting(now.Attributes["current_tilt_position"], 100)
	case "close_cover_tilt":
		return sameSetting(now.Attributes["current_tilt_position"], 0)
	case "volume_up", "volume_down":
		a, ok := number(old.Attributes["volume_level"])
		b, ok2 := number(now.Attributes["volume_level"])
		return ok && ok2 && (service == "volume_up" && b > a || service == "volume_down" && b < a)
	case "media_play":
		return now.State == "playing"
	case "media_pause":
		return now.State == "paused"
	case "media_stop":
		return now.State == "idle" || now.State == "off"
	case "alarm_disarm":
		return now.State == "disarmed"
	case "alarm_trigger":
		return now.State == "triggered"
	case "alarm_arm_home", "alarm_arm_away", "alarm_arm_night", "alarm_arm_vacation", "alarm_arm_custom_bypass":
		return now.State == "armed_"+strings.TrimPrefix(service, "alarm_arm_")
	case "start", "clean_spot":
		return now.State == "cleaning"
	case "stop":
		return now.State == "idle" || now.State == "docked"
	case "pause":
		return now.State == "paused"
	case "return_to_base":
		return now.State == "returning" || now.State == "docked"
	case "increment", "decrement":
		a, ok := number(old.State)
		b, ok2 := number(now.State)
		return ok && ok2 && (service == "increment" && b > a || service == "decrement" && b < a)
	case "select_first", "select_last":
		options, _ := now.Attributes["options"].([]any)
		if len(options) == 0 {
			return false
		}
		if service == "select_first" {
			return now.State == options[0]
		}
		return now.State == options[len(options)-1]
	case "press", "select_next", "select_previous":
		return now.State != old.State
	case "media_previous_track", "media_next_track":
		// Track identifiers may contain signed URLs and never enter public attributes.
		return now.track != "" && now.track != old.track
	}
	return len(body) > 1 // All settings were observed above.
}

// PowerStateMatches is shared with LAN event attribution. Some powered
// devices report their operating mode instead of "on".
func PowerStateMatches(domain, want, got string) bool {
	if want == "on" && (domain == "climate" || domain == "water_heater" || domain == "media_player") {
		return got != "" && got != "off" && got != "unavailable" && got != "unknown"
	}
	return got == want
}
