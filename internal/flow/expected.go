package flow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

type expectedKey struct{}
type promptKey struct{}

// Prompt is filled for one in-process authorization call. It never enters the
// command response, audit log, backup or a temporary credential file.
type Prompt struct {
	HasErrors      bool   `json:"-"`
	IncompleteMenu bool   `json:"-"`
	Fields         any    `json:"-"`
	URL            string `json:"-"`
}

func WithPrompt(ctx context.Context, p *Prompt) context.Context {
	return context.WithValue(ctx, promptKey{}, p)
}

// SchemaHash binds a submission to the actual upstream fields/options shown to its owner.
func SchemaHash(kind, step string, schema any) string {
	raw, err := json.Marshal([]any{kind, step, schema})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func ExpectedSchema(ctx context.Context, hash string) context.Context {
	return context.WithValue(ctx, expectedKey{}, hash)
}
func matchesExpected(ctx context.Context, m map[string]any) bool {
	hash, ok := ctx.Value(expectedKey{}).(string)
	if !ok {
		return true
	}
	var schema any
	switch str(m, "type") {
	case "menu":
		schema = m["menu_options"]
	case "form":
		schema = m["data_schema"]
	default:
		return false
	}
	return hash != "" && hash == SchemaHash(str(m, "type"), str(m, "step_id"), schema)
}
