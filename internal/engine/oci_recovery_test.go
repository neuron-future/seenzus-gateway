package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const oldHTTPFields = `"ssl_peer_certificate_remote":false,"cors_allowed_origins":["https://cast.home-assistant.io"],"login_attempts_threshold":-1,"ip_ban_enabled":true,"ssl_profile":"intermediate_v6","use_x_frame_options":true,"created_at":"2026-12-30T12:38:30.688817+00:00","error_message":null`
const oldHTTP = `{"version":3,"minor_version":2,"key":"http","data":{"yaml_migration_done":true,"stable":{"server_port":8123,"error":null,` + oldHTTPFields + `},"pending":{"server_host":["127.0.0.1"],"server_port":18123,"error":"not_promoted",` + oldHTTPFields + `}}}`
const migratedHTTP = `{"version":3,"minor_version":2,"key":"http","data":{"stable":{"server_host":["127.0.0.1"],"server_port":18123,"error":null,` + oldHTTPFields + `},"pending":null,"yaml_migration_done":true}}`

func legacyEngine(t *testing.T, record string) (*simulatedOCI, string) {
	t.Helper()
	s := simulateOCI(t, "windows")
	yaml := strings.Replace(strings.TrimSpace(s.template), "\nhttp:\n", "\nhttp:\n  server_host: 127.0.0.1\n  server_port: 18123\n", 1) + "\nhistory:\nseenzus_loader:\n"
	dir := s.Launch().EngineDir
	if err := os.WriteFile(filepath.Join(dir, "configuration.yaml"), []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".storage", "http")
	if record != "" {
		if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(record), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.created = true
	return s, path
}

func TestLegacyNativeHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, record string
		deny         bool
	}{
		{"rolled back", oldHTTP, false}, {"interrupted", "", false},
		{"wrong port", strings.Replace(oldHTTP, "18123", "18124", 1), true},
		{"custom", strings.Replace(oldHTTP, "8123,", "8124,", 1), true},
		{"failed bind", strings.Replace(oldHTTP, "not_promoted", "apply_failed", 1), true},
		{"corrupt", "{}", true},
		{"active pending", strings.Replace(oldHTTP, `"not_promoted"`, "null", 1), true},
		{"malformed stable", strings.Replace(migratedHTTP, `"ssl_profile":"intermediate_v6",`, "", 1), true},
		{"duplicate", strings.Replace(migratedHTTP, `"server_port":18123`, `"server_port":8123,"server_port":18123`, 1), true},
		{"wrong listener", strings.Replace(migratedHTTP, "127.0.0.1", "0.0.0.0", 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path := legacyEngine(t, tc.record)
			err := s.Start(t.Context())
			data, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			if tc.deny {
				if err == nil || s.running || string(data) != tc.record || !strings.Contains(err.Error(), ".storage/http") {
					t.Fatal("unsafe store not preserved and refused", err)
				}
				return
			}
			if err != nil || !s.running || !s.retry {
				t.Fatal("did not recover old container and policy", err)
			}
			if !strings.Contains(string(data), `"server_host":["127.0.0.1"]`) || !strings.Contains(string(data), `"server_port":18123`) || strings.Contains(string(data), "not_promoted") || strings.Contains(string(data), ":8123") {
				t.Fatal("not a stable loopback store")
			}
			if err = s.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err = s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(data) {
				t.Fatal("non-idempotent repair", err)
			}
		})
	}
	t.Run("update not applied", func(t *testing.T) {
		s, _ := legacyEngine(t, "")
		s.ignoreUpdate = true
		if s.Start(t.Context()) == nil || s.running {
			t.Fatal("accepted ineffective policy update")
		}
	})
	t.Run("running", func(t *testing.T) {
		s, path := legacyEngine(t, oldHTTP)
		s.running = true
		if s.Start(t.Context()) == nil || s.Restart(t.Context()) == nil {
			t.Fatal("accepted invalid live store")
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != oldHTTP {
			t.Fatal("modified live store")
		}
	})
	t.Run("running with custom settings", func(t *testing.T) {
		original := strings.Replace(migratedHTTP, "threshold\":-1", "threshold\":5", 1)
		s, path := legacyEngine(t, original)
		s.running = true
		if err := s.Start(t.Context()); err != nil || !s.retry {
			t.Fatal("could not update old live policy", err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != original {
			t.Fatal("modified custom settings", err)
		}
	})
	t.Run("custom YAML", func(t *testing.T) {
		s, path := legacyEngine(t, oldHTTP)
		yaml := filepath.Join(s.Launch().EngineDir, "configuration.yaml")
		if err := os.WriteFile(yaml, []byte("http:\n  server_port: 18123\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if s.Start(t.Context()) == nil || s.running {
			t.Fatal("repaired unrecognized YAML")
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != oldHTTP {
			t.Fatal("modified unrecognized store", err)
		}
	})
}

func TestWSLQueuedStop(t *testing.T) {
	t.Run("restart during stop", func(t *testing.T) {
		s := simulateOCI(t, "windows")
		s.created, s.retry = true, true
		stops := 0
		s.run = func(ctx context.Context, bin string, args ...string) (string, error) {
			if slices.Contains(args, "stop") {
				stops++
				if stops == 1 {
					s.running = true
					return "", errors.New("concurrent restart")
				}
			}
			return s.command(ctx, bin, args...)
		}
		if err := s.Stop(t.Context()); err != nil || stops != 2 || s.running || !s.stoppedByUser {
			t.Fatal("restart won race", err)
		}
	})
	for _, action := range []string{"stop", "rollback", "lost receipt", "ineffective"} {
		t.Run(action, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			s.created, s.retry = true, true
			ctx := t.Context()
			var err error
			switch action {
			case "rollback":
				err = (RuntimeState{}).RestoreRuntime(ctx, s)
			case "lost receipt":
				if s.confirmStart(ctx, "", s.id, errors.New("lost")) == nil {
					t.Fatal("accepted lost receipt")
				}
			case "ineffective":
				s.ignoreStop = true
				if s.Stop(ctx) == nil {
					t.Fatal("unconfirmed stop accepted")
				}
				return
			default:
				err = s.Stop(ctx)
			}
			if err != nil || !s.stoppedByUser || s.running {
				t.Fatal("pending restart not cancelled", err)
			}
		})
	}
}

func TestWSLMountDeadline(t *testing.T) {
	for _, tc := range []string{"bounded", "parent", "command", "policy", "cancelled"} {
		t.Run(tc, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			ctx := t.Context()
			if tc == "parent" {
				var end context.CancelFunc
				ctx, end = context.WithTimeout(ctx, 30*time.Millisecond)
				defer end()
			}
			fail := config.NewError(4, "runtime_command", "guest command failed")
			var deadline time.Time
			mounts := 0
			s.run = func(c context.Context, bin string, args ...string) (string, error) {
				if tc == "bounded" {
					d, ok := c.Deadline()
					if !ok || time.Until(d) > time.Minute || !deadline.IsZero() && !d.Equal(deadline) {
						t.Fatal("mount probes must share one deadline")
					}
					deadline = d
					switch {
					case slices.Contains(args, "/usr/bin/realpath"):
						return engineShare, nil
					case slices.Contains(args, "/usr/bin/mount"):
						mounts++
						if mounts == 1 {
							return "", fail
						}
						return "", nil
					case slices.Contains(args, "/proc/self/mountinfo") && mounts < 2:
						return "1 2 0:1 / / rw - ext4 /dev/sda rw", nil
					}
				}
				if slices.Contains(args, "/proc/self/mountinfo") {
					switch tc {
					case "parent":
						<-c.Done()
						return "", c.Err()
					case "command":
						return "", fail
					case "policy":
						return "invalid mount record", nil
					case "cancelled":
						return "", context.Canceled
					}
				}
				return s.command(c, bin, args...)
			}
			err := s.checkMount(ctx, true)
			want := map[string]error{"parent": context.DeadlineExceeded, "command": fail, "policy": errWSLPolicy, "cancelled": context.Canceled}[tc]
			if !errors.Is(err, want) || tc == "bounded" && mounts != 2 {
				t.Fatal("wrong mount diagnosis", err)
			}
			var fault *config.Fault
			code := map[string]string{"parent": "runtime_wsl_mount_timeout", "command": "runtime_command", "policy": "runtime_wsl_policy", "cancelled": "runtime_wsl_mount_cancelled"}[tc]
			if code != "" && (!errors.As(err, &fault) || fault.Code != code) {
				t.Fatalf("missing CLI diagnosis %s: %v", code, err)
			}
		})
	}
}
