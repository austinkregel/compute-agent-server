package relay

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/auth"
	"github.com/austinkregel/compute-agent-server/internal/state"
	"github.com/austinkregel/compute-agent-server/internal/ws"
	"github.com/austinkregel/compute-agent/pkg/logging"
)

// --- Mock DashSender ---

type sentMsg struct {
	Event string
	Data  map[string]any
}

type mockDash struct {
	mu         sync.Mutex
	sent       map[string][]sentMsg // connID → messages
	broadcasts []sentMsg
}

func newMockDash() *mockDash {
	return &mockDash{sent: make(map[string][]sentMsg)}
}

func (m *mockDash) Broadcast(event string, data any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.broadcasts = append(m.broadcasts, sentMsg{Event: event, Data: toMap(data)})
}

func (m *mockDash) SendTo(connID string, event string, data any) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent[connID] = append(m.sent[connID], sentMsg{Event: event, Data: toMap(data)})
	return true
}

func (m *mockDash) getSent(connID string) []sentMsg {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]sentMsg{}, m.sent[connID]...)
}

func (m *mockDash) findBroadcast(event string) *sentMsg {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.broadcasts {
		if m.broadcasts[i].Event == event {
			return &m.broadcasts[i]
		}
	}
	return nil
}

func (m *mockDash) findSent(connID, event string) *sentMsg {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.sent[connID] {
		if m.sent[connID][i].Event == event {
			return &m.sent[connID][i]
		}
	}
	return nil
}

func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

// --- Setup ---

func testRelay(t *testing.T) (*Relay, *mockDash, *state.Store) {
	t.Helper()
	store := state.New()
	log, err := logging.New(logging.Options{Level: "debug"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Sync() })

	md := newMockDash()
	r := New(store, log, md)
	return r, md, store
}

// newMockDC returns an admin dashboard connection, since most relay tests
// exercise privileged handlers. newMockNonAdminDC covers the gate itself.
func newMockDC(id string) *ws.DashboardConn {
	return &ws.DashboardConn{
		ID:      id,
		User:    &auth.SessionUser{Sub: "test-user", Email: "test@example.com"},
		IsAdmin: true,
	}
}

func newMockNonAdminDC(id string) *ws.DashboardConn {
	return &ws.DashboardConn{
		ID:      id,
		User:    &auth.SessionUser{Sub: "member-user", Email: "member@example.com"},
		IsAdmin: false,
	}
}

func makeMsg(event string, data map[string]any) *ws.Message {
	raw, _ := json.Marshal(data)
	return &ws.Message{Event: event, Data: raw}
}

// --- Shell tests ---

func TestShellStart_Success(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("shell_start", map[string]any{"clientId": "node-1"}))

	r.shellMu.RLock()
	count := len(r.shellSessions)
	var sess *shellSession
	for _, s := range r.shellSessions {
		sess = s
	}
	r.shellMu.RUnlock()

	if count != 1 {
		t.Fatalf("shell sessions = %d, want 1", count)
	}
	if sess.ClientID != "node-1" {
		t.Errorf("clientID = %q", sess.ClientID)
	}
	if sess.DashConnID != "dash-1" {
		t.Errorf("dashConnID = %q", sess.DashConnID)
	}
}

func TestShellStart_ClientOffline(t *testing.T) {
	r, _, _ := testRelay(t)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("shell_start", map[string]any{"clientId": "node-1"}))

	r.shellMu.RLock()
	count := len(r.shellSessions)
	r.shellMu.RUnlock()
	if count != 0 {
		t.Errorf("shell sessions = %d, want 0 (client offline)", count)
	}
}

func TestShellClose_RemovesSession(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("shell_start", map[string]any{"clientId": "node-1"}))

	r.shellMu.RLock()
	var sessionID string
	for id := range r.shellSessions {
		sessionID = id
	}
	r.shellMu.RUnlock()

	r.HandleDashboardEvent(dc, makeMsg("shell_close", map[string]any{"session": sessionID}))

	r.shellMu.RLock()
	count := len(r.shellSessions)
	r.shellMu.RUnlock()
	if count != 0 {
		t.Errorf("shell sessions = %d after close, want 0", count)
	}
}

func TestShellOutput_RoutedToOwner(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("shell_start", map[string]any{"clientId": "node-1"}))

	r.shellMu.RLock()
	var sessionID string
	for id := range r.shellSessions {
		sessionID = id
	}
	r.shellMu.RUnlock()

	r.HandleAgentEvent("node-1", makeMsg("shell_output", map[string]any{
		"session": sessionID, "data": "hello world",
	}))

	msg := md.findSent("dash-1", "shell_output")
	if msg == nil {
		t.Fatal("shell_output not sent to dash-1")
	}
	if msg.Data["data"] != "hello world" {
		t.Errorf("data = %v", msg.Data["data"])
	}
}

func TestShellClosed_AgentSide(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("shell_start", map[string]any{"clientId": "node-1"}))

	r.shellMu.RLock()
	var sessionID string
	for id := range r.shellSessions {
		sessionID = id
	}
	r.shellMu.RUnlock()

	r.HandleAgentEvent("node-1", makeMsg("shell_closed", map[string]any{
		"session": sessionID, "reason": "process exited",
	}))

	r.shellMu.RLock()
	count := len(r.shellSessions)
	r.shellMu.RUnlock()
	if count != 0 {
		t.Errorf("sessions = %d after agent close, want 0", count)
	}

	msg := md.findSent("dash-1", "shell_closed")
	if msg == nil {
		t.Error("shell_closed not sent to dashboard")
	}
}

// --- Log tail tests ---

