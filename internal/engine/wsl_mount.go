package engine

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const wslPolicy = "[automount]\nenabled=false\nmountFsTab=false\n[interop]\nenabled=false\nappendWindowsPath=false\n[gpu]\nenabled=false\n[boot]\nsystemd=true"
const engineShare = "/mnt/seenzus-engine"
const aggregateRoot = "/run/wsl/virtiofs-mounts/drvfs"
const wslMountTimeout = 45 * time.Second

var errWSLPolicy = config.NewError(4, "runtime_wsl_policy", "WSL guest must disable automatic drives, interop and GPU access and share only the engine directory")
var errWSLAggregate = config.NewError(4, "runtime_wsl_aggregate_unsupported", "WSL2 requires a single-directory DrvFS (9p) mount. Aggregate virtiofs with pre-exported fixed drives, other shares or unverifiable isolation is unsupported. Startup stopped to protect host data.")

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

// A virtiofs tag is an opaque GUID. WSL records its canonical Windows
// source in a symlink, not in the displayed filesystem options.
var shareID = regexp.MustCompile("(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$")

type sourceMapping func(string) (string, error)

func sameShare(actual, source string) bool {
	normalize := func(s string) string { return strings.ReplaceAll(s, "\\", "/") }
	return strings.EqualFold(normalize(actual), normalize(source))
}

func verifiedShare(fs, root, device, opts, source string, lookup sourceMapping) bool {
	if fs == "virtiofs" {
		// Aggregate shares use the GUID of the child directory. Never
		// follow an arbitrary path from mountinfo, or accept a subdirectory.
		tag := device
		if root != "/" {
			if device != "drvfs" {
				return false
			}
			tag = strings.TrimPrefix(root, "/")
		}
		id := tag
		if strings.HasPrefix(tag, "{") && strings.HasSuffix(tag, "}") {
			id = tag[1 : len(tag)-1]
		}
		if lookup == nil || !shareID.MatchString(id) {
			return false
		}
		mapped, e := lookup(tag)
		return e == nil && sameShare(mapped, source)
	}
	if root != "/" {
		return false
	}
	// WSL translates DrvFS metadata options into the 9p aname. A
	// fixed virtio device label is never evidence of a host path.
	var pathValue string
	hasPath, drvfs, metadata := false, false, false
	for opt := range strings.SplitSeq(opts, ",") {
		fields := strings.Split(opt, ";")
		if strings.HasPrefix(fields[0], "aname=") {
			if drvfs || fields[0] != "aname=drvfs" {
				return false
			}
			drvfs = true
		}
		for _, item := range fields {
			if item == "metadata" {
				metadata = true
			}
			if val, ok := strings.CutPrefix(item, "path="); ok {
				if hasPath || fs == "9p" && fields[0] != "aname=drvfs" {
					return false
				}
				hasPath, pathValue = true, unescapeMount(val)
			}
		}
	}
	if !metadata || hasPath && !sameShare(pathValue, source) {
		return false
	}
	if sameShare(device, source) {
		return true
	}
	if fs != "9p" || !hasPath || !drvfs {
		return false
	}
	return device == "drvfs" || device == "virtio-9p" || len(source) > 3 && source[1] == ':' && sameShare(device, source[:3])
}

// Some hosts retain the system GPU exports even with GPU access disabled.
// A path alone cannot identify a system export. Check both read-only flags
// and the share name, including older 9p records whose source is "none".
func systemGPUShare(target, device, flags, opts string) bool {
	if target != "/usr/lib/wsl/lib" && target != "/usr/lib/wsl/drivers" {
		return false
	}
	for _, options := range []string{flags, "," + opts + ","} {
		if !strings.Contains(options, ",ro,") || strings.Contains(options, ",rw,") {
			return false
		}
	}
	name := path.Base(target)
	named := false
	for _, field := range strings.FieldsFunc(opts, func(r rune) bool { return r == ',' || r == ';' }) {
		if strings.HasPrefix(field, "path=") {
			return false
		}
		if value, ok := strings.CutPrefix(field, "aname="); ok {
			if named || value != name {
				return false
			}
			named = true
		}
	}
	return device == name || device == "none" && named
}

