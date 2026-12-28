package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type expiringBody struct{ expire func() }

func (b expiringBody) MarshalJSON() ([]byte, error) {
	b.expire()
	return []byte("{}"), nil
}

func TestServiceGuardAtHTTPBoundary(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := &Client{base: server.URL, http: server.Client()}
	live := true
	ctx := WithServiceGuard(t.Context(), func() bool { return live })
	if _, err := c.request(ctx, http.MethodPost, "/api/services/switch/turn_on", expiringBody{func() { live = false }}, ""); err != context.Canceled || posts.Load() != 0 {
		t.Fatal("sent after expiry during request encoding")
	}
	live = true
	if _, err := c.request(ctx, http.MethodPost, "/api/services/switch/turn_on", nil, ""); err != nil || posts.Load() != 1 {
		t.Fatal("valid request did not reach local HTTP server")
	}
}
