package agentcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

var (
	errConfig   = errors.New("invalid or ambiguous Agent configuration")
	errConflict = errors.New("existing or edited seenzus-gateway registration")
)

type entry struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// Track only the registration we wrote. Client settings and credentials are
// never copied to the receipt or returned as part of a command response.
type registration struct {
	Entry      entry
	NewFile    bool
	NewServers bool
}

func (e entry) tomlBlock() []byte {
	// JSON string escaping is compatible with TOML basic strings for these
	// filesystem paths. Validate the parsed result before replacing anything.
	command, _ := json.Marshal(e.Command)
	args, _ := json.Marshal(e.Args)
	return []byte("\n# seenzus-gateway managed registration\n[mcp_servers.seenzus-gateway]\ncommand = " + string(command) + "\nargs = " + string(args) + "\n# End seenzus-gateway registration\n")
}

func parseCodex(b []byte) (map[string]any, map[string]any, error) {
	all := map[string]any{}
	if err := toml.Unmarshal(b, &all); err != nil {
		return nil, nil, errConfig
	}
	if raw, ok := all["mcp_servers"]; ok {
		if servers, ok := raw.(map[string]any); ok {
			return all, servers, nil
		}
		return nil, nil, errConfig
	}
	return all, nil, nil
}

// Match absence explicitly. A malformed or duplicate member must never
// be treated like a client without a registration.
func registrationMatcher(client string, b []byte) (func(*registration) bool, error) {
	absent := func(r *registration) bool { return r == nil }
	if len(bytes.TrimSpace(b)) == 0 {
		return absent, nil
	}
	if client == "codex" {
		_, servers, err := parseCodex(b)
		if err != nil {
			return nil, err
		}
		current, ok := servers["seenzus-gateway"]
		if !ok {
			return absent, nil
		}
		return func(r *registration) bool {
			if r == nil {
				return false
			}
			_, expected, e := parseCodex(r.Entry.tomlBlock())
			return e == nil && reflect.DeepEqual(current, expected["seenzus-gateway"])
		}, nil
	}
	top, err := members(b)
	if err != nil {
		return nil, err
	}
	parent, ok := top["mcpServers"]
	if !ok {
		return absent, nil
	}
	servers := b[parent.value:parent.end]
	items, err := members(servers)
	if err != nil {
		return nil, err
	}
	field, ok := items["seenzus-gateway"]
	if !ok {
		return absent, nil
	}
	current := servers[field.value:field.end]
	return func(r *registration) bool { return r != nil && sameJSONEntry(current, r.Entry) }, nil
}

func sameJSONEntry(b []byte, want entry) bool {
	fields, err := members(b)
	if err != nil || len(fields) != 2 {
		return false
	}
	if _, ok := fields["command"]; !ok {
		return false
	}
	if _, ok := fields["args"]; !ok {
		return false
	}
	var got entry
	return json.Unmarshal(b, &got) == nil && reflect.DeepEqual(got, want)
}

// A client may normalize line endings, quoting or spacing while saving
// unrelated settings. Locate the actual table (not text in a string) only
// after its complete parsed value matched the receipt. Keep trailing comments
// and verify the rest of the parsed document again in codex.
func removeFormattedTable(b []byte) ([]byte, error) {
	var p unstable.Parser
	p.Reset(b)
	start, end := -1, len(b)
	for p.NextExpression() {
		n := p.Expression()
		if n.Kind != unstable.Table && n.Kind != unstable.ArrayTable {
			continue
		}
		key := n.Key()
		if !key.Next() {
			return nil, errConflict
		}
		at := bytes.LastIndexByte(b[:key.Node().Raw.Offset], '\n') + 1
		if start >= 0 {
			end = at
			break
		}
		if n.Kind == unstable.Table && string(key.Node().Data) == "mcp_servers" && key.Next() && string(key.Node().Data) == "seenzus-gateway" && !key.Next() {
			start = at
		}
	}
	if p.Error() != nil || start < 0 {
		return nil, errConflict
	}
	for end > start {
		line := bytes.LastIndexByte(b[:end-1], '\n') + 1
		trim := bytes.TrimSpace(b[line:end])
		if len(trim) > 0 && trim[0] != '#' {
			break
		}
		end = line
	}
	for _, nl := range []string{"\r\n", "\n"} {
		begin := []byte(nl + "# seenzus-gateway managed registration" + nl)
		finish := []byte("# End seenzus-gateway registration" + nl)
		if bytes.HasSuffix(b[:start], begin) && bytes.HasPrefix(b[end:], finish) {
			start -= len(begin)
			end += len(finish)
			break
		}
	}
	return replace(b, start, end, nil), nil
}

