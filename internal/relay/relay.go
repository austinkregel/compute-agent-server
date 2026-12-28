package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/database"
	"github.com/austinkregel/compute-agent-server/internal/state"
	"github.com/austinkregel/compute-agent-server/internal/ws"
	"github.com/austinkregel/compute-agent/pkg/logging"
)

// isoMillis matches JavaScript's Date.toISOString() output (with milliseconds).
const isoMillis = "2006-01-02T15:04:05.000Z"

func nowISO() string {
	return time.Now().UTC().Format(isoMillis)
}

// auditDetail extracts the fields recorded for a privileged event. It is an
// allowlist rather than a payload dump: file contents and shell input pass
// through here and must not be written to the log.
func auditDetail(event string, data map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"path", "command", "session", "sessionId", "user", "requestId", "variant", "mode", "newPath"} {
		if v, ok := data[k]; ok {
			if s, isStr := v.(string); isStr && len(s) > 512 {
				s = s[:512] + "…"
				out[k] = s
				continue
			}
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// DashSender abstracts the dashboard message sending operations.
// Satisfied by *ws.DashboardHandler and by test mocks.
type DashSender interface {
	Broadcast(event string, data any)
	SendTo(connID string, event string, data any) bool
}

// Relay bridges dashboard events to agents and routes agent responses back.
type Relay struct {
	store *state.Store
	log   *logging.Logger

	// audit records privileged dashboard events at the authorization gate.
	// Nil disables recording.
	audit *audit.Logger

	dash DashSender

	// Shell sessions: sessionID → shellSession
	shellMu       sync.RWMutex
	shellSessions map[string]*shellSession
	// Lists of login terminals asked for: our requestID → who asked
	shellLists map[string]shellListRequest

	// Log tail sessions: sessionID → logTailSession
	logMu       sync.RWMutex
	logSessions map[string]*logTailSession

	// Pending file ops: requestID → fileOp
	fileMu  sync.RWMutex
	fileOps map[string]*fileOp

	// Pending cron/admin results: token → channel for synchronous wait
	pendingMu      sync.Mutex
	pendingResults map[pendingKey]chan adminResult

	// Generic pending responses: token → channel for arbitrary JSON results
	genericMu      sync.Mutex
	genericPending map[pendingKey]chan map[string]any

	// sms persists SMS threads/messages (nil until SetSMSStore is called —
	// only wired when the server has a working database connection).
	sms *database.SMSStore
}

// SetSMSStore wires SMS persistence. Nil-safe to skip calling: sms_received
// events are simply broadcast without being persisted if unset.
func (r *Relay) SetSMSStore(store *database.SMSStore) {
	r.sms = store
}

type shellSession struct {
	ClientID   string
	DashConnID string // dashboard connection that owns this session
	CreatedAt  time.Time

	// Login is set for a login terminal. The agent keeps those going on their own, so a
	// lost connection on either side only detaches them: the person who opened one, Owner,
	// comes back to it with shell_attach.
	Login bool
	Owner string
}

type logTailSession struct {
	ClientID   string
	DashConnID string
	Lines      int
	CreatedAt  time.Time
}

type fileOp struct {
	ClientID   string
	DashConnID string
	Type       string // list, get, put, patch, delete, chmod, mkdir, rename
	RequestID  string
	StartedAt  time.Time
	LastSeenAt time.Time
	// Finishing marks a put whose file_put_finish has been relayed to the agent.
	// A put emits two file_put_result frames — an accept (after start) and a
	// final (after finish) — so the op must survive the accept and only be
	// retired on the final/error frame.
	Finishing bool
}

type adminResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// pendingKey is what a result is waited for by: only the machine that was asked can answer.
type pendingKey struct{ clientID, token string }

// RegisterPendingResult creates a channel that will receive the admin_result
// of this machine that matches the given token. Caller must call
// UnregisterPendingResult when done.
func (r *Relay) RegisterPendingResult(clientID, token string) <-chan adminResult {
	ch := make(chan adminResult, 1)
	r.pendingMu.Lock()
	r.pendingResults[pendingKey{clientID, token}] = ch
	r.pendingMu.Unlock()
	return ch
}

// UnregisterPendingResult removes a pending result channel.
func (r *Relay) UnregisterPendingResult(clientID, token string) {
	r.pendingMu.Lock()
	delete(r.pendingResults, pendingKey{clientID, token})
	r.pendingMu.Unlock()
}

// RegisterGenericPending creates a channel for receiving an arbitrary JSON
// response of this machine keyed by token. Caller must call
// UnregisterGenericPending when done.
func (r *Relay) RegisterGenericPending(clientID, token string) <-chan map[string]any {
	ch := make(chan map[string]any, 1)
	r.genericMu.Lock()
	r.genericPending[pendingKey{clientID, token}] = ch
	r.genericMu.Unlock()
	return ch
}

// UnregisterGenericPending removes a generic pending channel.
func (r *Relay) UnregisterGenericPending(clientID, token string) {
	r.genericMu.Lock()
	delete(r.genericPending, pendingKey{clientID, token})
	r.genericMu.Unlock()
}

// ResolveGenericPending delivers a machine's response to a waiting generic pending channel.
func (r *Relay) ResolveGenericPending(clientID, token string, data map[string]any) bool {
	r.genericMu.Lock()
	ch, ok := r.genericPending[pendingKey{clientID, token}]
	r.genericMu.Unlock()
	if ok {
		select {
		case ch <- data:
		default:
		}
	}
	return ok
}

// New creates a new Relay instance.
// SetAudit attaches the audit logger. Called during server wiring.
func (r *Relay) SetAudit(a *audit.Logger) { r.audit = a }

// sendAs forwards a command to an agent attributed to the person behind the
// dashboard session. Handlers acting on a user's instruction use this rather
// than ws.SendSignedCommand so the agent's own logs record who caused it.
func (r *Relay) sendAs(dc *ws.DashboardConn, clientID, event string, payload any) bool {
	return ws.SendSignedCommandAs(r.store, clientID, event, payload, actorOf(dc), r.log)
}

// actorOf resolves the principal for a dashboard session. A session with no
// resolved user is attributed to the control plane rather than left blank.
func actorOf(dc *ws.DashboardConn) string {
	if dc == nil || dc.User == nil || dc.User.Sub == "" {
		return ws.ActorSystem
	}
	return dc.User.Sub
}

func New(store *state.Store, log *logging.Logger, dash DashSender) *Relay {
	return &Relay{
		store:          store,
		log:            log,
		dash:           dash,
		shellSessions:  make(map[string]*shellSession),
		shellLists:     make(map[string]shellListRequest),
		logSessions:    make(map[string]*logTailSession),
		fileOps:        make(map[string]*fileOp),
		pendingResults: make(map[pendingKey]chan adminResult),
		genericPending: make(map[pendingKey]chan map[string]any),
	}
}

// unprivilegedDashboardEvents is the closed set of dashboard events any
// authenticated user may send. Everything else requires the admin role.
//
// It is an allowlist of harmless events rather than a denylist of dangerous
// ones, so an event type added later is privileged until classified otherwise.
// The events routed here reach an agent as root: shell_start opens a PTY,
// exec_request runs a command, the file_* events write and delete on the
// managed machine. They deliver the same capabilities as /api/server/*, so
// gating the REST API alone leaves that gate bypassable.
var unprivilegedDashboardEvents = map[string]bool{
	// Read-only inspection of an agent's logs.
	"log_tail_start": true,
	"log_tail_stop":  true,

	// Kiosk layout reads.
	"kiosk_get_layouts": true,

	// Version reporting.
	"check_updates_request": true,

	// Docker/Swarm read-only inventory. The mutating swarm_init/join/leave
	// events are absent, as are SMS reads: /api/client/{id}/sms/* is
	// admin-gated, and exempting them here would reopen that over the
	// WebSocket.
	"swarm_info_request":         true,
	"swarm_node_list_request":    true,
	"swarm_service_list_request": true,
	"swarm_service_logs_request": true,
	"swarm_network_list_request": true,
	"swarm_stack_list_request":   true,
}

// repeatedDashboardEvents come once per keystroke or per part of a file. The audit log
// counts them instead of having a record for each. The value is the field that names what
// they belong to. The events that open and end it are recorded one by one.
var repeatedDashboardEvents = map[string]string{
	"shell_input":      "session",
	"shell_resize":     "session",
	"file_put_chunk":   "requestId",
	"file_patch_chunk": "requestId",
}

// authorizeDashboardEvent reports whether dc may send this event, emitting an
// error back to the dashboard and an audit line when it may not.
func (r *Relay) authorizeDashboardEvent(dc *ws.DashboardConn, event string, data map[string]any) bool {
	sub, name := "", ""
	var groups []string
	if dc.User != nil {
		sub, name, groups = dc.User.Sub, dc.User.Email, dc.User.Groups
	}
	clientID, _ := data["clientId"].(string)

	if dc.IsAdmin || unprivilegedDashboardEvents[event] {
		// Only privileged events are recorded; read-only inventory polling
		// would swamp the log.
		if r.audit != nil && !unprivilegedDashboardEvents[event] {
			record := audit.Event{
				Type:      audit.TypePrivilegedEvent,
				Outcome:   audit.OutcomeAllow,
				Actor:     sub,
				ActorName: name,
				Groups:    groups,
				ClientID:  clientID,
				Action:    event,
				Detail:    auditDetail(event, data),
			}
			if belongsTo, repeated := repeatedDashboardEvents[event]; repeated {
				r.audit.EmitRepeated(record, str(data, belongsTo))
			} else {
				r.audit.EmitAccess(record)
			}
		}
		return true
	}

	r.log.Warn("dashboard event denied: admin role required",
		"event", event, "sub", sub, "connId", dc.ID)
	if r.audit != nil {
		r.audit.EmitAccess(audit.Event{
			Type:      audit.TypeEventDenied,
			Outcome:   audit.OutcomeDeny,
			Actor:     sub,
			ActorName: name,
			Groups:    groups,
			ClientID:  clientID,
			Action:    event,
		})
	}
	r.dash.SendTo(dc.ID, "error", map[string]any{
		"event": event,
		"error": "forbidden: admin role required",
	})
	return false
}

// HandleDashboardEvent processes an event from a dashboard connection.
func (r *Relay) HandleDashboardEvent(dc *ws.DashboardConn, msg *ws.Message) {
	var data map[string]any
	json.Unmarshal(msg.Data, &data)

	if !r.authorizeDashboardEvent(dc, msg.Event, data) {
		return
	}

	switch msg.Event {
	// Shell
	case "shell_start", "start_shell":
		r.handleShellStart(dc, data)
	case "shell_attach":
		r.handleShellAttach(dc, data)
	case "shell_detach":
		r.handleShellDetach(dc, data)
	case "shell_list":
		r.handleShellList(dc, data)
	case "shell_input":
		r.handleShellInput(dc, data)
	case "shell_resize":
		r.handleShellResize(dc, data)
	case "shell_close", "close_shell":
		r.handleShellClose(dc, data)

	// Log tail
	case "log_tail_start":
		r.handleLogTailStart(dc, data)
	case "log_tail_stop":
		r.handleLogTailStop(dc, data)

	// File ops
	case "dir_list_request":
		r.handleDirListRequest(dc, data)
	case "file_get_request":
		r.handleFileGetRequest(dc, data)
	case "file_put_start":
		r.handleFilePutStart(dc, data)
	case "file_put_chunk", "file_put_finish":
		r.handleFilePutNext(dc, msg.Event, data)
	case "file_patch_start":
		r.handleFilePatchStart(dc, data)
	case "file_patch_chunk", "file_patch_finish":
		r.handleFilePatchNext(dc, msg.Event, data)
	case "file_delete_request":
		r.handleFileDeleteRequest(dc, data)
	case "file_chmod_request":
		r.handleFileChmodRequest(dc, data)
	case "file_mkdir_request":
		r.handleFileMkdirRequest(dc, data)
	case "file_rename_request":
		r.handleFileRenameRequest(dc, data)

	// Generic command exec
	case "exec_request":
		r.handleExecRequest(dc, data)
	case "exec_cancel":
		r.handleExecCancel(dc, data)

	// Kiosk
	case "kiosk_set":
		r.handleKioskSet(dc, data)
	case "kiosk_save_layout":
		r.handleKioskSaveLayout(dc, data)
	case "kiosk_get_layouts":
		r.handleKioskGetLayouts(dc, data)

	// Variant
	case "switch_variant":
		r.handleSwitchVariant(dc, data)

	// Update check
	case "check_updates_request":
		r.handleCheckUpdates(dc, data)

	// Docker / Swarm monitoring + cluster membership (forward to agent).
	// Read-only reporting plus swarm join/leave; stack/service/network/node
	// mutation is owned by a separate management tool, so those events are
	// no longer forwarded (agents no longer handle them).
	case "swarm_info_request",
		"swarm_init_request",
		"swarm_join_request",
		"swarm_leave_request",
		"swarm_node_list_request",
		"swarm_service_list_request",
		"swarm_service_logs_request",
		"swarm_network_list_request",
		"swarm_stack_list_request":
		r.handleDockerDashboardEvent(dc, msg.Event, data)
	}
}

// HandleAgentEvent processes an event from an agent connection.
func (r *Relay) HandleAgentEvent(clientID string, msg *ws.Message) {
	var data map[string]any
	json.Unmarshal(msg.Data, &data)

	switch msg.Event {
	// Shell
	case "shell_attached":
		r.handleShellAttached(clientID, data)
	case "shell_list_result":
		r.handleShellListResult(clientID, data)
	case "shell_output":
		r.handleShellOutput(clientID, data)
	case "shell_closed":
		r.handleShellClosed(clientID, data)

	// Log tail
	case "log_tail_output":
		r.handleLogTailOutput(clientID, data)
	case "log_tail_closed":
		r.handleLogTailClosed(clientID, data)

	// File ops
	case "dir_list_response":
		r.handleDirListResponse(clientID, data)
	case "file_get_chunk":
		r.handleFileGetChunk(clientID, data)
	case "file_get_result":
		r.handleFileGetResult(clientID, data)
	case "file_put_result":
		r.handleFilePutResult(clientID, data)
	case "file_patch_ready", "file_patch_result":
		r.handleFilePatchAnswer(clientID, msg.Event, data)
	case "file_delete_result":
		r.handleFileDeleteResult(clientID, data)
	case "file_chmod_result":
		r.handleFileChmodResult(clientID, data)
	case "file_mkdir_result":
		r.handleFileMkdirResult(clientID, data)
	case "file_rename_result":
		r.handleFileRenameResult(clientID, data)

	// Generic command exec
	case "exec_result":
		r.handleExecResult(clientID, data)

	// Kiosk
	case "kiosk_status":
		r.handleKioskStatus(clientID, data)
	case "kiosk_layout_saved":
		r.dash.Broadcast("kiosk_layout_saved", mergeClientID(clientID, data))
	case "kiosk_layouts":
		r.dash.Broadcast("kiosk_layouts", mergeClientID(clientID, data))

	// Variant
	case "variant_status":
		r.handleVariantStatus(clientID, data)
	case "variant_switch_result":
		r.handleVariantSwitchResult(clientID, data)

	// Update check
	case "agent_update_result":
		r.handleAgentUpdateResult(clientID, data)

	// Admin command result
	case "admin_result":
		r.handleAdminResult(clientID, data)

	// Keys sync
	case "keys_sync_result":
		r.handleKeysSyncResult(clientID, data)

	// Legacy shell exit (normalize to shell_closed)
	case "shell_exit":
		r.handleShellExit(clientID, data)

	// Network status (update last pong timestamp)
	case "net_status":
		r.handleNetStatus(clientID, data)

	// Docker / Swarm responses (broadcast to dashboards)
	case "swarm_info_response",
		"swarm_init_result",
		"swarm_join_result",
		"swarm_leave_result",
		"swarm_node_update_result",
		"swarm_node_list_response",
		"swarm_service_list_response",
		"swarm_service_create_result",
		"swarm_service_update_result",
		"swarm_service_remove_result",
		"swarm_service_logs_response",
		"swarm_network_list_response",
		"swarm_network_create_result",
		"swarm_network_remove_result",
		"swarm_stack_list_response",
		"swarm_stack_remove_result":
		r.dash.Broadcast(msg.Event, mergeClientID(clientID, data))

	// Compose import responses: resolve pending REST request if token matches,
	// otherwise broadcast to dashboards
	case "compose_scan_response", "compose_parse_response":
		merged := mergeClientID(clientID, data)
		if token, ok := data["token"].(string); ok && token != "" {
			if r.ResolveGenericPending(clientID, token, merged) {
				return
			}
		}
		r.dash.Broadcast(msg.Event, merged)

	// Stack deployment results
	case "stack_deploy_result", "stack_stop_result", "stack_status_response":
		merged := mergeClientID(clientID, data)
		if token, ok := data["token"].(string); ok && token != "" {
			r.ResolveGenericPending(clientID, token, merged)
		}
		r.dash.Broadcast(msg.Event, merged)

	// Container lifecycle events from managed containers
	case "container_event":
		r.dash.Broadcast("container_event", mergeClientID(clientID, data))

	// Container inventory response
	case "container_inventory_response":
		merged := mergeClientID(clientID, data)
		if token, ok := data["token"].(string); ok && token != "" {
			r.ResolveGenericPending(clientID, token, merged)
		}
		r.dash.Broadcast(msg.Event, merged)

	// Container metrics (per-container CPU/mem)
	case "container_metrics":
		r.dash.Broadcast("container_metrics", mergeClientID(clientID, data))

	// Container log responses
	case "container_logs_response", "container_logs_error":
		merged := mergeClientID(clientID, data)
		if token, ok := data["token"].(string); ok && token != "" {
			r.ResolveGenericPending(clientID, token, merged)
		}
		r.dash.Broadcast(msg.Event, merged)

	// Incoming SMS pushed live from the companion app. Persisted here (not by
	// the REST layer, since there's no REST request in flight for a push) and
	// then broadcast so any open dashboard updates immediately.
	case "sms_received":
		r.handleSMSReceived(clientID, data)

	// Outbound send result: the REST handler that issued sms_send already has
	// (to, body) in scope and does its own persistence before responding, so
	// this just resolves that pending request and mirrors it to other
	// dashboards that might have the same thread open.
	case "sms_send_result":
		merged := mergeClientID(clientID, data)
		if token, ok := data["token"].(string); ok && token != "" {
			r.ResolveGenericPending(clientID, token, merged)
		}
		r.dash.Broadcast(msg.Event, merged)

	// Reserved for M2's reconnect-reconciliation flow (pulling full thread/
	// message history from the phone's native SMS store) — no REST caller
	// registers a pending token for these yet, so today this only reaches
	// dashboards that happen to be listening for it directly.
	case "sms_thread_response", "sms_messages_response":
		merged := mergeClientID(clientID, data)
		if token, ok := data["token"].(string); ok && token != "" {
			r.ResolveGenericPending(clientID, token, merged)
		}
		r.dash.Broadcast(msg.Event, merged)
	}
}

// handleSMSReceived persists an incoming SMS (if a database is configured)
// and broadcasts it to dashboards either way — persistence is best-effort,
// never a reason to drop the live notification.
func (r *Relay) handleSMSReceived(clientID string, data map[string]any) {
	address, _ := data["address"].(string)
	body, _ := data["body"].(string)
	tsRaw, _ := data["ts"].(float64)

	ts := time.Now().UTC()
	if tsRaw > 0 {
		ts = time.UnixMilli(int64(tsRaw)).UTC()
	}

	if r.sms != nil && address != "" {
		threadID, err := r.sms.UpsertThread(clientID, address, body, ts, true)
		if err != nil {
			r.log.Warn("failed to upsert sms thread", "clientId", clientID, "error", err)
		} else {
			// Companion pushes for incoming SMS don't carry a messageId (unlike
			// sends, which get one from the companion's SmsManager call), so
			// derive a stable dedup key from the message's own content —
			// a redelivered push for the exact same message becomes a no-op
			// instead of a duplicate row.
			remoteID := smsInboundDedupKey(clientID, address, body, ts)
			if _, err := r.sms.InsertMessage(clientID, threadID, remoteID, address, "in", body, "received", ts); err != nil {
				r.log.Warn("failed to persist incoming sms", "clientId", clientID, "error", err)
			}
		}
	}

	r.dash.Broadcast("sms_received", mergeClientID(clientID, data))
}

// smsInboundDedupKey derives a stable identifier for an incoming SMS that
// didn't arrive with its own message ID.
func smsInboundDedupKey(clientID, address, body string, ts time.Time) string {
	h := sha256.Sum256([]byte(clientID + "|" + address + "|" + body + "|" + ts.Format(time.RFC3339Nano)))
	return "in-" + hex.EncodeToString(h[:16])
}

// CleanupDashboard removes all sessions owned by a disconnected dashboard.
func (r *Relay) CleanupDashboard(dc *ws.DashboardConn) {
	connID := dc.ID

	// Close shell sessions
	r.shellMu.Lock()
	for sessionID, sess := range r.shellSessions {
		if sess.DashConnID == connID {
			// Disconnect-driven cleanup, not a user instruction: attributed to
			// the control plane rather than to the departed user.
			event := "shell_close"
			if sess.Login {
				event = "shell_detach"
			}
			ws.SendSignedCommand(r.store, sess.ClientID, event,
				map[string]any{"session": sessionID}, r.log)
			delete(r.shellSessions, sessionID)
		}
	}
	for requestID, list := range r.shellLists {
		if list.DashConnID == connID {
			delete(r.shellLists, requestID)
		}
	}
	r.shellMu.Unlock()

	// Stop log tail sessions
	r.logMu.Lock()
	for sessionID, sess := range r.logSessions {
		if sess.DashConnID == connID {
			ws.SendSignedCommand(r.store, sess.ClientID, "log_tail_stop",
				map[string]any{"session": sessionID}, r.log)
			delete(r.logSessions, sessionID)
		}
	}
	r.logMu.Unlock()

	// Clean up pending file ops
	r.fileMu.Lock()
	for reqID, op := range r.fileOps {
		if op.DashConnID == connID {
			delete(r.fileOps, reqID)
		}
	}
	r.fileMu.Unlock()
}

// CleanupStaleFileOps removes file operations older than 5 minutes.
func (r *Relay) CleanupStaleFileOps() {
	threshold := time.Now().Add(-5 * time.Minute)
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	for reqID, op := range r.fileOps {
		if op.LastSeenAt.Before(threshold) {
			r.log.Info("cleaning stale file op", "requestId", reqID, "type", op.Type)
			delete(r.fileOps, reqID)
		}
	}
}

// --- Shell handlers ---

func (r *Relay) handleShellStart(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if clientID == "" {
		r.dash.SendTo(dc.ID, "shell_error", map[string]any{"message": "clientId required"})
		return
	}
	if why := r.unavailable(clientID, "shell_start"); why != "" {
		r.dash.SendTo(dc.ID, "shell_error", map[string]any{"message": why, "clientId": clientID})
		return
	}

	// With a user, a terminal on the machine's own login program for that account. An agent
	// that doesn't know of those would ignore the name and open its own shell, as root.
	user := str(data, "user")
	if _, named := data["user"]; named {
		refusal := ""
		if user == "" {
			refusal = "user must be the name of an account"
		} else if login, ok := r.capability(clientID, "login"); !ok {
			refusal = "this machine's agent has not reported login terminals; it may need an update"
		} else if login.State != "enabled" {
			refusal = login.Detail
		}
		if refusal != "" {
			r.dash.SendTo(dc.ID, "shell_error", map[string]any{"message": refusal, "clientId": clientID})
			return
		}
	}

	sessionID := uuid.NewString()

	r.shellMu.Lock()
	r.shellSessions[sessionID] = &shellSession{
		ClientID:   clientID,
		DashConnID: dc.ID,
		CreatedAt:  time.Now(),
		Login:      user != "",
		Owner:      actorOf(dc),
	}
	r.shellMu.Unlock()

	start := map[string]any{"session": sessionID}
	started := map[string]any{"session": sessionID, "clientId": clientID}
	if user != "" {
		start["user"] = user
		started["user"] = user
	}
	r.sendAs(dc, clientID, "shell_start", start)
	r.dash.SendTo(dc.ID, "shell_started", started)
}

// unavailable says why a machine can't be sent a command now, or "".
func (r *Relay) unavailable(clientID, event string) string {
	why := ws.Refusal(r.store, clientID, event)
	if why == ws.Offline {
		return "Client offline"
	}
	return why
}

// capability returns what an agent last reported about one of its capabilities.
func (r *Relay) capability(clientID, name string) (state.CapabilityInfo, bool) {
	entry := r.store.GetClient(clientID)
	if entry == nil {
		return state.CapabilityInfo{}, false
	}
	entry.Mu.Lock()
	defer entry.Mu.Unlock()
	info, ok := entry.Capabilities[name]
	return info, ok
}

// handleShellAttach goes on with a login terminal after a lost connection, or on another
// dashboard connection of the same person. This server may have been restarted since and
// know nothing of it: the agent does, and has the last word on whose it is.
func (r *Relay) handleShellAttach(dc *ws.DashboardConn, data map[string]any) {
	clientID, sessionID := str(data, "clientId"), str(data, "session")
	refuse := func(message string) {
		r.dash.SendTo(dc.ID, "shell_error", map[string]any{"message": message, "clientId": clientID, "session": sessionID})
	}
	if clientID == "" || sessionID == "" {
		refuse("clientId and session required")
		return
	}
	if why := r.unavailable(clientID, "shell_attach"); why != "" {
		refuse(why)
		return
	}
	owner := actorOf(dc)

	r.shellMu.Lock()
	old, known := r.shellSessions[sessionID]
	if known && (!old.Login || old.Owner != owner || old.ClientID != clientID) {
		r.shellMu.Unlock()
		refuse("Invalid session")
		return
	}
	r.shellSessions[sessionID] = &shellSession{
		ClientID:   clientID,
		DashConnID: dc.ID,
		CreatedAt:  time.Now(),
		Login:      true,
		Owner:      owner,
	}
	r.shellMu.Unlock()

	if known && old.DashConnID != dc.ID {
		r.sendDetached(old.DashConnID, clientID, sessionID, "opened elsewhere")
	}
	offset, _ := data["offset"].(float64)
	r.sendAs(dc, clientID, "shell_attach",
		map[string]any{"session": sessionID, "offset": int64(offset)})
}

func (r *Relay) handleShellDetach(dc *ws.DashboardConn, data map[string]any) {
	sessionID := str(data, "session")
	r.shellMu.Lock()
	sess, ok := r.shellSessions[sessionID]
	ok = ok && sess.Login && sess.DashConnID == dc.ID
	if ok {
		delete(r.shellSessions, sessionID)
	}
	r.shellMu.Unlock()
	if !ok {
		return
	}
	r.sendAs(dc, sess.ClientID, "shell_detach", map[string]any{"session": sessionID})
	r.sendDetached(dc.ID, sess.ClientID, sessionID, "detached")
}

func (r *Relay) sendDetached(connID, clientID, sessionID, reason string) {
	r.dash.SendTo(connID, "shell_detached", map[string]any{
		"clientId": clientID, "session": sessionID, "reason": reason,
	})
}

// DetachTerminals is called when an agent's connection begins or ends. The agent has let go
// of its login terminals then, and waits to be asked for each again.
func (r *Relay) DetachTerminals(clientID string) {
	detached := map[string]string{} // sessionID → connID
	r.shellMu.Lock()
	for sessionID, sess := range r.shellSessions {
		if sess.Login && sess.ClientID == clientID {
			detached[sessionID] = sess.DashConnID
			delete(r.shellSessions, sessionID)
		}
	}
	r.shellMu.Unlock()
	for sessionID, connID := range detached {
		r.sendDetached(connID, clientID, sessionID, "the agent's connection was lost")
	}
}

// EndSessions ends all that dashboards have open on a machine that takes no such commands any
// more. It can't be asked to end them itself: what it still sends is dropped.
func (r *Relay) EndSessions(clientID, reason string) {
	type message struct {
		connID, event string
		data          map[string]any
	}
	var ended []message
	end := func(connID, event string, data map[string]any) {
		data["clientId"] = clientID
		ended = append(ended, message{connID, event, data})
	}

	r.shellMu.Lock()
	for sessionID, sess := range r.shellSessions {
		if sess.ClientID == clientID {
			delete(r.shellSessions, sessionID)
			event := "shell_closed"
			if sess.Login {
				// The agent keeps it going, and it can be asked for again if that is allowed again.
				event = "shell_detached"
			}
			end(sess.DashConnID, event, map[string]any{"session": sessionID, "reason": reason})
		}
	}
	for requestID, list := range r.shellLists {
		if list.ClientID == clientID {
			delete(r.shellLists, requestID)
			end(list.DashConnID, "shell_list_result", map[string]any{"requestId": list.RequestID, "error": reason})
		}
	}
	r.shellMu.Unlock()

	r.logMu.Lock()
	for sessionID, sess := range r.logSessions {
		if sess.ClientID == clientID {
			delete(r.logSessions, sessionID)
			end(sess.DashConnID, "log_tail_closed", map[string]any{"session": sessionID, "reason": reason, "ts": nowISO()})
		}
	}
	r.logMu.Unlock()

	r.fileMu.Lock()
	for requestID, op := range r.fileOps {
		if op.ClientID != clientID {
			continue
		}
		delete(r.fileOps, requestID)
		event, data := "file_"+op.Type+"_result", map[string]any{"ok": false, "error": reason, "requestId": requestID}
		if op.Type == "list" {
			event, data["entries"] = "dir_list_response", []any{}
		}
		end(op.DashConnID, event, data)
	}
	r.fileMu.Unlock()

	for _, m := range ended {
		r.dash.SendTo(m.connID, m.event, m.data)
	}
}

// agentSession returns a session that is on this agent.
func (r *Relay) agentSession(clientID, sessionID string) (*shellSession, bool) {
	r.shellMu.RLock()
	defer r.shellMu.RUnlock()
	sess, ok := r.shellSessions[sessionID]
	return sess, ok && sess.ClientID == clientID
}

// endAgentSession returns a session that was on this agent, and forgets it.
func (r *Relay) endAgentSession(clientID, sessionID string) (*shellSession, bool) {
	r.shellMu.Lock()
	defer r.shellMu.Unlock()
	sess, ok := r.shellSessions[sessionID]
	if !ok || sess.ClientID != clientID {
		return nil, false
	}
	delete(r.shellSessions, sessionID)
	return sess, true
}

func (r *Relay) handleShellAttached(clientID string, data map[string]any) {
	sessionID := str(data, "session")
	sess, ok := r.agentSession(clientID, sessionID)
	if !ok {
		return
	}
	r.dash.SendTo(sess.DashConnID, "shell_attached", map[string]any{
		"clientId": clientID,
		"session":  sessionID,
		"user":     data["user"],
		"offset":   data["offset"],
		"end":      data["end"],
	})
}

// shellListRequest remembers who asked an agent for their login terminals.
type shellListRequest struct {
	ClientID   string
	DashConnID string
	RequestID  string // the dashboard's own name for the request
}

func (r *Relay) handleShellList(dc *ws.DashboardConn, data map[string]any) {
	clientID, theirs := str(data, "clientId"), str(data, "requestId")
	if why := r.unavailable(clientID, "shell_list"); why != "" {
		r.dash.SendTo(dc.ID, "shell_list_result", map[string]any{
			"clientId": clientID, "requestId": theirs, "error": why,
		})
		return
	}
	requestID := uuid.NewString()
	r.shellMu.Lock()
	r.shellLists[requestID] = shellListRequest{ClientID: clientID, DashConnID: dc.ID, RequestID: theirs}
	r.shellMu.Unlock()
	r.sendAs(dc, clientID, "shell_list", map[string]any{"requestId": requestID})
}

func (r *Relay) handleShellListResult(clientID string, data map[string]any) {
	requestID := str(data, "requestId")
	r.shellMu.Lock()
	list, ok := r.shellLists[requestID]
	ok = ok && list.ClientID == clientID
	if ok {
		delete(r.shellLists, requestID)
	}
	r.shellMu.Unlock()
	if !ok {
		return
	}
	result := map[string]any{"clientId": clientID, "requestId": list.RequestID}
	for _, key := range []string{"terminals", "error"} {
		if value, ok := data[key]; ok {
			result[key] = value
		}
	}
	r.dash.SendTo(list.DashConnID, "shell_list_result", result)
}

func (r *Relay) handleShellInput(dc *ws.DashboardConn, data map[string]any) {
	sessionID := str(data, "session")
	r.shellMu.RLock()
	sess, ok := r.shellSessions[sessionID]
	r.shellMu.RUnlock()
	if !ok || sess.DashConnID != dc.ID {
		r.dash.SendTo(dc.ID, "shell_error", map[string]any{"message": "Invalid session", "session": sessionID})
		return
	}

	r.sendAs(dc, sess.ClientID, "shell_input",
		map[string]any{"session": sessionID, "data": data["data"]})
}

func (r *Relay) handleShellResize(dc *ws.DashboardConn, data map[string]any) {
	sessionID := str(data, "session")
	r.shellMu.RLock()
	sess, ok := r.shellSessions[sessionID]
	r.shellMu.RUnlock()
	if !ok || sess.DashConnID != dc.ID {
		return
	}

	r.sendAs(dc, sess.ClientID, "shell_resize",
		map[string]any{"session": sessionID, "cols": data["cols"], "rows": data["rows"]})
}

func (r *Relay) handleShellClose(dc *ws.DashboardConn, data map[string]any) {
	sessionID := str(data, "session")
	r.shellMu.Lock()
	sess, ok := r.shellSessions[sessionID]
	if ok && sess.DashConnID == dc.ID {
		delete(r.shellSessions, sessionID)
	}
	r.shellMu.Unlock()
	if !ok {
		return
	}

	r.sendAs(dc, sess.ClientID, "shell_close",
		map[string]any{"session": sessionID})

	r.dash.SendTo(dc.ID, "shell_closed", map[string]any{
		"session": sessionID,
		"reason":  "operator closed",
	})
}

func (r *Relay) handleShellOutput(clientID string, data map[string]any) {
	sessionID := str(data, "session")
	sess, ok := r.agentSession(clientID, sessionID)
	if !ok {
		return
	}

	output := map[string]any{
		"clientId": clientID,
		"session":  sessionID,
		"data":     data["data"],
	}
	if sess.Login {
		output["offset"] = data["offset"]
	}
	r.dash.SendTo(sess.DashConnID, "shell_output", output)
}

func (r *Relay) handleShellClosed(clientID string, data map[string]any) {
	sessionID := str(data, "session")
	sess, ok := r.endAgentSession(clientID, sessionID)
	if !ok {
		return
	}

	r.dash.SendTo(sess.DashConnID, "shell_closed", map[string]any{
		"clientId": clientID,
		"session":  sessionID,
		"reason":   data["reason"],
	})
}

// --- Log tail handlers ---

func (r *Relay) handleLogTailStart(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if clientID == "" {
		r.dash.SendTo(dc.ID, "log_tail_error", map[string]any{"message": "clientId required"})
		return
	}
	if why := r.unavailable(clientID, "log_tail_start"); why != "" {
		r.dash.SendTo(dc.ID, "log_tail_error", map[string]any{"message": why, "clientId": clientID})
		return
	}

	lines := intVal(data, "lines", 10)
	if lines < 1 {
		lines = 1
	}
	if lines > 200 {
		lines = 200
	}

	sessionID := uuid.NewString()

	r.logMu.Lock()
	r.logSessions[sessionID] = &logTailSession{
		ClientID:   clientID,
		DashConnID: dc.ID,
		Lines:      lines,
		CreatedAt:  time.Now(),
	}
	r.logMu.Unlock()

	r.sendAs(dc, clientID, "log_tail_start",
		map[string]any{"session": sessionID, "lines": lines})

	r.dash.SendTo(dc.ID, "log_tail_started", map[string]any{
		"session":  sessionID,
		"clientId": clientID,
		"lines":    lines,
		"ts":       nowISO(),
	})
}

func (r *Relay) handleLogTailStop(dc *ws.DashboardConn, data map[string]any) {
	sessionID := str(data, "session")
	clientID := str(data, "clientId")

	r.logMu.Lock()
	if sessionID != "" {
		// Stop specific session
		if sess, ok := r.logSessions[sessionID]; ok && sess.DashConnID == dc.ID {
			r.sendAs(dc, sess.ClientID, "log_tail_stop",
				map[string]any{"session": sessionID})
			delete(r.logSessions, sessionID)
		}
	} else if clientID != "" {
		// Stop all sessions for this client owned by this dashboard
		for sid, sess := range r.logSessions {
			if sess.ClientID == clientID && sess.DashConnID == dc.ID {
				r.sendAs(dc, clientID, "log_tail_stop",
					map[string]any{"session": sid})
				delete(r.logSessions, sid)
			}
		}
	}
	r.logMu.Unlock()
}

func (r *Relay) handleLogTailOutput(clientID string, data map[string]any) {
	sessionID := str(data, "session")
	r.logMu.RLock()
	sess, ok := r.logSessions[sessionID]
	r.logMu.RUnlock()
	if !ok || sess.ClientID != clientID {
		return
	}

	r.dash.SendTo(sess.DashConnID, "log_tail_output", map[string]any{
		"clientId": clientID,
		"session":  sessionID,
		"data":     data["data"],
		"ts":       data["ts"],
	})
}

func (r *Relay) handleLogTailClosed(clientID string, data map[string]any) {
	sessionID := str(data, "session")
	r.logMu.Lock()
	sess, ok := r.logSessions[sessionID]
	ok = ok && sess.ClientID == clientID
	if ok {
		delete(r.logSessions, sessionID)
	}
	r.logMu.Unlock()
	if !ok {
		return
	}

	r.dash.SendTo(sess.DashConnID, "log_tail_closed", map[string]any{
		"clientId": clientID,
		"session":  sessionID,
		"reason":   data["reason"],
		"ts":       data["ts"],
	})
}

// --- File operation handlers ---

func (r *Relay) handleFilePutStart(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "file_put_start"); why != "" {
		r.dash.SendTo(dc.ID, "file_put_result", map[string]any{"error": why})
		return
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	now := time.Now()
	r.fileMu.Lock()
	_, exists := r.fileOps[reqID]
	if !exists {
		r.fileOps[reqID] = &fileOp{
			ClientID:   clientID,
			DashConnID: dc.ID,
			Type:       "put",
			RequestID:  reqID,
			StartedAt:  now,
			LastSeenAt: now,
		}
	}
	r.fileMu.Unlock()
	if exists {
		r.dash.SendTo(dc.ID, "file_put_result", map[string]any{
			"ok": false, "error": "this requestId is in use", "errorCode": "invalid",
			"clientId": clientID, "requestId": reqID, "path": data["path"],
		})
		return
	}

	payload := copyMap(data)
	payload["requestId"] = reqID
	r.sendAs(dc, clientID, "file_put_start", payload)

	r.dash.SendTo(dc.ID, "file_put_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
		"path":      data["path"],
	})
}

// handleDirListRequest asks the agent what is in one of its own directories. The
// answer goes to the dashboard connection that asked, and to no other: names of
// files are as much the machine's business as what is in them.
//
// Agents can also list directories of other hosts, over SSH or SMB. Only what is
// needed for a local listing is passed on, so that can't be asked for here.
func (r *Relay) handleDirListRequest(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "dir_list_request"); why != "" {
		r.dash.SendTo(dc.ID, "dir_list_response", map[string]any{
			"error": why, "clientId": clientID, "entries": []any{},
			"requestId": str(data, "requestId"), "path": data["path"],
		})
		return
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	now := time.Now()
	r.fileMu.Lock()
	r.fileOps[reqID] = &fileOp{
		ClientID:   clientID,
		DashConnID: dc.ID,
		Type:       "list",
		RequestID:  reqID,
		StartedAt:  now,
		LastSeenAt: now,
	}
	r.fileMu.Unlock()

	r.sendAs(dc, clientID, "dir_list_request", map[string]any{
		"requestId": reqID, "mode": "local", "path": data["path"],
	})

	r.dash.SendTo(dc.ID, "dir_list_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
		"path":      data["path"],
		"mode":      "local",
	})
}

