package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"nhooyr.io/websocket"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/auth"
	"github.com/austinkregel/compute-agent-server/internal/devices"
	"github.com/austinkregel/compute-agent-server/internal/ratelimit"
	"github.com/austinkregel/compute-agent-server/internal/state"
	"github.com/austinkregel/compute-agent/pkg/cmdsig"
	"github.com/austinkregel/compute-agent/pkg/logging"
)

// AgentHandler handles WebSocket connections from agents.
type AgentHandler struct {
	store     *state.Store
	log       *logging.Logger
	authToken string
	maxSkew   time.Duration

	// audit records agent handshake outcomes. Nil disables recording.
	audit *audit.Logger

	// readTimeout bounds how long a connection may deliver nothing at all
	// before it is treated as dead. Zero disables the deadline.
	readTimeout time.Duration

	// devices are the machines with a key of their own. Without them (in tests) there is
	// only the shared secret.
	devices *devices.Registry
	// keyAttempts limits the connections that don't prove who they are.
	keyAttempts  *ratelimit.Limiter
	helloTimeout time.Duration

	// OnAllowed is called when a connected machine may be sent every command from now on.
	OnAllowed func(clientID string)

	// OnRestricted is called when a machine may no longer be sent the commands it could be
	// sent before, connected or not.
	OnRestricted func(clientID string)

	// OnConnect is called after an agent successfully connects and authenticates.
	// Receives the client ID. Used to broadcast client_list to dashboards.
	OnConnect func(clientID string)

	// OnDisconnect is called when an agent disconnects.
	OnDisconnect func(clientID string)

	// OnEvent is called for each agent event. The handler should dispatch to relay logic.
	OnEvent func(clientID string, msg *Message)

	// OnMetadataChanged is called when a client's metadata fields (hostname, platform, etc.)
	// change from a stats update. Used to re-broadcast the client list.
	OnMetadataChanged func(clientID string)
}

// NewAgentHandler creates a handler for the /ws/agent endpoint.
func NewAgentHandler(store *state.Store, log *logging.Logger, authToken string, maxSkew time.Duration) *AgentHandler {
	return &AgentHandler{
		store:     store,
		log:       log,
		authToken: authToken,
		maxSkew:   maxSkew,

		keyAttempts:  ratelimit.New(time.Minute, keyAttemptsPerAddress, keyAttemptsOverall, time.Now),
		helloTimeout: helloTimeout,
	}
}

// SetAudit attaches the audit logger. Called during server wiring.
func (h *AgentHandler) SetAudit(a *audit.Logger) { h.audit = a }

// SetReadTimeout bounds how long an agent connection may stay completely
// silent before the server closes it. Zero (the default) disables it.
func (h *AgentHandler) SetReadTimeout(d time.Duration) { h.readTimeout = d }

