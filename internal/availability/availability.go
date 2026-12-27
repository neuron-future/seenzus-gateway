// Package availability holds back integrations that a release does not offer
// yet. Their code stays in place. Entries that already exist keep working.
package availability

import (
	"os"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Code identifies the refusal in every client envelope.
const Code = "integration_unavailable"

const TrialDomain = "xiaomi_home"

// A trial binary is scoped to one operator-selected installation. Never
// combine this mode with the legacy all-domains override.
func TrialRequested() bool {
	return trialBuild && os.Getenv("SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL") != ""
}

func trialAllowed(root string) bool {
	s, err := config.Load(root)
	return err == nil && !s.OfferDeferred && s.InstallID != "" &&
		os.Getenv("SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL") == "noncommercial:"+s.InstallID
}

// deferred lists integrations whose upstream license terms are not yet
// confirmed, or that sign in to the same vendor account. Local-only
// integrations of that vendor are not listed.
var deferred = map[string]bool{
	"xiaomi_home": true,
	"xiaomi_miio": true,
}

// Names a user or an agent may search for. Spacing and punctuation are ignored.
var names = []string{"xiaomi", "mijia", "mihome", "miio", "小米", "米家"}

const brand = "xiaomi"

var compact = strings.NewReplacer(" ", "", "_", "", "-", "", ".", "")

func settings(root string) config.Settings {
	s, err := config.Load(root)
	if err != nil {
		// An unreadable setting never enables anything.
		s.OfferDeferred = false
	}
	return s
}

// HiddenDomains lists the integrations to leave out of the catalog. Only the
// operator of the data directory can change this, by editing config.json.
func HiddenDomains(root string) map[string]bool {
	if TrialRequested() {
		if trialAllowed(root) {
			return map[string]bool{"xiaomi_miio": true}
		}
		return deferred
	}
	if settings(root).OfferDeferred {
		return nil
	}
	return deferred
}

// Check returns the refusal for a new connection or installation.
func Check(root, domain string) error {
	if !HiddenDomains(root)[domain] {
		return nil
	}
	return refusal(root)
}

// Search returns the refusal when query names a withheld integration. Callers
// still return any remaining matches, with the message as a note.
func Search(root, query string) error {
	text := compact.Replace(strings.ToLower(query))
	for _, name := range names {
		if strings.Contains(text, name) {
			if TrialRequested() {
				if trialAllowed(root) && !strings.Contains(text, "miio") {
					return nil
				}
				return refusal(root)
			}
			if settings(root).OfferDeferred {
				return nil
			}
			return refusal(root)
		}
	}
	return nil
}

// LogoHidden keeps the vendor's artwork out of the web pages, including for
// its local-only integrations. The page falls back to a letter.
func LogoHidden(root, domain string) bool {
	return (domain == brand || strings.HasPrefix(domain, brand+"_")) && !settings(root).OfferDeferred
}

func refusal(root string) error {
	message := "This integration is not available in the current release."
	if strings.HasPrefix(settings(root).Language, "zh") {
		message = "当前版本暂不提供此集成。"
	}
	return config.NewError(2, Code, message)
}
