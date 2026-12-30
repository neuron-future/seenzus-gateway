package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var errNativeHTTP = config.NewError(4, "runtime_http_recovery", "Cannot verify the native engine loopback listener. Stop the engine, back up configuration.yaml and .storage/http, then restore the matching known-good loopback configuration before starting.")

func httpSeed(port int) string {
	return fmt.Sprintf(`{"version":1,"minor_version":1,"key":"http","data":{"server_host":["127.0.0.1"],"server_port":%d}}`, port)
}

func (r *ociRuntime) checkLiveHTTP() error {
	base, err := openGatewayRoot(r.client.Root)
	if err != nil {
		return err
	}
	defer base.Close()
	dir, err := openManagedDirectory(base, "engine")
	if err != nil {
		return err
	}
	defer dir.Close()
	return checkNativeHTTP(dir, r.client.EnginePort, nil)
}

// Exact, case-sensitive fields. Reject duplicate keys rather than letting
// different JSON readers disagree about the listener or migration state.
type httpObject map[string]json.RawMessage

func parseHTTPObject(raw []byte) httpObject {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, _ := d.Token(); token != json.Delim('{') {
		return nil
	}
	obj := httpObject{}
	for d.More() {
		key, _ := d.Token()
		name, ok := key.(string)
		var value json.RawMessage
		if !ok || obj[name] != nil || d.Decode(&value) != nil {
			return nil
		}
		obj[name] = value
	}
	return obj
}

func (o httpObject) loopback(port int) bool {
	var hosts []string
	return string(o["server_port"]) == strconv.Itoa(port) && json.Unmarshal(o["server_host"], &hosts) == nil && slices.Equal(hosts, []string{"127.0.0.1"})
}

// Core reads these fields directly on load and bind. A partial slot with
// only host and port is not sufficient to start the listener.
func (o httpObject) validStable(port int) bool {
	if !o.loopback(port) || string(o["error"]) != "null" || string(o["error_message"]) != "null" {
		return false
	}
	for _, name := range []string{"ssl_peer_certificate_remote", "ip_ban_enabled", "use_x_frame_options"} {
		if string(o[name]) != "true" && string(o[name]) != "false" {
			return false
		}
	}
	switch string(o["ssl_profile"]) {
	case `"intermediate_v6"`, `"modern_v6"`, `"intermediate_v4"`, `"modern_v4"`:
	default:
		return false
	}
	var origins []string
	var stamp time.Time
	threshold, err := strconv.Atoi(string(o["login_attempts_threshold"]))
	return err == nil && threshold >= -1 && json.Unmarshal(o["cors_allowed_origins"], &origins) == nil && origins != nil &&
		json.Unmarshal(o["created_at"], &stamp) == nil && !stamp.IsZero()
}

// Only the two stock slots from the 2026.12.2 first migration qualify.
// Both must have identical non-binding settings, including the CORS list.
// A pending trial, failed bind or operator-defined listener needs review.
func legacyRollback(stable, pending httpObject, port int) bool {
	if len(stable) != 10 || len(pending) != 11 || string(stable["server_port"]) != "8123" || stable["server_host"] != nil ||
		string(stable["error"]) != "null" || string(pending["error"]) != `"not_promoted"` || !pending.loopback(port) {
		return false
	}
	for _, slot := range []httpObject{stable, pending} {
		var stamp time.Time
		var origins []string
		if json.Unmarshal(slot["created_at"], &stamp) != nil || stamp.IsZero() || string(slot["error_message"]) != "null" ||
			string(slot["ssl_peer_certificate_remote"]) != "false" || string(slot["ip_ban_enabled"]) != "true" ||
			string(slot["login_attempts_threshold"]) != "-1" || string(slot["use_x_frame_options"]) != "true" ||
			string(slot["ssl_profile"]) != `"intermediate_v6"` || json.Unmarshal(slot["cors_allowed_origins"], &origins) != nil || len(origins) != 1 {
			return false
		}
	}
	return bytes.Equal(stable["cors_allowed_origins"], pending["cors_allowed_origins"])
}

// A nil template is a live check: never mutate a running engine's store.
// Once migration is complete Core ignores YAML, so check the effective slot.
func checkNativeHTTP(dir *os.Root, port int, template func() (string, error)) error {
	store, err := openManagedDirectory(dir, ".storage")
	var previous os.FileInfo
	var raw []byte
	if err == nil {
		defer store.Close()
		previous, raw, err = readDiscoveryFile(store, "http")
	}
	missing := errors.Is(err, os.ErrNotExist)
	var repaired []byte
	if !missing {
		if err != nil || previous == nil || runtimeLink(previous) || raw == nil {
			return errNativeHTTP
		}
		if string(raw) == httpSeed(port) {
			return nil
		}
		record := parseHTTPObject(raw)
		data := parseHTTPObject(record["data"])
		stable := parseHTTPObject(data["stable"])
		if len(record) != 4 || string(record["key"]) != `"http"` || string(record["version"]) != "3" || string(record["minor_version"]) != "2" ||
			len(data) != 3 || string(data["yaml_migration_done"]) != "true" {
			return errNativeHTTP
		}
		if stable.validStable(port) && string(data["pending"]) == "null" {
			return nil
		}
		pending := parseHTTPObject(data["pending"])
		if !legacyRollback(stable, pending, port) {
			return errNativeHTTP
		}
		pending["error"] = json.RawMessage("null")
		data["stable"], err = json.Marshal(pending)
		if err != nil {
			return errNativeHTTP
		}
		data["pending"] = json.RawMessage("null")
		record["data"], err = json.Marshal(data)
		if err != nil {
			return errNativeHTTP
		}
		repaired, err = json.Marshal(record)
		if err != nil {
			return errNativeHTTP
		}
	}
	if template == nil {
		return errNativeHTTP
	}
	expected, err := template()
	if err != nil {
		return err
	}
	_, yaml, err := readDiscoveryFile(dir, "configuration.yaml")
	if err != nil || string(yaml) != expected+managedSuffix {
		return errNativeHTTP
	}
	if missing {
		return bootstrapNativeHTTP(dir, port)
	}
	// Publish atomically only if the exact previously inspected file remains.
	id, err := config.Random()
	if err != nil {
		return err
	}
	name := ".seenzus-http-" + id
	if err = publishNewConfig(store, name, string(repaired)); err != nil {
		return err
	}
	defer store.Remove(name)
	current, body, err := readDiscoveryFile(store, "http")
	if err != nil || current == nil || !os.SameFile(previous, current) || !bytes.Equal(raw, body) {
		return errNativeHTTP
	}
	return store.Rename(name, "http")
}