func mountScope(raw, source string, lookup, list sourceMapping) (bool, error) {
	found := false
	var rootDev, childDev, child string
	for line := range strings.SplitSeq(raw, "\n") {
		fields, tail, ok := strings.Cut(line, " - ")
		a, b := strings.Fields(fields), strings.SplitN(tail, " ", 3)
		if !ok || len(a) < 6 || len(b) != 3 || b[0] == "" || b[1] == "" || b[2] == "" {
			return false, errWSLPolicy
		}
		target := unescapeMount(a[4])
		// WSL binds a GUID directory from a separate device root. Match
		// both records regardless of order, excluding any overmounts.
		if target == aggregateRoot {
			if rootDev != "" || a[3] != "/" || b[0] != "virtiofs" || b[1] != "drvfs" {
				return false, errWSLPolicy
			}
			rootDev = a[2]
			continue
		}
		if strings.HasPrefix(target, aggregateRoot+"/") {
			return false, errWSLAggregate
		}
		if b[0] != "drvfs" && b[0] != "9p" && b[0] != "virtiofs" {
			if target == engineShare || strings.HasPrefix(target, engineShare+"/") {
				return false, errWSLPolicy
			}
			continue
		}
		flags := "," + a[5] + ","
		if b[0] == "9p" && a[3] == "/" && systemGPUShare(target, b[1], flags, b[2]) {
			continue
		}
		if found || target != engineShare || !strings.Contains(flags, ",rw,") || !strings.Contains(flags, ",nosuid,") || !strings.Contains(flags, ",nodev,") || !verifiedShare(b[0], a[3], unescapeMount(b[1]), b[2], source, lookup) {
			return false, errWSLPolicy
		}
		if b[0] == "virtiofs" && a[3] != "/" {
			childDev, child = a[2], strings.TrimPrefix(a[3], "/")
		}
		found = true
	}
	if rootDev != childDev {
		return false, errWSLAggregate
	}
	if rootDev != "" {
		// Unbound exports are visible at the aggregate root too. Require
		// exactly one directory, including hidden entries, without globbing.
		if list == nil {
			return false, errWSLAggregate
		}
		entries, err := list(aggregateRoot)
		if err != nil || entries != "d:"+child+"\x00" {
			return false, errWSLAggregate
		}
	}
	return found, nil
}

func (r *ociRuntime) checkMount(ctx context.Context, create bool) error {
	ctx, cancel := context.WithTimeout(ctx, wslMountTimeout)
	defer cancel()
	err := r.checkMountAttempt(ctx, create, create)
	return wslMountResult(ctx, err)
}