// ServeHTTP upgrades the HTTP connection to WebSocket for agents.
func (h *AgentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("auth") == "key" {
		h.serveKey(w, r)
		return
	}

	// Parse and validate HMAC auth from query params
	handshake, err := auth.ParseHandshakeParams(
		q.Get("clientId"),
		q.Get("ts"),
		q.Get("sig"),
	)
	if err != nil {
		h.log.Warn("agent auth: parse failed", "error", err, "remote", r.RemoteAddr)
		h.auditAgentAuthFailure(r, q.Get("clientId"), "handshake parse failed")
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return
	}

	if err := auth.ValidateAgentHandshake(handshake, h.authToken, h.maxSkew); err != nil {
		h.log.Warn("agent auth: validation failed",
			"clientId", handshake.ClientID,
			"error", err,
			"remote", r.RemoteAddr,
		)
		// A failed handshake means the agent endpoint was reached without the
		// shared secret.
		h.auditAgentAuthFailure(r, handshake.ClientID, "signature validation failed")
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return
	}

	clientID := handshake.ClientID
	if err := h.admitSharedSecret(clientID, func() {}); err != nil {
		h.log.Warn("agent auth: shared secret refused", "clientId", clientID, "error", err, "remote", r.RemoteAddr)
		h.auditAgentAuthFailure(r, clientID, "shared secret not accepted")
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return
	}

	// Upgrade to WebSocket
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Agent connections come from Go clients, not browsers — no origin check needed.
		InsecureSkipVerify: true,
	})
	if err != nil {
		h.log.Error("agent ws upgrade failed", "clientId", clientID, "error", err)
		return
	}
	// Chunked file transfers (file_get/file_put) send 256 KiB chunks (~341 KiB
	// base64); raise the read limit above coder/websocket's 32 KiB default to
	// the 1 MiB/frame protocol limit, matching the agent + direct listener.
	// Otherwise the first large frame trips "read limited" and drops the agent.
	conn.SetReadLimit(1 << 20)

	// Generate session nonce and derive session key
	nonce, err := cmdsig.GenerateSessionNonce()
	if err != nil {
		h.log.Error("generate session nonce failed", "clientId", clientID, "error", err)
		conn.Close(websocket.StatusInternalError, "internal error")
		return
	}
	entry := &state.ClientEntry{
		ClientID:     clientID,
		Conn:         conn,
		Access:       state.Access{SharedSecret: true},
		SessionNonce: nonce,
		Signer:       cmdsig.NewSigner(cmdsig.DeriveSessionKey(h.authToken, nonce)),
	}

	// The name may have got a key, or the switch been turned off, since the check above.
	if err := h.admitSharedSecret(clientID, func() { h.add(entry) }); err != nil {
		h.log.Warn("agent auth: shared secret refused", "clientId", clientID, "error", err)
		conn.Close(statusAuthFailed, authFailed)
		return
	}

	h.log.Info("agent connected", "clientId", clientID, "remote", r.RemoteAddr)
	if h.audit != nil {
		h.audit.EmitAccess(audit.Event{
			Type:     audit.TypeAgentConnect,
			Outcome:  audit.OutcomeAllow,
			Actor:    "agent:" + clientID,
			ClientID: clientID,
			Remote:   audit.RemoteIP(r),
		})
	}

	// Send hello_ack with session nonce
	helloAck, _ := Encode("hello_ack", map[string]string{
		"sessionNonce": nonce,
	})
	// Bounded like every other write, but derived from the request context so
	// it still aborts if the handler is torn down first.
	ackCtx, ackCancel := context.WithTimeout(r.Context(), WriteTimeout)
	defer ackCancel()
	if err := conn.Write(ackCtx, websocket.MessageText, helloAck); err != nil {
		h.log.Error("failed to send hello_ack", "clientId", clientID, "error", err)
		conn.Close(websocket.StatusInternalError, "hello_ack failed")
		h.store.RemoveClientConn(clientID, conn)
		return
	}

	h.serve(r, entry)
}

// add makes a connection the one of its machine.
//
// A reconnect while the previous socket is still open (the usual case after a power-cut,
// which never closes the old TCP connection) supersedes it; close it here so its handler
// unwinds instead of sitting in Read until the kernel gives up on a connection that is
// already replaced. In the background, because it waits for an answer.
func (h *AgentHandler) add(entry *state.ClientEntry) {
	if superseded := h.store.Add(entry); superseded != nil {
		h.log.Warn("agent reconnected over a still-open socket; retiring the old one", "clientId", entry.ClientID)
		go superseded.Close(websocket.StatusGoingAway, "superseded by a newer connection")
	}
}

// serve reads from a machine's connection until it ends.
func (h *AgentHandler) serve(r *http.Request, entry *state.ClientEntry) {
	clientID, conn := entry.ClientID, entry.Conn
	if h.OnConnect != nil {
		h.OnConnect(clientID)
	}

	// Start read loop
	h.readLoop(r, entry, h.offerIdentity(entry))
	if h.devices != nil {
		if err := h.devices.Seen(clientID); err != nil {
			h.log.Error("device not updated", "clientId", clientID, "error", err)
		}
	}

	// Cleanup on disconnect, scoped to this socket. If the agent reconnected
	// while this handler was still parked in Read, the entry now belongs to the
	// newer connection and is not ours to remove — dropping it would take a
	// live agent off the roster with its socket still open, which nothing
	// recovers from because the agent has no reason to reconnect.
	if !h.store.RemoveClientConn(clientID, conn) {
		h.log.Info("retired agent socket closed; live session kept", "clientId", clientID)
		return
	}
	h.log.Info("agent disconnected", "clientId", clientID)
	if h.OnDisconnect != nil {
		h.OnDisconnect(clientID)
	}
}