// takeFileOp ends an operation that this machine was asked for, and returns it.
func (r *Relay) takeFileOp(clientID, reqID, kind string) (*fileOp, bool) {
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	op, ok := r.fileOps[reqID]
	if !ok || op.Type != kind || op.ClientID != clientID {
		return nil, false
	}
	delete(r.fileOps, reqID)
	return op, true
}

func (r *Relay) handleDirListResponse(clientID string, data map[string]any) {
	reqID := str(data, "requestId")
	op, ok := r.takeFileOp(clientID, reqID, "list")
	if !ok {
		r.log.Warn("dir_list_response dropped: no pending op", "requestId", reqID, "clientId", clientID)
		return
	}
	r.dash.SendTo(op.DashConnID, "dir_list_response", mergeClientID(clientID, data))
}

// handleFileGetRequest forwards a read request to the agent and registers the
// operation so the streamed chunks + terminal result route back to the
// originating dashboard connection.
func (r *Relay) handleFileGetRequest(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "file_get_request"); why != "" {
		r.dash.SendTo(dc.ID, "file_get_result", map[string]any{
			"ok": false, "error": why, "clientId": clientID,
			"requestId": str(data, "requestId"), "path": data["path"],
		})
		return
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	now := time.Now()
	r.fileMu.Lock()
	r.fileOps[reqID] = &fileOp{
		ClientID:   clientID,
		DashConnID: dc.ID,
		Type:       "get",
		RequestID:  reqID,
		StartedAt:  now,
		LastSeenAt: now,
	}
	r.fileMu.Unlock()

	payload := copyMap(data)
	payload["requestId"] = reqID
	r.sendAs(dc, clientID, "file_get_request", payload)

	r.dash.SendTo(dc.ID, "file_get_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
		"path":      data["path"],
	})
}

