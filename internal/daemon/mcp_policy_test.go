package daemon

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestMCPRemovalRequiresOptInByOperator(t *testing.T) {
	root := t.TempDir()
	const listen = "127.0.0.1:9792"
	if err := config.Init(root, config.Settings{Listen: listen, EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	s := &Server{root: root, listen: listen, agents: access.New(root)}
	var operator config.Auth
	if err := config.ReadPrivate(root, "daemon.json", &operator); err != nil {
		t.Fatal(err)
	}
	_, agent, err := s.agents.Issue("automation", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, bearer                           string
		header, daemonOptIn, readOnly, visible bool
	}{
		{"operator default", operator.Admin, false, false, false, false},
		{"operator stdio opt in", operator.Admin, true, false, false, true},
		{"operator daemon opt in", operator.Admin, false, true, false, true},
		{"read-only mode", operator.Admin, true, true, true, false},
		{"read credential", operator.Read, true, true, false, false},
		{"external admin request", agent, true, false, false, false},
		{"external admin opt-in daemon", agent, true, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.readOnly, s.allowDestructive = tc.readOnly, tc.daemonOptIn
			call := func(body string) string {
				r := httptest.NewRequest("POST", "http://"+listen+"/mcp", strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+tc.bearer)
				r.Header.Set("Content-Type", "application/json")
				if tc.header {
					r.Header.Set("X-seenzus-gateway-Allow-Destructive", "1")
				}
				w := httptest.NewRecorder()
				s.ServeHTTP(w, r)
				if w.Code != 200 {
					t.Fatal("unexpected HTTP status", w.Code)
				}
				return w.Body.String()
			}
			var list struct {
				Result struct{ Tools []struct{ Name string } }
			}
			if err := json.Unmarshal([]byte(call(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)), &list); err != nil {
				t.Fatal(err)
			}
			count := 9
			if tc.visible {
				count++
			}
			if len(list.Result.Tools) != count {
				t.Fatalf("got %d tools, want %d", len(list.Result.Tools), count)
			}
			// Missing confirmation prevents even an authorized request from executing.
			reply := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"seenzus_gateway_remove_integration","arguments":{"id":"fixture","confirm":false}}}`)
			code := "unknown_tool"
			if tc.visible {
				code = "confirmation_required"
			}
			if !strings.Contains(reply, `"code":"`+code+`"`) {
				t.Fatalf("expected %s", code)
			}
		})
	}
}