// readLoop reads messages from the agent WebSocket until the connection closes.
// offer is the nonce that this connection's machine can register a key with, if any.
func (h *AgentHandler) readLoop(r *http.Request, entry *state.ClientEntry, offer string) {
	ctx, clientID, conn := r.Context(), entry.ClientID, entry.Conn
	dropped := 0
	defer func() {
		if dropped > 1 {
			h.log.Warn("events dropped that this machine may not send", "clientId", clientID, "count", dropped)
		}
	}()
	for {
		readCtx, cancel := ctx, context.CancelFunc(nil)
		// A half-open connection (agent powered off mid-session) delivers
		// neither data nor an error, so an unbounded Read parks this handler
		// until the kernel eventually gives up. A healthy agent is well inside
		// this window: it answers a ping every PingIntervalSec and reports
		// stats every minute.
		if h.readTimeout > 0 {
			readCtx, cancel = context.WithTimeout(ctx, h.readTimeout)
		}
		_, raw, err := conn.Read(readCtx)
		// Sampled before cancel(), which would otherwise mask the deadline.
		timedOut := readCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		if cancel != nil {
			cancel()
		}
		if err != nil {
			// Read deadline, not a peer error: the socket is silent past the
			// liveness window, so drop it rather than hold it open.
			if timedOut {
				h.log.Warn("agent socket silent past read timeout; closing",
					"clientId", clientID, "timeout", h.readTimeout)
				conn.Close(websocket.StatusGoingAway, "read timeout")
				return
			}
			// Normal closure or context cancellation — not an error
			if websocket.CloseStatus(err) != -1 || ctx.Err() != nil {
				return
			}
			h.log.Warn("agent read error", "clientId", clientID, "error", err)
			return
		}

		msg, err := Decode(raw)
		if err != nil {
			h.log.Warn("agent message decode error", "clientId", clientID, "error", err)
			continue
		}

		entry.Mu.Lock()
		access, closed := entry.Access, entry.Closed
		entry.Mu.Unlock()
		if closed {
			// Whoever closed it is waiting for the peer's answer; nothing else counts.
			continue
		}

		// Handle pong internally: update last-pong time and measure round-trip.
		// The agent echoes our ping's `ts` (Unix ms), so RTT = now - echoed ts.
		if msg.Event == "pong" {
			now := time.Now()
			var pong struct {
				TS int64 `json:"ts"`
			}
			_ = json.Unmarshal(msg.Data, &pong)
			entry.Mu.Lock()
			entry.LastPong = now
			// Guard against clock skew / missing ts: only record sane RTTs.
			if rtt := now.UnixMilli() - pong.TS; pong.TS > 0 && rtt >= 0 && rtt < 60_000 {
				entry.RttMs = rtt
			}
			entry.Mu.Unlock()
			continue
		}

		// Handle agent-initiated ping (reply with pong + timestamp)
		if msg.Event == "ping" {
			pongMsg, err := Encode("pong", map[string]any{
				"ts": time.Now().UnixMilli(),
			})
			if err == nil {
				writeCtx, writeCancel := context.WithTimeout(context.Background(), WriteTimeout)
				conn.Write(writeCtx, websocket.MessageText, pongMsg)
				writeCancel()
			}
			continue
		}

		if msg.Event == "identity_register" && offer != "" {
			h.migrate(r, entry, offer, msg.Data)
			offer = ""
			continue
		}
		if !maySend(access, msg.Event) {
			// Said once, and counted: the machine decides how many there are.
			if dropped++; dropped == 1 {
				h.log.Warn("event dropped that this machine may not send",
					"clientId", clientID, "event", fmt.Sprintf("%.64q", msg.Event), "state", access.State, "scope", access.Scope)
			}
			continue
		}

		// Handle stats internally (update cache)
		if msg.Event == "stats" {
			var data struct {
				Data json.RawMessage `json:"data"`
			}
			// Try to extract .data field; if not present, use raw data
			var stats map[string]any
			if err := json.Unmarshal(msg.Data, &data); err == nil && len(data.Data) > 0 {
				json.Unmarshal(data.Data, &stats)
			} else {
				json.Unmarshal(msg.Data, &stats)
			}
			if stats != nil {
				if limited(access) {
					// An offer to connect to it directly is one to send it commands.
					delete(stats, "direct")
				}
				if !access.SharedSecret {
					h.noteSharedSecret(entry, stats)
				}
				metadataChanged := h.store.UpdateStats(clientID, stats)
				if metadataChanged && h.OnMetadataChanged != nil {
					h.OnMetadataChanged(clientID)
				}
			}
		}

		// Dispatch all events (including stats) to the relay/event handler
		if h.OnEvent != nil {
			h.OnEvent(clientID, msg)
		}
	}
}

// SendSignedCommand sends a signed command to a connected agent.
// ActorSystem attributes a command to the control plane itself rather than to
// a person: allowlist pushes on agent connect, release-webhook fan-out, session
// cleanup on disconnect. It is a principal name, not a credential; no HTTP
// route accepts it.
const ActorSystem = "system:compute-agent-server"

// actorPayloadKey carries the acting principal inside the signed payload.
//
// It rides in the payload rather than in a new envelope field because the
// payload is already covered by the signature (canonicalPayload sorts and
// re-encodes it), which keeps the canonical string byte-identical to the
// previous format. Agents predating this field ignore the unknown key instead
// of failing verification, so servers and agents upgrade in either order.
const actorPayloadKey = "_actor"

