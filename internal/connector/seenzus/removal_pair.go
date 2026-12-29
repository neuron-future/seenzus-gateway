package seenzus

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/control"
)

// Stored only inside the private, atomic binding. Neither an unbind proof
// nor the broker password can authorize a catalog operation.
type removalCredential struct {
	API, BridgeID, Proof string
}

func removalChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func validRemovalSecret(s string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return len(s) == 43 && err == nil && len(raw) == 32
}

func (c *Connector) removalOrigin(api, label string) bool {
	u, err := url.Parse(api)
	return err == nil && u.Path == "/api/seenzus" && bindingEndpoint(api) && matchesEnvironment(api, label) &&
		c.trustedEnvironment(label) && (!c.mapsLabel(label) || c.origins[httpsOrigin(api)] == label)
}

func (c *Connector) offerRemoval(p *directPair, api string, body object) {
	if body["protocolVersion"] != 2 || !c.removalOrigin(api, p.environment) {
		return
	}
	var raw [32]byte
	rand.Read(raw[:])
	p.removalVerifier = base64.RawURLEncoding.EncodeToString(raw[:])
	body["catalogRemovalVersion"] = 1
	body["catalogRemovalChallenge"] = removalChallenge(p.removalVerifier)
}

func (p *directPair) acceptRemoval(payload object, b *Binding) error {
	value, supplied := payload["catalogRemoval"]
	if p.removalVerifier == "" {
		if supplied {
			return invalid()
		}
		return nil
	}
	m := obj(value)
	proof := str(m["proof"])
	if !p.cloud.V2 || b.Pending == nil || payload["ok"] != true || !validRemovalSecret(p.removalVerifier) ||
		len(m) != 3 || m["version"] != float64(1) || m["bridgeId"] != b.BridgeID || !validRemovalSecret(proof) ||
		proof == p.removalVerifier || proof == b.Password || proof == b.Pending.Token || proof == str(payload["bindingProof"]) ||
		p.device != nil && proof == p.device.secret {
		return invalid()
	}
	for _, field := range []string{b.WorldID, b.WorldName, b.SourceName, b.SourceID, b.BridgeID, b.TopicRoot} {
		if strings.Contains(field, proof) || strings.Contains(field, p.removalVerifier) {
			return invalid()
		}
	}
	b.CatalogRemoval = removalCredential{p.cloud.API, b.BridgeID, proof}
	return nil
}

func (c *Connector) removalAuthorized(b Binding) bool {
	r := b.CatalogRemoval
	return activeForRemoval(b) && control.ValidUnbindOption("binding_id", b.BindingID) && b.Source == "web_pair" && r.BridgeID == b.BridgeID &&
		validRemovalSecret(r.Proof) && r.Proof != b.Password && c.removalOrigin(r.API, b.Environment) &&
		(b.Cloud == nil || b.Cloud.API == r.API && b.Cloud.Proof != r.Proof)
}
