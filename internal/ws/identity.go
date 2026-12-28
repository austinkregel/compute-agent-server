package ws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"nhooyr.io/websocket"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/database"
	"github.com/austinkregel/compute-agent-server/internal/devices"
	"github.com/austinkregel/compute-agent-server/internal/ratelimit"
	"github.com/austinkregel/compute-agent-server/internal/state"
	"github.com/austinkregel/compute-agent/pkg/cmdsig"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

// Machines with a key of their own. docs/DEVICE-IDENTITY.md in compute-agent describes the
// messages.

const (
	statusAuthFailed websocket.StatusCode = 4401
	statusRevoked    websocket.StatusCode = 4403

	// authFailed is all that is said about a failure.
	authFailed = "authentication failed"

	helloTimeout = 10 * time.Second
	maxHello     = 4 << 10

	// Attempts a minute that don't prove who they are. Many machines can share an address,
	// and all come back at once when this server starts.
	keyAttemptsPerAddress = 60
	keyAttemptsOverall    = 600

	// secretNoteInterval is how often a machine can change what is stored about its
	// configuration.
	secretNoteInterval = time.Minute
)

// SetDevices attaches the registered machines. Called during server wiring.
func (h *AgentHandler) SetDevices(d *devices.Registry) {
	h.devices = d
	d.SetLive(h)
}

func (h *AgentHandler) admitSharedSecret(clientID string, add func()) error {
	if h.devices == nil {
		add()
		return nil
	}
	return h.devices.AdmitSharedSecret(clientID, add)
}

// serveKey connects a machine that proves with its own key which one it is.
func (h *AgentHandler) serveKey(w http.ResponseWriter, r *http.Request) {
	address := audit.RemoteIP(r)
	if h.devices == nil {
		http.Error(w, authFailed, http.StatusUnauthorized)
		return
	}
	// Every attempt counts until it succeeds. So many at once are limited too.
	if wait, ok := h.keyAttempts.Take(address); !ok {
		h.auditAgentAuthFailure(r, "", "too many attempts")
		ratelimit.Refuse(w, wait)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Agent connections come from Go clients, not browsers — no origin check needed.
		InsecureSkipVerify: true,
	})
	if err != nil {
		h.log.Warn("agent ws upgrade failed", "remote", r.RemoteAddr, "error", err)
		return
	}
	refuse := func(clientID string, err error) {
		h.log.Warn("agent auth: key refused", "clientId", clientID, "error", err, "remote", r.RemoteAddr)
		if errors.Is(err, devices.ErrRevoked) {
			h.auditAgentAuthFailure(r, clientID, "revoked")
			conn.Close(statusRevoked, "revoked")
			return
		}
		h.auditAgentAuthFailure(r, clientID, "key not accepted")
		conn.Close(statusAuthFailed, authFailed)
	}

	session, signature, err := h.hello(r.Context(), conn)
	if err != nil {
		refuse(session.Name, err)
		return
	}
	device, err := h.devices.Authenticate(session, signature)
	if err == nil || errors.Is(err, devices.ErrRevoked) {
		h.keyAttempts.Succeeded(address)
	}
	if err != nil {
		refuse(session.Name, err)
		return
	}

	conn.SetReadLimit(1 << 20)
	err = write(r.Context(), conn, "hello_ack", map[string]string{
		"state": device.State, "scope": device.Scope,
		"sig": session.SignWelcome(h.devices.PrivateKey(), device.State, device.Scope),
	})
	if err != nil {
		h.log.Warn("failed to send hello_ack", "clientId", device.ClientID, "error", err)
		conn.Close(websocket.StatusInternalError, "hello_ack failed")
		return
	}

	// Only now is it the machine's connection. What it was told may have changed since.
	entry := &state.ClientEntry{
		ClientID:     device.ClientID,
		Conn:         conn,
		SessionNonce: session.ServerNonce,
		Signer:       cmdsig.NewKeySigner(h.devices.PrivateKey(), session.ID()),
	}
	var now database.Device
	err = h.devices.Admit(device, func(d database.Device) {
		now = d
		entry.Access = state.Access{State: d.State, Scope: d.Scope}
		h.add(entry)
	})
	if err != nil {
		refuse(device.ClientID, err)
		return
	}
	if now.State != device.State || now.Scope != device.Scope {
		h.tellState(entry)
	}

	h.log.Info("agent connected", "clientId", device.ClientID, "remote", r.RemoteAddr, "state", now.State, "scope", now.Scope)
	if h.audit != nil {
		h.audit.EmitAccess(audit.Event{
			Type:     audit.TypeAgentConnect,
			Outcome:  audit.OutcomeAllow,
			Actor:    "agent:" + device.ClientID,
			ClientID: device.ClientID,
			Remote:   address,
			Detail:   map[string]any{"state": now.State, "scope": now.Scope},
		})
	}
	h.serve(r, entry)
}

