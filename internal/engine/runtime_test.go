package engine

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRuntimeHealth(t *testing.T) {
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"version":"1.2.3","safe_mode":true,"recovery_mode":false}`, true},
		{`{"safe_mode":"false"}`, false},
		{`{}`, false}, {`{"safe_mode":false}`, false}, {`{"recovery_mode":false}`, false},
		{`[]`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/config" || r.Method != "GET" {
				t.Error("unexpected health probe")
			}
			io.WriteString(w, tc.body)
		}))
		c := New(t.TempDir(), "", 0, 0)
		c.base = srv.URL
		c.setToken(rand.Text())
		h, err := Docker(c).Health(t.Context())
		srv.Close()
		if (err == nil) != tc.valid || tc.valid && (!h.SafeMode || h.RecoveryMode || h.Version != "1.2.3") {
			t.Fatal("incorrect health result", err)
		}
	}
}
