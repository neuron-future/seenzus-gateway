package config

import (
	"net/url"
	"path"
	"strings"
)

// PublicBaseURL accepts credential-free HTTPS directory URLs. These settings
// may be visible to Compose. Never echo the input in diagnostics.
func PublicBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(raw, "?#%\\$") || u.RawPath != "" || u.String() != raw {
		return false
	}
	return u.Path == "" || u.Path == "/" || path.Clean(u.Path) == strings.TrimSuffix(u.Path, "/")
}
