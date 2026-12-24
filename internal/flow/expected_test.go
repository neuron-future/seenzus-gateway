package flow

import (
	"maps"
	"os"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestExpectedConfirmation(t *testing.T) {
	for _, schema := range []any{nil, []any{}} {
		ctx := ExpectedConfirmation(t.Context(), SchemaHash("form", "confirm", schema), "original")
		page := map[string]any{"flow_id": "original", "type": "form", "step_id": "confirm", "data_schema": schema, "errors": map[string]any{}}
		if !matchesExpected(ctx, page) {
			t.Fatal("empty form rejected")
		}
		for _, id := range []any{"different", "", nil, false} {
			page["flow_id"] = id
			if matchesExpected(ctx, page) {
				t.Fatal("unexpected flow accepted")
			}
		}
		page["flow_id"] = "original"
		for _, errors := range []any{map[string]any{"base": "invalid_input"}, false} {
			page["errors"] = errors
			if matchesExpected(ctx, page) {
				t.Fatal("live error accepted")
			}
		}
		delete(page, "errors")
		page["step_id"] = "other"
		if matchesExpected(ctx, page) {
			t.Fatal("changed step accepted")
		}
		page["step_id"] = "confirm"
		page["data_schema"] = []any{map[string]any{"name": "confirm", "type": "boolean"}}
		if matchesExpected(ctx, page) {
			t.Fatal("real field accepted")
		}
	}
}

func TestPromptErrors(t *testing.T) {
	c := engine.New(t.TempDir(), "", 1, 2)
	for _, tc := range []struct {
		value     any
		hasErrors bool
	}{
		{"", false}, {"   ", false}, {"\t\n\u3000", false}, {nil, false},
		{"invalid_auth", true}, {"free text error", true}, {123, true},
		{false, true}, {map[string]any{}, true}, {[]any{}, true},
	} {
		var prompt Prompt
		form := map[string]any{"type": "form", "errors": map[string]any{"base": tc.value, "other": " "}}
		v, err := describe(WithPrompt(t.Context(), &prompt), c, form, "fixture")
		want := map[string]string{}
		if tc.value == "invalid_auth" {
			want["base"] = "invalid_auth"
		}
		safe, ok := v["errors"].(map[string]string)
		if err != nil || prompt.HasErrors != tc.hasErrors || !ok || !maps.Equal(safe, want) {
			t.Fatalf("value %#v: HasErrors=%t, errors=%v, err=%v", tc.value, prompt.HasErrors, safe, err)
		}
	}
}

func TestManagedFlowPromptNeverHitsDisk(t *testing.T) {
	root := t.TempDir()
	c := engine.New(root, "", 1, 2)
	var prompt Prompt
	ctx := WithPrompt(t.Context(), &prompt)
	v, e := describe(ctx, c, map[string]any{"type": "form", "data_schema": []any{map[string]any{"name": "password", "type": "string", "default": "private fixture"}}}, "form")
	if e != nil || prompt.Fields == nil || v["schema_file"] != nil || v["fields"] != nil {
		t.Fatal("unexpected public fields", e)
	}
	v, e = describe(ctx, c, map[string]any{"type": "external", "url": "https://example.invalid/login?state=fixture"}, "external")
	if e != nil || prompt.URL == "" || v["authorization_file"] != nil {
		t.Fatal("missing in-memory handoff")
	}
	_, e = describe(ctx, c, map[string]any{"type": "menu", "menu_options": []any{"search", "invalid/id"}}, "menu")
	if e != nil || !prompt.IncompleteMenu {
		t.Fatal("partially filtered menu indistinguishable from a complete schema")
	}
	entries, e := os.ReadDir(root)
	if e != nil || len(entries) != 0 {
		t.Fatal("managed prompt created on-disk state", e, len(entries))
	}
}

func TestSafeSubmissionRequiresSameLiveSchema(t *testing.T) {
	row := map[string]any{"name": "name", "type": "string"}
	m := map[string]any{"type": "form", "step_id": "user", "data_schema": []any{row}}
	ctx := ExpectedSchema(t.Context(), SchemaHash("form", "user", m["data_schema"]))
	if !matchesExpected(ctx, m) {
		t.Fatal("same schema denied")
	}
	row["selector"] = map[string]any{"text": map[string]any{"type": "password"}}
	if matchesExpected(ctx, m) {
		t.Fatal("a changed same-step form accepted old data")
	}
	m["type"] = "external"
	if matchesExpected(ctx, m) {
		t.Fatal("redirect accepted stale form")
	}
}
