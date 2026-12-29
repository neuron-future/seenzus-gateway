package installer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Artifact is an immutable entry from the trusted installer or an already
// authenticated release manifest. URLs are exact, ordered mirror locations.
// A download response can never supply the expected digest or another URL.
type Artifact struct {
	SHA256  string
	Size    int64
	Sources []string
	// Optional fixed sidecar supplied by the trusted package. Offline
	// installs never fall back to the network, even on a digest mismatch.
	OfflinePath string
	// Only the installed CLI repairing its own offline deployment can
	// rely exclusively on the authenticated per-installation cache.
	cacheOnly bool
}

var ErrIntegrity = engine.ErrRuntimeIntegrity

func validDigest(s string) bool {
	sum, e := hex.DecodeString(s)
	return e == nil && len(sum) == sha256.Size && hex.EncodeToString(sum) == s
}

// Validate checks trusted package metadata without touching the network or disk.
func (a Artifact) Validate() error {
	if !validDigest(a.SHA256) || a.Size <= 0 || a.Size > 32<<30 {
		return bad("Invalid runtime package metadata.")
	}
	if a.cacheOnly {
		if len(a.Sources) != 0 || a.OfflinePath != "" {
			return bad("Unexpected source for a cache-only repair.")
		}
		return nil
	}
	if (len(a.Sources) == 0) != (a.OfflinePath != "") {
		return bad("Invalid runtime package metadata.")
	}
	if a.OfflinePath != "" && (!filepath.IsAbs(a.OfflinePath) || filepath.Clean(a.OfflinePath) != a.OfflinePath || strings.HasPrefix(a.OfflinePath, `\\`)) {
		return bad("Invalid offline package path.")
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

// Walk relative to pinned directory handles. Reject redirections even within
// the tree, and check the identity and permissions of the opened cache.
func cacheRoot(dir string) (*os.Root, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, ErrIntegrity
	}
	base := filepath.VolumeName(dir) + string(os.PathSeparator)
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(dir, base), string(os.PathSeparator)) {
		before, e := root.Lstat(part)
		if e != nil || !before.IsDir() || isLink(before) {
			root.Close()
			return nil, ErrIntegrity
		}
		next, e := root.OpenRoot(part)
		root.Close()
		if e != nil {
			return nil, e
		}
		current, e := next.Stat(".")
		if e != nil || !os.SameFile(before, current) {
			next.Close()
			return nil, ErrIntegrity
		}
		root = next
	}
	f, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	defer f.Close()
	if !safeCacheHandle(f, true) {
		root.Close()
		return nil, ErrIntegrity
	}
	return root, nil
}

// A read-only descriptor does not prevent writes through another descriptor.
// Authenticate each private buffer against the original full-file pass before
// exposing any bytes. The platform receives no path, writable handle or seek.
type verifiedReader struct {
	f          *os.File
	hashes     [][sha256.Size]byte
	buf, ready []byte
	remaining  int64
}

func (v *verifiedReader) Close() error   { return v.f.Close() }
func (v *verifiedReader) complete() bool { return v.remaining == 0 && len(v.ready) == 0 }
func (v *verifiedReader) Read(dst []byte) (int, error) {
	if v.complete() {
		return 0, io.EOF
	}
	if len(v.ready) == 0 {
		chunk := v.buf[:min(int64(len(v.buf)), v.remaining)]
		if _, err := io.ReadFull(v.f, chunk); err != nil || sha256.Sum256(chunk) != v.hashes[0] {
			return 0, ErrIntegrity
		}
		v.hashes = v.hashes[1:]
		v.remaining -= int64(len(chunk))
		v.ready = chunk
	}
	n := copy(dst, v.ready)
	v.ready = v.ready[n:]
	return n, nil
}

func cacheEntry(root *os.Root, name string) (*os.File, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if isLink(st) || !st.Mode().IsRegular() {
		return nil, bad("Unsafe runtime cache entry.")
	}
	f, err := root.OpenFile(name, os.O_RDONLY|cacheFlags, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	after, e := root.Lstat(name)
	if err != nil || e != nil || isLink(after) || !info.Mode().IsRegular() || !os.SameFile(st, info) || !os.SameFile(after, info) || !safeCacheHandle(f, false) {
		f.Close()
		return nil, bad("Runtime cache identity changed.")
	}
	return f, nil
}

func (a Artifact) open(root *os.Root) (*verifiedReader, error) {
	f, err := cacheEntry(root, a.SHA256)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	v := &verifiedReader{f: f, remaining: a.Size, buf: make([]byte, 1<<20)}
	sum := sha256.New()
	for left := a.Size; left > 0; {
		chunk := v.buf[:min(left, int64(len(v.buf)))]
		if _, err = io.ReadFull(f, chunk); err != nil {
			f.Close()
			return nil, ErrIntegrity
		}
		sum.Write(chunk)
		v.hashes = append(v.hashes, sha256.Sum256(chunk))
		left -= int64(len(chunk))
	}
	if info.Size() != a.Size || hex.EncodeToString(sum.Sum(nil)) != a.SHA256 {
		f.Close()
		return nil, ErrIntegrity
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return v, nil
}

func (a Artifact) stage(ctx context.Context, dir string, transport http.RoundTripper) (*verifiedReader, error) {
	if err := a.Validate(); err != nil {
		return nil, err
	}
	root, err := cacheRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if f, e := a.open(root); !errors.Is(e, os.ErrNotExist) && !errors.Is(e, ErrIntegrity) {
		return f, e
	}
	if a.cacheOnly {
		return nil, ErrIntegrity
	}
	if a.OfflinePath != "" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := checkPath(a.OfflinePath); err != nil {
			return nil, err
		}
		st, err := os.Lstat(a.OfflinePath)
		if err != nil || !st.Mode().IsRegular() || st.Size() != a.Size {
			return nil, ErrIntegrity
		}
		f, err := os.Open(a.OfflinePath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if current, err := f.Stat(); err != nil || !os.SameFile(st, current) {
			return nil, ErrIntegrity
		}
		if err := a.store(root, f); err != nil {
			return nil, err
		}
		return a.open(root)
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
		err = a.store(root, res.Body)
		res.Body.Close()
		if errors.Is(err, ErrIntegrity) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return a.open(root)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, ErrIntegrity
}

func (a Artifact) store(root *os.Root, body io.Reader) error {
	name := ".runtime-" + rand.Text()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			discardTemp(root, name)
		}
	}()
	if !safeCacheHandle(f, false) {
		f.Close()
		return bad("Unsafe runtime staging handle.")
	}
	if err = a.copyVerified(f, body); err == nil {
		err = f.Chmod(0400)
	}
	if err == nil {
		err = f.Sync()
	}
	original, e := f.Stat()
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	st, err := root.Lstat(name)
	if e != nil || err != nil || isLink(st) || !os.SameFile(original, st) {
		return ErrIntegrity
	}
	return a.replaceCache(root, name)
}
