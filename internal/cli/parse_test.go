package cli

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestCLIInputPolicy(t *testing.T) {
	v, err := parse([]string{"device", "call", "switch.test", "turn_on", "--stdin", "--dry-run"}, strings.NewReader(`{"yes":true,"target":"other","read_only":false,"data":{"transition":2}}`))
	if err != nil || v.args["dry_run"] != true || v.args["service"] != "turn_on" {
		t.Fatal("invalid device invocation", err)
	}
	for _, key := range []string{"yes", "target", "read_only"} {
		if _, exists := v.args[key]; exists {
			t.Fatal("input overrides policy", key)
		}
	}
	for _, argv := range [][]string{{"connector", "bind", "--password", "example"}, {"status", "--json=true"}, {"status", "--stdin", "--data-file", "x"}, {"device", "list", "--limit", "-1"}} {
		if _, err := parse(argv, strings.NewReader("{}")); err == nil {
			t.Fatal("accepted invalid input", argv[0])
		}
	}
	for _, input := range []string{"[]", "{} {}", "null", strings.Repeat("a", (1<<20)+1)} {
		if _, err := readObject(strings.NewReader(input)); err == nil {
			t.Fatal("accepted malformed input")
		}
	}
	for _, c := range [][]string{{"integration", "ls"}, {"integration", "rm", "x"}} {
		v, err := parse(c, strings.NewReader(""))
		if err != nil || v.cmd.Action == c[1] {
			t.Fatal("alias resolution failed")
		}
	}
	b, err := json.Marshal(schema())
	if err != nil || strings.Contains(string(b), `"action":"ls"`) || strings.Contains(string(b), `"action":"rm"`) {
		t.Fatal("machine schema exposes aliases")
	}
}

func TestMissingOrReadOnlyBeforeIO(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		exit int
	}{{[]string{"device", "get"}, 2}, {[]string{"device", "call", "switch.test", "turn_on", "--read-only"}, 3}} {
		v, err := parse(tc.argv, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		res, code := execute(context.Background(), v, strings.NewReader(""), io.Discard, false)
		if code != tc.exit || res.OK || res.Error == nil {
			t.Fatal("unexpected envelope", code)
		}
	}
}

func TestRelayEnvironmentFlags(t *testing.T) {
	for _, env := range []string{"cn", "global"} {
		v, err := parse([]string{"connector", "bind", "seenzus", "--mode", "relay", "--environment", env, "--callback-scope", "local"}, strings.NewReader(""))
		if err != nil || v.args["kind"] != "seenzus" || v.args["mode"] != "relay" || v.args["environment"] != env || v.args["callback_scope"] != "local" {
			t.Fatal("relay flags", env, err)
		}
	}
}

func TestCustomEnvironmentOnlyForLocalPairing(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_CUSTOM_ENVIRONMENT", "staging-lab")
	for _, tc := range []struct {
		options     string
		local, want bool
	}{
		{"--environment custom --api-base https://example.invalid/api/seenzus", true, true},
		{"--environment custom --api-base https://example.invalid/api/seenzus", false, false},
		{"--environment custom", true, false},
		{"--api-base https://example.invalid/api/seenzus", true, false},
		{"--environment cn", true, false},
		{"--environment global", true, false},
	} {
		v, err := parse(strings.Fields("connector bind seenzus --mode relay --stdin "+tc.options),
			strings.NewReader(`{"custom_environment":"untrusted"}`))
		if err != nil {
			t.Fatal(err)
		}
		setPairingLabel(v, tc.local)
		label, ok := v.args["custom_environment"]
		if ok != tc.want || ok && label != "staging-lab" {
			t.Fatal(tc, label)
		}
	}
}
