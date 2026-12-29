// Package hostmap owns one exact local callback mapping.
package hostmap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

const (
	name = "homeassistant.local"
	line = "127.0.0.1 homeassistant.local # managed by seenzus-gateway"
)

var unsafeFile = errors.New("hosts must be a small regular file in a real directory")

func Apply(ctx context.Context, sandbox string, remove bool) (string, error) {
	return ApplyGuarded(ctx, sandbox, remove, nil)
}

// BeforeReplace runs after deciding an edit is necessary and before the
// compare-and-replace. Expose only fingerprints and the optional Windows lease ID.
type BeforeReplace func(before, after, lease string) error

func (guard BeforeReplace) check(raw, next []byte, lease string) error {
	if guard == nil {
		return nil
	}
	return guard(fmt.Sprintf("%x", sha256.Sum256(raw)), fmt.Sprintf("%x", sha256.Sum256(next)), lease)
}
func ApplyGuarded(ctx context.Context, sandbox string, remove bool, guard BeforeReplace) (string, error) {
	if sandbox == "" {
		return system(ctx, remove, guard)
	}
	if !Sandbox(sandbox) {
		return "", unsafeFile
	}
	return edit(ctx, filepath.Join(sandbox, "hosts"), remove, func(context.Context) bool { return true }, os.Rename, guard)
}

func Sandbox(root string) bool {
	if !filepath.IsAbs(root) || !strings.HasPrefix(filepath.Base(root), "seenzus-gateway-m3-") || !realDirs(root) {
		return false
	}
	p := filepath.Join(root, ".seenzus-gateway-sandbox")
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 128 {
		return false
	}
	b, err := os.ReadFile(p)
	return err == nil && strings.TrimSpace(string(b)) == "isolated-seenzus-gateway-install"
}
func realDirs(p string) bool {
	for {
		info, e := os.Lstat(p)
		if e != nil || !info.IsDir() || reparse(p) {
			return false
		}
		if parent := filepath.Dir(p); parent != p {
			p = parent
		} else {
			return true
		}
	}
}
func conflict(ip net.IP) bool {
	v := ip.To4()
	return v == nil || v[0] != 198 || v[1] != 18 && v[1] != 19
}

func rewrite(raw []byte, remove bool) ([]byte, string) {
	body := bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	var result bytes.Buffer
	result.Write(raw[:len(raw)-len(body)])
	managed, foreign := false, false
	for _, part := range bytes.SplitAfter(body, []byte("\n")) {
		s := strings.TrimSuffix(strings.TrimSuffix(string(part), "\n"), "\r")
		if s == line {
			managed = true
			if remove {
				continue
			}
		} else {
			record, _, _ := strings.Cut(s, "#")
			fields := strings.Fields(record)
			for i := 1; i < len(fields); i++ {
				if strings.EqualFold(strings.TrimSuffix(fields[i], "."), name) {
					foreign = true
				}
			}
		}
		result.Write(part)
	}
	if remove {
		if managed {
			return result.Bytes(), "removed"
		}
		return raw, "absent"
	}
	if foreign {
		return raw, "skipped: existing unmanaged homeassistant.local mapping"
	}
	if managed {
		return raw, "existing"
	}
	// Prepend so even a file without a trailing newline round-trips exactly.
	return bytes.Join([][]byte{raw[:len(raw)-len(body)], []byte(line + "\r\n"), body}, nil), "added"
}
func validHosts(raw []byte) bool {
	return len(raw) <= 1<<20 && bytes.IndexByte(raw, 0) < 0 && !bytes.Contains(bytes.ReplaceAll(raw, []byte("\r\n"), nil), []byte("\r"))
}
func edit(ctx context.Context, path string, remove bool, clear func(context.Context) bool, replace func(string, string) error, guard BeforeReplace) (string, error) {
	dir := filepath.Dir(path)
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() || reparse(path) || !realDirs(dir) || info.Size() > 1<<20 {
		return "", unsafeFile
	}
	raw, e := os.ReadFile(path)
	if e != nil || !validHosts(raw) {
		return "", unsafeFile
	}
	next, status := rewrite(raw, remove)
	if bytes.Equal(raw, next) {
		return status, nil
	}
	if !remove && !clear(ctx) {
		return "skipped: homeassistant.local is in use or lookup inconclusive", nil
	}
	tmp, e := os.CreateTemp(dir, ".seenzus-gateway-hosts-*")
	if e != nil {
		return "", e
	}
	defer os.Remove(tmp.Name())
	_, e = tmp.Write(next)
	if e == nil {
		e = tmp.Sync()
	}
	if closeErr := tmp.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return "", e
	}
	if e = guard.check(raw, next, ""); e != nil {
		return "", e
	}
	current, e := os.Lstat(path)
	if e != nil || !os.SameFile(current, info) || !realDirs(dir) || reparse(path) {
		return "", unsafeFile
	}
	fresh, e := os.ReadFile(path)
	if e != nil || !bytes.Equal(raw, fresh) {
		return "", unsafeFile
	}
	if e = ctx.Err(); e != nil {
		return "", e
	}
	if e = replace(tmp.Name(), path); e != nil {
		return "", e
	}
	return status, nil
}
