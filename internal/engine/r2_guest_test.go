package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestR2WSLMountFormats(t *testing.T) {
	const source = "C:\\Users\\Test User\\engine"
	const escaped = "C:\\134Users\\134Test\\040User\\134engine"
	const guid = "f20f5b9d-a620-442d-8467-18262661a4ec"
	const prefix = "50 41 0:5 / /mnt/seenzus-engine rw,nosuid,nodev - "
	const opts = " rw,trans=virtio,aname=drvfs;path=" + escaped + ";metadata;uid=1000;gid=1000;umask=077"
	lookup := func(tag string) (string, error) {
		if tag != guid {
			t.Fatal("invalid lookup")
		}
		return source, nil
	}
	virt := prefix + "virtiofs " + guid + " rw"
	plan9 := prefix + "9p drvfs" + opts
	child := strings.Replace(prefix, " / ", " /"+guid+" ", 1) + "virtiofs drvfs rw"
	for _, line := range []string{plan9, prefix + "9p virtio-9p" + opts, prefix + "9p C:\\134" + opts, prefix + "9p " + escaped + opts, prefix + "drvfs " + escaped + " rw,metadata", virt, child} {
		if ok, e := mountScope(line, source, lookup); e != nil || !ok {
			t.Fatal("valid share refused", line, e)
		}
	}
	for _, bad := range []string{
		strings.Replace(plan9, escaped, "C:\\134", 1), strings.Replace(plan9, escaped, escaped+"2", 1),
		strings.Replace(plan9, "drvfs;path", "other;path", 1), plan9 + ";path=" + escaped,
		prefix + "9p drvfs rw,metadata", prefix + "9p D:\\134" + opts, prefix + "9p other" + opts,
		strings.Replace(virt, engineShare, "/mnt/d", 1), virt + "\n" + plan9, plan9 + "\n" + strings.Replace(virt, engineShare, "/home", 1),
		strings.Replace(virt, guid, "../other", 1), strings.Replace(child, guid, guid+"/sub", 1),
		strings.Replace(virt, ",nodev", "", 1), strings.Replace(plan9, ",nosuid", "", 1),
	} {
		if _, e := mountScope(bad, source, lookup); e == nil {
			t.Fatal("unexpected host share accepted", bad)
		}
	}
	for _, resolve := range []sourceMapping{nil, func(string) (string, error) { return "", os.ErrNotExist }, func(string) (string, error) { return "C:\\", nil }, func(string) (string, error) { return source + "\\other", nil }} {
		if _, e := mountScope(virt, source, resolve); e == nil {
			t.Fatal("unknown mapping accepted")
		}
	}
	s := simulateOCI(t, "windows")
	mapped := s.Launch().EngineDir
	s.run = func(ctx context.Context, bin string, a ...string) (string, error) {
		switch a[len(a)-1] {
		case "/proc/self/mountinfo":
			return virt, nil
		case "/run/wsl/virtiofs/" + guid:
			if a[len(a)-3] != "/usr/bin/readlink" || a[len(a)-2] != "--" {
				t.Fatal("unexpected resolver")
			}
			return mapped, nil
		}
		return s.command(ctx, bin, a...)
	}
	if e := s.Preflight(t.Context()); e != nil {
		t.Fatal(e)
	}
	mapped = "C:\\"
	if e := s.Preflight(t.Context()); e == nil {
		t.Fatal("stale mapping trusted")
	}
}

func TestR2LimaInterruptedHome(t *testing.T) {
	s := simulateOCI(t, "darwin")
	parent := t.TempDir()
	s.limaHome = filepath.Join(parent, "gateway")
	abandoned, e := os.MkdirTemp(parent, ".szgw-init-")
	if e != nil {
		t.Fatal(e)
	}
	if e = s.checkLimaHome(true); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Lstat(abandoned); e != nil {
		t.Fatal("claimed unmarked staging")
	}
	s.limaHome = filepath.Join(parent, "foreign")
	if os.Mkdir(s.limaHome, 0700) != nil || s.checkLimaHome(true) == nil {
		t.Fatal("claimed foreign empty home")
	}
}

func TestR2LimaInterruptedInstance(t *testing.T) {
	for _, mode := range []string{"retry", "foreign", "wrong-owner", "no-record"} {
		t.Run(mode, func(t *testing.T) {
			s := simulateOCI(t, "darwin")
			s.limaHome = filepath.Join(t.TempDir(), "dedicated")
			dir := filepath.Dir(s.limaPath())
			attempts := 0
			s.run = func(_ context.Context, bin string, a ...string) (string, error) {
				if bin != "/usr/bin/env" || a[0] != "LIMA_HOME="+s.limaHome {
					t.Fatal("unscoped")
				}
				switch a[2] {
				case "create":
					attempts++
					if e := os.Mkdir(dir, 0700); e != nil {
						t.Fatal(e)
					}
					if attempts == 1 {
						return "", context.Canceled
					}
					return "", nil
				case "list":
					return s.vm("Stopped"), nil
				}
				return "", errors.ErrUnsupported
			}
			if mode == "no-record" {
				if s.checkLimaHome(true) != nil || os.Mkdir(dir, 0700) != nil {
					t.Fatal("fixture")
				}
			} else if !errors.Is(s.installLima(t.Context()), context.Canceled) {
				t.Fatal("interruption not observed")
			}
			if mode == "foreign" && os.WriteFile(filepath.Join(dir, "other"), []byte("occupied"), 0600) != nil {
				t.Fatal("fixture")
			}
			record := filepath.Join(s.limaHome, ".install", "private", "creating.json")
			if mode == "wrong-owner" && os.WriteFile(record, []byte("{}"), 0600) != nil {
				t.Fatal("fixture")
			}
			err := s.installLima(t.Context())
			if mode == "retry" {
				if err != nil || attempts != 2 {
					t.Fatal("did not recover", err)
				}
				if _, e := os.Stat(record); !errors.Is(e, os.ErrNotExist) {
					t.Fatal("stale transaction")
				}
			} else if err == nil || attempts > 1 {
				t.Fatal("claimed foreign target")
			}
		})
	}
}
