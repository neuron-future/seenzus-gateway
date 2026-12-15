// Package webui serves the two dashboard routes and their embedded assets.
package webui

import (
	"github.com/neuron-future/seenzus-gateway/web"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
)

var authPath = regexp.MustCompile(`^/auth/[A-Za-z0-9_-]{1,160}$`)
var assetPath = regexp.MustCompile(`^/assets/[A-Za-z0-9_.-]+\.(js|css)$`)

func New() http.Handler {
	dist, err := fs.Sub(web.Assets, "dist")
	if err != nil {
		panic(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'; object-src 'none'")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var filename, contentType string
		switch {
		case r.URL.Path == "/" || authPath.MatchString(r.URL.Path):
			filename, contentType = "index.html", "text/html; charset=utf-8"
			w.Header().Set("Cache-Control", "no-store")
		case assetPath.MatchString(r.URL.Path):
			filename = strings.TrimPrefix(r.URL.Path, "/")
			contentType = "text/javascript; charset=utf-8"
			if strings.HasSuffix(filename, ".css") {
				contentType = "text/css; charset=utf-8"
			}
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		default:
			http.NotFound(w, r)
			return
		}
		b, err := fs.ReadFile(dist, filename)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	})
}
