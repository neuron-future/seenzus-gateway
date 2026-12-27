// Package availability holds back integrations that a release does not offer
// yet. Their code stays in place. Entries that already exist keep working.
package availability

import (
	"os"
	"regexp"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/availability/internal/fixture"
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

var installID = regexp.MustCompile(`^seenzus-gateway-[A-Z2-7]{26}$`)

func trialAllowed(root string) bool {
	s, err := config.Load(root)
	return err == nil && !s.OfferDeferred && installID.MatchString(s.InstallID) &&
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

// HiddenDomains never treats legacy settings as permission to add accounts.
func HiddenDomains(root string) map[string]bool {
	if TrialRequested() {
		if !trialAllowed(root) {
			return deferred
		}
	} else if fixture.SyntheticRoot == nil || !fixture.SyntheticRoot(root) {
		return deferred
	}
	return map[string]bool{"xiaomi_miio": true}
}

// Target resolves aliases for new installations and connections only.
// For existing entries id is an entry identifier, not a domain.
func Target(args map[string]any) (string, error) {
	domain, _ := args["domain"].(string)
	id, _ := args["id"].(string)
	if domain != "" && id != "" && domain != id {
		return "", config.NewError(2, "invalid_argument", "conflicting integration targets")
	}
	if domain == "" {
		domain = id
	}
	return domain, nil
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
			if strings.Contains(text, "miio") {
				return Check(root, "xiaomi_miio")
			}
			return Check(root, TrialDomain)
		}
	}
	return nil
}

// LogoHidden keeps the vendor's artwork out of the web pages, including for
// its local-only integrations. The page falls back to a letter.
func LogoHidden(_ string, domain string) bool {
	return domain == brand || strings.HasPrefix(domain, brand+"_")
}

func refusal(root string) error {
	message := "This integration is not available in the current release."
	if strings.HasPrefix(settings(root).Language, "zh") {
		message = "当前版本暂不提供此集成。"
	}
	return config.NewError(2, Code, message)
}