func (r *Relay) handleFileGetChunk(clientID string, data map[string]any) {
	reqID := str(data, "requestId")
	r.fileMu.Lock()
	op, ok := r.fileOps[reqID]
	ok = ok && op.Type == "get" && op.ClientID == clientID
	if ok {
		op.LastSeenAt = time.Now()
	}
	r.fileMu.Unlock()
	if !ok {
		r.log.Warn("file_get_chunk dropped: no pending op", "requestId", reqID, "clientId", clientID)
		return
	}
	if !r.dash.SendTo(op.DashConnID, "file_get_chunk", mergeClientID(clientID, data)) {
		r.log.Warn("file_get_chunk dropped: dashboard connection gone",
			"requestId", reqID, "dashConnID", op.DashConnID)
	}
}

func (r *Relay) handleFileGetResult(clientID string, data map[string]any) {
	reqID := str(data, "requestId")
	op, ok := r.takeFileOp(clientID, reqID, "get")
	if !ok {
		r.log.Warn("file_get_result dropped: no pending op", "requestId", reqID, "clientId", clientID)
		return
	}
	if r.dash.SendTo(op.DashConnID, "file_get_result", mergeClientID(clientID, data)) {
		r.log.Info("file_get relayed to dashboard", "requestId", reqID, "dashConnID", op.DashConnID, "size", data["size"])
	} else {
		r.log.Warn("file_get_result dropped: dashboard connection gone",
			"requestId", reqID, "dashConnID", op.DashConnID)
	}
}

