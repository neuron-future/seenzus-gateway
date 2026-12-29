package seenzus

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
)

// Exercise the three gateway entry points up to the deferred commit boundary.
// A shared synthetic exchange checks field mapping, not cloud deduplication.
func TestTrialPairingEntries(t *testing.T) {
	const origin = "https://trial.example.invalid"
	const env = "trial-test"
	const claim = "ab23456789abcdefab23456789abcdefab23456789abcdefab23456789abcdef"
	environments[env] = origin + "/api/seenzus"
	defer delete(environments, env)
	for _, entry := range []string{"web", "mcp", "label"} {
		t.Run(entry, func(t *testing.T) {
			id := "wps_" + strings.Repeat(entry[:1], 24)
			old := http.DefaultTransport
			defer func() { http.DefaultTransport = old }()
			http.DefaultTransport = customRelayTransport(func(r *http.Request) object {
				var in object
				if r.Method != "POST" || r.URL.Host != "trial.example.invalid" || r.URL.Path != prefixV2+"session" || json.NewDecoder(r.Body).Decode(&in) != nil || in["flow"] != "device" || in["environment"] != env || in["redirectUri"] != nil {
					t.Error("wrong device session")
				}
				if entry == "label" && in["claimHash"] != claim || entry != "label" && in["claimHash"] != nil {
					t.Error("wrong claim scope")
				}
				reply := deviceReply(origin, id)
				reply["environment"] = env
				reply["interval"] = 60
				return reply
			})
			c := testPairConnector(t)
			defer c.ClosePairing()
			if entry == "label" {
				got, err := (&setupWindow{c: c}).provision(t.Context(), env, claim, func() error { return nil })
				if err != nil || got != id {
					t.Fatal("factory session failed", err)
				}
			} else {
				ctx := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: entry + "/fixture", MCP: entry == "mcp"})
				out, err := c.Do(ctx, "bind", object{"mode": "relay", "environment": env, "operation": "start"})
				if err != nil || obj(out)["qr_text"] != origin+"/pair?session_id="+id {
					t.Fatal("missing invitation", err)
				}
			}
			c.life.Lock()
			defer c.life.Unlock()
			p := c.pairing
			if p == nil || p.device == nil || p.listener != nil {
				t.Fatal("expected outbound device flow")
			}
			payload := object{"ok": true, "sessionId": id, "worldId": "world", "sourceId": "source", "bridgeId": "bridge",
				"catalogRemoval": object{"version": float64(1), "bridgeId": "bridge", "proof": fixtureProof()},
				"mqtt":           object{"host": "broker.invalid", "port": 443, "scheme": "wss", "username": "fixture", "password": "fixture"},
				"commit":         object{"token": proofV2, "expiresAt": time.Now().Add(time.Minute).Format(time.RFC3339Nano)}}
			b, err := p.exchanged(payload)
			if err != nil || b.Environment != env || b.WorldID != "world" || b.SourceID != "source" || b.BridgeID != "bridge" || b.SessionID != id || b.Pending == nil || c.trustedGateway(b) {
				t.Fatal("incorrect pending identity", err)
			}
			payload["sessionId"] = "wps_other"
			if _, err = p.exchanged(payload); err == nil {
				t.Fatal("accepted stale exchange")
			}
		})
	}
}