// SendSignedCommand signs and sends a command attributed to the control plane
// itself. Use SendSignedCommandAs for anything a person initiated.
func SendSignedCommand(store *state.Store, clientID string, event string, payload any, log *logging.Logger) bool {
	return SendSignedCommandAs(store, clientID, event, payload, ActorSystem, log)
}

// SendSignedCommandAs signs and sends a command attributed to actor. The actor
// is folded into the signed payload, so rewriting it invalidates the signature.
func SendSignedCommandAs(store *state.Store, clientID string, event string, payload any, actor string, log *logging.Logger) bool {
	payload, attributed := withActor(payload, actor)
	if !attributed {
		log.Warn("command payload is not a JSON object; sending unattributed",
			"clientId", clientID, "event", event)
	}
	return sendSignedCommand(store, clientID, event, payload, log)
}

// withActor returns payload with the acting principal added as a top-level key,
// and reports whether attribution succeeded.
//
// The actor must land alongside the payload's own fields, not nested beneath a
// wrapper, because agents unmarshal the payload straight into typed structs:
// a nested payload decodes without error into a zero-valued struct. Typed maps
// (map[string]string) and structs therefore go through a JSON round trip rather
// than being wrapped. UseNumber keeps int64 values exact across it.
//
// A payload that is not a JSON object has nowhere to put the key. Those are
// returned unchanged rather than restructured: losing attribution is recoverable
// from the server-side audit trail, whereas reshaping a payload silently breaks
// the command.
func withActor(payload any, actor string) (any, bool) {
	if actor == "" {
		actor = ActorSystem
	}
	if payload == nil {
		return map[string]any{actorPayloadKey: actor}, true
	}
	if m, ok := payload.(map[string]any); ok {
		out := make(map[string]any, len(m)+1)
		for k, v := range m {
			out[k] = v
		}
		out[actorPayloadKey] = actor
		return out, true
	}

	raw, err := json.Marshal(payload)
	if err != nil || len(raw) == 0 || raw[0] != '{' {
		return payload, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return payload, false
	}
	m[actorPayloadKey] = actor
	return m, true
}

func sendSignedCommand(store *state.Store, clientID string, event string, payload any, log *logging.Logger) bool {
	entry := store.GetClient(clientID)
	if entry == nil {
		log.Warn("send command: client not found", "clientId", clientID, "event", event)
		return false
	}
	return sendTo(entry, event, payload, log)
}

// sendTo signs and writes a command. Every command to every machine passes through here, so
// this is where it is refused if the machine's state or scope doesn't allow it.
func sendTo(entry *state.ClientEntry, event string, payload any, log *logging.Logger) bool {
	clientID := entry.ClientID
	entry.Mu.Lock()
	refusal := refusalOf(entry, event)
	signer, ok := entry.Signer.(*cmdsig.Signer)
	conn := entry.Conn
	entry.Mu.Unlock()

	if refusal != "" {
		log.Warn("send command: refused", "clientId", clientID, "event", event, "reason", refusal)
		return false
	}

	if !ok || signer == nil {
		log.Error("send command: no signer for client", "clientId", clientID, "event", event)
		return false
	}

	envelope, err := signer.Sign(event, payload)
	if err != nil {
		log.Error("sign command failed", "clientId", clientID, "event", event, "error", err)
		return false
	}

	// Wrap the signed envelope in our protocol message format
	envBytes, err := json.Marshal(envelope)
	if err != nil {
		log.Error("marshal envelope failed", "clientId", clientID, "event", event, "error", err)
		return false
	}

	msg, err := Encode("signed_command", json.RawMessage(envBytes))
	if err != nil {
		log.Error("encode command message failed", "clientId", clientID, "event", event, "error", err)
		return false
	}

	writeCtx, writeCancel := context.WithTimeout(context.Background(), WriteTimeout)
	defer writeCancel()
	if err := conn.Write(writeCtx, websocket.MessageText, msg); err != nil {
		log.Warn("send command failed", "clientId", clientID, "event", event, "error", err)
		return false
	}

	log.Debug("sent signed command", "clientId", clientID, "event", event, "seq", envelope.Seq)
	return true
}

// auditAgentAuthFailure records a rejected agent handshake.
func (h *AgentHandler) auditAgentAuthFailure(r *http.Request, clientID, reason string) {
	if h.audit == nil {
		return
	}
	// Reachable without a valid handshake, so throttled.
	h.audit.EmitThrottled(audit.Event{
		Type:      audit.TypeAgentAuthFail,
		Outcome:   audit.OutcomeDeny,
		Actor:     "agent:" + clientID,
		ClientID:  clientID,
		Remote:    audit.RemoteIP(r),
		UserAgent: r.UserAgent(),
		Detail:    map[string]any{"reason": reason},
	})
}
