// Package seenzus exposes only the local device pool using the seenzus connector wire contract.
package seenzus

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type object = map[string]any

func str(v any) string { s, _ := v.(string); return s }
func obj(v any) object { m, _ := v.(map[string]any); return m }
func first(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
func invalid() error { return config.NewError(2, "invalid_binding", "invalid connector configuration") }
func unavailable() error {
	return config.NewError(4, "connector_unavailable", "connector storage or transport unavailable")
}
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }
func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type Binding struct {
	CatalogRemoval                                      removalCredential `json:"catalog_removal,omitempty,omitzero"`
	Cloud                                               *cloudBinding     `json:"binding_unbind_v1,omitempty"`
	BindingID                                           string            `json:"binding_id,omitempty"`
	PairOwner                                           string            `json:",omitempty"`
	WorldID, WorldName                                  string
	Pending                                             *pendingCommit `json:",omitempty"`
	Environment                                         string         `json:",omitempty"`
	Retiring                                            bool
	RetireLocalOnly                                     bool `json:"retire_local_only,omitempty"`
	Broker, BridgeID, TopicRoot, Username, Password     string
	Source, SessionID, SourceID, SourceName, SourceType string
}
type topics struct{ base string }

var brokerPorts = map[string]string{"mqtt": "1883", "mqtts": "8883", "ws": "80", "wss": "443"}

// Keep the WS request path in the transport URL. All paths served by the same
// broker authority share a command fence for the same bridge and source.
func endpoint(raw string) url.URL {
	u, _ := url.Parse(raw) // callers validate the persisted binding before use
	port := brokerPorts[u.Scheme]
	if u.Port() != "" {
		n, _ := strconv.Atoi(u.Port())
		port = strconv.Itoa(n)
	}
	host, zone, scoped := strings.Cut(u.Hostname(), "%")
	host = strings.ToLower(host)
	if scoped {
		host += "%" + zone
	}
	u.Host = net.JoinHostPort(host, port)
	return *u
}
func brokerIdentity(raw string) string {
	u := endpoint(raw)
	u.Path = ""
	u.RawPath = ""
	return u.String()
}
func sameBinding(a, b Binding) bool {
	// The local confirmation ID is assigned on storage, not supplied by a peer.
	a.BindingID, b.BindingID = "", ""
	left, right := endpoint(a.Broker), endpoint(b.Broker)
	a.Broker, b.Broker = left.String(), right.String()
	return a == b
}