func TestLogTailStart_Success(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("log_tail_start", map[string]any{
		"clientId": "node-1", "lines": float64(50),
	}))

	r.logMu.RLock()
	count := len(r.logSessions)
	var sess *logTailSession
	for _, s := range r.logSessions {
		sess = s
	}
	r.logMu.RUnlock()

	if count != 1 {
		t.Fatalf("log sessions = %d, want 1", count)
	}
	if sess.Lines != 50 {
		t.Errorf("lines = %d, want 50", sess.Lines)
	}
}

func TestLogTailStart_ClampLines(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("log_tail_start", map[string]any{
		"clientId": "node-1", "lines": float64(999),
	}))

	r.logMu.RLock()
	var sess *logTailSession
	for _, s := range r.logSessions {
		sess = s
	}
	r.logMu.RUnlock()

	if sess.Lines != 200 {
		t.Errorf("lines = %d, want 200 (clamped)", sess.Lines)
	}
}

func TestLogTailStop_BySession(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("log_tail_start", map[string]any{
		"clientId": "node-1", "lines": float64(10),
	}))

	r.logMu.RLock()
	var sessionID string
	for id := range r.logSessions {
		sessionID = id
	}
	r.logMu.RUnlock()

	r.HandleDashboardEvent(dc, makeMsg("log_tail_stop", map[string]any{"session": sessionID}))

	r.logMu.RLock()
	count := len(r.logSessions)
	r.logMu.RUnlock()
	if count != 0 {
		t.Errorf("log sessions = %d after stop, want 0", count)
	}
}

func TestLogTailStop_ByClientID(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("log_tail_start", map[string]any{"clientId": "node-1", "lines": float64(10)}))
	r.HandleDashboardEvent(dc, makeMsg("log_tail_start", map[string]any{"clientId": "node-1", "lines": float64(20)}))

	r.logMu.RLock()
	count := len(r.logSessions)
	r.logMu.RUnlock()
	if count != 2 {
		t.Fatalf("expected 2 sessions, got %d", count)
	}

	r.HandleDashboardEvent(dc, makeMsg("log_tail_stop", map[string]any{"clientId": "node-1"}))

	r.logMu.RLock()
	count = len(r.logSessions)
	r.logMu.RUnlock()
	if count != 0 {
		t.Errorf("log sessions = %d after bulk stop, want 0", count)
	}
}

func TestLogTailOutput_Routed(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("log_tail_start", map[string]any{"clientId": "node-1", "lines": float64(10)}))

	r.logMu.RLock()
	var sessionID string
	for id := range r.logSessions {
		sessionID = id
	}
	r.logMu.RUnlock()

	r.HandleAgentEvent("node-1", makeMsg("log_tail_output", map[string]any{
		"session": sessionID, "data": "log line", "ts": "2024-01-01T00:00:00Z",
	}))

	msg := md.findSent("dash-1", "log_tail_output")
	if msg == nil {
		t.Fatal("log_tail_output not sent")
	}
	if msg.Data["data"] != "log line" {
		t.Errorf("data = %v", msg.Data["data"])
	}
}


func TestFilePutStart_CreatesOp(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_put_start", map[string]any{
		"clientId": "node-1", "path": "/tmp/test.txt", "size": float64(1024),
	}))

	r.fileMu.RLock()
	count := len(r.fileOps)
	var op *fileOp
	for _, o := range r.fileOps {
		op = o
	}
	r.fileMu.RUnlock()

	if count != 1 {
		t.Fatalf("file ops = %d, want 1", count)
	}
	if op.Type != "put" {
		t.Errorf("type = %q", op.Type)
	}
	if op.DashConnID != "dash-1" {
		t.Errorf("dashConnID = %q", op.DashConnID)
	}
}

func TestFilePutResult_RoutedToOwner(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_put_start", map[string]any{
		"clientId": "node-1", "path": "/tmp/test.txt",
	}))

	r.fileMu.RLock()
	var reqID string
	for id := range r.fileOps {
		reqID = id
	}
	r.fileMu.RUnlock()

	// A put emits two result frames. The first (accept, after start) is forwarded
	// but must NOT retire the op — deleting it here would drop the final frame and
	// hang the uploader at file_put_finish.
	r.HandleAgentEvent("node-1", makeMsg("file_put_result", map[string]any{
		"requestId": reqID, "ok": true, "path": "/tmp/test.txt",
	}))

	msg := md.findSent("dash-1", "file_put_result")
	if msg == nil {
		t.Fatal("accept file_put_result not sent to dash-1")
	}
	if msg.Data["ok"] != true {
		t.Errorf("ok = %v", msg.Data["ok"])
	}

	r.fileMu.RLock()
	count := len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 1 {
		t.Fatalf("file ops = %d after accept frame, want 1 (op must survive until finish)", count)
	}

	// finish marks the op terminal; the final result then retires it.
	r.HandleDashboardEvent(dc, makeMsg("file_put_finish", map[string]any{
		"clientId": "node-1", "requestId": reqID,
	}))
	r.HandleAgentEvent("node-1", makeMsg("file_put_result", map[string]any{
		"requestId": reqID, "ok": true, "path": "/tmp/test.txt", "size": 4,
	}))

	r.fileMu.RLock()
	count = len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 0 {
		t.Errorf("file ops = %d after final result, want 0", count)
	}
}