// Never reserialize a user's TOML (which would discard comments). Compare
// parsed trees before and after the surgical edit, excluding the one entry.
func codex(b []byte, prior, next *registration) ([]byte, error) {
	all, servers, err := parseCodex(b)
	if err != nil {
		return nil, err
	}
	existing, present := servers["seenzus-gateway"]
	if present != (prior != nil) {
		return nil, errConflict
	}
	if prior != nil {
		block := prior.Entry.tomlBlock()
		_, expected, err := parseCodex(block)
		if err != nil || !reflect.DeepEqual(existing, expected["seenzus-gateway"]) {
			return nil, errConflict
		}
		if bytes.Count(b, block) == 1 {
			b = bytes.Replace(b, block, nil, 1)
		} else {
			b, err = removeFormattedTable(b)
			if err != nil {
				return nil, err
			}
		}
		delete(servers, "seenzus-gateway")
	}
	if next != nil {
		block := next.Entry.tomlBlock()
		b = append(bytes.Clone(b), block...)
	}
	updated, actual, err := parseCodex(b)
	if err != nil {
		return nil, errConfig
	}
	if next != nil {
		_, expected, err := parseCodex(next.Entry.tomlBlock())
		if err != nil || !reflect.DeepEqual(actual["seenzus-gateway"], expected["seenzus-gateway"]) {
			return nil, errConfig
		}
		delete(actual, "seenzus-gateway")
	}
	if len(servers) == 0 {
		delete(all, "mcp_servers")
	}
	if len(actual) == 0 {
		delete(updated, "mcp_servers")
	}
	if !reflect.DeepEqual(all, updated) {
		return nil, errConflict
	}
	return b, nil
}

type member struct {
	start, value, end int
}

// Keep JSON outside the managed member byte-for-byte intact, including large
// numbers, indentation, escapes and property order. Offsets come from the
// standard decoder, so braces in strings and nested objects are unambiguous.
func members(b []byte) (map[string]member, error) {
	if !json.Valid(b) || !utf8.Valid(b) {
		return nil, errConfig
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if delim, _ := d.Token(); delim != json.Delim('{') {
		return nil, errConfig
	}
	rows := map[string]member{}
	for d.More() {
		pos := int(d.InputOffset())
		first := bytes.IndexByte(b[pos:], '"')
		if first < 0 {
			return nil, errConfig
		}
		name, err := d.Token()
		key, ok := name.(string)
		if err != nil || !ok {
			return nil, errConfig
		}
		if _, dup := rows[key]; dup {
			return nil, errConfig
		}
		var raw json.RawMessage
		if err = d.Decode(&raw); err != nil {
			return nil, errConfig
		}
		end := int(d.InputOffset())
		rows[key] = member{pos + first, end - len(raw), end}
	}
	return rows, nil
}

func replace(b []byte, start, end int, insert []byte) []byte {
	out := make([]byte, 0, len(b)-(end-start)+len(insert))
	out = append(out, b[:start]...)
	out = append(out, insert...)
	return append(out, b[end:]...)
}

func prepend(b []byte, key string, raw []byte, comma bool) []byte {
	at := bytes.IndexByte(b, '{') + 1
	pair := append([]byte("\""+key+"\":"), raw...)
	if comma {
		pair = append(pair, ',')
	}
	return replace(b, at, at, pair)
}

func remove(b []byte, m member) []byte {
	next := bytes.TrimLeft(b[m.end:], " \t\r\n")
	if len(next) > 0 && next[0] == ',' {
		m.end = len(b) - len(next) + 1
	} else {
		before := bytes.TrimRight(b[:m.start], " \t\r\n")
		if len(before) > 0 && before[len(before)-1] == ',' {
			m.start = len(before) - 1
		}
	}
	return replace(b, m.start, m.end, nil)
}

func editJSON(b []byte, prior, next *registration) ([]byte, error) {
	top, err := members(b)
	if err != nil {
		return nil, err
	}
	parent, hasServers := top["mcpServers"]
	servers := []byte("{}")
	if hasServers {
		servers = b[parent.value:parent.end]
	}
	entries, err := members(servers)
	if err != nil {
		return nil, err
	}
	field, present := entries["seenzus-gateway"]
	if present != (prior != nil) {
		return nil, errConflict
	}
	if prior != nil {
		current := servers[field.value:field.end]
		if !sameJSONEntry(current, prior.Entry) {
			return nil, errConflict
		}
		servers = remove(servers, field)
		delete(entries, "seenzus-gateway")
	}
	if next != nil {
		next.NewServers = !hasServers || prior != nil && prior.NewServers
		raw, _ := json.Marshal(next.Entry)
		servers = prepend(servers, "seenzus-gateway", raw, len(entries) > 0)
	} else if prior.NewServers && len(entries) == 0 {
		return remove(b, parent), nil
	}
	if !hasServers {
		return prepend(b, "mcpServers", servers, len(top) > 0), nil
	}
	return replace(b, parent.value, parent.end, servers), nil
}