// handleFilePutNext passes on the content of an upload, and that it is complete. Both only go to
// the machine that the upload was started on, and only from who started it.
func (r *Relay) handleFilePutNext(dc *ws.DashboardConn, event string, data map[string]any) {
	reqID := str(data, "requestId")
	fail := func(clientID, code, reason string) {
		r.dash.SendTo(dc.ID, "file_put_result", map[string]any{
			"ok": false, "error": reason, "errorCode": code, "clientId": clientID, "requestId": reqID,
		})
	}
	finish := event == "file_put_finish"

	r.fileMu.Lock()
	op, ok := r.fileOps[reqID]
	ok = ok && op.Type == "put" && op.DashConnID == dc.ID
	var clientID string
	if ok {
		clientID = op.ClientID
		op.LastSeenAt = time.Now()
		// The next file_put_result (the final frame) is then treated as terminal and
		// retires the op.
		op.Finishing = op.Finishing || finish
	}
	r.fileMu.Unlock()
	if !ok {
		// Content can still be on its way after a failure, which was told then.
		if finish {
			fail(str(data, "clientId"), "invalid", "no upload in progress for this request")
		}
		return
	}

	payload := map[string]any{"requestId": reqID}
	if finish {
		payload["checksum"] = data["checksum"]
	} else {
		payload["offset"], payload["data"] = data["offset"], data["data"]
	}
	if !r.sendAs(dc, clientID, event, payload) {
		r.endFileOp(reqID)
		fail(clientID, "offline", "the connection to the machine's agent was lost")
	}
}

