package authsession

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Withheld domains must stop before any provider callback.
func TestWithheldDomains(t *testing.T) {
	root := t.TempDir()
	m := New(root, 0, func(context.Context, string, string, object) (any, error) {
		t.Fatal("provider called")
		return nil, nil
	})
	defer m.Close()
	closed := func(err error) {
		t.Helper()
		var f *config.Fault
		if !errors.As(err, &f) || f.Code != availability.Code {
			t.Fatal("missing release refusal", err)
		}
	}
	for _, domain := range []string{"xiaomi_home", "xiaomi_miio"} {
		if availability.Check(root, domain) == nil {
			continue
		}
		_, err := catalog.New(root).Do(t.Context(), "search", object{"query": domain})
		closed(err)
		for _, agent := range []bool{false, true} {
			_, err = m.Create(t.Context(), "owner", base, Request{Kind: "integration", Domain: domain, Agent: agent})
			closed(err)
		}
	}
}

// State-machine unit test only. The session is never registered, addressable
// by a browser or connected to a real catalog, OAuth endpoint or engine.
func TestHomeTrialOffline(t *testing.T) {
	const domain = "xiaomi_home"
	const terms = "Synthetic terms"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(terms)))
	commit, archive := strings.Repeat("a", 40), strings.Repeat("b", 64)
	root := t.TempDir()
	ctx := t.Context()
	searches, approvals, flows := 0, 0, 0
	loaded, discovered := false, false
	m := New(root, 0, func(_ context.Context, g, a string, args object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			if discovered && args["integration"] == "entry" {
				return []object{{"id": "lamp"}}, nil
			}
			return []object{}, nil
		case "integration/search":
			if args["query"] != domain || loaded {
				t.Fatal("outside clean fixture")
			}
			searches++
			return []object{{"domain": domain, "source": "community"}}, nil
		case "integration/install":
			if args["domain"] != domain {
				t.Fatal("unexpected domain")
			}
			if args["dry_run"] == true {
				return object{"commit": commit, "archive_sha256": archive, "license_url": "https://fixture.invalid/terms", "license_text": terms, "license_sha256": hash}, nil
			}
			if args["yes"] != true || args["approved_commit"] != commit || args["approved_license_sha256"] != hash || args["approved_archive_sha256"] != archive {
				t.Fatal("unbound approval")
			}
			approvals++
			return object{"installed": true}, nil
		case "integration/connect":
			if args["domain"] != domain || approvals == 0 {
				t.Fatal("unapproved connect")
			}
			flows++
			switch flows {
			case 1, 3:
				if err := config.WritePrivate(root, "flow-form-test.json", object{"fields": []object{{"name": "eula", "type": "boolean"}}}); err != nil {
					t.Fatal(err)
				}
				return object{"flow_id": "test", "type": "form", "step_id": "eula", "schema_file": "private"}, config.NewError(3, "flow_input_required", "fixture")
			case 2, 4:
				if mapAt(args["data"])["eula"] != true {
					t.Fatal("missing consent")
				}
				if err := config.WritePrivate(root, "flow-auth-test.json", object{"url": "https://fixture.invalid/consent"}); err != nil {
					t.Fatal(err)
				}
				return object{"flow_id": "test", "type": "external", "step_id": "oauth"}, config.NewError(3, "flow_input_required", "fixture")
			case 5:
				loaded = true
				return object{"state": "loaded", "entry_id": "entry"}, nil
			}
		}
		t.Fatal("unexpected call", g, a)
		return nil, nil
	})
	m.DefaultLanguage = "zh-Hans"
	defer m.Close()
	for i, stop := range []string{"preview", "oauth", "finish"} {
		life, cancel := context.WithCancel(ctx)
		defer cancel()
		s := &session{id: stop, ctx: life, cancel: cancel, req: Request{Kind: "integration", Domain: domain, Language: "zh-Hans"}, view: View{State: "pending", Stage: "start", Revision: 1}}
		step := func(action string, data object) View {
			t.Helper()
			s.mu.Lock()
			defer m.release(s)
			v, err := m.submitLocked(ctx, s, Input{Action: action, Data: data})
			if err != nil {
				t.Fatal(err)
			}
			// Inspect the real cleanup handoff before release clears it. This
			// manager has no engine; DELETE is covered separately by lifecycle_test.
			if action == "cancel" {
				target := s.pendingAbort
				if stop == "oauth" {
					if target == nil || target.Action != "connect" || target.RequestID != s.id || target.Domain != domain || target.FlowID != "test" {
						t.Fatal("missing owned abort target")
					}
				} else if target != nil {
					t.Fatal("abort before flow")
				}
				if s.startedFlow || s.flowID != "" || s.oauth {
					t.Fatal("active cancelled flow")
				}
			}
			return v
		}
		v := step("start", nil)
		if v.Stage != "xiaomi_login" || v.License == nil || v.License.SHA != hash || v.CloudServer != "cn" || searches != i+1 || approvals != max(0, i-1) {
			t.Fatal("preview", v.Stage, v.Reason)
		}
		if stop != "preview" {
			v = step("login", object{"cloud_server": "cn"})
			if v.Stage != "oauth" || approvals != i {
				t.Fatal("oauth", v.Stage, v.Reason)
			}
		}
		if stop != "finish" {
			before := flows
			if step("cancel", nil).Error != "cancelled" || step("refresh", nil).Error != "cancelled" || loaded || flows != before {
				t.Fatal("cancelled session advanced on refresh")
			}
			continue
		}
		v = step("refresh", nil)
		if !loaded || v.State != "completed" || v.Summary == nil || v.Summary.DeviceCount == nil || *v.Summary.DeviceCount != 0 {
			t.Fatal("expected loaded without discovery", v.State)
		}
		if s.id != "finish" || v.Summary.EntryID != "entry" {
			t.Fatal("unexpected discovery owner")
		}
		discovered = true
		v = m.currentView(ctx, s)
		if v.Summary.DeviceCount == nil || *v.Summary.DeviceCount != 1 || flows != 5 {
			t.Fatal("discovery")
		}
	}
	t.Log("synthetic search=3 approvals=2 preview cancel + OAuth cancel terminal; new session loaded, discovered 0 -> 1")
}
