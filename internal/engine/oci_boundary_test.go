package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestNativeHTTPHistory(t *testing.T) {
	proxies := make([]string, 300)
	for i := range proxies {
		proxies[i] = fmt.Sprintf(`"2001:db8:%x::/48"`, i)
	}
	long := strings.Replace(migratedHTTP, `"stable":{`, `"stable":{"trusted_proxies":[`+strings.Join(proxies, ",")+`],"use_x_forwarded_for":true,`, 1)
	history := func(code string) string {
		return strings.Replace(migratedHTTP, `"pending":null`, `"pending":{"server_port":8123,"error":`+code+`,`+oldHTTPFields+`}`, 1)
	}
	for _, tc := range []struct {
		name, record string
		allow        bool
	}{
		{"not promoted", history(`"not_promoted"`), true},
		{"error on stable", strings.Replace(migratedHTTP, `"error_message":null`, `"error_message":"failed"`, 1), false},
		{"apply failed", strings.Replace(history(`"apply_failed"`), `"error_message":null},"yaml_migration_done"`, `"error_message":"failed"},"yaml_migration_done"`, 1), true},
		{"failed history", history(`"apply_failed"`), true},
		{"active", history("null"), false},
		{"unknown", history(`"unknown"`), false},
		{"unloadable history", strings.Replace(history(`"apply_failed"`), `"apply_failed",`+oldHTTPFields, `"apply_failed","ssl_profile":"unknown"`, 1), false},
		{"long IPv6", long, true},
		{"oversized", migratedHTTP + strings.Repeat(" ", 256<<10), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path := legacyEngine(t, tc.record)
			for _, live := range []bool{false, true} {
				s.running = live
				err := s.Start(t.Context())
				if (err == nil) != tc.allow {
					t.Fatalf("live=%t allowed=%t err=%v", live, tc.allow, err)
				}
				if raw, e := os.ReadFile(path); e != nil || string(raw) != tc.record {
					t.Fatal("rewrote HTTP configuration", e)
				}
			}
		})
	}
}

func TestNativeHTTPOptions(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		allow        bool
	}{
		{"valid", `"trusted_proxies":["10.0.0.1","2001:db8::/32"],"use_x_forwarded_for":true,"ssl_certificate":"/config/server.pem","ssl_key":"/config/key.pem","ssl_peer_certificate":"/config/ca.pem"`, true},
		{"proxy type", `"trusted_proxies":42`, false},
		{"null", `"trusted_proxies":null`, false},
		{"non-string", `"trusted_proxies":[123]`, false},
		{"bad address", `"trusted_proxies":["invalid"]`, false},
		{"host bits", `"trusted_proxies":["192.0.2.1/24"]`, false},
		{"forward", `"use_x_forwarded_for":"false"`, false},
		{"cert", `"ssl_certificate":true`, false},
		{"key", `"ssl_key":"\u0000"`, false},
		{"peer", `"ssl_peer_certificate":null`, false},
		{"cors", `"cors_allowed_origins":[null]`, false},
		{"ban", `"ip_ban_enabled":1`, false},
		{"threshold", `"login_attempts_threshold":-2`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := migratedHTTP
			for _, field := range strings.Split(oldHTTPFields, ",") {
				name, _, _ := strings.Cut(field, ":")
				if strings.HasPrefix(tc.fields, name+":") {
					record = strings.Replace(record, field+",", "", 1)
				}
			}
			record = strings.Replace(record, `"stable":{`, `"stable":{`+tc.fields+",", 1)
			s, path := legacyEngine(t, record)
			err := s.Start(t.Context())
			if (err == nil) != tc.allow || s.running != tc.allow {
				t.Fatal("incorrect validation", err)
			}
			if raw, e := os.ReadFile(path); e != nil || string(raw) != record {
				t.Fatal("changed operator settings", e)
			}
		})
	}
}