// Preserve context identity for callers, and distinct fault codes for the
// CLI, whose generic fallback otherwise reports both conditions as timeout.
func wslMountResult(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	switch {
	case errors.Is(err, context.Canceled):
		return errors.Join(config.NewError(4, "runtime_wsl_mount_cancelled", "WSL mount verification was cancelled."), context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return errors.Join(config.NewError(4, "runtime_wsl_mount_timeout", "WSL mount verification exceeded its deadline."), context.DeadlineExceeded)
	}
	return err
}

// WSL2 registers binfmt handlers (including WSLInterop-late) VM-wide.
// A fresh --exec gets WSL_INTEROP and a relay socket when interop is
// enabled. Also check PID fallback paths in the same guest invocation.
// Never print environment values or follow links in the writable directory.
const wslInteropProbe = `if [ "${WSL_INTEROP+x}" = x ]; then echo exposed; exit 0; fi
exec /usr/bin/find /run -maxdepth 2 \
  \( -path /run -o -path /run/WSL \) -printf '%y:%U:%p\0' \
  -o -prune -path '/run/WSL/*_interop' -printf '%y:%U:%f:%l\0'`

var wslInitSocket = regexp.MustCompile("^s:0:([1-9][0-9]{0,9})_interop:$")

func (r *ociRuntime) checkWSLInterop(ctx context.Context) error {
	raw, err := r.guest(ctx, "/bin/sh", "-c", wslInteropProbe)
	if err != nil {
		return err
	}
	const run = "d:0:/run\x00"
	const dir = run + "d:0:/run/WSL\x00"
	if raw == run || raw == dir {
		return nil
	}
	// WSL 2.7.11 config.cpp creates the init control socket even when
	// interop is disabled (no Windows channel). With systemd, 1_interop
	// is an absolute alias. Allow only this exact root-owned pair.
	rest, ok := strings.CutPrefix(raw, dir)
	entries := strings.Split(rest, "\x00")
	if !ok || len(entries) != 3 || entries[2] != "" {
		return errWSLPolicy
	}
	socket, link := entries[0], entries[1]
	if strings.HasPrefix(link, "s:") {
		socket, link = link, socket
	}
	match := wslInitSocket.FindStringSubmatch(socket)
	if match == nil || link != "l:0:1_interop:/run/WSL/"+match[1]+"_interop" {
		return errWSLPolicy
	}
	status, err := r.guest(ctx, "/usr/bin/cat", "/proc/"+match[1]+"/status")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(status, "Name:\tinit-systemd(") || !strings.Contains(status, "\nPPid:\t1\n") ||
		!strings.Contains(status+"\n", "\nUid:\t0\t0\t0\t0\n") {
		return errWSLPolicy
	}
	return nil
}

func (r *ociRuntime) checkMountAttempt(ctx context.Context, create, retry bool) error {
	source := r.Launch().EngineDir
	if !safeRuntimePath(source, true) || strings.ContainsAny(source, ";\r\n,") {
		return errWSLPolicy
	}
	conf, e := r.guest(ctx, "/usr/bin/cat", "/etc/wsl.conf")
	if e != nil {
		return e
	}
	if conf != wslPolicy {
		return errWSLPolicy
	}
	if e = r.checkWSLInterop(ctx); e != nil {
		return e
	}
	inspect := func() (bool, error) {
		raw, err := r.guest(ctx, "/usr/bin/cat", "/proc/self/mountinfo")
		if err != nil {
			return false, err
		}
		var probeErr error
		probe := func(args ...string) (string, error) {
			var out string
			out, probeErr = r.guest(ctx, args...)
			return out, probeErr
		}
		ok, err := mountScope(raw, source, func(tag string) (string, error) {
			return probe("/usr/bin/readlink", "--", "/run/wsl/virtiofs/"+tag)
		}, func(dir string) (string, error) {
			return probe("/usr/bin/find", dir, "-mindepth", "1", "-maxdepth", "1", "-printf", "%y:%f\\0")
		})
		if probeErr != nil {
			return false, probeErr
		}
		return ok, err
	}
	ok, e := inspect()
	if e != nil || ok {
		return e
	}
	if !create {
		return errWSLPolicy
	}
	real, e := r.guest(ctx, "/usr/bin/realpath", "-e", engineShare)
	if e != nil {
		return e
	}
	if real != engineShare {
		return errWSLPolicy
	}
	bin, e := r.wsl()
	if e != nil {
		return e
	}
	_, mountErr := r.run(ctx, bin, "--distribution", r.guestName(), "--user", "root", "--cd", "/", "--exec", "/usr/bin/mount", "-t", "drvfs", source, engineShare, "-o", "metadata,uid=1000,gid=1000,umask=077,nosuid,nodev")
	if errors.Is(mountErr, context.Canceled) || errors.Is(mountErr, context.DeadlineExceeded) {
		return mountErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Even a failed command can leave a valid mount. Never retry over an
	// existing, unsafe or unverifiable share. On a cold guest allow one
	// more fully validated probe, remounting only if the command failed.
	if ok, e = inspect(); e != nil || ok {
		return e
	}
	if retry {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
			return r.checkMountAttempt(ctx, mountErr != nil, false)
		}
	}
	if mountErr != nil {
		return mountErr
	}
	return errWSLPolicy
}

func verifyRootFS(root string) error {
	f, e := os.Open(filepath.Join(root, "rootfs.tar"))
	if e != nil {
		return ErrRuntimeIntegrity
	}
	defer f.Close()
	return checkRootFS(f)
}
