package engine

import (
	"context"
	"regexp"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var translationDomain = regexp.MustCompile("^[a-z][a-z0-9_]{0,80}$")

// ConfigText contains a complete pair of language snapshots. A nil Labels
// means the transport, response shape or resource validation failed.
type ConfigText struct {
	Labels    map[string]string
	Alternate map[string]string
}

func (c *Client) ConfigTranslations(ctx context.Context, domain, language string) ConfigText {
	return configTranslations(ctx, c.WS, domain, language)
}

func configTranslations(ctx context.Context, ws func(context.Context, string, map[string]any) (any, error), domain, language string) ConfigText {
	if !translationDomain.MatchString(domain) {
		return ConfigText{}
	}
	// Check both supported languages for credential semantics, including when
	// the requester explicitly selected English. The UI may still fall back
	// to English for any keys absent from a successful Chinese response.
	read := func(lang string) map[string]string {
		labels := map[string]string{}
		for _, category := range []string{"config", "selector"} {
			raw, err := ws(ctx, "frontend/get_translations", map[string]any{"language": lang, "category": category, "integration": []string{domain}})
			m, _ := raw.(map[string]any)
			resources, ok := m["resources"].(map[string]any)
			if err != nil || !ok || resources == nil {
				return nil
			}
			prefix := "component." + domain + "." + category + "."
			for key, raw := range resources {
				if !strings.HasPrefix(key, prefix) {
					continue
				}
				label, ok := raw.(string)
				if !ok || len(label) > 16384 {
					return nil
				}
				if label != "" {
					labels[key] = label
				}
			}
		}
		return labels
	}
	en := read("en")
	if en == nil {
		return ConfigText{}
	}
	zh := read("zh-Hans")
	if zh == nil {
		return ConfigText{}
	}
	if lang, _ := config.NormalizeLanguage(language); lang != "zh-Hans" {
		return ConfigText{en, zh}
	}
	for key, label := range en {
		if zh[key] == "" {
			zh[key] = label
		}
	}
	return ConfigText{zh, en}
}
