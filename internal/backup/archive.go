package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Only these top-level names are ever swapped during restore. Daemon locks,
// control sockets, caches and the backup store itself stay outside snapshots.
var managed = []string{"config.json", "targets.json", "services.json", "catalog.json", "private", "engine", "mosquitto", "zigbee2mqtt", "matter", "deploy"}

const maxItems = 1_000_000
const maxBytes = int64(64) << 30

func skip(name string) bool {
	for _, part := range strings.Split(name, "/") {
		if part == "__pycache__" || part == ".cache" {
			return true
		}
	}
	return strings.HasSuffix(name, ".pyc") || strings.HasPrefix(name, "engine/home-assistant.log") ||
		name == "engine/.ha_run.lock"
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func pack(ctx context.Context, base string, dest io.Writer) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	gz := gzip.NewWriter(dest)
	tw := tar.NewWriter(gz)
	var size int64
	var count int
	for _, name := range managed {
		if _, err = root.Lstat(name); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		err = fs.WalkDir(root.FS(), name, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if skip(p) || config.TemporaryPrompt(p) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !portable(p) {
				return errors.New("unsupported snapshot filename")
			}
			st, err := d.Info()
			if err != nil {
				return err
			}
			if !st.IsDir() && !st.Mode().IsRegular() {
				return errors.New("snapshot contains a link or special file")
			}
			if p == name && st.IsDir() == strings.HasSuffix(name, ".json") {
				return errors.New("unexpected type for snapshot component")
			}
			hdr, err := tar.FileInfoHeader(st, "")
			if err != nil {
				return err
			}
			hdr.Name = p
			hdr.Uname = ""
			hdr.Gname = ""
			hdr.Mode = snapshotMode(p, st)
			count++
			size += hdr.Size
			if count > maxItems || size > maxBytes {
				return errors.New("snapshot exceeds supported size")
			}
			if err = tw.WriteHeader(hdr); err != nil {
				return err
			}
			if st.IsDir() {
				return nil
			}
			f, err := root.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			now, err := f.Stat()
			if err != nil || !os.SameFile(st, now) {
				return errors.New("snapshot source changed while reading")
			}
			_, err = io.Copy(tw, contextReader{ctx, f})
			return err
		})
		if err != nil {
			return err
		}
	}
	if count == 0 {
		return errors.New("no gateway data found for backup")
	}
	return errors.Join(tw.Close(), gz.Close())
}

func portable(name string) bool {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") {
		return false
	}
	if _, err := filepath.Localize(name); err != nil {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
	}
	return true
}

type fileAttrs struct {
	name     string
	uid, gid int
	mode     os.FileMode
	mtime    time.Time
}

func extract(ctx context.Context, src io.Reader, dest string) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return errors.New("invalid gzip snapshot")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	seen := map[string]bool{}
	var dirs []fileAttrs
	var cache restoreCache
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("invalid tar snapshot")
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		top, _, _ := strings.Cut(name, "/")
		isDir := hdr.Typeflag == tar.TypeDir
		if !portable(name) || !slices.Contains(managed, top) || skip(name) || (hdr.Typeflag != tar.TypeReg && !isDir) || hdr.Linkname != "" || hdr.Size < 0 || hdr.Size > maxBytes-total {
			return errors.New("unsupported snapshot entry")
		}
		normalized := strings.ToLower(name)
		if _, ok := seen[normalized]; ok {
			return errors.New("duplicate snapshot path")
		}
		parent := path.Dir(name)
		if parent != "." && !seen[strings.ToLower(parent)] {
			return errors.New("missing parent in snapshot")
		}
		if name == top && isDir == strings.HasSuffix(top, ".json") {
			return errors.New("invalid snapshot component")
		}
		seen[normalized] = isDir
		total += hdr.Size
		if len(seen) > maxItems {
			return errors.New("too many snapshot entries")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		a := fileAttrs{name, hdr.Uid, hdr.Gid, os.FileMode(hdr.Mode) & 0777, hdr.ModTime}
		discard, err := cache.prepare(&a, hdr, dirs)
		if err != nil {
			return err
		}
		prompt := config.TemporaryPrompt(name)
		if prompt && isDir {
			return errors.New("invalid temporary authorization entry")
		}
		if prompt || discard {
			// Consume the body through the same bounded, cancellable path even
			// when restoring an older authenticated archive.
			if _, err := io.CopyN(io.Discard, contextReader{ctx, tr}, hdr.Size); err != nil {
				return err
			}
			continue
		}
		if top == "private" || name == "mosquitto/passwords" {
			// A Windows source has ACLs instead of POSIX group/other permissions.
			// A portable restore must not broaden access to gateway credentials.
			if isDir {
				a.mode &= 0700
			} else {
				a.mode &= 0600
			}
		}
		if isDir {
			if err = root.Mkdir(name, 0700); err != nil {
				return err
			}
			dirs = append(dirs, a)
			continue
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.CopyN(f, contextReader{ctx, tr}, hdr.Size)
		err = errors.Join(err, f.Close())
		if err != nil {
			return err
		}
		if err = a.apply(root); err != nil {
			return err
		}
	}
	// tar stops before the gzip trailer. Reading it validates the gzip CRC.
	if n, err := io.Copy(io.Discard, io.LimitReader(gz, 1)); err != nil || n != 0 {
		return errors.New("invalid snapshot trailer")
	}
	if len(seen) == 0 {
		return errors.New("empty snapshot")
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := dirs[i].apply(root); err != nil {
			return err
		}
	}
	return nil
}
func (a fileAttrs) apply(root *os.Root) error {
	if runtime.GOOS != "windows" {
		// A non-root gateway and its engine/broker overlays run with this
		// host's identity. Source numeric IDs do not identify users here.
		// Root-run deployments preserve image-specific data ownership, while
		// the gateway's own credentials and settings belong to the daemon.
		top, _, _ := strings.Cut(a.name, "/")
		if os.Geteuid() != 0 || !slices.Contains([]string{"engine", "mosquitto", "zigbee2mqtt", "matter"}, top) {
			a.uid, a.gid = os.Geteuid(), os.Getegid()
		}
		st, err := root.Stat(a.name)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(st, "")
		if err != nil {
			return err
		}
		if hdr.Uid != a.uid || hdr.Gid != a.gid {
			if err := root.Chown(a.name, a.uid, a.gid); err != nil {
				return errors.New("cannot restore snapshot file ownership")
			}
		}
	}
	if err := root.Chmod(a.name, a.mode); err != nil {
		return err
	}
	return root.Chtimes(a.name, a.mtime, a.mtime)
}
