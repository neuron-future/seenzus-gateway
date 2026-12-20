package pool

import (
	"context"
	"regexp"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// ManualCode identifies a refused high-risk action in every client envelope.
const ManualCode = "manual_action_required"

// ManualMessage is shown to the user as is.
const ManualMessage = "这个操作请在设备上或原来的 App 里完成。"

func manualOnly() error { return config.NewError(3, ManualCode, ManualMessage) }

type personKey struct{}

// ByPerson is an internal policy fixture. No local session proves a direct press.
// Everything else counts as an agent, including the CLI and the HTTP API,
// because an agent can run the same commands. Never derive this mark from
// request arguments.
func ByPerson(ctx context.Context) context.Context {
	return context.WithValue(ctx, personKey{}, true)
}
func byPerson(ctx context.Context) bool { v, _ := ctx.Value(personKey{}).(bool); return v }

// risk describes why an agent may not switch something on. It is derived from
// registry records, so a live check sees the same facts as the cached pool.
type risk uint8

const (
	riskHeat risk = 1 << iota // heating or gas equipment, by type or by name
	riskLock                  // an auxiliary control on the same device as a lock
)

// Names only add protection. A plain socket with a neutral name that feeds a
// heater or a gas valve cannot be recognized.
var riskWords = regexp.MustCompile(`(?:^|[^a-z])(?:gas|lpg|heat|heats|heater|heaters|heating|boiler|furnace|stove|cooktop|hob|oven|kettle|radiator|fireplace|thermostat|geyser|hvac|aircon|air conditioner|air conditioning)(?:$|[^a-z])` +
	`|燃气|煤气|天然气|液化气|沼气|灶|热水器|热水壶|电水壶|加热|电热|制热|取暖|电暖|暖气|暖风|暖炉|地暖|采暖|供暖|供热|壁挂炉|锅炉|油汀|浴霸|烤箱|恒温|温控|空调`)
var lockWords = regexp.MustCompile(`(?:^|[^a-z])(?:unlock|door lock|smart lock)(?:$|[^a-z])|开锁|解锁|门锁`)
var wordBreaks = strings.NewReplacer("_", " ", "-", " ", ".", " ")

func matches(words *regexp.Regexp, names ...any) bool {
	for _, v := range names {
		if words.MatchString(wordBreaks.Replace(strings.ToLower(str(v)))) {
			return true
		}
	}
	return false
}

// deviceRisks looks at every registered entity, including hidden and disabled
// ones. A heater may expose its power switch while hiding its main entity.
func deviceRisks(registry any, states map[string]object) map[string]risk {
	out := map[string]risk{}
	for _, r := range entries(registry) {
		if str(r["device_id"]) == "" {
			continue
		}
		if str(obj(states[str(r["entity_id"])]["attributes"])["device_class"]) == "gas" {
			out[str(r["device_id"])] |= riskHeat
		}
		domain, _, _ := strings.Cut(str(r["entity_id"]), ".")
		switch domain {
		case "climate", "water_heater", "valve":
			out[str(r["device_id"])] |= riskHeat
		case "lock":
			out[str(r["device_id"])] |= riskLock
		}
	}
	return out
}

func entityRisk(inherited risk, registry, device, state object) risk {
	attrs := obj(state["attributes"])
	names := []any{registry["entity_id"], registry["name"], registry["original_name"], registry["translation_key"], attrs["friendly_name"], registry["device_class"], registry["original_device_class"]}
	// An ordinary lamp on the same device is independent. A lamp with its
	// own risk markers or a wrapped switch is still restricted.
	if strings.HasPrefix(str(registry["entity_id"]), "light.") && registry["platform"] != "switch_as_x" {
		inherited = 0
	} else {
		names = append(names, device["name"], device["name_by_user"], device["model"], device["model_id"])
	}
	if matches(riskWords, names...) {
		inherited |= riskHeat
	}
	if matches(lockWords, names...) {
		inherited |= riskLock
	}
	// These helpers wrap another entity and can hide what it controls.
	switch str(registry["platform"]) {
	case "generic_thermostat", "generic_hygrostat":
		inherited |= riskHeat
	}
	return inherited
}

// agentMay reports whether an agent may run an action from the services table.
// Reading, locking and switching off stay available. Anything not listed as
// harmless for a risky target is refused, so a new action starts out blocked.
func agentMay(domain, service string, body object, e Entity) bool {
	switch domain {
	case "lock":
		return service == "lock"
	case "climate", "water_heater", "valve":
		return switchesOff(service, body)
	case "switch", "select", "number":
		// Off may mean unlocked on a switch that belongs to a lock.
		if e.risk&riskLock != 0 {
			return false
		}
	case "light":
		// A lamp on a heater is only a lamp, unless it wraps a switch.
		if e.risk == 0 {
			return true
		}
		if e.risk&riskLock != 0 {
			return false
		}
	case "media_player":
		return true
	}
	if switchesOff(service, body) {
		return true
	}
	if e.risk&riskHeat != 0 || domain == "cover" && e.risk&riskLock != 0 {
		return false
	}
	for _, key := range []string{"preset_mode", "mode", "option"} {
		if matches(riskWords, body[key]) || matches(lockWords, body[key]) {
			return false
		}
	}
	// Switching on resumes the last mode and cycling picks the next one, so
	// neither says whether the result heats.
	if domain == "fan" || domain == "humidifier" || service == "select_next" || service == "select_previous" {
		for _, key := range []string{"preset_mode", "preset_modes", "mode", "options"} {
			values, ok := e.Attributes[key].([]any)
			if !ok {
				values = []any{e.Attributes[key]}
			}
			if matches(riskWords, values...) || matches(lockWords, values...) {
				return false
			}
		}
	}
	// A settable temperature is a heating target on most equipment.
	if domain == "number" {
		switch str(e.Attributes["unit_of_measurement"]) {
		case "°C", "°F", "K":
			return false
		}
		return str(e.Attributes["device_class"]) != "temperature"
	}
	return true
}

func switchesOff(service string, body object) bool {
	switch service {
	case "turn_off", "close_cover", "stop_cover", "close_valve", "stop_valve":
		return true
	case "set_hvac_mode":
		return body["hvac_mode"] == "off"
	}
	return false
}