// An upload belongs to the connection and the machine it was started with.
func TestFilePut_OnlyWhoStartedItGoesOn(t *testing.T) {
	r, md, store := testRelay(t)
	next := connectAgent(t, store, "node-1", nil)
	connectAgent(t, store, "node-2", nil)
	mine, other := person("ada-sub", "dash-1"), person("bob-sub", "dash-2")
	start := makeMsg("file_put_start", map[string]any{"clientId": "node-1", "requestId": "u1", "path": "/tmp/x", "size": 3})
	content := makeMsg("file_put_chunk", map[string]any{"clientId": "node-2", "requestId": "u1", "offset": 0, "data": "YWJj"})
	finish := makeMsg("file_put_finish", map[string]any{"requestId": "u1"})

	r.HandleDashboardEvent(mine, start)
	if event, _ := next(); event != "file_put_start" {
		t.Fatalf("the agent got %q", event)
	}
	theirs := makeMsg("file_put_chunk", map[string]any{"clientId": "node-1", "requestId": "u1", "offset": 0, "data": "eHl6"})
	for _, msg := range []*ws.Message{start, theirs, finish} {
		r.HandleDashboardEvent(other, msg)
	}
	if sent := md.findSent("dash-2", "file_put_result"); sent == nil || sent.Data["ok"] != false || sent.Data["requestId"] != "u1" {
		t.Errorf("who didn't start it was told %+v", sent)
	}
	if sent := md.findSent("dash-1", "file_put_result"); sent != nil {
		t.Errorf("who started it was told %+v", sent)
	}

	// The machine is the one it was started on, whatever the message says. Had anything of
	// the other connection been passed on, the agent would have it first.
	r.HandleDashboardEvent(mine, content)
	if event, data := next(); event != "file_put_chunk" || data["data"] != "YWJj" {
		t.Errorf("the agent got %s %v", event, data)
	}
	r.HandleDashboardEvent(mine, finish)
	if event, data := next(); event != "file_put_finish" || data["requestId"] != "u1" {
		t.Errorf("the agent got %s %v", event, data)
	}
	done := makeMsg("file_put_result", map[string]any{"requestId": "u1", "ok": true, "version": "v2"})
	r.HandleAgentEvent("node-2", done)
	if sent := md.findSent("dash-1", "file_put_result"); sent != nil {
		t.Errorf("another machine answered: %+v", sent)
	}
	r.HandleAgentEvent("node-1", done)
	if sent := md.findSent("dash-1", "file_put_result"); sent == nil || sent.Data["version"] != "v2" {
		t.Errorf("who started it was told %+v", sent)
	}
	if len(r.fileOps) != 0 {
		t.Errorf("file ops = %d, want 0", len(r.fileOps))
	}
}

func TestFilePut_SaysWhenTheMachineWentAway(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil) // known, but not connected
	dc := person("ada-sub", "dash-1")
	r.HandleDashboardEvent(dc, makeMsg("file_put_start", map[string]any{"clientId": "node-1", "requestId": "u1", "path": "/tmp/x"}))
	r.HandleDashboardEvent(dc, makeMsg("file_put_chunk", map[string]any{"requestId": "u1", "offset": 0, "data": "YWJj"}))
	if sent := md.findSent("dash-1", "file_put_result"); sent == nil || sent.Data["errorCode"] != "offline" {
		t.Errorf("told %+v", sent)
	}
	if len(r.fileOps) != 0 {
		t.Errorf("file ops = %d, want 0", len(r.fileOps))
	}
}

// A failure result (ok:false) — a rejected start or a chunk error — is terminal
// and retires the op immediately, without waiting for a finish that never comes.
func TestFilePutResult_FailureRetiresOp(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_put_start", map[string]any{
		"clientId": "node-1", "path": "/tmp/test.txt",
	}))
	r.fileMu.RLock()
	var reqID string
	for id := range r.fileOps {
		reqID = id
	}
	r.fileMu.RUnlock()

	r.HandleAgentEvent("node-1", makeMsg("file_put_result", map[string]any{
		"requestId": reqID, "ok": false, "error": "disk full",
	}))

	if msg := md.findSent("dash-1", "file_put_result"); msg == nil {
		t.Fatal("failure file_put_result not sent to dash-1")
	}
	r.fileMu.RLock()
	count := len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 0 {
		t.Errorf("file ops = %d after failure, want 0", count)
	}
}

func TestDirList_AnswersWhoAsked(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	store.AddClient("node-2", nil)

	r.HandleDashboardEvent(newMockDC("dash-1"), makeMsg("dir_list_request", map[string]any{
		"clientId": "node-1", "requestId": "l1", "path": "/srv", "mode": "remote", "host": "other",
	}))
	asked := md.findSent("dash-1", "dir_list_dispatched")
	if asked == nil || asked.Data["mode"] != "local" || asked.Data["requestId"] != "l1" || asked.Data["path"] != "/srv" {
		t.Fatalf("dir_list_dispatched = %+v", asked)
	}

	answer := makeMsg("dir_list_response", map[string]any{
		"requestId": "l1", "path": "/srv", "entries": []any{map[string]any{"name": "www", "type": "dir"}},
	})
	// Another machine can't answer for this one.
	r.HandleAgentEvent("node-2", answer)
	if md.findSent("dash-1", "dir_list_response") != nil {
		t.Fatal("an answer from another machine was passed on")
	}
	r.HandleAgentEvent("node-1", answer)
	got := md.findSent("dash-1", "dir_list_response")
	if got == nil || got.Data["clientId"] != "node-1" || len(got.Data["entries"].([]any)) != 1 {
		t.Fatalf("dir_list_response = %+v", got)
	}
	if md.findBroadcast("dir_list_response") != nil {
		t.Error("the names of files went to every dashboard")
	}
	if len(r.fileOps) != 0 {
		t.Errorf("file ops = %d, want 0", len(r.fileOps))
	}
}

func TestDirList_ClientOffline(t *testing.T) {
	r, md, _ := testRelay(t)
	r.HandleDashboardEvent(newMockDC("dash-1"), makeMsg("dir_list_request", map[string]any{
		"clientId": "ghost", "requestId": "l1", "path": "/srv",
	}))
	got := md.findSent("dash-1", "dir_list_response")
	if got == nil || got.Data["error"] != "client offline" || got.Data["requestId"] != "l1" || got.Data["path"] != "/srv" {
		t.Fatalf("dir_list_response = %+v", got)
	}
	if len(r.fileOps) != 0 {
		t.Errorf("file ops = %d, want 0", len(r.fileOps))
	}
}

