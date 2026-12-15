package webui

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type iconTransport func(*http.Request) (*http.Response, error)

func (f iconTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testIcon(t *testing.T, red uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.SetRGBA(0, 0, color.RGBA{R: red, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestIconsPreferLocalAndUseValidatedOfflineCache(t *testing.T) {
	dir := t.TempDir()
	store := NewIconStore(dir)
	remote := testIcon(t, 255)
	calls := 0
	store.client.Transport = iconTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://brands.home-assistant.io/_/mqtt/icon.png" || len(r.Header.Values("Authorization")) != 0 {
			t.Fatal("unexpected icon destination or credentials")
		}
		if calls > 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(remote))}, nil
	})
	get := func() []byte {
		w := httptest.NewRecorder()
		store.Serve(w, httptest.NewRequest("GET", "/api/web/icon/mqtt", nil), "mqtt")
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
			t.Fatal(w.Code)
		}
		return w.Body.Bytes()
	}
	if !bytes.Equal(get(), remote) || !bytes.Equal(get(), remote) || calls != 1 {
		t.Fatal("download/cache miss")
	}
	old := time.Now().Add(-2 * iconTTL)
	if err := os.Chtimes(filepath.Join(dir, "cache", "icons", "mqtt.png"), old, old); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(get(), remote) || !bytes.Equal(get(), remote) || calls != 2 {
		t.Fatal("stale offline cache or retry suppression failed")
	}
	comp := filepath.Join(dir, "engine", "custom_components", "mqtt")
	if err := os.MkdirAll(comp, 0700); err != nil {
		t.Fatal(err)
	}
	local := testIcon(t, 127)
	if err := os.WriteFile(filepath.Join(comp, "logo.png"), local, 0600); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(get(), local) || calls != 2 {
		t.Fatal("local logo lost precedence")
	}
}

func TestIconsRestrictDomainsMediaAndRedirects(t *testing.T) {
	store := NewIconStore(t.TempDir())
	calls := 0
	var response *http.Response
	store.client.Transport = iconTransport(func(r *http.Request) (*http.Response, error) { calls++; return response, nil })
	for _, domain := range []string{"", "../mqtt", "mqtt/other", "mqtt?x", "https://elsewhere.invalid", strings.Repeat("x", 65)} {
		w := httptest.NewRecorder()
		store.Serve(w, httptest.NewRequest("GET", "/api/web/icon/test", nil), domain)
		if w.Code != 404 || calls != 0 {
			t.Fatal("invalid domain accepted")
		}
	}
	for _, tc := range []struct {
		kind string
		body []byte
	}{
		{"image/svg+xml", []byte("<svg/>")}, {"image/png", []byte("<svg/>")}, {"image/webp", testIcon(t, 1)},
		{"image/png", make([]byte, iconLimit+1)}, {"image/png", []byte("\x89PNG\r\n\x1a\n")},
	} {
		response = &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.kind}}, Body: io.NopCloser(bytes.NewReader(tc.body))}
		if _, err := store.download(context.Background(), "mqtt"); err == nil {
			t.Fatal("invalid raster accepted")
		}
	}
	response = &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://elsewhere.invalid/icon.png"}}, Body: http.NoBody}
	before := calls
	if _, err := store.download(context.Background(), "mqtt"); err == nil || calls != before+1 {
		t.Fatal("followed redirected icon")
	}
}

func TestColdIconWaitsForDownloadSlot(t *testing.T) {
	store := NewIconStore(t.TempDir())
	icon := testIcon(t, 80)
	store.client.Transport = iconTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(icon))}, nil
	})
	for range cap(store.slots) {
		store.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := store.load(ctx, "mqtt")
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("cold icon request returned while all slots were occupied: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	<-store.slots
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestIconsFallbackBrandAlias(t *testing.T) {
	store := NewIconStore(t.TempDir())
	xiaomi := testIcon(t, 200)
	var seen []string
	store.client.Transport = iconTransport(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.Path)
		if r.URL.Path == "/_/xiaomi/icon.png" {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(xiaomi))}, nil
		}
		return &http.Response{StatusCode: 404, Header: http.Header{}, Body: http.NoBody}, nil
	})
	w := httptest.NewRecorder()
	store.Serve(w, httptest.NewRequest("GET", "/api/web/icon/xiaomi_home", nil), "xiaomi_home")
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), xiaomi) {
		t.Fatalf("expected alias icon, got status %d", w.Code)
	}
	if len(seen) != 2 || seen[0] != "/_/xiaomi_home/icon.png" || seen[1] != "/_/xiaomi/icon.png" {
		t.Fatalf("unexpected fallback sequence: %v", seen)
	}
}