func (r *Relay) handleFilePutResult(clientID string, data map[string]any) {
	reqID := str(data, "requestId")
	// A put emits two result frames: an accept (after start) and a final (after
	// finish). The op is retired only on a terminal frame — a failure (ok:false,
	// from a rejected start or a chunk error) or the post-finish result. Deleting
	// on the accept frame would drop the final frame and hang the uploader.
	terminal := !boolVal(data, "ok")
	r.fileMu.Lock()
	op, ok := r.fileOps[reqID]
	ok = ok && op.Type == "put" && op.ClientID == clientID
	if ok {
		if op.Finishing {
			terminal = true
		}
		if terminal {
			delete(r.fileOps, reqID)
		} else {
			op.LastSeenAt = time.Now()
		}
	}
	r.fileMu.Unlock()
	if !ok {
		return
	}

	r.dash.SendTo(op.DashConnID, "file_put_result", mergeClientID(clientID, data))
}

func (r *Relay) handleFileDeleteRequest(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "file_delete_request"); why != "" {
		r.dash.SendTo(dc.ID, "file_delete_result", map[string]any{"error": why})
		return
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	now := time.Now()
	r.fileMu.Lock()
	r.fileOps[reqID] = &fileOp{
		ClientID:   clientID,
		DashConnID: dc.ID,
		Type:       "delete",
		RequestID:  reqID,
		StartedAt:  now,
		LastSeenAt: now,
	}
	r.fileMu.Unlock()

	payload := copyMap(data)
	payload["requestId"] = reqID
	r.sendAs(dc, clientID, "file_delete_request", payload)

	r.dash.SendTo(dc.ID, "file_delete_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
		"path":      data["path"],
	})
}

