package authsession

import "github.com/neuron-future/seenzus-gateway/internal/catalog"

type publicEnumOption struct {
	value float64 // JSON number, never a numeric string
	label string
}

type publicEnumRule struct {
	domain, step, field         string
	emptyConfirmation           string // separate opt-in for an audited zero-input step
	labelZH                     string
	repository, commit, archive string
	defaultValue                float64
	options                     []publicEnumOption
}

// Only the literal labels below are approved for private forms. Review
// every release and option change independently of runtime translations.
// v0.4.24: custom_components/midea_auto_cloud/{const.py CONF_SERVERS,
// config_flow.py async_step_user} at the pinned GitHub revision.
// Fixed caption from translations/zh-Hans.json, options.step.change_credentials.data.server.
var publicEnums = []publicEnumRule{{
	domain: "midea_auto_cloud", step: "user", field: "server",
	emptyConfirmation: "confirm", // async_step_confirm creates the entry on {}.

	labelZH:      "服务器",
	repository:   "https://github.com/sususweet/midea_auto_cloud",
	commit:       "116515622725f5ec67893a6ec40f70697c20f864",
	archive:      "e0282277c274c085978ea46486904dcfa68ab815406164d2bf41f8e7d4accb05",
	defaultValue: 2,
	options:      []publicEnumOption{{1, "MSmartHome"}, {2, "美的美居"}},
}}

func (m *Manager) matchPublicEnums(s *session, v *View, rows []object) {
	for i := range publicEnums {
		r := &publicEnums[i]
		if r.domain != s.req.Domain || r.step != s.step {
			continue
		}
		for j, f := range v.Fields {
			if r.matches(rows[j], f) && catalog.MatchesInstalledRelease(m.root, r.domain, r.repository, r.commit, r.archive) {
				v.Fields[j].publicEnum = r
			}
		}
	}
}

// Check the original pairs, including order, before any trimming, type
// conversion or localization. Choice IDs are positional on the wire.
func (r *publicEnumRule) matches(row object, f Field) bool {
	if f.Name != r.field || row["name"] != r.field || row["type"] != "select" ||
		row["selector"] != nil || f.Type != "select" || f.Multiple || f.Default == nil ||
		row["default"] != r.defaultValue || len(f.Options) != len(r.options) {
		return false
	}
	pairs, ok := row["options"].([]any)
	if !ok || len(pairs) != len(r.options) {
		return false
	}
	for i, want := range r.options {
		pair, ok := pairs[i].([]any)
		if !ok || len(pair) != 2 || pair[0] != want.value || pair[1] != want.label || f.Options[i].raw != want.value {
			return false
		}
	}
	return true
}
