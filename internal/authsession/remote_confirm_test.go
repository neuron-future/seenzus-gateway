package authsession

import (
	"maps"
	"reflect"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestRemoteReviewedConfirm(t *testing.T) {
	const domain = "midea_auto_cloud"
	phase := 0
	m := remoteFixtureForDomain(t, domain, func(a object) (any, error) {
		phase++
		switch phase {
		case 1:
			return object{"type": "form", "flow_id": "fixture", "step_id": "select_homes", "fields": []object{{"name": "homes", "type": "multi_select", "required": true, "options": []any{"fixture-home"}}}}, nil
		case 2:
			if a["step"] != "select_homes" {
				t.Error("wrong step")
			}
			return object{"type": "progress", "step_id": "download", "flow_id": "fixture"}, config.NewError(4, "flow_pending", "pending")
		case 3:
			if a["data"] != nil {
				t.Error("replayed selection")
			}
			return object{"type": "form", "step_id": "confirm", "flow_id": "fixture"}, config.NewError(3, "flow_input_required", "input required")
		case 4:
			if a["step"] != "confirm" || !reflect.DeepEqual(a["data"], object{}) {
				t.Error("expected empty object")
			}
			return object{"state": "loaded", "entry_id": "fixture"}, nil
		}
		t.Error("unexpected call")
		return nil, invalid()
	})
	installEnumFixture(t, m.root, "")
	if _, err := m.RemoteAuth(t.Context(), t.Context(), "start", "fixture", object{"owner": "fixture", "domain": domain, "language": "zh-Hans"}); err != nil {
		t.Fatal(err)
	}
	homes := awaitRemote(t, m, "form")
	name := stringAt(mapAt(homes["step"])["fields"].([]object)[0], "name")
	waiting := remoteCall(t, m, "submit", homes, object{"values": object{name: []any{"choice-0"}}}, true)
	if mapAt(waiting["step"])["kind"] != "waiting" {
		t.Fatal("missing wait")
	}
	v := awaitRemote(t, m, "form")
	want := []object{{"type": "checkbox", "name": "confirm", "label": "确认完成接入", "secret": false, "required": true}}
	if !reflect.DeepEqual(mapAt(v["step"])["fields"], want) {
		t.Fatal("wrong confirmation")
	}
	for _, bad := range []object{{}, {"confirm": false}, {"other": true}, {"confirm": "true"}, {"confirm": true, "extra": true}} {
		remoteCall(t, m, "submit", v, object{"values": bad}, false)
	}
	data := object{"values": object{"confirm": true}}
	remoteCall(t, m, "submit", v, object{"values": data["values"], "extra": true}, false)
	installEnumFixture(t, m.root, "archive")
	remoteCall(t, m, "submit", v, data, false)
	installEnumFixture(t, m.root, "")
	remoteCall(t, m, "submit", v, data, true)
	awaitRemote(t, m, "done")
}

func TestRemoteConfirmBoundaries(t *testing.T) {
	const domain = "midea_auto_cloud"
	for _, variant := range []string{"absent", "repository", "archive", "commit", "pending", "domain", "step", "errors", "malformed", "filtered"} {
		t.Run(variant, func(t *testing.T) {
			d := domain
			reply := object{"type": "form", "step_id": "confirm", "flow_id": "fixture", "fields": []object{}}
			switch variant {
			case "domain":
				d = "fixture"
			case "step":
				reply["step_id"] = "other"
			case "errors":
				reply["errors"] = object{"base": "invalid_input"}
			case "malformed":
				reply["fields"] = object{}
			case "filtered":
				reply["fields"] = []object{{"name": "unsupported", "type": "nested"}}
			}
			m := remoteFixtureForDomain(t, d, func(object) (any, error) { return reply, nil })
			if variant != "absent" {
				installEnumFixture(t, m.root, variant)
			}
			if _, err := m.RemoteAuth(t.Context(), t.Context(), "start", "fixture", object{"owner": "fixture", "domain": d}); err != nil {
				t.Fatal(err)
			}
			if mapAt(awaitRemote(t, m, "failed")["step"])["code"] != "unsupported_step" {
				t.Fatal("wrong failure")
			}
		})
	}
}

func TestRemoteConfirmSnapshot(t *testing.T) {
	root := t.TempDir()
	installEnumFixture(t, root, "")
	s := &session{remote: &remoteSession{emptyRoot: root}, req: Request{Domain: "midea_auto_cloud", Language: "en"}, step: "confirm", view: View{Stage: "form", State: "waiting_user", Description: "fixture-reflection"}}
	s.remote.rememberValues(map[string]struct{}{"fixture-reflection": {}})
	step := s.remoteStep()
	if step == nil || step["description"] != nil {
		t.Fatal("expected confirmation without echoed description")
	}
	field := step["fields"].([]object)[0]
	if field["label"] != "Confirm setup" {
		t.Fatal("missing fixed label")
	}
	data := object{"values": object{"confirm": true}}
	for k, v := range (object{"label": "changed", "secret": true, "required": false, "type": "text", "name": "other", "default": true}) {
		f := maps.Clone(field)
		f[k] = v
		if _, ok := s.remoteInput(object{"kind": "form", "fields": []object{f}}, data); ok {
			t.Errorf("accepted modified %s", k)
		}
	}
	for _, v := range []View{{Stage: "form", State: "failed"}, {Stage: "form", State: "pending", Error: "failed"}, {Stage: "menu", State: "pending"}, {Stage: "form", State: "pending", Fields: []Field{{Name: "other", Type: "text"}}}} {
		s.view = v
		if s.remoteConfirmation() != nil {
			t.Fatal("unexpected synthetic confirmation")
		}
	}
}
