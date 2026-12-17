package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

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