func (r *Relay) handleFileDeleteResult(clientID string, data map[string]any) {
	reqID := str(data, "requestId")
	op, ok := r.takeFileOp(clientID, reqID, "delete")
	if !ok {
		return
	}

	r.dash.SendTo(op.DashConnID, "file_delete_result", mergeClientID(clientID, data))
}

func (r *Relay) handleFileChmodRequest(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "file_chmod_request"); why != "" {
		r.dash.SendTo(dc.ID, "file_chmod_result", map[string]any{"error": why})
		return
	}

	if str(data, "mode") == "" {
		r.dash.SendTo(dc.ID, "file_chmod_result", map[string]any{"error": "mode required"})
		return
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	now := time.Now()
	r.fileMu.Lock()
	r.fileOps[reqID] = &fileOp{
		ClientID:   clientID,
		DashConnID: dc.ID,
		Type:       "chmod",
		RequestID:  reqID,
		StartedAt:  now,
		LastSeenAt: now,
	}
	r.fileMu.Unlock()

	payload := copyMap(data)
	payload["requestId"] = reqID
	r.sendAs(dc, clientID, "file_chmod_request", payload)

	r.dash.SendTo(dc.ID, "file_chmod_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
		"path":      data["path"],
		"mode":      data["mode"],
	})
}