func TestFileGetRequest_CreatesOp(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_get_request", map[string]any{
		"clientId": "node-1", "path": "/tmp/read.txt",
	}))

	r.fileMu.RLock()
	count := len(r.fileOps)
	var op *fileOp
	for _, o := range r.fileOps {
		op = o
	}
	r.fileMu.RUnlock()

	if count != 1 {
		t.Fatalf("file ops = %d, want 1", count)
	}
	if op.Type != "get" {
		t.Errorf("type = %q, want get", op.Type)
	}
	if op.DashConnID != "dash-1" {
		t.Errorf("dashConnID = %q", op.DashConnID)
	}
}

func TestFileGetRequest_ClientOffline(t *testing.T) {
	r, md, _ := testRelay(t)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_get_request", map[string]any{
		"clientId": "ghost", "path": "/tmp/read.txt", "requestId": "req-1",
	}))

	msg := md.findSent("dash-1", "file_get_result")
	if msg == nil {
		t.Fatal("file_get_result (offline) not sent to dash-1")
	}
	if msg.Data["ok"] != false {
		t.Errorf("ok = %v, want false", msg.Data["ok"])
	}

	r.fileMu.RLock()
	count := len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 0 {
		t.Errorf("file ops = %d, want 0 (client offline)", count)
	}
}

func TestFileGetChunkAndResult_RoutedToOwner(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_get_request", map[string]any{
		"clientId": "node-1", "path": "/tmp/read.txt",
	}))

	r.fileMu.RLock()
	var reqID string
	for id := range r.fileOps {
		reqID = id
	}
	r.fileMu.RUnlock()

	// Streamed chunk routes back to the requesting dashboard, op stays open.
	r.HandleAgentEvent("node-1", makeMsg("file_get_chunk", map[string]any{
		"requestId": reqID, "offset": float64(0), "data": "aGVsbG8=",
	}))
	chunk := md.findSent("dash-1", "file_get_chunk")
	if chunk == nil {
		t.Fatal("file_get_chunk not routed to dash-1")
	}
	if chunk.Data["data"] != "aGVsbG8=" {
		t.Errorf("chunk data = %v", chunk.Data["data"])
	}
	r.fileMu.RLock()
	stillOpen := len(r.fileOps)
	r.fileMu.RUnlock()
	if stillOpen != 1 {
		t.Errorf("file ops = %d after chunk, want 1 (still streaming)", stillOpen)
	}

	// Terminal result routes back and clears the op.
	r.HandleAgentEvent("node-1", makeMsg("file_get_result", map[string]any{
		"requestId": reqID, "ok": true, "path": "/tmp/read.txt", "size": float64(5),
	}))
	result := md.findSent("dash-1", "file_get_result")
	if result == nil {
		t.Fatal("file_get_result not routed to dash-1")
	}
	if result.Data["ok"] != true {
		t.Errorf("ok = %v, want true", result.Data["ok"])
	}

	r.fileMu.RLock()
	count := len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 0 {
		t.Errorf("file ops = %d after result, want 0", count)
	}
}

func TestFileGetRange_FieldsRelayedVerbatim(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_get_request", map[string]any{
		"clientId": "node-1", "path": "/tmp/big.log", "offset": float64(100), "length": float64(50),
	}))
	if md.findSent("dash-1", "file_get_dispatched") == nil {
		t.Fatal("file_get_dispatched not sent to dash-1")
	}

	r.fileMu.RLock()
	var reqID string
	for id := range r.fileOps {
		reqID = id
	}
	r.fileMu.RUnlock()

	r.HandleAgentEvent("node-1", makeMsg("file_get_result", map[string]any{
		"requestId": reqID, "ok": true, "path": "/tmp/big.log",
		"size": float64(1000), "offset": float64(100), "returned": float64(50),
		"eof": false, "truncated": true, "errorCode": "",
	}))

	result := md.findSent("dash-1", "file_get_result")
	if result == nil {
		t.Fatal("file_get_result not routed to dash-1")
	}
	for k, want := range map[string]any{
		"size": float64(1000), "offset": float64(100), "returned": float64(50),
		"eof": false, "truncated": true,
	} {
		if result.Data[k] != want {
			t.Errorf("result[%q] = %v, want %v", k, result.Data[k], want)
		}
	}
}

func TestFileGetChunk_UnknownRequestIgnored(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)

	// A chunk for a requestId with no registered op must be dropped silently.
	r.HandleAgentEvent("node-1", makeMsg("file_get_chunk", map[string]any{
		"requestId": "nope", "offset": float64(0), "data": "eA==",
	}))
	if msg := md.findSent("dash-1", "file_get_chunk"); msg != nil {
		t.Error("orphan file_get_chunk should not be routed anywhere")
	}
}

func TestFileDeleteRequest(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_delete_request", map[string]any{
		"clientId": "node-1", "path": "/tmp/test.txt", "force": true,
	}))

	r.fileMu.RLock()
	count := len(r.fileOps)
	var op *fileOp
	for _, o := range r.fileOps {
		op = o
	}
	r.fileMu.RUnlock()

	if count != 1 {
		t.Fatalf("file ops = %d, want 1", count)
	}
	if op.Type != "delete" {
		t.Errorf("type = %q, want delete", op.Type)
	}
}

func TestFileChmodRequest_MissingMode(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_chmod_request", map[string]any{
		"clientId": "node-1", "path": "/tmp/test.txt",
	}))

	r.fileMu.RLock()
	count := len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 0 {
		t.Errorf("file ops = %d, want 0 (missing mode)", count)
	}
}

