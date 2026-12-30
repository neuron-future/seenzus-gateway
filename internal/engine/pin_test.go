package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestMissingImageAdvice(t *testing.T) {
	m := &MissingImage{arch: "arm64", pin: config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)}
	msg := m.Suggestion()
	for _, want := range []string{"confirm", "may use", "credentials", "helper", "anonymous", "docker pull --platform linux/arm64 " + m.pin, "dry-run"} {
		if !strings.Contains(msg, want) || strings.Contains(msg, "confirm an anonymous pull") {
			t.Fatal(msg)
		}
	}
}

func TestSignedEngineSelection(t *testing.T) {
	pin := config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	other := config.EngineRepository + "@sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, selected, configured, local, arch string
		ok                                      bool
	}{
		{"missing", pin, "", "missing", "amd64", false},
		{"no-tag", pin, "", "", "amd64", true},
		{"same", pin, pin, pin, "amd64", true},
		{"different", pin, "", other, "amd64", false},
		{"override", pin, other, pin, "amd64", false},
		{"explicit", other, "", pin, "amd64", false},
		{"no-package", "", "", pin, "amd64", false},
		{"wrong-platform", pin, "", pin, "arm64", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(args ...string) (string, error) {
				if args[0] != "image" {
					t.Fatal(args)
				}
				if args[1] == "ls" {
					if tc.local == "" || tc.local == "missing" {
						return "", nil
					}
					return "id", nil
				}
				if args[1] != "inspect" {
					t.Fatal(args)
				}
				if tc.local == "missing" {
					return "", errors.New("missing")
				}
				ref := pin
				if args[len(args)-1] == config.BuiltinEngine {
					ref = tc.local
				}
				return fmt.Sprintf("{\"Id\":\"id\",\"Os\":\"linux\",\"Architecture\":\"%s\",\"RepoDigests\":[%q]}", tc.arch, ref), nil
			}
			err := verifyPinnedImage(run, pin, tc.selected, tc.configured, "amd64")
			if (err == nil) != tc.ok {
				t.Fatal(err)
			}
		})
	}
	for _, img := range []string{pin, other} {
		raw := []byte(fmt.Sprintf("{\"services\":{\"seenzus-gateway-engine\":{\"image\":%q,\"platform\":\"linux/amd64\",\"pull_policy\":\"never\"},\"seenzus-gateway-init\":{\"image\":%q,\"platform\":\"linux/amd64\",\"pull_policy\":\"never\"}}}", pin, img))
		if (checkResolution(raw, pin, "amd64", true) == nil) != (img == pin) {
			t.Fatal("wrong service init")
		}
		if checkResolution(raw, pin, "amd64", false) != nil {
			t.Fatal("wrong personal image")
		}
		if checkResolution(raw, pin, "arm64", false) == nil || checkResolution([]byte(strings.ReplaceAll(string(raw), "never", "always")), pin, "amd64", false) == nil {
			t.Fatal("Compose accepted a platform or pull override")
		}
	}
}

func TestOfflineMachineRelease(t *testing.T) {
	pin := ReleaseEngine
	if pin == "" {
		pin = config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	}
	id := strings.Split(pin, "@")[1]
	for _, fault := range []string{"none", "wrong-selection", "missing", "wrong-platform", "wrong-tag-id", "tag-only", "wrong-digest"} {
		t.Run(fault, func(t *testing.T) {
			selected := pin
			if fault == "wrong-selection" {
				selected = ""
			}
			probe := func(args ...string) (string, error) {
				if args[0] != "image" {
					t.Fatalf("unexpected Docker command %v", args)
				}
				if args[1] == "ls" {
					return id, nil
				}
				if args[1] != "inspect" {
					t.Fatal(args)
				}
				ref := args[len(args)-1]
				actual, arch, digest := id, "arm64", pin
				switch fault {
				case "missing":
					return "", errors.New("missing")
				case "wrong-platform":
					arch = "amd64"
				case "wrong-tag-id":
					if ref == config.BuiltinEngine {
						actual = "sha256:" + strings.Repeat("b", 64)
					}
				case "tag-only":
					if ref == pin {
						return "", errors.New("no digest reference")
					}
				case "wrong-digest":
					digest = config.EngineRepository + "@sha256:" + strings.Repeat("c", 64)
				}
				return fmt.Sprintf(`{"Id":%q,"Os":"linux","Architecture":%q,"RepoDigests":[%q]}`, actual, arch, digest), nil
			}
			err := verifyImages(probe, pin, selected, "", "arm64", "", config.BuiltinEngine)
			if (err == nil) != (fault == "none") {
				t.Fatalf("unexpected release decision: %v", err)
			}
		})
	}
}

func TestRetainedLocalImageIdentity(t *testing.T) {
	const tag = "seenzus-gateway-engine:2026.12.1"
	old := "sha256:" + strings.Repeat("1", 64)
	other := "sha256:" + strings.Repeat("2", 64)
	pin := config.EngineRepository + "@" + other
	local := "seenzus-gateway-engine@" + old
	for _, tc := range []struct {
		name, id, repoTag string
		digests           []string
		ok                bool
	}{
		{"classic", old, tag, nil, true},
		{"local self digest", old, tag, []string{local}, true},
		{"replaced image", other, tag, []string{local}, false},
		{"different digest", old, tag, []string{"seenzus-gateway-engine@" + other}, false},
		{"foreign repository", old, tag, []string{config.EngineRepository + "@" + old}, false},
		{"additional digest", old, tag, []string{local, pin}, false},
		{"different tag", old, "other:latest", []string{local}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(args ...string) (string, error) {
				if args[1] == "ls" {
					return old, nil
				}
				if args[len(args)-1] == pin {
					return fmt.Sprintf(`{"Id":%q,"Os":"linux","Architecture":"amd64","RepoDigests":[%q]}`, other, pin), nil
				}
				digests, err := json.Marshal(tc.digests)
				return fmt.Sprintf(`{"Id":%q,"Os":"linux","Architecture":"amd64","RepoTags":[%q],"RepoDigests":%s,
					"Config":{"Entrypoint":["/bin/sh","/usr/local/bin/seenzus-gateway-engine-entry"],
					"Labels":{"org.opencontainers.image.documentation":"https://github.com/neuron-future/seenzus-gateway-ota/releases"}}}`, tc.id, tc.repoTag, digests), err
			}
			if err := verifyImages(run, pin, pin, "", "amd64", old, tag); (err == nil) != tc.ok {
				t.Fatalf("want success=%v, got %v", tc.ok, err)
			}
		})
	}
}