func (r *Relay) handleFileChmodResult(clientID string, data map[string]any) {
	reqID := str(data, "requestId")
	op, ok := r.takeFileOp(clientID, reqID, "chmod")
	if !ok {
		return
	}

	r.dash.SendTo(op.DashConnID, "file_chmod_result", mergeClientID(clientID, data))
}

func (r *Relay) handleFileMkdirRequest(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "file_mkdir_request"); why != "" {
		r.dash.SendTo(dc.ID, "file_mkdir_result", map[string]any{"ok": false, "error": why})
		return
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	now := time.Now()
	r.fileMu.Lock()
	r.fileOps[reqID] = &fileOp{
		ClientID:   clientID,
		DashConnID: dc.ID,
		Type:       "mkdir",
		RequestID:  reqID,
		StartedAt:  now,
		LastSeenAt: now,
	}
	r.fileMu.Unlock()

	payload := copyMap(data)
	payload["requestId"] = reqID
	r.sendAs(dc, clientID, "file_mkdir_request", payload)

	r.dash.SendTo(dc.ID, "file_mkdir_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
		"path":      data["path"],
	})
}

func (r *Relay) handleFileMkdirResult(clientID string, data map[string]any) {
	reqID := str(data, "requestId")
	op, ok := r.takeFileOp(clientID, reqID, "mkdir")
	if !ok {
		return
	}
	r.dash.SendTo(op.DashConnID, "file_mkdir_result", mergeClientID(clientID, data))
}

func (r *Relay) handleFileRenameRequest(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "file_rename_request"); why != "" {
		r.dash.SendTo(dc.ID, "file_rename_result", map[string]any{"ok": false, "error": why})
		return
	}
	if str(data, "newPath") == "" {
		r.dash.SendTo(dc.ID, "file_rename_result", map[string]any{"ok": false, "error": "newPath required"})
		return
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	now := time.Now()
	r.fileMu.Lock()
	r.fileOps[reqID] = &fileOp{
		ClientID:   clientID,
		DashConnID: dc.ID,
		Type:       "rename",
		RequestID:  reqID,
		StartedAt:  now,
		LastSeenAt: now,
	}
	r.fileMu.Unlock()

	payload := copyMap(data)
	payload["requestId"] = reqID
	r.sendAs(dc, clientID, "file_rename_request", payload)

	r.dash.SendTo(dc.ID, "file_rename_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
		"path":      data["path"],
		"newPath":   data["newPath"],
	})
}

func (r *Relay) handleFileRenameResult(clientID string, data map[string]any) {
	reqID := str(data, "requestId")
	op, ok := r.takeFileOp(clientID, reqID, "rename")
	if !ok {
		return
	}
	r.dash.SendTo(op.DashConnID, "file_rename_result", mergeClientID(clientID, data))
}

// --- Git handlers ---

func (r *Relay) handleExecRequest(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "exec_request"); why != "" {
		r.dash.SendTo(dc.ID, "exec_result", map[string]any{
			"ok": false, "error": why, "clientId": clientID,
			"requestId": str(data, "requestId"),
		})
		return
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	payload := copyMap(data)
	payload["requestId"] = reqID
	r.sendAs(dc, clientID, "exec_request", payload)

	r.dash.SendTo(dc.ID, "exec_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
	})
}

// handleExecCancel forwards a fire-and-forget cancel for an in-flight exec to the
// agent, which kills the running process. The result still arrives via the
// original exec_result, so nothing to route back here.
func (r *Relay) handleExecCancel(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if clientID == "" || !r.store.HasClient(clientID) {
		return
	}
	r.sendAs(dc, clientID, "exec_cancel", map[string]any{
		"requestId": str(data, "requestId"),
	})
}

func (r *Relay) handleExecResult(clientID string, data map[string]any) {
	r.dash.Broadcast("exec_result", mergeClientID(clientID, data))
}

// --- Kiosk handlers ---

func (r *Relay) handleKioskSet(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "kiosk_set"); why != "" {
		r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": why})
		return
	}

	content, ok := data["content"].(map[string]any)
	if !ok {
		r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": "content required"})
		return
	}

	kind := str(content, "kind")
	if kind != "blank" && kind != "dashboard" && kind != "message" && kind != "url" && kind != "page" {
		r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": "content.kind must be blank, dashboard, message, url, or page"})
		return
	}

	// Validate kind-specific fields
	switch kind {
	case "message":
		text := str(content, "text")
		title := str(content, "title")
		if len(text) > 10000 {
			r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": "content.text exceeds 10,000 chars"})
			return
		}
		if len(title) > 500 {
			r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": "content.title exceeds 500 chars"})
			return
		}
	case "url":
		u := str(content, "url")
		if len(u) > 2048 {
			r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": "content.url exceeds 2,048 chars"})
			return
		}
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": "content.url must be http or https"})
			return
		}
	case "page":
		layout := str(content, "layout")
		if layout == "" || len(layout) > 64 {
			r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": "content.layout required (max 64 chars)"})
			return
		}
	}

	reqID := str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}

	// Build deterministic payload with only kind-specific fields
	cleanContent := map[string]any{"kind": kind}
	switch kind {
	case "message":
		cleanContent["text"] = str(content, "text")
		cleanContent["title"] = str(content, "title")
	case "url":
		cleanContent["url"] = str(content, "url")
	case "page":
		cleanContent["layout"] = str(content, "layout")
		if widgets, ok := content["widgets"]; ok {
			cleanContent["widgets"] = widgets
		}
	}
	if units := str(content, "units"); units == "imperial" || units == "metric" {
		cleanContent["units"] = units
	}

	r.sendAs(dc, clientID, "kiosk_set",
		map[string]any{"requestId": reqID, "content": cleanContent})

	r.dash.SendTo(dc.ID, "kiosk_set_dispatched", map[string]any{
		"clientId":  clientID,
		"requestId": reqID,
		"content":   cleanContent,
	})
}

func (r *Relay) handleKioskStatus(clientID string, data map[string]any) {
	kiosk, _ := data["kiosk"].(map[string]any)
	if kiosk != nil {
		r.store.SetKioskStatus(clientID, kiosk)
	}
	r.dash.Broadcast("kiosk_status", map[string]any{
		"clientId": clientID,
		"kiosk":    kiosk,
		"ts":       nowISO(),
	})
}

func (r *Relay) handleKioskSaveLayout(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "kiosk_save_layout"); why != "" {
		r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": why})
		return
	}

	layout := str(data, "layout")
	if layout == "" || len(layout) > 64 {
		r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": "layout name required (max 64 chars)"})
		return
	}

	payload := map[string]any{
		"layout": layout,
	}
	if cols, ok := data["cols"]; ok {
		payload["cols"] = cols
	}
	if rows, ok := data["rows"]; ok {
		payload["rows"] = rows
	}
	if widgets, ok := data["widgets"]; ok {
		payload["widgets"] = widgets
	}
	if units := str(data, "units"); units == "imperial" || units == "metric" {
		payload["units"] = units
	}

	r.sendAs(dc, clientID, "kiosk_save_layout", payload)
}

