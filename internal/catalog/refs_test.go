package catalog

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func advertisement(lines ...string) string {
	b := new(strings.Builder)
	b.WriteString("001e# service=git-upload-pack\n0000")
	for _, line := range lines {
		fmt.Fprintf(b, "%04x%s\n", len(line)+5, line)
	}
	return b.String() + "0000"
}

func TestGitSmartHTTP(t *testing.T) {
	c := New(t.TempDir())
	other := strings.Repeat("a", 40)
	body := advertisement(fixtureSHA+" HEAD\x00multi_ack symref=HEAD:refs/heads/main", fixtureSHA+" refs/heads/main", other+" refs/heads/fix/test", other+" refs/tags/light", other+" refs/tags/v1", fixtureSHA+" refs/tags/v1^{}")
	calls := 0
	status := 200
	c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if _, ok := r.Context().Deadline(); !ok || r.Method != "GET" || r.URL.String() != fixtureRepo+".git/info/refs?service=git-upload-pack" {
			t.Fatal("unexpected request")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Location": {"https://example.invalid/"}}}, nil
	})
	resolve := func(ref string) (string, error) { return c.resolve(t.Context(), "example/fixture", ref) }
	if got, err := resolve(strings.ToUpper(fixtureSHA)); err != nil || got != fixtureSHA || calls != 0 {
		t.Fatal("SHA used network")
	}
	for ref, want := range map[string]string{"HEAD": fixtureSHA, "main": fixtureSHA, "fix/test": other, "refs/heads/fix/test": other, "light": other, "v1": fixtureSHA, "refs/tags/v1": fixtureSHA} {
		if got, err := resolve(ref); err != nil || got != want {
			t.Errorf("%s: %s %v", ref, got, err)
		}
	}
	if _, err := resolve("missing"); err == nil {
		t.Fatal("unknown ref")
	}
	body = advertisement(other+" refs/heads/dev\x00symref=HEAD:refs/heads/main", fixtureSHA+" refs/heads/main")
	if got, err := resolve("HEAD"); err != nil || got != fixtureSHA {
		t.Fatal("missing symref target", err)
	}
	status = 302
	if _, err := resolve("HEAD"); err == nil {
		t.Fatal("redirect followed")
	}
	status = 200
	good := advertisement(fixtureSHA + " HEAD")
	if got, err := resolve("HEAD"); err != nil || got != fixtureSHA {
		t.Fatal("HEAD", err)
	}
	prefix := strings.TrimSuffix(good, "0000")
	for i, b := range []string{"", good[1:], prefix, prefix + "0001", prefix + "zzzz", prefix + "0004", prefix + "ffff", good + "garbage", advertisement("not-a-sha HEAD"), advertisement(fixtureSHA+" HEAD", other+" HEAD"), advertisement(fixtureSHA+" HEAD\x00symref=HEAD:refs/heads/main", other+" refs/heads/main"), good + strings.Repeat("x", 4<<20)} {
		body = b
		if _, err := resolve("HEAD"); err == nil {
			t.Errorf("accepted malformed response %d", i)
		}
	}
}
