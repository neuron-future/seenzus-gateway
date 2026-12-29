package installer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Artifact is an immutable entry from the trusted installer or an already
// authenticated release manifest. URLs are exact, ordered mirror locations.
// A download response can never supply the expected digest or another URL.
type Artifact struct {
	SHA256  string
	Size    int64
	Sources []string
}

var ErrIntegrity = errors.New("runtime package integrity check failed")

func validDigest(s string) bool {
	sum, e := hex.DecodeString(s)
	return e == nil && len(sum) == sha256.Size && hex.EncodeToString(sum) == s
}

func (a Artifact) validate() error {
	if !validDigest(a.SHA256) || a.Size <= 0 || a.Size > 32<<30 || len(a.Sources) == 0 {
		return bad("Invalid runtime package metadata.")
	}
	for _, src := range a.Sources {
		if !config.PublicBaseURL(src) {
			return bad("Invalid runtime package source.")
		}
	}
	return nil
}

func (a Artifact) copyVerified(dst io.Writer, src io.Reader) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, a.Size+1))
	if err != nil || n != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return ErrIntegrity
	}
	return nil
}

// Open a verified handle rather than letting the activator reopen a path.
func (a Artifact) open(path string) (*os.File, error) {
	if err := checkPath(path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err = a.copyVerified(io.Discard, f); err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (a Artifact) stage(ctx context.Context, dir string, transport http.RoundTripper) (*os.File, error) {
	if err := a.validate(); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, a.SHA256)
	if f, e := a.open(path); !errors.Is(e, os.ErrNotExist) && !errors.Is(e, ErrIntegrity) {
		return f, e
	}
	if transport == nil {
		direct := &http.Transport{Proxy: nil, DisableCompression: true, ResponseHeaderTimeout: 30 * time.Second}
		defer direct.CloseIdleConnections()
		transport = direct
	}
	client := http.Client{Transport: transport, Timeout: 30 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, src := range a.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return nil, bad("Invalid runtime package request.")
		}
		req.Header.Set("Cache-Control", "no-cache, no-store")
		res, err := client.Do(req)
		if err != nil {
			continue
		}
		if res.StatusCode != http.StatusOK || res.ContentLength >= 0 && res.ContentLength != a.Size {
			res.Body.Close()
			continue
		}
		err = a.store(path, res.Body)
		res.Body.Close()
		if errors.Is(err, ErrIntegrity) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return a.open(path)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, ErrIntegrity
}

func (a Artifact) store(path string, body io.Reader) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".runtime-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = a.copyVerified(f, body); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
