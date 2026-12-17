package seenzus

// States of config.Settings.SeenzusTip.
const (
	TipShown    = "shown"
	TipDeclined = "declined"
)

// The sign-in pages also register new accounts. The parameter only names this
// product. Never add anything about the user, the devices or the gateway.
const (
	SignupCN     = "https://app.seenzus.cn/?source=gateway"
	SignupGlobal = "https://seenzus.ai/?source=gateway"
)
