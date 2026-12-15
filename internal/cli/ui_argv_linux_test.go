package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDesktopOpenerReceivesOnlyPrivatePath(t *testing.T) {
	home := t.TempDir()
	bin := t.TempDir()
	capture := filepath.Join(home, "opener-arguments")
	helper := "#!/bin/sh\nset -eu\n[ \"$#\" -eq 1 ]\ncase \"$1\" in *'#ticket='*) exit 2;; esac\nprintf '%s' \"$1\" > \"$SEENZUS_GATEWAY_UI_ARG_CAPTURE\"\n"
	if err := os.WriteFile(filepath.Join(bin, "xdg-open"), []byte(helper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SEENZUS_GATEWAY_UI_ARG_CAPTURE", capture)
	target := "https://gateway.example/#ticket=" + strings.Repeat("1", 64)
	if err := openHandoff(home, target, openResource, func(string, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(2 * time.Second)
	for time.Now().Before(end) {
		contents, e := os.ReadFile(capture)
		if e == nil && len(contents) > 0 {
			name := string(contents)
			if filepath.Dir(name) != filepath.Join(home, handoffDir) || !handoffName.MatchString(filepath.Base(name)) {
				t.Fatal("unsafe desktop argument")
			}
			body, e := os.ReadFile(name)
			if e != nil || !strings.Contains(string(body), target) {
				t.Fatal("handoff target missing")
			}
			return
		}
		time.Sleep(time.Millisecond * 10)
	}
	t.Fatal("desktop opener did not receive a safe resource")
}
