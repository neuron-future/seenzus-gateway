package agentcfg

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRegistrationCrash(t *testing.T) {
	if n, err := strconv.Atoi(os.Getenv("SEENZUS_GATEWAY_TEST_CRASH_STEP")); err == nil {
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		_, err = run(t.Context(), Options{Sandbox: dir, Client: "all", ReadOnly: true, Uninstall: os.Getenv("SEENZUS_GATEWAY_TEST_CRASH_UNINSTALL") == "1", Yes: true}, func(root *os.Root, changes []change) error {
			if len(changes) != 7 || changes[0].path != receiptPath || changes[6].path != receiptPath {
				t.Fatal("no transaction receipt")
			}
			if err := commit(root, changes[:n]); err != nil {
				t.Fatal(err)
			}
			os.Exit(73) // abandon the lock and every deferred cleanup
			return nil
		})
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const original = "# unrelated setting\nmodel='keep-this-private'\n"
	for _, n := range []int{1, 2, 4, 6} {
		for _, action := range []string{"install", "uninstall", "conflict"} {
			t.Run(fmt.Sprintf("%d/%s", n, action), func(t *testing.T) {
				opts, home := sandbox(t)
				path := filepath.Join(home, clients["codex"])
				writeFile(t, path, original)
				cmd := exec.Command(exe, "-test.run=^TestRegistrationCrash$")
				cmd.Dir = opts.Sandbox
				cmd.Env = append(os.Environ(), fmt.Sprintf("SEENZUS_GATEWAY_TEST_CRASH_STEP=%d", n))
				output, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 73 {
					t.Fatalf("child %v %s", err, output)
				}
				receipt := filepath.Join(home, receiptPath)
				pending := fileText(t, receipt)
				if !strings.Contains(pending, "Pending") || strings.Contains(pending, "keep-this-private") {
					t.Fatal("unsafe receipt")
				}
				if action == "conflict" {
					const foreign = "# edited independently\n[mcp_servers.seenzus-gateway]\ncommand='foreign'\nargs=[]\n"
					writeFile(t, path, foreign)
					if _, err := Run(t.Context(), opts); err == nil || fileText(t, path) != foreign || fileText(t, receipt) != pending {
						t.Fatal("clobbered concurrent edit")
					}
					return
				}
				opts.Uninstall, opts.Yes = action == "uninstall", true
				opts.DryRun = true
				checkRun(t, opts, true)
				if fileText(t, receipt) != pending {
					t.Fatal("preview wrote receipt")
				}
				opts.DryRun = false
				checkRun(t, opts, true)
				checkRun(t, opts, false)
				if !opts.Uninstall {
					if strings.Contains(fileText(t, receipt), "Pending") || strings.Count(fileText(t, path), "[mcp_servers.seenzus-gateway]") != 1 {
						t.Fatal("not committed exactly once")
					}
					opts.Uninstall = true
					checkRun(t, opts, true)
				}
				if fileText(t, path) != original || exists(t, receipt) || exists(t, filepath.Join(home, skillPath)) {
					t.Fatal("not restored")
				}
				for _, key := range []string{"agy", "cursor", "claude"} {
					if exists(t, filepath.Join(home, clients[key])) {
						t.Fatal("unexpected remaining client")
					}
				}
			})
		}
	}
}

func TestRecoveryPreservesOtherSettings(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, remove := range []bool{false, true} {
		for _, n := range []int{1, 3, 6} {
			for _, action := range []string{"install", "uninstall", "tamper"} {
				t.Run(fmt.Sprintf("removing=%t/step=%d/%s", remove, n, action), func(t *testing.T) {
					opts, home := sandbox(t)
					for key, file := range clients {
						original := "{\"model\":\"old\"}"
						if key == "codex" {
							original = "model='old'\n"
						}
						writeFile(t, filepath.Join(home, file), original)
					}
					if remove {
						checkRun(t, opts, true)
					}
					cmd := exec.Command(exe, "-test.run=^TestRegistrationCrash$")
					cmd.Dir = opts.Sandbox
					flag := "0"
					if remove {
						flag = "1"
					}
					cmd.Env = append(os.Environ(), fmt.Sprintf("SEENZUS_GATEWAY_TEST_CRASH_STEP=%d", n), "SEENZUS_GATEWAY_TEST_CRASH_UNINSTALL="+flag)
					output, e := cmd.CombinedOutput()
					var exit *exec.ExitError
					if !errors.As(e, &exit) || exit.ExitCode() != 73 {
						t.Fatalf("child %v %s", e, output)
					}
					opts.Yes = true
					if action == "tamper" {
						for key, file := range clients {
							path := filepath.Join(home, file)
							before := fileText(t, path)
							for _, bad := range []string{"[", tampered(key)} {
								writeFile(t, path, bad)
								for _, opts.Uninstall = range []bool{false, true} {
									if _, e := Run(t.Context(), opts); e == nil || fileText(t, path) != bad {
										t.Fatal("accepted invalid or foreign entry", key)
									}
								}
							}
							writeFile(t, path, before)
						}
						return
					}
					for key, file := range clients {
						path := filepath.Join(home, file)
						b := fileText(t, path)
						if key == "codex" {
							b += "\n[other]\nkeep = 1\n"
						} else {
							b = strings.TrimSuffix(b, "}") + ",\"keep\":18446744073709551617}"
						}
						writeFile(t, path, b)
					}
					opts.Uninstall = action == "uninstall"
					checkRun(t, opts, true)
					checkRun(t, opts, false)
					if !opts.Uninstall {
						opts.Uninstall = true
						checkRun(t, opts, true)
					}
					for key, file := range clients {
						want := "{\"model\":\"old\",\"keep\":18446744073709551617}"
						if key == "codex" {
							want = "model='old'\n\n[other]\nkeep = 1\n"
						}
						if fileText(t, filepath.Join(home, file)) != want {
							t.Fatal("lost unrelated edits", key)
						}
					}
					if exists(t, filepath.Join(home, receiptPath)) || exists(t, filepath.Join(home, skillPath)) {
						t.Fatal("incomplete recovery")
					}
				})
			}
		}
	}
}

func tampered(key string) string {
	if key == "codex" {
		return "[mcp_servers.seenzus-gateway]\ncommand='foreign'\nargs=[]\n"
	}
	return "{\"mcpServers\":{\"seenzus-gateway\":{\"command\":\"foreign\",\"args\":[]}}}"
}

func TestRecoveryFormattedRegistration(t *testing.T) {
	reg := &registration{Entry: entry{Command: "seenzus-gateway", Args: []string{"mcp", "serve"}}}
	for _, tc := range []struct{ client, b, want string }{
		{"codex", "old=1\r\n\r\n# seenzus-gateway managed registration\r\n[mcp_servers.seenzus-gateway]\r\nargs=['mcp', 'serve']\r\ncommand='seenzus-gateway'\r\n# End seenzus-gateway registration\r\n[other]\r\nkeep=2\r\n", "old=1\r\n[other]\r\nkeep=2\r\n"},
		{"claude", "{\"mcpServers\":{\"seenzus-gateway\":{\"args\":[\"mcp\",\"serve\"],\"command\":\"seenzus-gateway\"}},\"keep\":1}", "{\"mcpServers\":{},\"keep\":1}"},
	} {
		matches, err := registrationMatcher(tc.client, []byte(tc.b))
		if err != nil || !matches(reg) || matches(nil) {
			t.Fatal(tc.client, err)
		}
		edit := editJSON
		if tc.client == "codex" {
			edit = codex
		}
		result, err := edit([]byte(tc.b), reg, nil)
		if err != nil || string(result) != tc.want {
			t.Fatal(tc.client, err, string(result))
		}
	}
}
