package engine

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func DataOwner() string {
	if os.Geteuid() == 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid())
}

// An older rootful deployment may have left a 0600 broker database or
// registry owned by a container account. Migrate only the two managed bind
// mounts. The helper never follows symlinks or modifies hard-linked inodes.
func (c *Client) EnsureReadableData(ctx context.Context) error {
	if DataOwner() == "" {
		return nil
	}
	for _, name := range []string{"engine", "mosquitto"} {
		dir := filepath.Join(c.Root, name)
		top, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !top.IsDir() {
			return errors.New("managed data mount must be a local directory")
		}
		wrongOwner := errors.New("foreign file ownership")
		err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			info, e := d.Info()
			if e != nil {
				return e
			}
			if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Geteuid() {
				return wrongOwner
			}
			return nil
		})
		if err == nil {
			continue
		}
		if !errors.Is(err, wrongOwner) && !errors.Is(err, os.ErrPermission) {
			return err
		}
		tool, e := DockerPath()
		if e != nil {
			return e
		}
		var mountCSV strings.Builder
		writer := csv.NewWriter(&mountCSV)
		if e = writer.Write([]string{"type=bind", "src=" + dir, "dst=/data", "bind-recursive=disabled"}); e != nil {
			return e
		}
		writer.Flush()
		if e = writer.Error(); e != nil {
			return e
		}
		mount := strings.TrimSuffix(mountCSV.String(), "\n")
		cmd := exec.CommandContext(ctx, tool, "run", "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--security-opt", "no-new-privileges", "--mount", mount, "--entrypoint", "python", "seenzus-gateway-engine:2026.12.1", "-c", migrateOwner, fmt.Sprint(os.Geteuid()), fmt.Sprint(os.Getegid()))
		if e = cmd.Run(); e != nil {
			return config.NewError(4, "data_owner", "Cannot adopt the managed data files; verify the bind directory ownership and hard links")
		}
	}
	return nil
}

const migrateOwner = `import os, stat, sys
uid, gid = map(int, sys.argv[1:])
base="/data"
device=os.stat(base).st_dev
for root, dirs, files, parent in os.fwalk(base, topdown=True, follow_symlinks=False):
    names = dirs + files
    for name in names:
        fd=os.open(name,os.O_PATH|os.O_NOFOLLOW,dir_fd=parent)
        try:
            st=os.fstat(fd)
            if stat.S_ISLNK(st.st_mode):
                if name in dirs: dirs.remove(name)
                continue
            if st.st_dev != device:
                raise SystemExit(1)
            if st.st_uid == uid: continue
            if not stat.S_ISDIR(st.st_mode) and (not stat.S_ISREG(st.st_mode) or st.st_nlink != 1):
                raise SystemExit(1)
            os.chown(f"/proc/self/fd/{fd}",uid,gid)
        finally:
            os.close(fd)
os.chown(base,uid,gid,follow_symlinks=False)`
