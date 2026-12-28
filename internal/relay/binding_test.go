package relay

import (
	"strings"
	"testing"

	"github.com/austinkregel/compute-agent-server/internal/state"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

// openAll opens one of everything on node-1, for dash-1.
func openAll(t *testing.T, r *Relay, md *mockDash) (shell, tail string) {
	t.Helper()
	dc := newMockDC("dash-1")
	r.HandleDashboardEvent(dc, makeMsg("shell_start", map[string]any{"clientId": "node-1"}))
	r.HandleDashboardEvent(dc, makeMsg("log_tail_start", map[string]any{"clientId": "node-1"}))
	for _, kind := range []string{"get", "delete", "chmod", "mkdir", "rename"} {
		r.HandleDashboardEvent(dc, makeMsg("file_"+kind+"_request", map[string]any{
			"clientId": "node-1", "requestId": kind, "path": "/srv/x", "mode": "0600", "newPath": "/srv/y",
		}))
	}
	r.HandleDashboardEvent(dc, makeMsg("file_put_start", map[string]any{"clientId": "node-1", "requestId": "put", "path": "/srv/x"}))
	r.HandleDashboardEvent(dc, makeMsg("dir_list_request", map[string]any{"clientId": "node-1", "requestId": "list", "path": "/srv"}))
	started, tailing := md.findSent("dash-1", "shell_started"), md.findSent("dash-1", "log_tail_started")
	if started == nil || tailing == nil {
		t.Fatalf("not open: %+v", md.getSent("dash-1"))
	}
	return started.Data["session"].(string), tailing.Data["session"].(string)
}

// A machine that knows, or guesses, the name of something open on another one can't answer
// for that one, nor end it.
func TestAgentEvents_OnlyForTheirOwnSessions(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	store.AddClient("node-2", nil)
	shell, tail := openAll(t, r, md)
	admin := r.RegisterPendingResult("node-1", "tok")
	defer r.UnregisterPendingResult("node-1", "tok")
	generic := r.RegisterGenericPending("node-1", "tok")
	defer r.UnregisterGenericPending("node-1", "tok")

	answers := []struct {
		event string
		data  map[string]any
	}{
		{"shell_output", map[string]any{"session": shell, "data": "x"}},
		{"shell_closed", map[string]any{"session": shell}},
		{"shell_exit", map[string]any{"session": shell, "code": 0}},
		{"log_tail_output", map[string]any{"session": tail, "data": "x"}},
		{"log_tail_closed", map[string]any{"session": tail}},
		{"dir_list_response", map[string]any{"requestId": "list"}},
		{"file_get_chunk", map[string]any{"requestId": "get", "data": "x"}},
		{"file_get_result", map[string]any{"requestId": "get", "ok": true}},
		{"file_put_result", map[string]any{"requestId": "put", "ok": false}},
		{"file_delete_result", map[string]any{"requestId": "delete", "ok": true}},
		{"file_chmod_result", map[string]any{"requestId": "chmod", "ok": true}},
		{"file_mkdir_result", map[string]any{"requestId": "mkdir", "ok": true}},
		{"file_rename_result", map[string]any{"requestId": "rename", "ok": true}},
	}
	before := len(md.getSent("dash-1"))
	for _, a := range answers {
		r.HandleAgentEvent("node-2", makeMsg(a.event, a.data))
	}
	for _, event := range []string{"admin_result", "container_inventory_response", "container_logs_response", "sms_send_result"} {
		r.HandleAgentEvent("node-2", makeMsg(event, map[string]any{"token": "tok"}))
	}
	if sent := md.getSent("dash-1"); len(sent) != before {
		t.Errorf("node-2 answered for node-1: %+v", sent[before:])
	}
	select {
	case got := <-admin:
		t.Errorf("node-2 gave the result of node-1: %+v", got)
	case got := <-generic:
		t.Errorf("node-2 gave the answer of node-1: %+v", got)
	default:
	}

	// All of it is still open, for the machine that it is on.
	for _, a := range answers {
		if a.event == "shell_exit" {
			continue // the session has ended with shell_closed
		}
		r.HandleAgentEvent("node-1", makeMsg(a.event, a.data))
		if got := md.findSent("dash-1", a.event); got == nil || got.Data["clientId"] != "node-1" {
			t.Errorf("%s of node-1: %+v", a.event, got)
		}
	}
	r.HandleAgentEvent("node-1", makeMsg("admin_result", map[string]any{"token": "tok"}))
	r.HandleAgentEvent("node-1", makeMsg("container_logs_response", map[string]any{"token": "tok"}))
	if len(admin) != 1 || len(generic) != 1 {
		t.Errorf("results of node-1: %d, %d", len(admin), len(generic))
	}
}

func TestEndSessions(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	shell, tail := openAll(t, r, md)
	r.EndSessions("node-2", "over")
	if md.findSent("dash-1", "shell_closed") != nil {
		t.Fatal("ended what is on another machine")
	}
	r.EndSessions("node-1", "over")
	if got := md.findSent("dash-1", "shell_closed"); got == nil || got.Data["session"] != shell || got.Data["reason"] != "over" {
		t.Errorf("shell: %+v", got)
	}
	if got := md.findSent("dash-1", "log_tail_closed"); got == nil || got.Data["session"] != tail {
		t.Errorf("log: %+v", got)
	}
	for _, kind := range []string{"get", "put", "delete", "chmod", "mkdir", "rename"} {
		if got := md.findSent("dash-1", "file_"+kind+"_result"); got == nil || got.Data["requestId"] != kind || got.Data["error"] != "over" || got.Data["ok"] != false {
			t.Errorf("%s: %+v", kind, got)
		}
	}
	if got := md.findSent("dash-1", "dir_list_response"); got == nil || got.Data["error"] != "over" {
		t.Errorf("list: %+v", got)
	}
	if len(r.shellSessions)+len(r.logSessions)+len(r.fileOps) != 0 {
		t.Error("something is left")
	}
}

// Who asks for something that a machine may not be sent is told at once.
func TestDashboardEvents_RefusedByState(t *testing.T) {
	for _, access := range []state.Access{
		{},
		{State: deviceauth.StatePending, Scope: deviceauth.ScopeFull},
		{State: deviceauth.StateApproved, Scope: deviceauth.ScopeReporting},
	} {
		for event, answer := range map[string]string{
			"shell_start":                "shell_error",
			"shell_attach":               "shell_error",
			"shell_list":                 "shell_list_result",
			"log_tail_start":             "log_tail_error",
			"dir_list_request":           "dir_list_response",
			"file_get_request":           "file_get_result",
			"file_put_start":             "file_put_result",
			"file_patch_start":           "file_patch_result",
			"file_delete_request":        "file_delete_result",
			"file_chmod_request":         "file_chmod_result",
			"file_mkdir_request":         "file_mkdir_result",
			"file_rename_request":        "file_rename_result",
			"exec_request":               "exec_result",
			"kiosk_set":                  "kiosk_error",
			"kiosk_save_layout":          "kiosk_error",
			"kiosk_get_layouts":          "kiosk_error",
			"switch_variant":             "variant_error",
			"check_updates_request":      "check_updates_error",
			"swarm_leave_request":        "docker_error",
			"swarm_stack_list_request":   "docker_error",
			"swarm_service_logs_request": "docker_error",
		} {
			r, md, store := testRelay(t)
			store.Add(&state.ClientEntry{ClientID: "node-1", Access: access})
			r.HandleDashboardEvent(newMockDC("dash-1"), makeMsg(event, map[string]any{"clientId": "node-1", "session": "s", "requestId": "r"}))
			sent := md.getSent("dash-1")
			if len(sent) != 1 || sent[0].Event != answer {
				t.Errorf("%+v, %s: %+v", access, event, sent)
				continue
			}
			why, _ := sent[0].Data["error"].(string)
			if why == "" {
				why, _ = sent[0].Data["message"].(string)
			}
			if !strings.HasPrefix(why, "this machine ") {
				t.Errorf("%+v, %s: %q", access, event, why)
			}
			if len(r.shellSessions)+len(r.shellLists)+len(r.logSessions)+len(r.fileOps) != 0 {
				t.Errorf("%+v, %s: it is waited for", access, event)
			}
		}
	}
}