// hello sends the challenge and reads the machine's answer. The session has a name only if
// it is one that a machine can have.
func (h *AgentHandler) hello(ctx context.Context, conn *websocket.Conn) (deviceauth.Session, string, error) {
	var s deviceauth.Session
	nonce, err := deviceauth.NewNonce()
	if err != nil {
		return s, "", err
	}
	// Not a deadline of Read: that would drop the connection without the code that says why.
	timeout := time.AfterFunc(h.helloTimeout, func() { conn.Close(statusAuthFailed, authFailed) })
	defer timeout.Stop()
	if err := write(ctx, conn, "challenge", map[string]string{"nonce": nonce}); err != nil {
		return s, "", err
	}
	_, reader, err := conn.Reader(ctx)
	if err != nil {
		return s, "", err
	}
	// Not SetReadLimit either: it closes with a code and a reason of its own.
	raw, err := io.ReadAll(io.LimitReader(reader, maxHello+1))
	if err != nil {
		return s, "", err
	}
	if len(raw) > maxHello {
		return s, "", errors.New("hello too large")
	}
	var data struct {
		ClientID string `json:"clientId"`
		Nonce    string `json:"nonce"`
		Sig      string `json:"sig"`
	}
	msg, err := Decode(raw)
	if err == nil && msg.Event != "hello" {
		err = errors.New("no hello")
	}
	if err == nil {
		err = json.Unmarshal(msg.Data, &data)
	}
	if err == nil {
		err = deviceauth.CheckName(data.ClientID)
	}
	if err != nil {
		return s, "", err
	}
	s.Name = data.ClientID
	if data.Nonce == "" {
		return s, "", errors.New("hello without a nonce")
	}
	if !timeout.Stop() {
		return s, "", errors.New("hello too late")
	}
	s.ServerNonce, s.AgentNonce = nonce, data.Nonce
	return s, data.Sig, nil
}

func write(ctx context.Context, conn *websocket.Conn, event string, data any) error {
	msg, err := Encode(event, data)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, WriteTimeout)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, msg)
}

// --- Moving off the shared secret ---

// offerIdentity asks a machine that is connected with the shared secret to register a key,
// and returns the nonce it has to sign. An agent that doesn't know of this ignores it.
func (h *AgentHandler) offerIdentity(entry *state.ClientEntry) string {
	entry.Mu.Lock()
	shared := entry.Access.SharedSecret
	entry.Mu.Unlock()
	if h.devices == nil || !shared {
		return ""
	}
	nonce, err := deviceauth.NewNonce()
	if err != nil {
		h.log.Error("generate identity nonce failed", "clientId", entry.ClientID, "error", err)
		return ""
	}
	if !h.tell(entry, "identity_offer", map[string]any{
		"serverPublicKey": deviceauth.EncodeKey(h.devices.ServerKey()), "nonce": nonce,
	}) {
		return ""
	}
	return nonce
}

// tell sends a command from this server itself over one connection.
func (h *AgentHandler) tell(entry *state.ClientEntry, event string, payload any) bool {
	payload, _ = withActor(payload, ActorSystem)
	return sendTo(entry, event, payload, h.log)
}

// migrate registers the key of a machine that is connected with the shared secret. Its
// connection is as limited as the machine from then on, until it comes back with the key.
func (h *AgentHandler) migrate(r *http.Request, entry *state.ClientEntry, offer string, data json.RawMessage) {
	var answer struct {
		PublicKey string `json:"publicKey"`
		Sig       string `json:"sig"`
	}
	err := json.Unmarshal(data, &answer)
	var registered deviceauth.Registered
	var device database.Device
	if err == nil {
		registered, device, err = h.devices.Migrate(entry.ClientID, answer.PublicKey, answer.Sig, offer, func(d database.Device) {
			entry.Mu.Lock()
			entry.Access.State, entry.Access.Scope = d.State, d.Scope
			entry.Mu.Unlock()
		})
	}
	event := audit.Event{
		Type:     audit.TypeDeviceMigrated,
		Outcome:  audit.OutcomeAllow,
		Actor:    "agent:" + entry.ClientID,
		ClientID: entry.ClientID,
		Remote:   audit.RemoteIP(r),
	}
	if err != nil {
		h.log.Error("machine can't be moved off the shared secret", "clientId", entry.ClientID, "error", err)
		event.Outcome, event.Detail = audit.OutcomeDeny, map[string]any{"reason": err.Error()}
	} else {
		event.Detail = map[string]any{"fingerprint": h.devices.Fingerprint(device)}
		if !h.tell(entry, "identity_accepted", registered) {
			event.Outcome, event.Detail["reason"] = audit.OutcomeDeny, "the machine could not be told"
			if err := h.devices.UndoMigration(device); err != nil {
				h.log.Error("machine is registered but doesn't know; delete it so that it can try again",
					"clientId", entry.ClientID, "error", err)
			}
		}
		h.restricted(entry.ClientID)
	}
	if h.audit != nil {
		h.audit.EmitAccess(event)
	}
}

