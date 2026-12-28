package relay

import (
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/austinkregel/compute-agent-server/internal/ws"
)

// A patch changes parts of a file: the dashboard sends only what is new, and the machine's agent
// puts it together. It goes
//
//	file_patch_start   →  file_patch_dispatched (from here), file_patch_ready
//	file_patch_chunk   →  no answer, unless it fails
//	file_patch_finish  →  file_patch_result
//
// A file_patch_result also ends it at any time before, when something is wrong.

func (r *Relay) handleFilePatchStart(dc *ws.DashboardConn, data map[string]any) {
	clientID, reqID := str(data, "clientId"), str(data, "requestId")
	if reqID == "" {
		reqID = uuid.NewString()
	}
	refuse := func(code, reason string) {
		r.dash.SendTo(dc.ID, "file_patch_result", map[string]any{
			"ok": false, "error": reason, "errorCode": code,
			"clientId": clientID, "requestId": reqID, "path": data["path"],
		})
	}
	if why := ws.Refusal(r.store, clientID, "file_patch_start"); why != "" {
		code := "refused"
		if why == ws.Offline {
			code = "offline"
		}
		refuse(code, why)
		return
	}
	// An agent that doesn't know patches would not answer at all.
	if file, ok := r.capability(clientID, "file"); !ok || !slices.Contains(file.Features, "patch") {
		refuse("unsupported", "this machine's agent can't change parts of files; it may need an update")
		return
	}

	now := time.Now()
	r.fileMu.Lock()
	_, exists := r.fileOps[reqID]
	if !exists {
		r.fileOps[reqID] = &fileOp{
			ClientID:   clientID,
			DashConnID: dc.ID,
			Type:       "patch",
			RequestID:  reqID,
			StartedAt:  now,
			LastSeenAt: now,
		}
	}
	r.fileMu.Unlock()
	if exists {
		refuse("invalid", "this requestId is in use")
		return
	}

	payload := copyMap(data)
	payload["requestId"] = reqID
	if !r.sendAs(dc, clientID, "file_patch_start", payload) {
		r.endFileOp(reqID)
		refuse("offline", "the machine's agent could not be reached")
		return
	}
	r.dash.SendTo(dc.ID, "file_patch_dispatched", map[string]any{
		"clientId": clientID, "requestId": reqID, "path": data["path"],
	})
}

// handleFilePatchNext passes on the text of a patch, and that it is complete. Both only go to
// the machine that the patch was started on, and only from who started it.
func (r *Relay) handleFilePatchNext(dc *ws.DashboardConn, event string, data map[string]any) {
	reqID := str(data, "requestId")
	fail := func(clientID, code, reason string) {
		r.dash.SendTo(dc.ID, "file_patch_result", map[string]any{
			"ok": false, "error": reason, "errorCode": code, "clientId": clientID, "requestId": reqID,
		})
	}
	op, ok := r.patch(reqID)
	if !ok || op.DashConnID != dc.ID {
		// Text can still be on its way after a failure, which was told then.
		if event == "file_patch_finish" {
			fail(str(data, "clientId"), "invalid", "no patch in progress for this request")
		}
		return
	}
	payload := map[string]any{"requestId": reqID}
	if event == "file_patch_chunk" {
		payload["offset"], payload["data"] = data["offset"], data["data"]
	}
	if !r.sendAs(dc, op.ClientID, event, payload) {
		r.endFileOp(reqID)
		fail(op.ClientID, "offline", "the connection to the machine's agent was lost")
	}
}

// handleFilePatchAnswer passes on what the agent says about a patch to who started it.
func (r *Relay) handleFilePatchAnswer(clientID, event string, data map[string]any) {
	reqID := str(data, "requestId")
	op, ok := r.patch(reqID)
	if !ok || op.ClientID != clientID {
		r.log.Warn(fmt.Sprintf("%s dropped: no pending op", event), "requestId", reqID, "clientId", clientID)
		return
	}
	if event == "file_patch_result" {
		r.endFileOp(reqID)
	}
	if !r.dash.SendTo(op.DashConnID, event, mergeClientID(clientID, data)) {
		r.log.Warn(fmt.Sprintf("%s dropped: dashboard connection gone", event),
			"requestId", reqID, "dashConnID", op.DashConnID)
	}
}

// patch finds a patch in progress, and notes that it is still of use.
func (r *Relay) patch(reqID string) (fileOp, bool) {
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	op, ok := r.fileOps[reqID]
	if !ok || op.Type != "patch" {
		return fileOp{}, false
	}
	op.LastSeenAt = time.Now()
	return *op, true
}

func (r *Relay) endFileOp(reqID string) {
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	delete(r.fileOps, reqID)
}
