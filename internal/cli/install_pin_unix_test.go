//go:build !windows

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestInstallMissingEngineAdvice(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "seenzus-gateway-m3-pin")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".seenzus-gateway-sandbox"), []byte("isolated-seenzus-gateway-install"), 0600); err != nil {
		t.Fatal(err)
	}
	// Never contact a real daemon. Only image, health and Compose configuration probes are valid.
	const docker = `#!/bin/sh
case "$1 $2" in
"compose --project-name")
    case "$*" in *" config --format json") ;; *) echo unexpected > "$BAD"; exit 9 ;; esac
    image=$SEENZUS_GATEWAY_MANAGED_ENGINE
    platform=$SEENZUS_GATEWAY_ENGINE_PLATFORM
    case "$FAIL" in
        compose-unavailable) exit 127 ;;
        compose-denied) echo 'permission denied PRIVATE' >&2; exit 1 ;;
        compose-malformed) echo PRIVATE; exit 0 ;;
        compose-pin) image=other ;;
        compose-arch) platform=linux/other ;;
    esac
    printf '{"services":{"seenzus-gateway-engine":{"image":"%s","platform":"%s","pull_policy":"never"}}}' "$image" "$platform"
    ;;
"info --format")
    [ "$FAIL" != offline ] || exit 1
    id=11111111-2222-3333-4444-555555555555
    if [ "$FAIL" = badinfo ]; then id=PRIVATE; fi
    if [ "$FAIL" = wrongarch ]; then ARCH=unknown; fi
    if [ "$FAIL" = changed ] && [ -f "$MARK" ]; then id=22222222-2222-3333-4444-555555555555; fi
    : > "$MARK"
    echo "$id linux/$ARCH"
    ;;
"image ls")
    if [ "$FAIL" = tag ]; then echo legacy; fi
    ;;
"image inspect")
    ref=$5
    case "$FAIL" in
        denied) echo 'permission denied PRIVATE' >&2 ;;
        unknown) echo 'unknown PRIVATE' >&2 ;;
        mismatch) echo '{"Id":"other","Os":"linux","Architecture":"'$ARCH'","RepoDigests":[]}' ; exit 0 ;;
        malformed) echo PRIVATE; exit 0 ;;
        other) echo "Error response from daemon: No such image: $ref-extra" >&2 ;;
        mixed) echo "Error response from daemon: No such image: $ref" >&2; echo PRIVATE >&2 ;;
        *) echo "Error response from daemon: No such image: $ref" >&2 ;;
    esac
    exit 1 ;;
*) echo unexpected > "$BAD"; exit 9 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("ARCH", runtime.GOARCH)
	t.Setenv("BAD", filepath.Join(dir, "unexpected"))
	t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", "")
	t.Setenv("SEENZUS_GATEWAY_CURRENT_PACKAGE", "")
	pin := config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	old := engine.ReleaseEngine
	engine.ReleaseEngine = pin
	defer func() { engine.ReleaseEngine = old }()
	for _, name := range []string{"missing", "compose-unavailable", "compose-denied", "compose-malformed", "compose-pin", "compose-arch",
		"denied", "offline", "changed", "badinfo", "wrongarch", "unknown", "mismatch", "malformed", "other", "mixed", "conflict", "tag", "invalid"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("FAIL", name)
			t.Setenv("MARK", filepath.Join(dir, "info-"+name))
			selected := pin
			if name == "conflict" {
				selected = pin[:len(pin)-1] + "b"
			} else if name == "invalid" {
				selected += "\nPRIVATE"
			}
			t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", selected)
			v, err := parse([]string{"install", "--sandbox", root, "--dry-run", "--json"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, exit := runLocal(context.Background(), v)
			if exit != 1 || res.OK || res.Error == nil || res.Error.Code != "operation_failed" || res.Data != nil {
				t.Fatal(res.Error, exit)
			}
			raw, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			var output map[string]json.RawMessage
			var problem map[string]string
			const exact = "The pinned engine image is missing from this Docker daemon."
			if json.Unmarshal(raw, &output) != nil || json.Unmarshal(output["error"], &problem) != nil ||
				(problem["message"] == exact) != (name == "missing") {
				t.Fatal(string(raw))
			}
			msg := res.Error.Message + " " + res.Error.Suggestion
			if strings.Contains(msg, "PRIVATE") || strings.Contains(msg, "docker pull") != (name == "missing") {
				t.Fatal(msg)
			}
			if name == "missing" {
				for _, want := range []string{"docker pull --platform linux/" + runtime.GOARCH + " " + pin, "confirm", "anonymous", "dry-run"} {
					if !strings.Contains(msg, want) {
						t.Fatal(msg)
					}
				}
			}
		})
	}
	for _, path := range []string{os.Getenv("BAD"), filepath.Join(root, "data"), filepath.Join(root, "bin")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("unexpected side effect", path)
		}
	}
}
