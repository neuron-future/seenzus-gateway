// Package gateway exposes the skill shipped with this build.
package gateway

import "embed"

//go:embed SKILL.md
var GatewaySkill string

// Notices includes the licensing material for standalone downloads.
//
//go:embed LICENSE NOTICE THIRD_PARTY_NOTICES.txt
var Notices embed.FS
