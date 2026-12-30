package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var errNativeHTTP = config.NewError(4, "runtime_http_recovery", "Cannot verify the native engine loopback listener. Stop the engine, back up configuration.yaml and .storage/http, then restore the matching known-good loopback configuration before starting.")

// Includes both slots, proxy networks, origins and any retained error text.
const maxHTTPStore = 256 << 10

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

// Core restores the enum on BOTH slots, even for failed trials. Only
// the selected slot is passed to make_server and the HTTP middleware.
func (o httpObject) validProfile() bool {
	switch string(o["ssl_profile"]) {
	case `"intermediate_v6"`, `"modern_v6"`, `"intermediate_v4"`, `"modern_v4"`:
		return true
	}
	return false
}

func validHTTPList(raw json.RawMessage, valid func(string) bool) bool {
	// json.Unmarshal otherwise silently accepts null as an empty string.
	var values []*string
	if json.Unmarshal(raw, &values) != nil || values == nil {
		return false
	}
	for _, v := range values {
		if v == nil || valid != nil && !valid(*v) {
			return false
		}
	}
	return true
}

func validProxy(value string) bool {
	if addr, err := netip.ParseAddr(value); err == nil {
		return addr.Zone() == ""
	}
	// Python ip_network uses strict=True and rejects nonzero host bits.
	p, err := netip.ParsePrefix(value)
	return err == nil && p == p.Masked()
}

func (o httpObject) validStable(port int) bool {
	if !o.loopback(port) || !o.validProfile() || string(o["error"]) != "null" || string(o["error_message"]) != "null" {
		return false
	}
	for _, name := range []string{"ssl_peer_certificate_remote", "ip_ban_enabled", "use_x_frame_options"} {
		if string(o[name]) != "true" && string(o[name]) != "false" {
			return false
		}
	}
	if v := o["use_x_forwarded_for"]; v != nil && string(v) != "true" && string(v) != "false" {
		return false
	}
	if v := o["trusted_proxies"]; v != nil && !validHTTPList(v, validProxy) {
		return false
	}
	for _, key := range []string{"ssl_certificate", "ssl_peer_certificate", "ssl_key"} {
		var path string
		if raw := o[key]; raw != nil && (json.Unmarshal(raw, &path) != nil || strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0)) {
			return false
		}
	}
	var stamp time.Time
	threshold, err := strconv.Atoi(string(o["login_attempts_threshold"]))
	return err == nil && threshold >= -1 && validHTTPList(o["cors_allowed_origins"], nil) &&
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
			string(slot["ssl_profile"]) != `"intermediate_v6"` || json.Unmarshal(slot["cors_allowed_origins"], &origins) != nil || len(origins) != 1 || origins[0] == "" {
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
		previous, raw, err = readManagedFile(store, "http", maxHTTPStore)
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
		pending := parseHTTPObject(data["pending"])
		if stable.validStable(port) {
			if string(data["pending"]) == "null" || pending.validProfile() &&
				(string(pending["error"]) == `"not_promoted"` || string(pending["error"]) == `"apply_failed"`) {
				return nil
			}
			return errNativeHTTP
		}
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
	current, body, err := readManagedFile(store, "http", maxHTTPStore)
	if err != nil || current == nil || !os.SameFile(previous, current) || !bytes.Equal(raw, body) {
		return errNativeHTTP
	}
	return store.Rename(name, "http")
}