func TestNativeHTTPListener(t *testing.T) {
	for _, mode := range []string{"occupied", "fallback", "live fallback", "restart fallback", "v6 fallback", "both", "wildcard", "unknown", "probe failed", "retried", "loopback"} {
		t.Run(mode, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			if mode == "live fallback" || mode == "restart fallback" {
				s, _ = legacyEngine(t, migratedHTTP)
				s.running = true
			}
			preflight, checked := false, false
			s.run = func(ctx context.Context, bin string, a ...string) (string, error) {
				if slices.Contains(a, "--entrypoint") && slices.Contains(a, "/opt/venv/bin/python") {
					preflight = true
					if s.running || !slices.Contains(a, "host") || !slices.Contains(a, s.id) || a[len(a)-1] != "18123" {
						t.Fatal("wrong bind probe")
					}
					if mode == "occupied" {
						return "occupied", nil
					}
					return "available", nil
				}
				if i := slices.Index(a, "exec"); i >= 0 {
					checked = true
					if !s.running || a[i+1] != s.cid || a[len(a)-1] != "18123" {
						t.Fatal("unowned listener probe")
					}
					switch mode {
					case "loopback", "retried":
						return "0100007F:46CB", nil
					case "both":
						return "0100007F:46CB 00000000:1FBB", nil
					case "v6 fallback":
						return "00000000000000000000000000000000:1FBB", nil
					case "wildcard":
						return "00000000:46CB", nil
					case "probe failed":
						return "", errors.New("probe failed")
					case "unknown":
						return "", nil
					}
					return "00000000:1FBB", nil
				}
				if mode == "retried" && checked && slices.Contains(a, "inspect") {
					body, err := s.command(ctx, bin, a...)
					return strings.Replace(body, `"State":{`, `"State":{"StartedAt":"2026-12-30T13:05:00Z",`, 1), err
				}
				return s.command(ctx, bin, a...)
			}
			start := s.Start
			if mode == "restart fallback" {
				start = s.Restart
			}
			err := start(t.Context())
			if mode == "loopback" {
				if err != nil || !s.running || !preflight || !checked {
					t.Fatal("missing listener verification", err)
				}
			} else if mode == "occupied" {
				if err == nil || !preflight || s.created {
					t.Fatal("started on occupied port", err)
				}
			} else if err == nil || !checked || s.running || !s.stoppedByUser {
				t.Fatal("accepted unverified HTTP listener or left retries enabled", err)
			}
		})
	}
}

func TestOCIStopRenamed(t *testing.T) {
	for _, mode := range []string{"running", "stopped", "removed", "inspect failure"} {
		t.Run(mode, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			s.running, s.created, s.retry = true, true, true
			renamed, checked := false, false
			s.run = func(ctx context.Context, bin string, a ...string) (string, error) {
				if slices.Contains(a, "stop") {
					renamed = true
					if a[len(a)-1] != s.cid {
						t.Fatal("wrong stop target")
					}
					if mode == "stopped" {
						s.running, s.stoppedByUser = false, true
					}
					return "", errors.New("stop receipt lost")
				}
				if renamed && slices.Contains(a, "ps") {
					if !slices.Contains(a, "id="+s.cid) || mode == "removed" {
						return "", nil
					}
				}
				if renamed && slices.Contains(a, "inspect") {
					if a[len(a)-1] != s.cid {
						t.Fatal("mutable inspect target")
					}
					checked = true
					if mode == "removed" || mode == "inspect failure" {
						return "", errors.New("inspect error")
					}
					body, err := s.command(ctx, bin, a...)
					return strings.Replace(body, `"Name":"`+s.client.Project()+`"`, `"Name":"renamed"`, 1), err
				}
				return s.command(ctx, bin, a...)
			}
			err := s.Stop(t.Context())
			if (err == nil) != (mode == "stopped" || mode == "removed") || (!checked && mode != "removed") {
				t.Fatal("incorrect stop result after rename", err)
			}
		})
	}
}
