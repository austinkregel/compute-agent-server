package relay

import (
	"fmt"
	"testing"

	"github.com/austinkregel/compute-agent-server/internal/state"
)

// patchRelay is a relay with one machine whose agent has these file features.
func patchRelay(t *testing.T, features ...string) (*Relay, *mockDash, func() (string, map[string]any)) {
	t.Helper()
	r, md, store := testRelay(t)
	next := connectAgent(t, store, "node-1", nil)
	entry := store.GetClient("node-1")
	entry.Mu.Lock()
	entry.Capabilities = map[string]state.CapabilityInfo{"file": {State: "enabled", Features: features}}
	entry.Mu.Unlock()
	return r, md, next
}

func startPatch(r *Relay, connID string) {
	r.HandleDashboardEvent(person("ada-sub", connID), makeMsg("file_patch_start", map[string]any{
		"clientId": "node-1", "requestId": "r1", "path": "/srv/app.log", "version": "v1",
		"edits": []map[string]any{{"offset": 5_000_000_000, "removeLen": 1, "insertLen": 3}},
	}))
}

func TestPatch_GoesToTheAgentAndBack(t *testing.T) {
	r, md, next := patchRelay(t, "range", "patch")
	startPatch(r, "dash-1")

	event, data := next()
	edits, _ := data["edits"].([]any)
	if event != "file_patch_start" || data["version"] != "v1" || data["path"] != "/srv/app.log" || data["_actor"] != "ada-sub" || len(edits) != 1 {
		t.Fatalf("the agent got %s %v", event, data)
	}
	if got := fmt.Sprintf("%.0f", edits[0].(map[string]any)["offset"]); got != "5000000000" {
		t.Errorf("the offset became %s", got)
	}
	if sent := md.findSent("dash-1", "file_patch_dispatched"); sent == nil || sent.Data["requestId"] != "r1" {
		t.Errorf("dispatched: %+v", sent)
	}

	r.HandleAgentEvent("node-1", makeMsg("file_patch_ready", map[string]any{"requestId": "r1", "path": "/srv/app.log"}))
	if sent := md.findSent("dash-1", "file_patch_ready"); sent == nil || sent.Data["clientId"] != "node-1" {
		t.Fatalf("ready: %+v", sent)
	}

	// The machine is the one it was started on, whatever the message says.
	dc := person("ada-sub", "dash-1")
	r.HandleDashboardEvent(dc, makeMsg("file_patch_chunk", map[string]any{
		"clientId": "node-2", "requestId": "r1", "offset": 0, "data": "YWJj",
	}))
	if event, data := next(); event != "file_patch_chunk" || data["data"] != "YWJj" || data["offset"] != 0.0 {
		t.Errorf("the agent got %s %v", event, data)
	}
	r.HandleDashboardEvent(dc, makeMsg("file_patch_finish", map[string]any{"requestId": "r1"}))
	if event, data := next(); event != "file_patch_finish" || data["requestId"] != "r1" {
		t.Errorf("the agent got %s %v", event, data)
	}
	r.HandleAgentEvent("node-1", makeMsg("file_patch_result", map[string]any{"requestId": "r1", "ok": true, "version": "v2"}))
	if sent := md.findSent("dash-1", "file_patch_result"); sent == nil || sent.Data["version"] != "v2" || sent.Data["ok"] != true {
		t.Errorf("result: %+v", sent)
	}
	if _, ok := r.patch("r1"); ok {
		t.Error("it is still remembered after the result")
	}
}

func TestPatch_IsRefusedWhereItCantWork(t *testing.T) {
	r, md, next := patchRelay(t, "range")
	startPatch(r, "dash-1")
	if sent := md.findSent("dash-1", "file_patch_result"); sent == nil || sent.Data["errorCode"] != "unsupported" || sent.Data["requestId"] != "r1" {
		t.Errorf("an agent that can't: %+v", sent)
	}
	if event, _ := next(); event != "" {
		t.Errorf("the agent got %s", event)
	}

	r, md, _ = testRelay(t)
	startPatch(r, "dash-1")
	if sent := md.findSent("dash-1", "file_patch_result"); sent == nil || sent.Data["errorCode"] != "offline" {
		t.Errorf("no such machine: %+v", sent)
	}

	// Known, but nothing can be sent to it.
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	entry := store.GetClient("node-1")
	entry.Mu.Lock()
	entry.Capabilities = map[string]state.CapabilityInfo{"file": {State: "enabled", Features: []string{"patch"}}}
	entry.Mu.Unlock()
	startPatch(r, "dash-1")
	if sent := md.findSent("dash-1", "file_patch_result"); sent == nil || sent.Data["errorCode"] != "offline" {
		t.Errorf("a lost connection: %+v", sent)
	}
	if _, ok := r.patch("r1"); ok {
		t.Error("it is remembered though it never started")
	}
}

func TestPatch_NobodyElseCanTakePart(t *testing.T) {
	r, md, next := patchRelay(t, "patch")
	startPatch(r, "dash-1")
	next()

	// Another connection, also of the same person.
	other := person("ada-sub", "dash-2")
	r.HandleDashboardEvent(other, makeMsg("file_patch_chunk", map[string]any{"clientId": "node-1", "requestId": "r1", "data": "YWJj"}))
	r.HandleDashboardEvent(other, makeMsg("file_patch_finish", map[string]any{"clientId": "node-1", "requestId": "r1"}))
	startPatch(r, "dash-2")
	if event, data := next(); event != "" {
		t.Errorf("the agent got %s %v", event, data)
	}
	if sent := md.findSent("dash-2", "file_patch_result"); sent == nil || sent.Data["errorCode"] != "invalid" {
		t.Errorf("the other one is told %+v", sent)
	}

	// Another machine.
	r.HandleAgentEvent("node-2", makeMsg("file_patch_result", map[string]any{"requestId": "r1", "ok": true}))
	if sent := md.findSent("dash-1", "file_patch_result"); sent != nil {
		t.Errorf("dash-1 got %+v", sent)
	}
	if op, ok := r.patch("r1"); !ok || op.DashConnID != "dash-1" {
		t.Errorf("the patch became %+v", op)
	}

	// Someone who is no administrator.
	r.HandleDashboardEvent(newMockNonAdminDC("dash-3"), makeMsg("file_patch_start", map[string]any{"clientId": "node-1", "requestId": "r3"}))
	if event, _ := next(); event != "" {
		t.Errorf("the agent got %s", event)
	}
	if sent := md.findSent("dash-3", "error"); sent == nil {
		t.Error("a member was not refused")
	}
}
