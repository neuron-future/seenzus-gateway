package access

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgentCredentialLifecycle(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	expiry := time.Now().UTC().Add(time.Hour)
	token, secret, err := s.Issue("local reader", ReadOnly, &expiry)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "runtime", "private", tokenFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), secret) || !strings.Contains(string(data), digest(secret)) {
		t.Fatal("persisted credentials must be hashed")
	}
	after := New(root)
	auth, ok := after.Check(secret)
	if !ok || auth.ID != token.ID || auth.Scope != ReadOnly {
		t.Fatal("failed to authenticate persisted scope")
	}
	rows, err := after.List()
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	out, _ := json.Marshal(rows)
	if strings.Contains(string(out), secret) || strings.Contains(string(out), "digest") {
		t.Fatal("public metadata contains credential material")
	}
	if err = after.Revoke(token.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok = s.Check(secret); ok {
		t.Fatal("revoked credential accepted")
	}
	past := time.Now().Add(-time.Minute)
	if _, _, err = s.Issue("expired", Admin, &past); err == nil {
		t.Fatal("accepted past expiry")
	}
	if _, _, err = s.Issue("invalid", "other", nil); err == nil {
		t.Fatal("accepted invalid scope")
	}
	if _, ok = s.Check("seenzus_gateway_agent_bad"); ok {
		t.Fatal("accepted invalid token")
	}
	// Exercise authentication after an expiry without sleeping.
	encoded, _ := json.Marshal([]saved{{Token: Token{ID: token.ID, Scope: ReadOnly, Expires: &past}, Digest: digest(secret)}})
	if err = os.WriteFile(filepath.Join(root, "runtime", "private", tokenFile), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok = s.Check(secret); ok {
		t.Fatal("accepted expired credential")
	}
}
