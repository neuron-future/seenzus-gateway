package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/control"
)

func TestParseAuthWait(t *testing.T) {
	v, err := parse([]string{"auth", "wait", "sess-1", "--timeout", "120", "--json"}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if v.cmd.Group != "auth" || v.cmd.Action != "wait" || v.args["session_id"] != "sess-1" || v.args["timeout"] != 120 {
		t.Fatalf("unexpected parse result: %#v", v)
	}
	for _, argv := range [][]string{
		{"auth", "wait", "sess-1", "--timeout", "0"},
		{"auth", "wait", "sess-1", "--timeout", "601"},
		{"auth", "status", "sess-1", "--timeout", "10"},
	} {
		if _, err := parse(argv, strings.NewReader("")); err == nil {
			t.Fatalf("expected parse rejection for %v", argv)
		}
	}
}

func TestPollAuthWaitTransitionsAndTimeout(t *testing.T) {
	calls := 0
	res, code := pollAuthWait(context.Background(), time.Second, 5*time.Millisecond, func(context.Context) (control.Envelope, int) {
		calls++
		if calls < 3 {
			return control.Envelope{OK: true, Data: map[string]any{"status": "action_required", "state": "waiting_user"}}, 0
		}
		return control.Envelope{OK: true, Data: map[string]any{"status": "input_required", "state": "waiting_user", "step_id": "homes_select"}}, 3
	})
	if calls != 3 || code != 3 || !res.OK {
		t.Fatalf("expected input_required after 3 polls, got calls=%d code=%d res=%#v", calls, code, res)
	}

	res, code = pollAuthWait(context.Background(), 25*time.Millisecond, 5*time.Millisecond, func(context.Context) (control.Envelope, int) {
		return control.Envelope{OK: true, Data: map[string]any{"status": "action_required", "state": "waiting_user"}}, 0
	})
	if code != 4 || res.OK || res.Error == nil || res.Error.Code != "auth_wait_timeout" {
		t.Fatalf("expected timeout exit 4, got code=%d res=%#v", code, res)
	}
}

func TestWaitUsesSegmentedDaemonRPC(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args map[string]any
		if r.URL.Path != "/v1/auth/wait" || json.NewDecoder(r.Body).Decode(&args) != nil || args["timeout_seconds"] != float64(45) || args["session_id"] != "owned" {
			t.Error("wrong wait RPC")
		}
		calls++
		data := map[string]any{"status": "input_required", "state": "waiting_user"}
		if calls == 1 {
			data["status"] = "action_required"
			data["timed_out"] = true
		}
		json.NewEncoder(w).Encode(control.Envelope{OK: true, Data: data})
	}))
	defer srv.Close()
	v, err := parse([]string{"auth", "wait", "owned", "--timeout", "120"}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	result, code := waitAuth(t.Context(), endpoint{url: srv.URL}, v)
	if !result.OK || code != 3 || calls != 2 {
		t.Fatal("wait failed")
	}
}
