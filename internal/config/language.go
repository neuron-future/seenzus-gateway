package config

import (
	"errors"
	"os"
	"strings"
)

// The release image retains English and Simplified Chinese integration resources.
func NormalizeLanguage(raw string) (string, bool) {
	tag := strings.ToLower(strings.TrimSpace(raw))
	tag, _, _ = strings.Cut(tag, ".")
	tag, _, _ = strings.Cut(tag, "@")
	tag = strings.ReplaceAll(tag, "_", "-")
	switch {
	case tag == "zh", strings.HasPrefix(tag, "zh-"):
		return "zh-Hans", true
	case tag == "en", strings.HasPrefix(tag, "en-"), tag == "c", tag == "posix":
		return "en", true
	default:
		return "", false
	}
}

func defaultLanguage() string {
	for _, raw := range []string{os.Getenv("LC_ALL"), os.Getenv("LC_MESSAGES"), os.Getenv("LANG")} {
		if raw != "" {
			if lang, ok := NormalizeLanguage(raw); ok {
				return lang
			}
			return "en"
		}
	}
	if lang, ok := NormalizeLanguage(platformLocale()); ok {
		return lang
	}
	return "en"
}

// EngineLanguage also supports standalone engine clients without gateway settings.
func EngineLanguage(root string) (string, error) {
	settings, err := Load(root)
	if errors.Is(err, os.ErrNotExist) || err == nil && settings.Language == "" {
		return defaultLanguage(), nil
	}
	return settings.Language, err
}