func TestFileMkdirRequest_RoutedAndCleared(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_mkdir_request", map[string]any{
		"clientId": "node-1", "path": "/srv/new",
	}))
	if md.findSent("dash-1", "file_mkdir_dispatched") == nil {
		t.Fatal("file_mkdir_dispatched not sent")
	}

	r.fileMu.RLock()
	var reqID string
	var op *fileOp
	for id, o := range r.fileOps {
		reqID, op = id, o
	}
	r.fileMu.RUnlock()
	if op == nil || op.Type != "mkdir" {
		t.Fatalf("mkdir op not registered (op=%v)", op)
	}

	r.HandleAgentEvent("node-1", makeMsg("file_mkdir_result", map[string]any{
		"requestId": reqID, "ok": true, "path": "/srv/new",
	}))
	if md.findSent("dash-1", "file_mkdir_result") == nil {
		t.Fatal("file_mkdir_result not routed to owner")
	}
	r.fileMu.RLock()
	count := len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 0 {
		t.Errorf("file ops = %d after result, want 0", count)
	}
}

func TestFileRenameRequest_RequiresNewPath(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_rename_request", map[string]any{
		"clientId": "node-1", "path": "/srv/a",
	}))

	msg := md.findSent("dash-1", "file_rename_result")
	if msg == nil || msg.Data["ok"] != false {
		t.Fatalf("expected ok:false rename result for missing newPath, got %v", msg)
	}
	r.fileMu.RLock()
	count := len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 0 {
		t.Errorf("file ops = %d, want 0 (missing newPath)", count)
	}
}

func TestFileRenameRequest_RoutedAndCleared(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("file_rename_request", map[string]any{
		"clientId": "node-1", "path": "/srv/a", "newPath": "/srv/b",
	}))
	r.fileMu.RLock()
	var reqID string
	var op *fileOp
	for id, o := range r.fileOps {
		reqID, op = id, o
	}
	r.fileMu.RUnlock()
	if op == nil || op.Type != "rename" {
		t.Fatalf("rename op not registered (op=%v)", op)
	}

	r.HandleAgentEvent("node-1", makeMsg("file_rename_result", map[string]any{
		"requestId": reqID, "ok": true, "path": "/srv/b",
	}))
	if md.findSent("dash-1", "file_rename_result") == nil {
		t.Fatal("file_rename_result not routed to owner")
	}
	r.fileMu.RLock()
	count := len(r.fileOps)
	r.fileMu.RUnlock()
	if count != 0 {
		t.Errorf("file ops = %d after result, want 0", count)
	}
}

// --- Exec tests ---

func TestExecRequest_DispatchesToAgent(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("exec_request", map[string]any{
		"clientId": "node-1", "command": "git status --porcelain --branch", "cwd": "/srv/project",
	}))

	if md.findSent("dash-1", "exec_dispatched") == nil {
		t.Fatal("exec_dispatched not sent to dash-1")
	}
}

func TestExecRequest_ClientOffline(t *testing.T) {
	r, md, _ := testRelay(t)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("exec_request", map[string]any{
		"clientId": "ghost", "command": "git status", "requestId": "req-1",
	}))

	msg := md.findSent("dash-1", "exec_result")
	if msg == nil {
		t.Fatal("offline exec_result not sent to dash-1")
	}
	if msg.Data["ok"] != false {
		t.Errorf("ok = %v, want false", msg.Data["ok"])
	}
}

func TestExecResult_Broadcast(t *testing.T) {
	r, md, _ := testRelay(t)

	r.HandleAgentEvent("node-1", makeMsg("exec_result", map[string]any{
		"requestId": "req-1", "ok": true, "code": float64(0), "stdout": "## main\n",
	}))

	msg := md.findBroadcast("exec_result")
	if msg == nil {
		t.Fatal("exec_result not broadcast")
	}
	if msg.Data["clientId"] != "node-1" {
		t.Errorf("clientId = %v", msg.Data["clientId"])
	}
	if msg.Data["stdout"] != "## main\n" {
		t.Errorf("stdout = %v", msg.Data["stdout"])
	}
}

// --- Kiosk tests ---

func TestKioskSet_ValidMessage(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content":  map[string]any{"kind": "message", "title": "Hello", "text": "World"},
	}))
}

func TestKioskSet_ValidBlank(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content":  map[string]any{"kind": "blank"},
	}))
}

func TestKioskSet_ValidURL(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content":  map[string]any{"kind": "url", "url": "https://example.com"},
	}))
}

func TestKioskSet_ValidDashboard(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content":  map[string]any{"kind": "dashboard"},
	}))
}

func TestKioskSet_InvalidKind(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content":  map[string]any{"kind": "invalid"},
	}))
}

func TestKioskSet_URLNotHTTP(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content":  map[string]any{"kind": "url", "url": "ftp://evil.com"},
	}))
}

func TestKioskStatus_BroadcastAndStore(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)

	r.HandleAgentEvent("node-1", makeMsg("kiosk_status", map[string]any{
		"kiosk": map[string]any{"running": true, "connected": true},
	}))

	msg := md.findBroadcast("kiosk_status")
	if msg == nil {
		t.Fatal("kiosk_status not broadcast")
	}
	if msg.Data["clientId"] != "node-1" {
		t.Errorf("clientId = %v", msg.Data["clientId"])
	}

	status := store.GetKioskStatus("node-1")
	if status == nil {
		t.Fatal("kiosk status not in store")
	}
}

func TestKioskSet_ValidPage(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content":  map[string]any{"kind": "page", "layout": "ultrawide"},
	}))

	// Should not get an error (no kiosk_error sent back to dashboard)
	// Just verify no panic occurred
}

func TestKioskSet_PageMissingLayout(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content":  map[string]any{"kind": "page"},
	}))
}

func TestKioskSet_PageWithWidgets(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_set", map[string]any{
		"clientId": "node-1",
		"content": map[string]any{
			"kind":   "page",
			"layout": "custom",
			"widgets": []map[string]any{
				{"type": "stats-primary", "col": 1, "row": 1, "w": 1, "h": 1},
			},
		},
	}))
}