// Older releases hashed the stored URL verbatim. Reconstruct both default-port
// spellings, including the original case and WS path when known.
func legacyBrokerNames(raw string) []string {
	u, _ := url.Parse(raw)
	effective := endpoint(raw)
	seen := map[string]bool{raw: true, effective.String(): true}
	for _, host := range []string{u.Hostname(), effective.Hostname()} {
		u.Host = net.JoinHostPort(host, effective.Port())
		seen[u.String()] = true
		if effective.Port() == brokerPorts[u.Scheme] {
			u.Host = host
			if strings.Contains(host, ":") {
				u.Host = "[" + host + "]"
			}
			seen[u.String()] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	return out
}

func routes(b Binding) topics         { return topics{b.TopicRoot + "/bridge/" + b.BridgeID} }
func (t topics) path(s string) string { return t.base + "/" + s }

var segment = regexp.MustCompile(`^[A-Za-z0-9._:@-]{1,160}$`)
var idJunk = regexp.MustCompile(`[^a-z0-9._-]+`)
var dashes = regexp.MustCompile(`-{2,}`)

func binding(args object) (Binding, error) {
	id := idJunk.ReplaceAllString(strings.ToLower(strings.TrimSpace(str(args["bridge_id"]))), "-")
	b := Binding{Broker: first(str(args["broker"]), str(args["broker_url"])), BridgeID: strings.Trim(dashes.ReplaceAllString(id, "-"), "-"), TopicRoot: first(strings.Trim(strings.TrimSpace(str(args["topic_root"])), "/"), "seenzus/v2"), Username: str(args["username"]), Password: str(args["password"]), Source: "manual"}
	if !segment.MatchString(b.BridgeID) || len(b.TopicRoot) > 220 {
		return b, invalid()
	}
	for _, s := range strings.Split(b.TopicRoot, "/") {
		if !segment.MatchString(s) {
			return b, invalid()
		}
	}
	u, err := url.Parse(b.Broker)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return b, invalid()
	}
	if u.Port() != "" {
		n, e := strconv.Atoi(u.Port())
		if e != nil || n == 0 || n > 65535 {
			return b, invalid()
		}
	}
	switch u.Scheme {
	case "tcp":
		u.Scheme = "mqtt"
	case "ssl", "tls":
		u.Scheme = "mqtts"
	}
	switch u.Scheme {
	case "mqtt", "mqtts":
		if u.Path != "" && u.Path != "/" {
			return b, invalid()
		}
		u.Path = ""
	case "ws", "wss":
		if u.Path == "" {
			u.Path = "/mqtt"
		}
		if u.RawPath != "" || !strings.HasPrefix(u.Path, "/") || strings.Contains(u.Path, "\\") {
			return b, invalid()
		}
		for _, seg := range strings.Split(u.Path, "/") {
			if seg == "." || seg == ".." {
				return b, invalid()
			}
		}
	default:
		return b, invalid()
	}
	b.Broker = u.String()
	return b, nil
}
func presence(b Binding, status string, req, errs uint64) object {
	u, _ := url.Parse(b.Broker)
	p := object{"bridgeId": b.BridgeID, "status": status, "transport": u.Scheme, "mqttConnected": status == "online", "pairingStatus": "bridge_ready", "configSource": b.Source, "sourceId": optional(b.SourceID), "sourceName": optional(b.SourceName), "sourceType": optional(b.SourceType), "pairingLastError": nil, "pairingSessionId": optional(b.SessionID), "ts": now(), "requestCount": req, "errorCount": errs, "lastError": nil, "version": config.BuildVersion, "capabilities": object{"persistentOperationIdempotency": true}}
	if u.Scheme == "ws" || u.Scheme == "wss" {
		p["wsPath"] = u.Path
	}
	return p
}
func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func state(b Binding, e pool.Entity, source, msg string) object {
	return stateAt(b, e, source, msg, now())
}
func stateAt(b Binding, e pool.Entity, source, msg, ts string) object {
	p := object{"bridgeId": b.BridgeID, "eventId": uuid(), "entityId": e.ID, "state": e.State, "attributes": e.Attributes, "available": e.Available, "ts": ts, "source": source}
	if e.InstanceID != "" {
		p["deviceId"], p["instanceId"] = e.DeviceID, e.InstanceID
	}
	if msg != "" {
		p["correlationMsgId"] = msg
	}
	return p
}

var catalogAttributes = [...]struct{ key, wire string }{
	{"device_class", "deviceClass"}, {"unit_of_measurement", "unit"}, {"icon", "icon"},
}

// Pool IDs are unique and normally already sorted. Never reorder a shared view.
func orderedByID[T any](rows []T, id func(T) string) []T {
	compare := func(a, b T) int { return strings.Compare(id(a), id(b)) }
	if slices.IsSortedFunc(rows, compare) {
		return rows
	}
	out := slices.Clone(rows)
	slices.SortFunc(out, compare)
	return out
}

// Stream newline-delimited JSON records into the hash without constructing the
// wire catalog. State values and timestamps travel on the state topics.
func catalogStructureDigest(s pool.Snapshot) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	if enc.Encode([]any{s.Ready, s.EngineVersion, len(s.Devices)}) != nil {
		return ""
	}
	for _, d := range orderedByID(s.Devices, func(d pool.Device) string { return d.ID }) {
		sources := orderedByID(d.Sources, func(src pool.Source) string { return src.ID })
		if enc.Encode([]any{d.ID, d.InstanceID, d.Name, d.AreaID, d.Manufacturer, d.Model, d.ModelID, d.ViaDeviceID, sources, len(d.Entities)}) != nil {
			return ""
		}
		for _, e := range orderedByID(d.Entities, func(e pool.Entity) string { return e.ID }) {
			// A missing property and a property whose JSON value is null differ.
			var attrs [len(catalogAttributes)]struct {
				Value   any
				Present bool
			}
			for i, a := range catalogAttributes {
				attrs[i].Value, attrs[i].Present = e.Attributes[a.key]
			}
			if enc.Encode([]any{e.ID, e.Name, e.Domain, e.DeviceID, e.StableID, e.AreaID, e.MainFeature, e.Available, attrs}) != nil {
				return ""
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func catalog(b Binding, s pool.Snapshot, source, msg string) object {
	devices := make([]object, 0, len(s.Devices))
	count := 0
	for _, d := range s.Devices {
		ents := make([]object, 0, len(d.Entities))
		domains := map[string]bool{}
		avail := 0
		for _, e := range d.Entities {
			item := object{"entityId": e.ID, "name": e.Name, "domain": e.Domain, "state": e.State, "available": e.Available, "deviceId": d.ID}
			if e.StableID != "" {
				item["stableEntityId"] = e.StableID
			}
			if e.AreaID != "" {
				item["areaId"] = e.AreaID
			}
			if e.MainFeature {
				item["isMainFeature"] = true
			}
			for _, a := range catalogAttributes {
				if v, ok := e.Attributes[a.key]; ok {
					item[a.wire] = v
				}
			}
			ents = append(ents, item)
			domains[e.Domain] = domains[e.Domain] || e.Available
			if e.Available {
				avail++
			}
		}
		primary := "unknown"
		if len(ents) > 0 {
			primary = str(ents[0]["domain"])
		}
		for _, candidate := range strings.Fields("climate light cover fan media_player lock humidifier vacuum water_heater alarm_control_panel switch number select button camera") {
			if _, ok := domains[candidate]; ok {
				primary = candidate
				break
			}
		}
		item := object{"deviceId": d.ID, "name": d.Name, "displayName": d.Name, "configEntries": d.Sources, "entities": ents, "entityCount": len(ents), "availableEntityCount": avail, "primaryDomain": primary, "online": avail > 0, "primaryAvailable": domains[primary]}
		if d.InstanceID != "" {
			item["instanceId"] = d.InstanceID
		}
		for k, v := range map[string]string{"areaId": d.AreaID, "manufacturer": d.Manufacturer, "model": d.Model, "modelId": d.ModelID, "viaDeviceId": d.ViaDeviceID} {
			if v != "" {
				item[k] = v
			}
		}
		devices = append(devices, item)
		count += len(ents)
	}
	sort.SliceStable(devices, func(i, j int) bool {
		a, c := devices[i], devices[j]
		if a["entityCount"] != c["entityCount"] {
			return a["entityCount"].(int) > c["entityCount"].(int)
		}
		return strings.ToLower(str(a["name"])) < strings.ToLower(str(c["name"]))
	})
	payload := object{"eventId": uuid(), "bridgeId": b.BridgeID, "homeAssistantVersion": s.EngineVersion, "wireVersion": "2.1", "source": source, "ts": now(), "isComplete": s.Ready, "devices": devices, "deviceCount": len(devices), "entityCount": count}
	payload["access"] = object{"mode": "all"}
	if msg != "" {
		payload["correlationMsgId"] = msg
	}
	return payload
}

type outcome struct {
	Status int
	Data   any
	Error  string
}

func result(b Binding, id string, r outcome) object {
	m := object{"msgId": id, "bridgeId": b.BridgeID, "success": r.Status < 400, "status": r.Status, "finishedAt": now()}
	if r.Error != "" {
		m["error"] = r.Error
	}
	if r.Error == "" || r.Data != nil {
		m["data"] = r.Data
	}
	return m
}
