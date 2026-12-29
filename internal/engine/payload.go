package engine

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var ErrRuntimeIntegrity = config.NewError(4, "runtime_integrity", "The installed runtime is missing, modified or unsafe. Restore the verified package and retry.")

// Verify against the original release digest, never a manifest supplied
// by the installed executable tree. Do not execute helpers on a mismatch.
func VerifyPayload(root, platform, sum string, src io.Reader) error {
	if !imageID.MatchString("sha256:" + sum) {
		return ErrRuntimeIntegrity
	}
	dir := RuntimeDir(root, sum)
	if !safeRuntimePath(dir, true) {
		return ErrRuntimeIntegrity
	}
	hash := sha256.New()
	stream := io.TeeReader(src, hash)
	seen := map[string]bool{}
	check := func(rel string, data io.Reader, exec bool) bool {
		if !fs.ValidPath(rel) || !filepath.IsLocal(rel) || strings.ContainsAny(rel, "\\:\r\n") || seen[rel] {
			return false
		}
		seen[rel] = true
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if !safeRuntimePath(path, false) {
			return false
		}
		f, e := os.Open(path)
		if e != nil {
			return false
		}
		defer f.Close()
		info, e := f.Stat()
		if e != nil || !info.Mode().IsRegular() || !validPayloadMode(info, exec) {
			return false
		}
		expected, actual := sha256.New(), sha256.New()
		n, e := io.Copy(expected, data)
		if e != nil || n == 0 || info.Size() != n {
			return false
		}
		_, e = io.Copy(actual, f)
		return e == nil && string(expected.Sum(nil)) == string(actual.Sum(nil))
	}
	if platform == "windows" {
		if !check("rootfs.tar", stream, false) {
			return ErrRuntimeIntegrity
		}
	} else {
		tr := tar.NewReader(stream)
		for {
			h, e := tr.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				return ErrRuntimeIntegrity
			}
			if h.Typeflag == tar.TypeDir {
				continue
			}
			if h.Typeflag != tar.TypeReg || !check(h.Name, tr, h.Mode&0111 != 0 || strings.HasPrefix(h.Name, "bin/")) {
				return ErrRuntimeIntegrity
			}
		}
		if platform == "linux" && !seen["bin/podman"] || platform == "darwin" && (!seen["bin/limactl"] || !seen["base.img"]) {
			return ErrRuntimeIntegrity
		}
		// An extra executable in the package PATH could take precedence over a
		// system helper. Reject additions as well as changed release files.
		if filepath.WalkDir(dir, func(path string, d fs.DirEntry, e error) error {
			if e != nil {
				return ErrRuntimeIntegrity
			}
			if d.IsDir() {
				if !safeRuntimePath(path, true) {
					return ErrRuntimeIntegrity
				}
				return nil
			}
			rel, e := filepath.Rel(dir, path)
			if e != nil || !seen[filepath.ToSlash(rel)] {
				return ErrRuntimeIntegrity
			}
			return nil
		}) != nil {
			return ErrRuntimeIntegrity
		}
	}
	if _, e := io.Copy(io.Discard, stream); e != nil || hex.EncodeToString(hash.Sum(nil)) != sum {
		return ErrRuntimeIntegrity
	}
	return nil
}

func safeRuntimePath(path string, dir bool) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	for {
		st, e := os.Lstat(path)
		if e != nil || runtimeLink(st) || dir && !st.IsDir() || !dir && !st.Mode().IsRegular() {
			return false
		}
		next := filepath.Dir(path)
		if path == next {
			return true
		}
		path, dir = next, true
	}
}

func (r *ociRuntime) verifyPayload() error {
	cache, e := runtimeCache()
	if e != nil {
		return ErrRuntimeIntegrity
	}
	path := filepath.Join(cache, r.bundle)
	if !safeRuntimePath(path, false) {
		return ErrRuntimeIntegrity
	}
	f, e := os.Open(path)
	if e != nil {
		return ErrRuntimeIntegrity
	}
	defer f.Close()
	return VerifyPayload(r.client.Root, r.platform, r.bundle, f)
}