func TestKioskSaveLayout(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_save_layout", map[string]any{
		"clientId": "node-1",
		"layout":   "my-layout",
		"cols":     3,
		"rows":     3,
		"widgets": []map[string]any{
			{"type": "stats-primary", "col": 1, "row": 1, "w": 1, "h": 1},
		},
	}))
}

func TestKioskSaveLayout_ClientOffline(t *testing.T) {
	r, _, _ := testRelay(t)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_save_layout", map[string]any{
		"clientId": "missing",
		"layout":   "test",
	}))
}

func TestKioskGetLayouts(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("kiosk_get_layouts", map[string]any{
		"clientId": "node-1",
	}))
}

func TestKioskLayoutSaved_Broadcast(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)

	r.HandleAgentEvent("node-1", makeMsg("kiosk_layout_saved", map[string]any{
		"layout": "ultrawide",
		"ok":     true,
	}))

	msg := md.findBroadcast("kiosk_layout_saved")
	if msg == nil {
		t.Fatal("kiosk_layout_saved not broadcast")
	}
	if msg.Data["clientId"] != "node-1" {
		t.Errorf("clientId = %v", msg.Data["clientId"])
	}
}

func TestKioskLayouts_Broadcast(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)

	r.HandleAgentEvent("node-1", makeMsg("kiosk_layouts", map[string]any{
		"layouts": map[string]any{"ultrawide": map[string]any{"cols": 5, "rows": 3}},
	}))

	msg := md.findBroadcast("kiosk_layouts")
	if msg == nil {
		t.Fatal("kiosk_layouts not broadcast")
	}
}

// --- Variant tests ---

func TestSwitchVariant_Valid(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("switch_variant", map[string]any{
		"clientId": "node-1", "variant": "kiosk", "tag": "v1.0.0",
	}))
}

func TestSwitchVariant_InvalidVariant(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("switch_variant", map[string]any{
		"clientId": "node-1", "variant": "invalid",
	}))
}

func TestVariantStatus_BroadcastAndStore(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)

	r.HandleAgentEvent("node-1", makeMsg("variant_status", map[string]any{
		"current": "headless", "desired": "kiosk", "kioskAvailable": true,
	}))

	msg := md.findBroadcast("variant_status")
	if msg == nil {
		t.Fatal("variant_status not broadcast")
	}
	if msg.Data["clientId"] != "node-1" {
		t.Errorf("clientId = %v", msg.Data["clientId"])
	}

	status := store.GetVariantStatus("node-1")
	if status == nil {
		t.Fatal("variant status not in store")
	}
}

func TestVariantSwitchResult_Broadcast(t *testing.T) {
	r, md, _ := testRelay(t)

	r.HandleAgentEvent("node-1", makeMsg("variant_switch_result", map[string]any{
		"ok": true, "variant": "kiosk",
	}))

	msg := md.findBroadcast("variant_switch_result")
	if msg == nil {
		t.Fatal("variant_switch_result not broadcast")
	}
}

// --- Update check tests ---

func TestCheckUpdates_Success(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("check_updates_request", map[string]any{
		"clientId": "node-1",
	}))
}

func TestCheckUpdates_ClientOffline(t *testing.T) {
	r, _, _ := testRelay(t)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("check_updates_request", map[string]any{
		"clientId": "node-offline",
	}))
}

func TestAgentUpdateResult_Broadcast(t *testing.T) {
	r, md, _ := testRelay(t)

	r.HandleAgentEvent("node-1", makeMsg("agent_update_result", map[string]any{
		"ok": true, "tag": "v2.0.0",
	}))

	msg := md.findBroadcast("agent_update_result")
	if msg == nil {
		t.Fatal("agent_update_result not broadcast")
	}
	if msg.Data["tag"] != "v2.0.0" {
		t.Errorf("tag = %v", msg.Data["tag"])
	}
}

// --- Cleanup tests ---

func TestCleanupDashboard(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("shell_start", map[string]any{"clientId": "node-1"}))
	r.HandleDashboardEvent(dc, makeMsg("log_tail_start", map[string]any{"clientId": "node-1", "lines": float64(10)}))
	r.HandleDashboardEvent(dc, makeMsg("file_put_start", map[string]any{"clientId": "node-1", "path": "/tmp/x"}))

	r.shellMu.RLock()
	shells := len(r.shellSessions)
	r.shellMu.RUnlock()
	r.logMu.RLock()
	logs := len(r.logSessions)
	r.logMu.RUnlock()
	r.fileMu.RLock()
	files := len(r.fileOps)
	r.fileMu.RUnlock()

	if shells != 1 || logs != 1 || files != 1 {
		t.Fatalf("before cleanup: shells=%d, logs=%d, files=%d", shells, logs, files)
	}

	r.CleanupDashboard(dc)

	r.shellMu.RLock()
	shells = len(r.shellSessions)
	r.shellMu.RUnlock()
	r.logMu.RLock()
	logs = len(r.logSessions)
	r.logMu.RUnlock()
	r.fileMu.RLock()
	files = len(r.fileOps)
	r.fileMu.RUnlock()

	if shells != 0 || logs != 0 || files != 0 {
		t.Errorf("after cleanup: shells=%d, logs=%d, files=%d", shells, logs, files)
	}
}

func TestCleanupStaleFileOps(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)

	r.fileMu.Lock()
	r.fileOps["stale-1"] = &fileOp{
		ClientID:   "node-1",
		DashConnID: "dash-1",
		Type:       "put",
		RequestID:  "stale-1",
		StartedAt:  time.Now().Add(-10 * time.Minute),
		LastSeenAt: time.Now().Add(-10 * time.Minute),
	}
	r.fileOps["fresh-1"] = &fileOp{
		ClientID:   "node-1",
		DashConnID: "dash-1",
		Type:       "put",
		RequestID:  "fresh-1",
		StartedAt:  time.Now(),
		LastSeenAt: time.Now(),
	}
	r.fileMu.Unlock()

	r.CleanupStaleFileOps()

	r.fileMu.RLock()
	_, hasStale := r.fileOps["stale-1"]
	_, hasFresh := r.fileOps["fresh-1"]
	r.fileMu.RUnlock()

	if hasStale {
		t.Error("stale op should have been cleaned up")
	}
	if !hasFresh {
		t.Error("fresh op should still exist")
	}
}

