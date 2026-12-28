package seenzus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync/atomic"
	"time"
)

func grantDigest(raw json.RawMessage) string {
	sum := sha256.Sum256(bytes.TrimSpace(raw))
	return hex.EncodeToString(sum[:])
}

type leaseWindow struct {
	anchor    time.Time
	remaining time.Duration
	invalid   atomic.Bool
}

func (w *leaseWindow) live(now time.Time) bool {
	// Round(0) strips the monotonic reading for the independent wall check.
	if now == now.Round(0) || w.anchor == w.anchor.Round(0) {
		w.invalid.Store(true)
		return false
	}
	return w.within(now.Sub(w.anchor), now.Round(0).Sub(w.anchor.Round(0)))
}

func (w *leaseWindow) within(mono, wall time.Duration) bool {
	if mono < 0 || wall < 0 || mono >= w.remaining || wall >= w.remaining || (wall-mono).Abs() > 2*time.Second {
		// A clock correction must never resurrect an invalidated lease.
		w.invalid.Store(true)
	}
	return !w.invalid.Load()
}

func (g *localLease) verify(ctx context.Context, b cloudBinding, raw json.RawMessage) bool {
	id, sum := g.grantID, grantDigest(raw)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	r := bindingPost(ctx, b.API, "lan-grant-verify", b.Proof, object{"bindingId": b.ID, "grantId": id, "grantDigest": sum})
	end := time.Now()
	if ctx.Err() != nil || r.code != 200 || r.body["error"] != nil || r.body["ok"] != nil && r.body["ok"] != true ||
		r.body["bindingId"] != b.ID || r.body["grantId"] != id || r.body["grantDigest"] != sum {
		return false
	}
	return g.applyVerification(r.body, start, end)
}

func (g *localLease) applyVerification(body object, start, end time.Time) bool {
	server, ok := body["serverNowMs"].(float64)
	if !ok || body["issuedAtMs"] != float64(g.issuedAt) || body["expiresAtMs"] != float64(g.expiresAt) ||
		g.issuedAt <= 0 || g.expiresAt <= g.issuedAt || g.expiresAt-g.issuedAt > 120000 ||
		server != float64(int64(server)) || server < float64(g.issuedAt) || server >= float64(g.expiresAt) {
		return false
	}
	mono, wall := end.Sub(start), end.Round(0).Sub(start.Round(0))
	if start == start.Round(0) || end == end.Round(0) || mono < 0 || wall < 0 || max(mono, wall) > 2*time.Second {
		return false
	}
	// Round the full trip up. A paused monotonic clock during verification
	// cannot turn sleep time into extra authority.
	rtt := (max(mono, wall) + time.Millisecond - 1).Milliseconds()
	remaining := g.expiresAt - int64(server) - rtt - 1000
	if remaining <= 0 {
		return false
	}
	g.window = &leaseWindow{anchor: end, remaining: time.Duration(remaining) * time.Millisecond}
	g.deadline = end.Add(g.window.remaining)
	return true
}
