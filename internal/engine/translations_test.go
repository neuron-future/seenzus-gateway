package engine

import (
	"context"
	"errors"
	"testing"
)

func TestCompleteTranslationSnapshotsAndEnglishFallback(t *testing.T) {
	const key = "component.demo.config.step.user.data.host"
	sentinel := errors.New("fixture interrupted")
	for _, fail := range []string{"", "en/config", "en/selector", "zh-Hans/config", "zh-Hans/selector", "malformed", "invalid-value"} {
		read := func(_ context.Context, _ string, a map[string]any) (any, error) {
			lang := a["language"].(string)
			category := a["category"].(string)
			if lang+"/"+category == fail {
				return nil, sentinel
			}
			if fail == "malformed" && lang == "zh-Hans" {
				return map[string]any{"resources": nil}, nil
			}
			resources := map[string]any{}
			if category == "config" && lang == "en" {
				resources[key] = "Host"
			}
			if fail == "invalid-value" && category == "config" && lang == "zh-Hans" {
				resources[key] = 5
			}
			return map[string]any{"resources": resources}, nil
		}
		got := configTranslations(t.Context(), read, "demo", "zh-Hans")
		if fail == "" {
			if got.Labels[key] != "Host" || got.Alternate[key] != "Host" {
				t.Fatal("English fallback lost")
			}
		} else if got.Labels != nil || got.Alternate != nil {
			t.Fatal("partial snapshot accepted", fail)
		}
	}
}
