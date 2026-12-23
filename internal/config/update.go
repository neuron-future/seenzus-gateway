package config

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

const DefaultManifest = "https://neuron-future.github.io/seenzus-gateway-releases/ota/stable/ota-manifest.json"

// Resolve only the exact serialized legacy default. Leave the on-disk value
// untouched so rolling back to the prior binary also restores its default.
func (u UpdateSettings) ManifestEndpoint() string {
	url := u.ManifestURL
	if url == strings.Replace(DefaultManifest, "-releases/", "-ota/", 1) {
		url = DefaultManifest
	}
	if url == DefaultManifest && u.Channel == "beta" {
		return strings.Replace(url, "/stable/", "/beta/", 1)
	}
	return url
}

const BuiltinEngine = "seenzus-gateway-engine:2026.12.2"
const EngineRepository = "ghcr.io/neuron-future/seenzus-gateway-engine"

type UpdateSettings struct {
	Enabled              bool   `json:"enabled"`
	Channel              string `json:"channel"`
	AutoDownload         bool   `json:"auto_download"`
	AutoApply            bool   `json:"auto_apply"`
	CheckIntervalMinutes int    `json:"check_interval_minutes"`
	ManifestURL          string `json:"manifest_url"`
	DismissedVersion     string `json:"dismissed_version,omitempty"`
}

func DefaultUpdate() UpdateSettings {
	return UpdateSettings{Enabled: true, AutoDownload: true, Channel: "stable", CheckIntervalMinutes: 360, ManifestURL: DefaultManifest}
}

const part = "(0|[1-9][0-9]*)"
const versionPattern = part + "[.]" + part + "[.]" + part

var releaseVersion = regexp.MustCompile("^" + versionPattern + "$")
var localImageID = regexp.MustCompile("^sha256:[a-f0-9]{64}$")
var engineRef = regexp.MustCompile("^" + regexp.QuoteMeta(EngineRepository) + "(:" + versionPattern + "|@sha256:[a-f0-9]{64})$")

func ReleaseVersion(s string) bool   { return len(s) <= 64 && releaseVersion.MatchString(s) }
func ValidEngineImage(s string) bool { return len(s) < 160 && engineRef.MatchString(s) }
func HTTPSResource(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2048 && strings.HasPrefix(raw, "https://") && u.Hostname() != "" && u.User == nil && u.Opaque == "" && u.RawPath == "" && !strings.ContainsAny(raw, "\\?#% \t\r\n") && u.Path != "" && !strings.HasSuffix(u.Path, "/")
}
func validateUpdates(s Settings) error {
	u := s.Update
	if (u.Channel != "stable" && u.Channel != "beta") || u.CheckIntervalMinutes < 15 || u.CheckIntervalMinutes > 10080 || !HTTPSResource(u.ManifestURL) || u.DismissedVersion != "" && !ReleaseVersion(u.DismissedVersion) || s.EngineImage != "" && !ValidEngineImage(s.EngineImage) && !localImageID.MatchString(s.EngineImage) {
		return errors.New("invalid update settings")
	}
	return nil
}
