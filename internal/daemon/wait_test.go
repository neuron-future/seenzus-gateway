package daemon

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestMCPWaitConcurrentBrowserAndRevocation(t *testing.T) {
	const listen = "127.0.0.1:9792"
	const origin = "http://" + listen
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: listen, EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	s := &Server{root: root, listen: listen}
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	agent, token, err := s.agents.Issue("waiter", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := s.agents.Issue("other", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	create := func() string {
		p, e := s.sessions.Create(t.Context(), "agent/"+agent.ID, origin, authsession.Request{Kind: "connector"})
		if e != nil {
			t.Fatal(e)
		}
		return p.SessionID
	}
	wait := func(secret, id string) string {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": map[string]any{"name": "seenzus_gateway_connect_integration", "arguments": map[string]any{"operation": "wait", "session_id": id, "timeout_seconds": 1}}})
		r := httptest.NewRequest("POST", origin+"/mcp", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+secret)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Body.String()
	}
	id := create()
	if out := wait(other, id); strings.Contains(out, id) || !strings.Contains(out, "session_unavailable") {
		t.Fatal("foreign owner got session or wrong error")
	}
	then := time.Now()
	if out := wait(token, id); time.Since(then) < 900*time.Millisecond || !strings.Contains(out, `"timed_out":true`) || !strings.Contains(out, `"next"`) {
		t.Fatalf("missing timeout %s", out)
	}
	for _, revoke := range []bool{false, true} {
		id := create()
		result := make(chan string, 1)
		go func() { result <- wait(token, id) }()
		time.Sleep(80 * time.Millisecond)
		if !s.gate.TryLock() {
			t.Fatal("wait monopolized browser gate")
		}
		if revoke {
			if e := s.agents.Revoke(agent.ID); e != nil {
				s.gate.Unlock()
				t.Fatal(e)
			}
		}
		_, e := s.sessions.Submit(t.Context(), "browser", id, authsession.Input{Action: "cancel", Revision: 1})
		s.gate.Unlock()
		if e != nil {
			t.Fatal(e)
		}
		select {
		case out := <-result:
			if revoke {
				if strings.Contains(out, id) || strings.Contains(out, "oauth_aborted") {
					t.Fatal("revoked waiter got result")
				}
			} else if !strings.Contains(out, "oauth_aborted") {
				t.Fatal("missing failed payload")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("MCP waiter was not notified")
		}
	}
}