// --- Docker/Swarm relay tests ---

func TestDockerDashboardEvent_ForwardsToAgent(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("swarm_info_request", map[string]any{
		"clientId": "node-1",
	}))

	dispatched := md.findSent("dash-1", "swarm_info_request_dispatched")
	if dispatched == nil {
		t.Fatal("expected swarm_info_request_dispatched to be sent to dashboard")
	}
	if dispatched.Data["clientId"] != "node-1" {
		t.Errorf("clientId = %v", dispatched.Data["clientId"])
	}
}

func TestDockerDashboardEvent_ClientOffline(t *testing.T) {
	r, md, _ := testRelay(t)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("swarm_info_request", map[string]any{
		"clientId": "offline-node",
	}))

	errMsg := md.findSent("dash-1", "docker_error")
	if errMsg == nil {
		t.Fatal("expected docker_error for offline client")
	}
	if errMsg.Data["error"] != "client offline" {
		t.Errorf("error = %v", errMsg.Data["error"])
	}
}

func TestDockerDashboardEvent_MissingClientId(t *testing.T) {
	r, md, _ := testRelay(t)
	dc := newMockDC("dash-1")

	r.HandleDashboardEvent(dc, makeMsg("swarm_init_request", map[string]any{}))

	errMsg := md.findSent("dash-1", "docker_error")
	if errMsg == nil {
		t.Fatal("expected docker_error for missing clientId")
	}
	if errMsg.Data["error"] != "clientId required" {
		t.Errorf("error = %v", errMsg.Data["error"])
	}
}

func TestDockerAgentResponse_BroadcastsToDashboards(t *testing.T) {
	r, md, _ := testRelay(t)

	events := []string{
		"swarm_info_response",
		"swarm_init_result",
		"swarm_join_result",
		"swarm_leave_result",
		"swarm_node_list_response",
		"swarm_service_list_response",
		"swarm_network_list_response",
		"swarm_stack_list_response",
	}

	for _, event := range events {
		r.HandleAgentEvent("node-1", makeMsg(event, map[string]any{
			"success": true,
		}))

		found := md.findBroadcast(event)
		if found == nil {
			t.Errorf("expected broadcast of %q", event)
			continue
		}
		if found.Data["clientId"] != "node-1" {
			t.Errorf("%s: clientId = %v, want node-1", event, found.Data["clientId"])
		}
	}
}

func TestDockerDashboardEvent_AllEventTypes(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)
	dc := newMockDC("dash-1")

	events := []string{
		"swarm_info_request",
		"swarm_init_request",
		"swarm_join_request",
		"swarm_leave_request",
		"swarm_node_list_request",
		"swarm_service_list_request",
		"swarm_service_logs_request",
		"swarm_network_list_request",
		"swarm_stack_list_request",
	}

	for _, event := range events {
		r.HandleDashboardEvent(dc, makeMsg(event, map[string]any{
			"clientId": "node-1",
		}))

		dispatched := md.findSent("dash-1", event+"_dispatched")
		if dispatched == nil {
			t.Errorf("expected %s_dispatched to be sent", event)
		}
	}
}

// /ws/dashboard delivers the same capabilities as /api/server/*, so a
// non-admin session must not be able to open a root shell, run a command, or
// mutate the filesystem on a managed machine through it.
func TestDashboardEvent_NonAdminDeniedPrivilegedEvents(t *testing.T) {
	privileged := []string{
		"shell_start", "start_shell", "shell_input", "shell_resize", "shell_close",
		"shell_attach", "shell_detach", "shell_list",
		"exec_request", "exec_cancel",
		"dir_list_request",
		"file_get_request", "file_put_start", "file_put_chunk", "file_put_finish",
		"file_delete_request", "file_chmod_request", "file_mkdir_request",
		"file_rename_request",
		"switch_variant", "kiosk_set", "kiosk_save_layout",
		"swarm_init_request", "swarm_join_request", "swarm_leave_request",
	}

	for _, event := range privileged {
		t.Run(event, func(t *testing.T) {
			r, md, store := testRelay(t)
			store.AddClient("node-1", nil)
			dc := newMockNonAdminDC("dash-1")

			r.HandleDashboardEvent(dc, makeMsg(event, map[string]any{
				"clientId": "node-1", "sessionId": "s1",
				"command": "id", "path": "/etc/passwd", "requestId": "r1",
			}))

			if md.findSent("dash-1", "error") == nil {
				t.Errorf("%s: no error returned to a non-admin dashboard", event)
			}
			r.shellMu.RLock()
			shells := len(r.shellSessions)
			r.shellMu.RUnlock()
			if shells != 0 {
				t.Errorf("%s: opened %d shell session(s) for a non-admin", event, shells)
			}
		})
	}
}

// Read-only events stay usable by a non-admin.
func TestDashboardEvent_NonAdminAllowedReadOnlyEvents(t *testing.T) {
	for _, event := range []string{"log_tail_start", "log_tail_stop"} {
		t.Run(event, func(t *testing.T) {
			r, md, store := testRelay(t)
			store.AddClient("node-1", nil)

			r.HandleDashboardEvent(newMockNonAdminDC("dash-1"), makeMsg(event, map[string]any{
				"clientId": "node-1", "path": "/tmp", "requestId": "r1", "lines": 10,
			}))

			if sent := md.findSent("dash-1", "error"); sent != nil {
				if m := toMap(sent.Data); m["error"] == "forbidden: admin role required" {
					t.Errorf("%s was admin-gated; read-only events must stay available", event)
				}
			}
		})
	}
}

