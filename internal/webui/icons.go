package webui

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/webp"
	"golang.org/x/sync/singleflight"
)

const (
	iconLimit = 512 << 10
	iconTTL   = 7 * 24 * time.Hour
	maxIcons  = 256
)

var iconDomain = regexp.MustCompile("^[a-z0-9_]{1,64}$")

// brandAliases maps community integration domains whose upstream brand slug
// differs from the component domain on the Home Assistant brands CDN.
var brandAliases = map[string]string{
	"xiaomi_home": "xiaomi",
}

type iconData struct {
	body  []byte
	mime  string
	mtime time.Time
}

type IconStore struct {
	home       string
	client     *http.Client
	inflight   singleflight.Group
	slots      chan struct{}
	mu         sync.Mutex
	retryAfter map[string]time.Time
}

func NewIconStore(home string) *IconStore {
	return &IconStore{home: home, slots: make(chan struct{}, 4), retryAfter: make(map[string]time.Time),
		client: &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// openIconDir pins each real directory. An installed component or cache link
// cannot redirect an icon read or replacement into another directory.
func openIconDir(parent *os.Root, create bool, parts ...string) (*os.Root, error) {
	cur := parent
	for _, part := range parts {
		if create {
			err := cur.Mkdir(part, 0700)
			if err != nil && !errors.Is(err, fs.ErrExist) {
				if cur != parent {
					cur.Close()
				}
				return nil, err
			}
		}
		info, err := cur.Lstat(part)
		if err == nil && !info.IsDir() {
			err = fs.ErrInvalid
		}
		var next *os.Root
		if err == nil {
			next, err = cur.OpenRoot(part)
		}
		if cur != parent {
			cur.Close()
		}
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

func raster(reader io.Reader, declared string) (iconData, error) {
	body, err := io.ReadAll(io.LimitReader(reader, iconLimit+1))
	if err != nil || len(body) > iconLimit {
		return iconData{}, fs.ErrInvalid
	}
	kind := http.DetectContentType(body)
	if declared != "" && kind != declared {
		return iconData{}, fs.ErrInvalid
	}
	var cfg image.Config
	switch kind {
	case "image/png":
		cfg, err = png.DecodeConfig(bytes.NewReader(body))
	case "image/webp":
		cfg, err = webp.DecodeConfig(bytes.NewReader(body))
	default:
		return iconData{}, fs.ErrInvalid
	}
	if err != nil || cfg.Width < 1 || cfg.Width > 2048 || cfg.Height < 1 || cfg.Height > 2048 {
		return iconData{}, fs.ErrInvalid
	}
	return iconData{body: body, mime: kind}, nil
}

func readIcon(dir *os.Root, name string) (iconData, error) {
	info, err := dir.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > iconLimit {
		return iconData{}, fs.ErrNotExist
	}
	f, err := dir.Open(name)
	if err != nil {
		return iconData{}, err
	}
	defer f.Close()
	data, err := raster(f, "")
	data.mtime = info.ModTime()
	return data, err
}

func (s *IconStore) download(ctx context.Context, domain string) (iconData, error) {
	data, err := s.fetchBrand(ctx, domain)
	if errors.Is(err, fs.ErrNotExist) {
		if alias, ok := brandAliases[domain]; ok {
			return s.fetchBrand(ctx, alias)
		}
	}
	return data, err
}

func (s *IconStore) fetchBrand(ctx context.Context, brand string) (iconData, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://brands.home-assistant.io/_/"+brand+"/icon.png", nil)
	if err != nil {
		return iconData{}, err
	}
	req.Header.Set("Accept", "image/png, image/webp")
	r, err := s.client.Do(req)
	if err != nil {
		return iconData{}, err
	}
	defer r.Body.Close()
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.StatusCode != 200 || err != nil || (kind != "image/png" && kind != "image/webp") || r.ContentLength > iconLimit {
		return iconData{}, fs.ErrNotExist
	}
	return raster(r.Body, kind)
}

func (s *IconStore) save(dir *os.Root, name string, data iconData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return
	}
	if _, err := dir.Lstat(name); errors.Is(err, fs.ErrNotExist) && len(entries) >= maxIcons {
		var oldest string
		var when time.Time
		for _, e := range entries {
			stem, ok := strings.CutSuffix(e.Name(), ".png")
			if !ok || !iconDomain.MatchString(stem) || !e.Type().IsRegular() {
				continue
			}
			info, err := e.Info()
			if err == nil && (oldest == "" || info.ModTime().Before(when)) {
				oldest = e.Name()
				when = info.ModTime()
			}
		}
		if oldest == "" || dir.Remove(oldest) != nil {
			return
		}
	}
	// A single writer holds mu. Remove an interrupted write without following links.
	const tmp = ".icon-part"
	_ = dir.Remove(tmp)
	f, err := dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer dir.Remove(tmp)
	_, err = f.Write(data.body)
	closed := f.Close()
	if err == nil && closed == nil {
		_ = dir.Rename(tmp, name)
	}
}

func (s *IconStore) load(ctx context.Context, domain string) (iconData, error) {
	root, err := os.OpenRoot(s.home)
	if err != nil {
		return iconData{}, err
	}
	defer root.Close()
	local, err := openIconDir(root, false, "engine", "custom_components", domain)
	if err == nil {
		defer local.Close()
		for _, name := range []string{"icon.png", "logo.png"} {
			if data, err := readIcon(local, name); err == nil {
				return data, nil
			}
		}
	}
	cache, err := openIconDir(root, true, "cache", "icons")
	if err != nil {
		return iconData{}, err
	}
	defer cache.Close()
	name := domain + ".png"
	stale, _ := readIcon(cache, name)
	now := time.Now()
	if len(stale.body) > 0 && now.Sub(stale.mtime) < iconTTL {
		return stale, nil
	}
	if brand := brandAliases[domain]; brand != "" {
		if alias, e := readIcon(cache, brand+".png"); e == nil && now.Sub(alias.mtime) < iconTTL {
			return alias, nil
		}
	}
	s.mu.Lock()
	cooldown := now.Before(s.retryAfter[domain])
	s.mu.Unlock()
	if !cooldown {
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
			data, err := s.download(ctx, domain)
			if err == nil {
				s.save(cache, name, data)
				return data, nil
			}
			if ctx.Err() == nil {
				s.mu.Lock()
				for key, expiry := range s.retryAfter {
					if !now.Before(expiry) {
						delete(s.retryAfter, key)
					}
				}
				if len(s.retryAfter) < maxIcons {
					s.retryAfter[domain] = now.Add(time.Minute)
				}
				s.mu.Unlock()
			}
		case <-ctx.Done():
			if len(stale.body) == 0 {
				return iconData{}, ctx.Err()
			}
		}
	}
	if len(stale.body) > 0 {
		return stale, nil
	}
	return iconData{}, fs.ErrNotExist
}

func (s *IconStore) Serve(w http.ResponseWriter, r *http.Request, domain string) {
	if !iconDomain.MatchString(domain) || r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	result, err, _ := s.inflight.Do(domain, func() (any, error) { return s.load(r.Context(), domain) })
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data := result.(iconData)
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("Content-Type", data.mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	_, _ = w.Write(data.body)
}
