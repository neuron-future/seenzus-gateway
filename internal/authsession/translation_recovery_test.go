package authsession

import (
	"context"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestUnavailableTranslationsRetryWithoutSubmitting(t *testing.T) {
	for _, stage := range []string{"form", "menu"} {
		t.Run(stage, func(t *testing.T) {
			engineSteps := 0
			mode := "offline"
			m := New(t.TempDir(), 1234, func(ctx context.Context, g, a string, args object) (any, error) {
				if g == "device" || a == "search" {
					return []object{}, nil
				}
				engineSteps++
				return object{"type": stage, "flow_id": "fixture", "step_id": "user", "fields": []object{{"name": "host", "type": "string", "required": true}}, "menu_options": []string{"local"}}, nil
			})
			defer m.Close()
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				if mode == "offline" {
					return engine.ConfigText{}
				}
				alt := map[string]string{}
				if mode == "secret" {
					alt["component.demo.config.step.user.data.host"] = "密码"
					alt["component.demo.config.step.user.menu_options.local"] = "本地访问令牌"
				}
				return engine.ConfigText{Labels: map[string]string{}, Alternate: alt}
			}
			v, err := m.Create(t.Context(), "owner", base, Request{Kind: "integration", Domain: "demo", Agent: true, Language: "en"})
			if err != nil || v.Status != "action_required" || v.AuthURL == "" || v.Fields != nil || v.MenuOptions != nil {
				t.Fatal("offline translation policy", err)
			}
			s := m.sessions[v.SessionID]
			poll := func(want string) Public {
				s.mu.Lock()
				s.nextTextCheck = time.Time{}
				s.mu.Unlock()
				got, e := m.Poll(t.Context(), "owner", v.SessionID)
				if e != nil || got.Status != want {
					t.Fatal("retry", mode, stage, got.Status, e)
				}
				return got
			}
			mode = "secret"
			poll("action_required")
			// A verified sensitive step is never re-offered on an ordinary read.
			// Start a second session with a temporarily unavailable safe schema.
			mode = "offline"
			v, err = m.Create(t.Context(), "owner", base, Request{Kind: "integration", Domain: "demo", Agent: true, Language: "en"})
			if err != nil {
				t.Fatal(err)
			}
			s = m.sessions[v.SessionID]
			mode = "safe"
			v = poll("input_required")
			data := object{"host": "localhost"}
			if stage == "menu" {
				data = object{"next_step_id": "choice_1"}
			}
			input := AgentInput{v.SessionID, v.StepID, v.Revision, data}
			mode = "offline"
			v, err = m.SubmitAgent(t.Context(), "owner", input)
			if err != nil || v.Status != "action_required" || v.Fields != nil || v.MenuOptions != nil || engineSteps != 2 {
				t.Fatal("outage on submit advanced flow", err, engineSteps)
			}
			mode = "safe"
			v = poll("input_required")
			if v.Revision <= input.Revision {
				t.Fatal("revision not renewed")
			}
			if _, err = m.SubmitAgent(t.Context(), "owner", input); err == nil {
				t.Fatal("stale answer accepted")
			}
			input.Revision = v.Revision
			mode = "secret"
			v, err = m.SubmitAgent(t.Context(), "owner", input)
			if err != nil || v.Status != "action_required" || engineSteps != 2 {
				t.Fatal("alternate locale credential label bypassed", err)
			}
		})
	}
}