// Deny-by-default: an unclassified event is treated as privileged.
func TestDashboardEvent_UnknownEventIsPrivileged(t *testing.T) {
	r, md, store := testRelay(t)
	store.AddClient("node-1", nil)

	r.HandleDashboardEvent(newMockNonAdminDC("dash-1"),
		makeMsg("some_future_event", map[string]any{"clientId": "node-1"}))

	if md.findSent("dash-1", "error") == nil {
		t.Error("unclassified event was not denied for a non-admin; want deny-by-default")
	}
}

// An admin is unaffected by the gate.
func TestDashboardEvent_AdminRetainsPrivilegedEvents(t *testing.T) {
	r, _, store := testRelay(t)
	store.AddClient("node-1", nil)

	r.HandleDashboardEvent(newMockDC("dash-1"), makeMsg("shell_start", map[string]any{"clientId": "node-1"}))

	r.shellMu.RLock()
	shells := len(r.shellSessions)
	r.shellMu.RUnlock()
	if shells != 1 {
		t.Errorf("admin shell sessions = %d, want 1", shells)
	}
}

// The audit record for a privileged event is produced by the gate rather than
// by individual handlers, and covers denied attempts as well as allowed ones.
func TestDashboardEvent_AuditsAtTheGate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	al, err := audit.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer al.Close()

	r, _, store := testRelay(t)
	r.SetAudit(al)
	store.AddClient("node-1", nil)

	r.HandleDashboardEvent(newMockDC("dash-1"),
		makeMsg("shell_start", map[string]any{"clientId": "node-1"}))
	r.HandleDashboardEvent(newMockNonAdminDC("dash-2"),
		makeMsg("exec_request", map[string]any{"clientId": "node-1", "command": "id"}))
	// Read-only traffic stays out of the trail.
	r.HandleDashboardEvent(newMockNonAdminDC("dash-2"),
		makeMsg("log_tail_start", map[string]any{"clientId": "node-1", "path": "/tmp", "lines": 10}))

	events, err := audit.Read(path, 0)
	if err != nil {
		t.Fatal(err)
	}

	var allowed, denied, readOnly int
	for _, e := range events {
		switch {
		case e.Type == audit.TypePrivilegedEvent && e.Action == "shell_start":
			allowed++
			if e.Actor != "test-user" || e.ClientID != "node-1" {
				t.Errorf("allowed record missing attribution: %+v", e)
			}
		case e.Type == audit.TypeEventDenied && e.Action == "exec_request":
			denied++
			if e.Actor != "member-user" {
				t.Errorf("denied record missing attribution: %+v", e)
			}
		case e.Action == "log_tail_start":
			readOnly++
		}
	}
	if allowed != 1 {
		t.Errorf("allowed privileged events recorded = %d, want 1", allowed)
	}
	if denied != 1 {
		t.Errorf("denied privileged events recorded = %d, want 1", denied)
	}
	if readOnly != 0 {
		t.Errorf("read-only event was recorded %d time(s); want 0", readOnly)
	}
	if res := audit.Verify(events); !res.Valid {
		t.Errorf("audit chain invalid: %+v", res)
	}
}

// Shell input and file contents must not be copied into the audit trail.
func TestDashboardEvent_AuditDoesNotRecordPayloadBodies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	al, _ := audit.Open(path)
	defer al.Close()

	r, _, store := testRelay(t)
	r.SetAudit(al)
	store.AddClient("node-1", nil)

	r.HandleDashboardEvent(newMockDC("dash-1"), makeMsg("file_put_chunk", map[string]any{
		"clientId": "node-1", "path": "/tmp/x", "data": "SUPER-SECRET-CONTENT",
	}))

	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "SUPER-SECRET-CONTENT") {
		t.Error("audit trail captured a payload body; it must record metadata only")
	}
	if !strings.Contains(string(raw), "/tmp/x") {
		t.Error("audit trail should still record the path acted upon")
	}
}

func TestDashboardEvent_AuditCountsKeystrokes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	al, err := audit.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r, _, store := testRelay(t)
	r.SetAudit(al)
	store.AddClient("node-1", nil)
	dc := person("ada-sub", "dash-1")
	type sent struct {
		event string
		field string
		times int
	}
	for _, s := range []sent{
		{"shell_attach", "session", 2}, {"shell_input", "session", 50}, {"shell_resize", "session", 5},
		{"file_put_chunk", "requestId", 7}, {"file_patch_chunk", "requestId", 9}, {"shell_close", "session", 1},
	} {
		for range s.times {
			r.HandleDashboardEvent(dc, makeMsg(s.event, map[string]any{"clientId": "node-1", s.field: "it"}))
		}
	}
	if err := al.Close(); err != nil {
		t.Fatal(err)
	}
	events, err := audit.Read(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	records, total := map[string]int{}, map[string]float64{}
	for _, e := range events {
		if e.Type != audit.TypePrivilegedEvent {
			continue
		}
		records[e.Action]++
		if count, ok := e.Detail["count"].(float64); ok {
			total[e.Action] += count
		} else {
			total[e.Action]++
		}
		if e.Actor != "ada-sub" || e.ClientID != "node-1" || (e.Detail["session"] != "it" && e.Detail["requestId"] != "it") {
			t.Errorf("the record doesn't say who did what: %+v", e)
		}
	}
	want := map[string]int{
		"shell_attach": 2, "shell_input": 2, "shell_resize": 2, "file_put_chunk": 2, "file_patch_chunk": 2, "shell_close": 1,
	}
	if !maps.Equal(records, want) {
		t.Errorf("records = %v, want %v", records, want)
	}
	if total["shell_input"] != 50 || total["shell_resize"] != 5 || total["file_put_chunk"] != 7 || total["file_patch_chunk"] != 9 {
		t.Errorf("accounted for %v", total)
	}
}
