package seenzus

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestGrantClockBounds(t *testing.T) {
	start := time.Now()
	w := leaseWindow{anchor: start, remaining: time.Minute}
	if w.live(start.Round(0)) || w.live(start) {
		t.Fatal("missing monotonic reading did not invalidate the lease")
	}
	const issued = int64(1700000000000)
	for _, tc := range []struct {
		name     string
		ttl, age int64
		trip     time.Duration
		want     time.Duration
	}{
		{"delayed", 120000, 100000, 500 * time.Millisecond, 18500 * time.Millisecond},
		{"rounded", 120000, 0, time.Nanosecond, 118999 * time.Millisecond},
		{"at-limit", 120000, 0, 2 * time.Second, 117 * time.Second},
		{"margin", 120000, 118500, 500 * time.Millisecond, 0},
		{"slow", 120000, 0, 2*time.Second + 1, 0},
		{"late", 120000, 119500, 500 * time.Millisecond, 0},
		{"long", 120001, 0, time.Second, 0},
		{"future", 5000, -1, time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := localLease{issuedAt: issued, expiresAt: issued + tc.ttl}
			fields := object{"issuedAtMs": float64(issued), "expiresAtMs": float64(g.expiresAt), "serverNowMs": float64(issued + tc.age)}
			end := start.Add(tc.trip)
			ok := g.applyVerification(fields, start, end)
			if ok != (tc.want > 0) {
				t.Fatal("unexpected acceptance")
			}
			if ok && (g.window.remaining != tc.want || !g.live(end) || g.live(end.Add(tc.want)) || g.live(end)) {
				t.Fatal("deadline extended or revived")
			}
		})
	}
	for _, tc := range []struct {
		name       string
		mono, wall time.Duration
		live       bool
	}{
		{"backwards", time.Second, -1, false},
		{"sleep", time.Second, 10 * time.Second, false},
		{"jump", 5 * time.Second, time.Second, false},
		{"tolerance", time.Second, 3 * time.Second, true},
		{"wall-end", 9 * time.Second, 10 * time.Second, false},
		{"mono-end", 10 * time.Second, 9 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := leaseWindow{remaining: 10 * time.Second}
			if w.within(tc.mono, tc.wall) != tc.live || !tc.live && w.within(time.Second, time.Second) {
				t.Fatal("unsafe clock accepted")
			}
		})
	}
}

func TestGrantGuardAtDispatch(t *testing.T) {
	for _, mode := range []string{"expired", "inactive", "valid"} {
		t.Run(mode, func(t *testing.T) {
			client := newLocalClient(t)
			client.binding.Cloud = &cloudBinding{ID: uuid()}
			g := client.grants[str(client.body["grantId"])]
			g.window = &leaseWindow{anchor: time.Now(), remaining: time.Minute}
			var checked bool
			for action, target := range g.targets {
				run := target.execute
				target.execute = func(ctx context.Context) (any, error) {
					// This happens after the connector's last pre-execution check.
					checked = true
					switch mode {
					case "expired":
						g.window.anchor = g.window.anchor.Add(-time.Minute)
					case "inactive":
						client.connector.pending.Store(true)
					}
					if err := engine.CheckServiceGuard(ctx); err != nil {
						return nil, err
					}
					return run(ctx)
				}
				g.targets[action] = target
			}
			client.send(client.controlRequest())
			if !checked || mode == "valid" && client.pool.calls.Load() != 1 ||
				mode != "valid" && client.pool.calls.Load() != 0 || mode == "expired" && len(client.grants) != 0 {
				t.Fatal("guard missing at dispatch")
			}
		})
	}
}

func TestGrantVerifyHTTPS(t *testing.T) {
	raw := `{"b":[1,2], "a":"<&"}`
	if grantDigest([]byte(" "+raw+"\n")) != fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) {
		t.Fatal("grant encoding")
	}
	for _, mode := range []string{"valid", "redirect", "offline", "denied", "bad digest", "wrong generation", "wrong grant", "wrong time", "no server clock"} {
		t.Run(mode, func(t *testing.T) {
			client := newLocalClient(t)
			c := client.connector
			client.grants = make(map[string]*localLease)
			g := &cloudBinding{ID: uuid(), Proof: fixtureProof()}
			client.binding.Cloud = g
			c.SetGateway(new(fakeGateway))
			c.bindingCtx = client.ctx
			issued := client.body["issuedAt"].(float64)
			id := str(client.body["grantId"])
			rawBody, _ := json.MarshalIndent(client.body, "", " ")
			sum := fmt.Sprintf("%x", sha256.Sum256(rawBody))
			wire := fmt.Sprintf(`{"msgId":"verify","method":"POST","path":"%slan/grant","body": %s }`, gatewayPrefix, rawBody)
			cmd, ok := parseCommand("verify", []byte(wire))
			if !ok || string(cmd.RawBody) != string(rawBody) {
				t.Fatal("wire bytes changed")
			}
			cmd.Body = nil // execution must derive from the verified bytes
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body object
				if r.URL.Path != prefixV2+"callback/lan-grant-verify" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+g.Proof || r.Header.Get("Cache-Control") != "no-store" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 3 || body["grantId"] != id || body["bindingId"] != g.ID || body["grantDigest"] != sum {
					t.Error("invalid verification request")
					w.WriteHeader(400)
					return
				}
				out := object{"bindingId": g.ID, "grantDigest": sum, "grantId": id, "issuedAtMs": issued, "expiresAtMs": issued + 120000, "serverNowMs": issued + 95000}
				switch mode {
				case "redirect":
					w.Header().Set("Location", "/unexpected")
					w.WriteHeader(307)
					return
				case "denied":
					w.WriteHeader(403)
				case "bad digest":
					out["grantDigest"] = "invalid"
				case "wrong generation":
					out["bindingId"] = uuid()
				case "wrong grant":
					out["grantId"] = fixtureHex(16)
				case "wrong time":
					out["expiresAtMs"] = issued + 120001
				case "no server clock":
					delete(out, "serverNowMs")
				}
				_ = json.NewEncoder(w).Encode(out)
			}))
			defer srv.Close()
			g.API = srv.URL + "/api/seenzus"
			old := http.DefaultTransport
			http.DefaultTransport = srv.Client().Transport
			defer func() { http.DefaultTransport = old }()
			if mode == "offline" {
				srv.Close()
			}
			r := c.manage(client.ctx, client.binding, cmd)
			lease := client.grants[id]
			if mode != "valid" {
				if r.Status == 200 || lease != nil {
					t.Fatal("unverified lease installed")
				}
				return
			}
			if r.Status != 200 || lease == nil || lease.window == nil || lease.window.remaining > 24*time.Second {
				t.Fatal("server age ignored")
			}
			req := client.controlRequest()
			lease.window.anchor = lease.window.anchor.Add(-time.Minute)
			if client.send(req) != nil || client.pool.calls.Load() != 0 || len(client.grants) != 0 {
				t.Fatal("expired grant executed")
			}
			srv.Close()
			if r := c.manage(client.ctx, client.binding, cmd); r.Status == 200 || len(client.grants) != 0 {
				t.Fatal("replayed grant bypassed verification")
			}
		})
	}
}
