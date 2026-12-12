package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/auth"
	"github.com/austinkregel/compute-agent-server/internal/state"
	"github.com/austinkregel/compute-agent-server/internal/ws"
	"github.com/austinkregel/compute-agent/pkg/cmdsig"
)

// connectAgent connects a machine, and returns what reads the commands sent to it.
func connectAgent(t *testing.T, store *state.Store, clientID string, login *state.CapabilityInfo) func() (string, map[string]any) {
	t.Helper()
	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conns <- conn
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	agent, _, err := websocket.Dial(context.Background(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { agent.CloseNow() })
	store.AddClient(clientID, <-conns)
	entry := store.GetClient(clientID)
	entry.Mu.Lock()
	entry.Signer = cmdsig.NewSigner(cmdsig.DeriveSessionKey("token", "nonce"))
	if login != nil {
		entry.Capabilities = map[string]state.CapabilityInfo{"login": *login}
	}
	entry.Mu.Unlock()

	return func() (string, map[string]any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, raw, err := agent.Read(ctx)
		if err != nil {
			return "", nil
		}
		var msg struct {
			Event string
			Data  json.RawMessage
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		event := msg.Event
		// A signed command carries its event and payload in an envelope.
		var envelope struct {
			Event   string          `json:"event"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(msg.Data, &envelope) == nil && envelope.Event != "" {
			event, msg.Data = envelope.Event, envelope.Payload
		}
		if err := json.Unmarshal(msg.Data, &payload); err != nil {
			t.Fatal(err)
		}
		return event, payload
	}
}

var loginEnabled = &state.CapabilityInfo{State: "enabled"}

func person(sub, connID string) *ws.DashboardConn {
	return &ws.DashboardConn{ID: connID, User: &auth.SessionUser{Sub: sub}, IsAdmin: true}
}

func openTerminal(t *testing.T, r *Relay, md *mockDash, dc *ws.DashboardConn) string {
	t.Helper()
	r.HandleDashboardEvent(dc, makeMsg("shell_start", map[string]any{"clientId": "node-1", "user": "ada"}))
	started := md.findSent(dc.ID, "shell_started")
	if started == nil || started.Data["user"] != "ada" {
		t.Fatalf("started = %+v, error = %+v", started, md.findSent(dc.ID, "shell_error"))
	}
	return started.Data["session"].(string)
}

func TestTerminal_NamesTheAccountAndThePerson(t *testing.T) {
	r, md, store := testRelay(t)
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	al, err := audit.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer al.Close()
	r.SetAudit(al)
	next := connectAgent(t, store, "node-1", loginEnabled)
	session := openTerminal(t, r, md, person("ada-sub", "dash-1"))

	event, data := next()
	if event != "shell_start" || data["user"] != "ada" || data["_actor"] != "ada-sub" || data["session"] != session {
		t.Errorf("the agent got %s %v", event, data)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"user":"ada"`) {
		t.Errorf("the audit trail does not say which account: %s", raw)
	}

	// The plain shell of the web dashboard stays what it was.
	r.HandleDashboardEvent(person("ada-sub", "dash-1"), makeMsg("shell_start", map[string]any{"clientId": "node-1"}))
	if event, data := next(); event != "shell_start" || len(data) != 2 {
		t.Errorf("the agent got %s %v, want only a session and an actor", event, data)
	}
}

// Asked for an account, an agent that doesn't know of those would open its own shell.
func TestTerminal_IsRefusedWithoutLogin(t *testing.T) {
	for name, tt := range map[string]struct {
		login *state.CapabilityInfo
		user  any
		want  string
	}{
		"old agent":    {nil, "ada", "may need an update"},
		"can't":        {&state.CapabilityInfo{State: "unavailable", Detail: "needs root"}, "ada", "needs root"},
		"empty name":   {loginEnabled, "", "name of an account"},
		"not a string": {loginEnabled, 7, "name of an account"},
		"null":         {loginEnabled, nil, "name of an account"},
	} {
		t.Run(name, func(t *testing.T) {
			r, md, store := testRelay(t)
			next := connectAgent(t, store, "node-1", tt.login)
			r.HandleDashboardEvent(newMockDC("dash-1"), makeMsg("shell_start", map[string]any{"clientId": "node-1", "user": tt.user}))
			refused := md.findSent("dash-1", "shell_error")
			if refused == nil || !strings.Contains(refused.Data["message"].(string), tt.want) {
				t.Errorf("refused = %+v, want %q", refused, tt.want)
			}
			if event, _ := next(); event != "" {
				t.Errorf("the agent was sent %s", event)
			}
		})
	}
}

// Whichever side is lost, the terminal is let go of and not closed.
func TestTerminal_IsDetachedWhenAConnectionIsLost(t *testing.T) {
	t.Run("the dashboard's", func(t *testing.T) {
		r, md, store := testRelay(t)
		next := connectAgent(t, store, "node-1", loginEnabled)
		dc := person("ada-sub", "dash-1")
		session := openTerminal(t, r, md, dc)
		next()
		r.CleanupDashboard(dc)
		if event, data := next(); event != "shell_detach" || data["session"] != session {
			t.Errorf("the agent got %s %v", event, data)
		}
	})
	t.Run("the agent's", func(t *testing.T) {
		r, md, store := testRelay(t)
		connectAgent(t, store, "node-1", loginEnabled)
		session := openTerminal(t, r, md, person("ada-sub", "dash-1"))
		r.HandleDashboardEvent(person("ada-sub", "dash-1"), makeMsg("shell_start", map[string]any{"clientId": "node-1"}))
		r.DetachTerminals("node-2")
		if md.findSent("dash-1", "shell_detached") != nil {
			t.Fatal("another machine's connection detached it")
		}
		r.DetachTerminals("node-1")
		if got := md.findSent("dash-1", "shell_detached"); got == nil || got.Data["session"] != session {
			t.Errorf("detached = %+v", got)
		}
		if len(r.shellSessions) != 1 {
			t.Errorf("%d sessions, want the plain shell only", len(r.shellSessions))
		}
	})
}

func TestTerminal_Attach(t *testing.T) {
	attach := func(session string) *ws.Message {
		return makeMsg("shell_attach", map[string]any{"clientId": "node-1", "session": session, "offset": 70000000000})
	}
	t.Run("after this server was restarted", func(t *testing.T) {
		r, md, store := testRelay(t)
		next := connectAgent(t, store, "node-1", nil) // nothing reported yet
		r.HandleDashboardEvent(person("ada-sub", "dash-9"), attach("s1"))
		event, data := next()
		if event != "shell_attach" || data["session"] != "s1" || data["offset"] != 7e10 || data["_actor"] != "ada-sub" {
			t.Fatalf("the agent got %s %v", event, data)
		}
		r.HandleAgentEvent("node-1", makeMsg("shell_attached", map[string]any{"session": "s1", "user": "ada", "offset": 5, "end": 6}))
		r.HandleAgentEvent("node-1", makeMsg("shell_output", map[string]any{"session": "s1", "data": "hi", "offset": 7}))
		if got := md.findSent("dash-9", "shell_attached"); got == nil || got.Data["user"] != "ada" || got.Data["offset"] != 5.0 || got.Data["end"] != 6.0 {
			t.Errorf("attached = %+v", got)
		}
		if got := md.findSent("dash-9", "shell_output"); got == nil || got.Data["data"] != "hi" || got.Data["offset"] != 7.0 {
			t.Errorf("output = %+v", got)
		}
	})
	t.Run("elsewhere, by the same person", func(t *testing.T) {
		r, md, store := testRelay(t)
		connectAgent(t, store, "node-1", loginEnabled)
		session := openTerminal(t, r, md, person("ada-sub", "dash-1"))
		r.HandleDashboardEvent(person("ada-sub", "dash-2"), attach(session))
		if got := md.findSent("dash-1", "shell_detached"); got == nil || got.Data["reason"] != "opened elsewhere" {
			t.Errorf("the first was told %+v", got)
		}
		r.HandleAgentEvent("node-1", makeMsg("shell_output", map[string]any{"session": session, "data": "hi"}))
		if md.findSent("dash-2", "shell_output") == nil || md.findSent("dash-1", "shell_output") != nil {
			t.Error("the output went to the wrong one")
		}
	})
	t.Run("by another admin", func(t *testing.T) {
		r, md, store := testRelay(t)
		connectAgent(t, store, "node-1", loginEnabled)
		session := openTerminal(t, r, md, person("ada-sub", "dash-1"))
		r.HandleDashboardEvent(person("grace-sub", "dash-2"), attach(session))
		if md.findSent("dash-2", "shell_error") == nil {
			t.Error("it was not refused")
		}
		r.HandleAgentEvent("node-1", makeMsg("shell_output", map[string]any{"session": session, "data": "hi"}))
		if md.findSent("dash-1", "shell_output") == nil || md.findSent("dash-2", "shell_output") != nil {
			t.Error("the output went to the wrong one")
		}
	})
	t.Run("from another machine", func(t *testing.T) {
		r, md, store := testRelay(t)
		connectAgent(t, store, "node-1", loginEnabled)
		session := openTerminal(t, r, md, person("ada-sub", "dash-1"))
		r.HandleAgentEvent("node-2", makeMsg("shell_attached", map[string]any{"session": session}))
		if md.findSent("dash-1", "shell_attached") != nil {
			t.Error("a machine spoke for another")
		}
	})
}

func TestTerminal_List(t *testing.T) {
	r, md, store := testRelay(t)
	next := connectAgent(t, store, "node-1", loginEnabled)
	r.HandleDashboardEvent(person("ada-sub", "dash-1"), makeMsg("shell_list", map[string]any{"clientId": "node-1", "requestId": "mine"}))
	event, data := next()
	if event != "shell_list" || data["_actor"] != "ada-sub" || data["requestId"] == "mine" {
		t.Fatalf("the agent got %s %v", event, data)
	}
	answer := makeMsg("shell_list_result", map[string]any{"requestId": data["requestId"], "terminals": []any{map[string]any{"session": "s1"}}})
	r.HandleAgentEvent("node-2", answer)
	if md.findSent("dash-1", "shell_list_result") != nil {
		t.Fatal("a machine answered for another")
	}
	r.HandleAgentEvent("node-1", answer)
	got := md.findSent("dash-1", "shell_list_result")
	if got == nil || got.Data["requestId"] != "mine" || len(got.Data["terminals"].([]any)) != 1 {
		t.Errorf("got %+v", got)
	}

	r.HandleDashboardEvent(person("ada-sub", "dash-2"), makeMsg("shell_list", map[string]any{"clientId": "away", "requestId": "x"}))
	if got := md.findSent("dash-2", "shell_list_result"); got == nil || got.Data["error"] == nil {
		t.Errorf("offline: %+v", got)
	}
}
