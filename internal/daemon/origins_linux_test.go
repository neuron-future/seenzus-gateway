package daemon

import (
	"strings"
	"testing"
)

func TestOriginMachineLabelInjection(t *testing.T) {
	s, auth := entryFixture(t)
	r := entryReq("http://127.0.0.1:9792", "/v1/connector/bind", map[string]any{
		"kind": "seenzus", "mode": "relay", "environment": "custom",
		"api_base": "https://lab.example.test/api/seenzus", "custom_environment": "lab",
	}, false)
	r.Header.Set("Authorization", "Bearer "+auth.Admin)
	if !s.localSocket(r) {
		t.Fatal("personal loopback rejected")
	}
	root := s.root
	s.root = "/var/lib/seenzus-gateway"
	if s.localSocket(r) {
		t.Fatal("machine loopback accepted a CLI label")
	}
	// Use the fixture credentials, simulating another localSocket exclusion.
	// No real machine credential should be read from the host.
	s.root, s.publicURL = root, "https://gateway.example.test"
	w := entryResponse(s, r)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "local_only") {
		t.Fatalf("expected local_only, got %d", w.Code)
	}
}
