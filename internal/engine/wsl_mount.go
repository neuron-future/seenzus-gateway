package engine

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const wslPolicy = "[automount]\nenabled=false\nmountFsTab=false\n[interop]\nenabled=false\nappendWindowsPath=false\n[boot]\nsystemd=true"
const engineShare = "/mnt/seenzus-engine"

var errWSLPolicy = errors.New("WSL guest must disable automatic drives and interop and share only the engine directory")

// Check the imported rootfs before the first boot, when WSL applies wsl.conf.
func checkRootFS(src io.Reader) error {
	tr := tar.NewReader(src)
	found := false
	for {
		h, e := tr.Next()
		if e == io.EOF && found {
			return nil
		}
		if e != nil {
			return errWSLPolicy
		}
		name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
		if strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || name != "" && path.Clean(name) != name || strings.HasPrefix(name, "../") {
			return errWSLPolicy
		}
		switch name {
		case "etc":
			if h.Typeflag != tar.TypeDir {
				return errWSLPolicy
			}
		case "etc/wsl.conf":
			if found || h.Typeflag != tar.TypeReg || h.Size > 1024 || h.Uid != 0 || h.Mode&0022 != 0 {
				return errWSLPolicy
			}
			data, e := io.ReadAll(tr)
			if e != nil || strings.TrimSpace(string(data)) != wslPolicy {
				return errWSLPolicy
			}
			found = true
		}
	}
}

func unescapeMount(p string) string {
	return strings.NewReplacer("\\040", " ", "\\134", "\\", "\\011", "\t", "\\012", "\n").Replace(p)
}

// 9p is also used by WSL for internal mounts. Only accept a single host
// filesystem, rooted at the exact approved directory, never a drive or bind.
func mountScope(raw, source string) (bool, error) {
	found := false
	if raw == "" {
		return false, errWSLPolicy
	}
	for line := range strings.SplitSeq(raw, "\n") {
		fields, tail, ok := strings.Cut(line, " - ")
		a, b := strings.Fields(fields), strings.Fields(tail)
		if !ok || len(a) < 6 || len(b) < 3 {
			return false, errWSLPolicy
		}
		target := unescapeMount(a[4])
		if b[0] != "drvfs" && b[0] != "9p" {
			if target == engineShare || strings.HasPrefix(target, engineShare+"/") {
				return false, errWSLPolicy
			}
			continue
		}
		normalize := func(p string) string { return strings.ReplaceAll(p, "\\", "/") }
		opts := "," + strings.ReplaceAll(b[2], ";", ",") + ","
		if found || a[3] != "/" || target != engineShare || !strings.EqualFold(normalize(unescapeMount(b[1])), normalize(source)) || !strings.Contains(","+a[5]+",", ",rw,") || !strings.Contains(opts, ",metadata,") {
			return false, errWSLPolicy
		}
		for opt := range strings.SplitSeq(opts, ",") {
			if val, ok := strings.CutPrefix(opt, "path="); ok && !strings.EqualFold(normalize(unescapeMount(val)), normalize(source)) {
				return false, errWSLPolicy
			}
		}
		found = true
	}
	return found, nil
}

func (r *ociRuntime) checkMount(ctx context.Context, create bool) error {
	source := r.Launch().EngineDir
	if !safeRuntimePath(source, true) || strings.ContainsAny(source, ";\r\n,") {
		return errWSLPolicy
	}
	conf, e := r.guest(ctx, "/usr/bin/cat", "/etc/wsl.conf")
	if e != nil || conf != wslPolicy {
		return errWSLPolicy
	}
	if _, e = r.guest(ctx, "/usr/bin/test", "!", "-e", "/proc/sys/fs/binfmt_misc/WSLInterop"); e != nil {
		return errWSLPolicy
	}
	inspect := func() (bool, error) {
		raw, err := r.guest(ctx, "/usr/bin/cat", "/proc/self/mountinfo")
		if err != nil {
			return false, errWSLPolicy
		}
		return mountScope(raw, source)
	}
	ok, e := inspect()
	if e != nil || ok {
		return e
	}
	if !create {
		return errWSLPolicy
	}
	real, e := r.guest(ctx, "/usr/bin/realpath", "-e", engineShare)
	if e != nil || real != engineShare {
		return errWSLPolicy
	}
	bin, e := r.wsl()
	if e != nil {
		return e
	}
	_, e = r.run(ctx, bin, "--distribution", r.guestName(), "--user", "root", "--cd", "/", "--exec", "/usr/bin/mount", "-t", "drvfs", source, engineShare, "-o", "metadata,uid=1000,gid=1000,umask=077,nosuid,nodev")
	if e != nil {
		return e
	}
	if ok, e = inspect(); e != nil || !ok {
		return errWSLPolicy
	}
	return nil
}

func verifyRootFS(root string) error {
	f, e := os.Open(filepath.Join(root, "rootfs.tar"))
	if e != nil {
		return ErrRuntimeIntegrity
	}
	defer f.Close()
	return checkRootFS(f)
}