func (r *Relay) handleKioskGetLayouts(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "kiosk_get_layouts"); why != "" {
		r.dash.SendTo(dc.ID, "kiosk_error", map[string]any{"error": why})
		return
	}

	r.sendAs(dc, clientID, "kiosk_get_layouts", map[string]any{})
}

// --- Variant handlers ---

func (r *Relay) handleSwitchVariant(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "switch_variant"); why != "" {
		r.dash.SendTo(dc.ID, "variant_error", map[string]any{"error": why})
		return
	}

	variant := strings.ToLower(str(data, "variant"))
	if variant != "headless" && variant != "kiosk" {
		r.dash.SendTo(dc.ID, "variant_error", map[string]any{"error": "variant must be headless or kiosk"})
		return
	}

	tag := str(data, "tag")

	r.sendAs(dc, clientID, "switch_variant",
		map[string]any{
			"variant": variant,
			"repo":    "austinkregel/compute-agent",
			"tag":     tag,
		})

	r.dash.SendTo(dc.ID, "variant_switch_dispatched", map[string]any{
		"clientId": clientID,
		"variant":  variant,
		"tag":      tag,
		"ts":       nowISO(),
	})
}

func (r *Relay) handleVariantStatus(clientID string, data map[string]any) {
	r.store.SetVariantStatus(clientID, data)
	payload := mergeClientID(clientID, data)
	payload["ts"] = nowISO()
	r.dash.Broadcast("variant_status", payload)
}

func (r *Relay) handleVariantSwitchResult(clientID string, data map[string]any) {
	payload := mergeClientID(clientID, data)
	payload["ts"] = nowISO()
	r.dash.Broadcast("variant_switch_result", payload)
}

// --- Update check handlers ---

func (r *Relay) handleCheckUpdates(dc *ws.DashboardConn, data map[string]any) {
	clientID := str(data, "clientId")
	if why := ws.Refusal(r.store, clientID, "check_updates"); why != "" {
		r.dash.SendTo(dc.ID, "check_updates_error", map[string]any{"message": why})
		return
	}

	r.sendAs(dc, clientID, "check_updates",
		map[string]any{"at": nowISO()})

	r.dash.SendTo(dc.ID, "check_updates_dispatched", map[string]any{
		"clientId": clientID,
		"ts":       nowISO(),
	})
}

func (r *Relay) handleAgentUpdateResult(clientID string, data map[string]any) {
	r.log.Info("agent update result",
		"clientId", clientID,
		"ok", data["ok"],
		"tag", data["tag"],
		"error", data["error"],
	)
	payload := mergeClientID(clientID, data)
	payload["ts"] = nowISO()
	r.dash.Broadcast("agent_update_result", payload)
}

// --- Admin result handler ---

func (r *Relay) handleAdminResult(clientID string, data map[string]any) {
	r.log.Debug("admin result received", "clientId", clientID)

	result, _ := data["result"].(map[string]any)
	command := str(data, "command")
	if command == "" {
		command = "admin"
	}

	var stdout, stderr string
	var exitCode int
	if result != nil {
		stdout = str(result, "stdout")
		stderr = str(result, "stderr")
		if stderr == "" {
			stderr = str(result, "error")
		}
		summary, _ := result["summary"].(map[string]any)
		if summary != nil {
			exitCode = intVal(summary, "code", 0)
		}
	}
	success := exitCode == 0

	// Resolve any pending synchronous waiter (e.g. remote cron HTTP handler)
	token := str(data, "token")
	if token != "" {
		r.pendingMu.Lock()
		key := pendingKey{clientID, token}
		ch, ok := r.pendingResults[key]
		if ok {
			delete(r.pendingResults, key)
		}
		r.pendingMu.Unlock()
		if ok {
			ch <- adminResult{Stdout: stdout, Stderr: stderr, ExitCode: exitCode}
		}
	}

	ts := nowISO()

	r.dash.Broadcast("command_output", map[string]any{
		"clientId":  clientID,
		"command":   command,
		"output":    stdout,
		"error":     stderr,
		"exitCode":  exitCode,
		"success":   success,
		"timestamp": ts,
	})
	r.dash.Broadcast("command_complete", map[string]any{
		"clientId":  clientID,
		"command":   command,
		"exitCode":  exitCode,
		"success":   success,
		"timestamp": ts,
	})
}

// --- Keys sync result handler ---

func (r *Relay) handleKeysSyncResult(clientID string, data map[string]any) {
	// Broadcast raw result
	r.dash.Broadcast("keys_sync_result", mergeClientID(clientID, data))

	// Also emit command_output/command_complete for unified command display
	success := boolVal(data, "ok")
	var output, errMsg string
	if success {
		added := intVal(data, "added", 0)
		user := str(data, "user")
		if user == "" {
			user = "unknown"
		}
		ms := intVal(data, "ms", 0)
		output = fmt.Sprintf("Synced %d key(s) for %s in %dms", added, user, ms)
	} else {
		errMsg = str(data, "error")
		if errMsg == "" {
			errMsg = "Keys sync failed"
		}
	}

	exitCode := 0
	if !success {
		exitCode = 1
	}
	ts := nowISO()

	r.dash.Broadcast("command_output", map[string]any{
		"clientId":  clientID,
		"command":   "keys_sync",
		"output":    output,
		"error":     errMsg,
		"exitCode":  exitCode,
		"success":   success,
		"timestamp": ts,
	})
	r.dash.Broadcast("command_complete", map[string]any{
		"clientId":  clientID,
		"command":   "keys_sync",
		"exitCode":  exitCode,
		"success":   success,
		"timestamp": ts,
	})
}

// --- Legacy shell_exit normalization ---

func (r *Relay) handleShellExit(clientID string, data map[string]any) {
	sessionID := str(data, "session")
	code := intVal(data, "code", -1)
	reason := str(data, "reason")
	if reason == "" {
		if code == 0 {
			reason = "exit 0"
		} else if code >= 0 {
			reason = fmt.Sprintf("exit %d", code)
		} else {
			reason = "closed"
		}
	}

	sess, ok := r.endAgentSession(clientID, sessionID)
	if !ok {
		return
	}

	r.dash.SendTo(sess.DashConnID, "shell_closed", map[string]any{
		"clientId": clientID,
		"session":  sessionID,
		"code":     code,
		"reason":   reason,
		"signal":   data["signal"],
	})
}

// --- Docker/Swarm dashboard → agent forwarding ---

func (r *Relay) handleDockerDashboardEvent(dc *ws.DashboardConn, event string, data map[string]any) {
	clientID := str(data, "clientId")
	if clientID == "" {
		r.dash.SendTo(dc.ID, "docker_error", map[string]any{"error": "clientId required", "event": event})
		return
	}
	agentCommand := strings.TrimSuffix(event, "_request")
	if why := ws.Refusal(r.store, clientID, agentCommand); why != "" {
		r.dash.SendTo(dc.ID, "docker_error", map[string]any{"error": why, "clientId": clientID, "event": event})
		return
	}

	payload := copyMap(data)
	delete(payload, "clientId")

	r.sendAs(dc, clientID, agentCommand, payload)

	r.dash.SendTo(dc.ID, event+"_dispatched", map[string]any{
		"clientId": clientID,
		"ts":       nowISO(),
	})
}

// --- Network status handler ---

func (r *Relay) handleNetStatus(clientID string, data map[string]any) {
	entry := r.store.GetClient(clientID)
	if entry != nil {
		entry.Mu.Lock()
		entry.LastPong = time.Now()
		entry.Mu.Unlock()
	}
}

// --- Helpers ---

func str(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func intVal(m map[string]any, key string, def int) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		n, err := v.Int64()
		if err == nil {
			return int(n)
		}
	}
	return def
}

func boolVal(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mergeClientID(clientID string, data map[string]any) map[string]any {
	out := copyMap(data)
	out["clientId"] = clientID
	return out
}