// noteSharedSecret keeps whether the machine says that its configuration still has the
// shared secret.
func (h *AgentHandler) noteSharedSecret(entry *state.ClientEntry, stats map[string]any) {
	if h.devices == nil {
		return
	}
	present, _ := stats["sharedSecretPresent"].(bool)
	entry.Mu.Lock()
	now := time.Now()
	unchanged := !entry.SecretNotedAt.IsZero() && (present == entry.SharedSecretPresent || now.Sub(entry.SecretNotedAt) < secretNoteInterval)
	if !unchanged {
		entry.SharedSecretPresent, entry.SecretNotedAt = present, now
	}
	entry.Mu.Unlock()
	if unchanged {
		return
	}
	if err := h.devices.SetSharedSecretPresent(entry.ClientID, present); err != nil {
		h.log.Error("device not updated", "clientId", entry.ClientID, "error", err)
	}
}

// --- devices.Live ---

// UsesSharedSecret implements devices.Live.
func (h *AgentHandler) UsesSharedSecret(clientID string) bool {
	entry := h.store.GetClient(clientID)
	if entry == nil {
		return false
	}
	entry.Mu.Lock()
	defer entry.Mu.Unlock()
	return entry.Access.SharedSecret
}

// SharedSecretClients lists the connected machines that use the shared secret.
func (h *AgentHandler) SharedSecretClients() []string {
	names := []string{}
	for _, clientID := range h.store.ClientIDs() {
		if h.UsesSharedSecret(clientID) {
			names = append(names, clientID)
		}
	}
	return names
}

// Apply implements devices.Live.
func (h *AgentHandler) Apply(clientID, deviceState, scope string) {
	entry := h.store.GetClient(clientID)
	if entry == nil {
		return
	}
	entry.Mu.Lock()
	before := limited(entry.Access)
	entry.Access.State, entry.Access.Scope = deviceState, scope
	after := limited(entry.Access)
	if after {
		entry.DirectAddr, entry.DirectCertSHA256, entry.DirectPinRequired = "", "", false
	}
	entry.Mu.Unlock()
	go func() {
		h.tellState(entry)
		if before && !after && h.OnAllowed != nil {
			h.OnAllowed(clientID)
		}
		if !before && after {
			h.restricted(clientID)
		}
	}()
}

// tellState tells a machine what it may be asked for now. Changes that follow each other
// closely are told in order, and the last one told is the one that holds.
func (h *AgentHandler) tellState(entry *state.ClientEntry) {
	entry.StateMu.Lock()
	defer entry.StateMu.Unlock()
	entry.Mu.Lock()
	access := entry.Access
	entry.Mu.Unlock()
	h.tell(entry, "device_state", map[string]any{"state": access.State, "scope": access.Scope})
}

func (h *AgentHandler) restricted(clientID string) {
	if h.OnRestricted != nil {
		h.OnRestricted(clientID)
	}
}

// Cut implements devices.Live.
func (h *AgentHandler) Cut(clientID string, revoked bool) {
	if entry := h.store.GetClient(clientID); entry != nil {
		if revoked {
			h.cut(entry, statusRevoked, "revoked")
		} else {
			h.cut(entry, statusAuthFailed, authFailed)
		}
	}
	if !revoked {
		h.store.ForgetClient(clientID)
	}
}

// CutSharedSecret implements devices.Live.
func (h *AgentHandler) CutSharedSecret() {
	for _, clientID := range h.SharedSecretClients() {
		if entry := h.store.GetClient(clientID); entry != nil {
			h.cut(entry, statusAuthFailed, authFailed)
		}
	}
}

// cut drops a connection. It has no effect any more when this returns; the socket closes
// in the background, because that waits for an answer.
func (h *AgentHandler) cut(entry *state.ClientEntry, code websocket.StatusCode, reason string) {
	removed := h.store.RemoveClientConn(entry.ClientID, entry.Conn)
	go func() {
		if entry.Conn != nil {
			entry.Conn.Close(code, reason)
		}
	}()
	if removed {
		h.log.Info("agent connection closed", "clientId", entry.ClientID, "reason", reason)
		go func() {
			h.restricted(entry.ClientID)
			if h.OnDisconnect != nil {
				h.OnDisconnect(entry.ClientID)
			}
		}()
	}
}
