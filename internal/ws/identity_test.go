package ws

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/austinkregel/compute-agent-server/internal/clientaddr"
	"github.com/austinkregel/compute-agent-server/internal/database"
	"github.com/austinkregel/compute-agent-server/internal/devices"
	"github.com/austinkregel/compute-agent-server/internal/ratelimit"
	"github.com/austinkregel/compute-agent-server/internal/state"
	"github.com/austinkregel/compute-agent/pkg/cmdsig"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

type keyServer struct {
	url     string
	store   *state.Store
	handler *AgentHandler
	devices *devices.Registry
}

func setupKeyServer(t *testing.T) *keyServer {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open("sqlite://" + filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := devices.Open(db, filepath.Join(dir, "server.key"), true, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	s := &keyServer{store: state.New(), devices: reg}
	s.handler = NewAgentHandler(s.store, testLogger(t), testAuthToken, time.Minute)
	s.handler.SetDevices(reg)
	proxies, err := clientaddr.ParseProxies([]string{"127.0.0.0/8", "::1/128"})
	if err != nil {
		t.Fatal(err)
	}
	handler := clientaddr.Middleware(proxies, s.handler)
	var handlers sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		server.Close()
		// Close doesn't wait for WebSockets, whose handlers still write to the database.
		handlers.Wait()
	})
	s.url = "ws" + strings.TrimPrefix(server.URL, "http")
	return s
}

func (s *keyServer) register(t *testing.T, name string) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := s.devices.NewCode(deviceauth.ScopeFull, name, name)
	if err != nil {
		t.Fatal(err)
	}
	r, err := deviceauth.NewRegistration(key, name, code, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.devices.Register(r); err != nil {
		t.Fatal(err)
	}
	return key
}

func (s *keyServer) approve(t *testing.T, name, scope string) {
	t.Helper()
	all, err := s.devices.Devices()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
		if d.ClientID == name {
			if _, _, err := s.devices.Approve(name, scope, s.devices.Fingerprint(d), "ada"); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no %s", name)
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func read(t *testing.T, conn *websocket.Conn, event string, into any) {
	t.Helper()
	_, raw, err := conn.Read(testContext(t))
	if err != nil {
		t.Fatalf("waiting for %s: %v", event, err)
	}
	msg, err := Decode(raw)
	if err != nil || msg.Event != event {
		t.Fatalf("got %s (%v), want %s", raw, err, event)
	}
	if err := json.Unmarshal(msg.Data, into); err != nil {
		t.Fatal(err)
	}
}

func send(t *testing.T, conn *websocket.Conn, event string, data any) {
	t.Helper()
	msg, err := Encode(event, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(testContext(t), websocket.MessageText, msg); err != nil {
		t.Fatal(err)
	}
}

// challenge connects and returns the server's nonce.
func (s *keyServer) challenge(t *testing.T) (*websocket.Conn, string) {
	t.Helper()
	conn, _, err := websocket.Dial(testContext(t), s.url+"?auth=key", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	var data struct{ Nonce string }
	read(t, conn, "challenge", &data)
	if len(data.Nonce) != 64 {
		t.Fatalf("nonce %q", data.Nonce)
	}
	return conn, data.Nonce
}

type hello struct {
	ClientID string `json:"clientId"`
	Nonce    string `json:"nonce"`
	Sig      string `json:"sig"`
}

func (s *keyServer) hello(name, serverNonce string, key ed25519.PrivateKey) (hello, deviceauth.Session) {
	session := deviceauth.Session{Name: name, ServerNonce: serverNonce, AgentNonce: "agent-nonce"}
	return hello{name, session.AgentNonce, session.SignConnect(key, s.devices.ServerKey())}, session
}

func (s *keyServer) connect(t *testing.T, name string, key ed25519.PrivateKey) (*websocket.Conn, *cmdsig.Verifier, string) {
	t.Helper()
	conn, nonce := s.challenge(t)
	h, session := s.hello(name, nonce, key)
	send(t, conn, "hello", h)
	var ack struct{ State, Scope, Sig string }
	read(t, conn, "hello_ack", &ack)
	if err := session.VerifyWelcome(s.devices.ServerKey(), ack.Sig, ack.State, ack.Scope); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the connection to count", func() bool { return s.store.HasClient(name) })
	return conn, cmdsig.NewKeyVerifier(s.devices.ServerKey(), session.ID()), ack.State
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

func command(t *testing.T, conn *websocket.Conn, v *cmdsig.Verifier, event string) map[string]any {
	t.Helper()
	var env cmdsig.SignedEnvelope
	read(t, conn, "signed_command", &env)
	if err := v.Verify(&env); err != nil {
		t.Fatalf("%s: %v", env.Event, err)
	}
	if env.Event != event {
		t.Fatalf("got the command %s %s, want %s", env.Event, env.Payload, event)
	}
	var payload map[string]any
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func closedWith(t *testing.T, conn *websocket.Conn, code websocket.StatusCode, reason string) {
	t.Helper()
	for {
		_, _, err := conn.Read(testContext(t))
		if err == nil {
			continue
		}
		want := websocket.CloseError{Code: code, Reason: reason}
		if websocket.CloseStatus(err) != code || !strings.Contains(err.Error(), want.Error()) {
			t.Errorf("closed with %v, want %v", err, want)
		}
		return
	}
}

func TestKey_RefusalsAllLookTheSame(t *testing.T) {
	s := setupKeyServer(t)
	key := s.register(t, "attic-pc")
	other := s.register(t, "cellar-pc")
	server2 := ed25519.NewKeyFromSeed(make([]byte, 32)).Public().(ed25519.PublicKey)

	// What was good on an earlier connection.
	conn, nonce := s.challenge(t)
	old, _ := s.hello("attic-pc", nonce, key)
	send(t, conn, "hello", old)
	read(t, conn, "hello_ack", &struct{}{})
	waitFor(t, "the connection to count", func() bool { return s.store.HasClient("attic-pc") })
	first := s.store.GetClient("attic-pc")

	for name, message := range map[string]func(nonce string) (string, any){
		"replay of an old hello": func(string) (string, any) { return "hello", old },
		"another machine's key":  func(n string) (string, any) { h, _ := s.hello("attic-pc", n, other); return "hello", h },
		"unknown name":           func(n string) (string, any) { h, _ := s.hello("shed-pc", n, key); return "hello", h },
		"impossible name":        func(n string) (string, any) { h, _ := s.hello("../x", n, key); return "hello", h },
		"no signature":           func(string) (string, any) { return "hello", hello{ClientID: "attic-pc", Nonce: "n"} },
		"no nonce": func(n string) (string, any) {
			session := deviceauth.Session{Name: "attic-pc", ServerNonce: n}
			return "hello", hello{"attic-pc", "", session.SignConnect(key, s.devices.ServerKey())}
		},
		"signed for another server": func(n string) (string, any) {
			session := deviceauth.Session{Name: "attic-pc", ServerNonce: n, AgentNonce: "a"}
			return "hello", hello{"attic-pc", "a", session.SignConnect(key, server2)}
		},
		"not a hello":   func(string) (string, any) { return "stats", map[string]any{} },
		"not an object": func(string) (string, any) { return "hello", "x" },
		"too large": func(n string) (string, any) {
			h, _ := s.hello("attic-pc", n, key)
			return "hello", map[string]any{"clientId": h.ClientID, "nonce": h.Nonce, "sig": h.Sig, "more": strings.Repeat("x", maxHello)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn, nonce := s.challenge(t)
			event, data := message(nonce)
			send(t, conn, event, data)
			closedWith(t, conn, statusAuthFailed, "authentication failed")
		})
	}
	if s.store.GetClient("attic-pc") != first {
		t.Error("a failure took the place of the machine's connection")
	}
	if len(s.store.ClientIDs()) != 1 {
		t.Errorf("connected: %v", s.store.ClientIDs())
	}
}

func TestKey_HelloHasToComeSoon(t *testing.T) {
	s := setupKeyServer(t)
	s.handler.helloTimeout = 50 * time.Millisecond
	conn, _ := s.challenge(t)
	closedWith(t, conn, statusAuthFailed, "authentication failed")
}

func TestKey_RevokedIsOnlyToldToTheMachine(t *testing.T) {
	s := setupKeyServer(t)
	key := s.register(t, "attic-pc")
	conn, _, _ := s.connect(t, "attic-pc", key)
	if _, err := s.devices.Revoke("attic-pc"); err != nil {
		t.Fatal(err)
	}
	if s.store.HasClient("attic-pc") {
		t.Error("it still counts as connected")
	}
	closedWith(t, conn, statusRevoked, "revoked")

	conn, nonce := s.challenge(t)
	h, _ := s.hello("attic-pc", nonce, key)
	send(t, conn, "hello", h)
	closedWith(t, conn, statusRevoked, "revoked")

	conn, nonce = s.challenge(t)
	h, _ = s.hello("attic-pc", nonce, s.register(t, "cellar-pc"))
	send(t, conn, "hello", h)
	closedWith(t, conn, statusAuthFailed, "authentication failed")
}

func TestKey_NewConnectionReplacesTheOldOne(t *testing.T) {
	s := setupKeyServer(t)
	key := s.register(t, "attic-pc")
	old, _, _ := s.connect(t, "attic-pc", key)
	first := s.store.GetClient("attic-pc")
	s.connect(t, "attic-pc", key)
	waitFor(t, "the new connection", func() bool { return s.store.GetClient("attic-pc") != first })
	closedWith(t, old, websocket.StatusGoingAway, "superseded by a newer connection")
	if !s.store.HasClient("attic-pc") {
		t.Error("the old one took the new one with it")
	}
}

// Every command there is goes through SendSignedCommand. Only those of the table in the
// protocol come out of it.
func TestKey_CommandsByStateAndScope(t *testing.T) {
	s := setupKeyServer(t)
	key := s.register(t, "attic-pc")
	allowed := make(chan string, 4)
	restricted := make(chan string, 4)
	s.handler.OnAllowed = func(id string) { allowed <- id }
	s.handler.OnRestricted = func(id string) { restricted <- id }
	log := testLogger(t)
	conn, v, st := s.connect(t, "attic-pc", key)
	if st != deviceauth.StatePending {
		t.Fatalf("state %s", st)
	}
	commands := []string{
		"shell_start", "shell_input", "exec_request", "admin_run", "file_get_request", "sync_keys", "exec_allowlist",
		"kiosk_set", "switch_variant", "check_updates", "sms_send", "container_inventory", "identity_offer", "identity_accepted",
	}
	none := func(when string) {
		t.Helper()
		for _, c := range commands {
			if SendSignedCommandAs(s.store, "attic-pc", c, map[string]any{}, "ada", log) || Refusal(s.store, "attic-pc", c) == "" {
				t.Errorf("%s: %s was sent", when, c)
			}
		}
	}
	none("pending")
	if SendSignedCommand(s.store, "attic-pc", "agent_update", nil, log) {
		t.Error("pending: agent_update was sent")
	}

	s.approve(t, "attic-pc", deviceauth.ScopeReporting)
	// Had one of those above been sent, it would come first.
	if got := command(t, conn, v, "device_state"); got["state"] != "approved" || got["scope"] != "reporting" {
		t.Errorf("told %v", got)
	}
	none("reporting")
	if !SendSignedCommand(s.store, "attic-pc", "agent_update", nil, log) {
		t.Error("reporting: agent_update was refused")
	}
	command(t, conn, v, "agent_update")

	s.approve(t, "attic-pc", deviceauth.ScopeFull)
	if got := command(t, conn, v, "device_state"); got["scope"] != "full" {
		t.Errorf("told %v", got)
	}
	if id := <-allowed; id != "attic-pc" {
		t.Error(id)
	}
	if !SendSignedCommandAs(s.store, "attic-pc", "exec_request", map[string]any{"command": "id"}, "ada", log) {
		t.Error("full: exec_request was refused")
	}
	if got := command(t, conn, v, "exec_request"); got["command"] != "id" || got["_actor"] != "ada" {
		t.Errorf("got %v", got)
	}

	s.approve(t, "attic-pc", deviceauth.ScopeReporting)
	command(t, conn, v, "device_state")
	<-restricted
	none("reporting again")
	if len(allowed)+len(restricted) != 0 {
		t.Error("said more often than it happened")
	}
}

// The zero value of Access is a mistake, not a permission.
func TestAccess_NothingByDefault(t *testing.T) {
	for _, event := range []string{"device_state", "agent_update", "identity_offer", "identity_accepted", "admin_run"} {
		if mayReceive(state.Access{}, event) {
			t.Errorf("%s", event)
		}
	}
	if maySend(state.Access{}, "exec_result") {
		t.Error("exec_result was taken")
	}
	if mayReceive(state.Access{State: deviceauth.StateRevoked, Scope: deviceauth.ScopeFull}, "device_state") {
		t.Error("revoked")
	}
}

func TestKey_EventsByState(t *testing.T) {
	s := setupKeyServer(t)
	events := make(chan string, 16)
	s.handler.OnEvent = func(_ string, msg *Message) { events <- msg.Event }
	conn, v, _ := s.connect(t, "attic-pc", s.register(t, "attic-pc"))
	report := func() {
		t.Helper()
		for _, event := range []string{"shell_output", "exec_result", "admin_result", "sms_received", "kiosk_status", "agent_update_result", "identity_register", "container_metrics"} {
			send(t, conn, event, map[string]any{})
		}
		send(t, conn, "stats", map[string]any{"data": map[string]any{
			"hostname": "attic", "sharedSecretPresent": true, "direct": map[string]any{"addr": "192.0.2.1:9"},
		}})
	}
	pub := func() state.PublicClient { return s.store.PublicClients()[0] }

	report()
	if a, b := <-events, <-events; a != "container_metrics" || b != "stats" {
		t.Errorf("pending: %s, %s", a, b)
	}
	if p := pub(); p.Hostname != "attic" || p.DirectAddr != "" || p.DeviceState != "pending" || p.DeviceScope != "full" {
		t.Errorf("pending: %+v", p)
	}
	if all, _ := s.devices.Devices(); !all[0].SharedSecretPresent {
		t.Error("sharedSecretPresent isn't kept")
	}

	s.approve(t, "attic-pc", deviceauth.ScopeReporting)
	command(t, conn, v, "device_state")
	report()
	if a, b := <-events, <-events; a != "container_metrics" || b != "stats" {
		t.Errorf("reporting: %s, %s", a, b)
	}

	s.approve(t, "attic-pc", deviceauth.ScopeFull)
	command(t, conn, v, "device_state")
	report()
	for want := range strings.FieldsSeq("shell_output exec_result admin_result sms_received kiosk_status agent_update_result identity_register container_metrics stats") {
		if got := <-events; got != want {
			t.Errorf("full: %s, want %s", got, want)
		}
	}
	if p := pub(); p.DirectAddr == "" || p.DeviceState != "approved" || p.DeviceScope != "full" {
		t.Errorf("full: %+v", p)
	}
	s.approve(t, "attic-pc", deviceauth.ScopeReporting)
	if p := pub(); p.DirectAddr != "" || p.DeviceScope != "reporting" {
		t.Errorf("reporting again: %+v", p)
	}
}

func TestKey_LargeFramesAfterHello(t *testing.T) {
	s := setupKeyServer(t)
	conn, _, _ := s.connect(t, "attic-pc", s.register(t, "attic-pc"))
	send(t, conn, "stats", map[string]any{"hostname": "attic", "more": strings.Repeat("x", 500<<10)})
	waitFor(t, "the stats", func() bool { return s.store.GetStats("attic-pc") != nil })
}

func TestKey_FailuresAreLimited(t *testing.T) {
	s := setupKeyServer(t)
	now := time.UnixMilli(1_798_000_000_000)
	s.handler.keyAttempts = ratelimit.New(time.Minute, 3, 5, func() time.Time { return now })
	key := s.register(t, "attic-pc")
	dial := func(address string) (*websocket.Conn, *http.Response) {
		t.Helper()
		conn, resp, err := websocket.Dial(testContext(t), s.url+"?auth=key", &websocket.DialOptions{HTTPHeader: http.Header{"X-Forwarded-For": {address}}})
		if err != nil {
			return nil, resp
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn, resp
	}
	try := func(address string, good bool) (status int) {
		t.Helper()
		conn, resp := dial(address)
		if conn == nil {
			if resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get("Retry-After") != "60" {
				t.Errorf("Retry-After: %q", resp.Header.Get("Retry-After"))
			}
			return resp.StatusCode
		}
		var data struct{ Nonce string }
		read(t, conn, "challenge", &data)
		h, _ := s.hello("attic-pc", data.Nonce, key)
		if !good {
			h.Sig = ""
		}
		send(t, conn, "hello", h)
		if good {
			read(t, conn, "hello_ack", &struct{}{})
		} else {
			closedWith(t, conn, statusAuthFailed, "authentication failed")
		}
		return resp.StatusCode
	}
	for range 6 {
		if got := try("192.0.2.1", true); got != 101 {
			t.Fatalf("a success was counted: %d", got)
		}
	}
	for range 3 {
		try("198.51.100.1", false)
	}
	if got := try("198.51.100.1", true); got != 429 {
		t.Errorf("after three failures: %d", got)
	}
	try("198.51.100.2", false)
	try("198.51.100.2", false)
	if got := try("198.51.100.3", false); got != 429 {
		t.Errorf("after five failures overall: %d", got)
	}
	if got := try("192.0.2.1", true); got != 101 {
		t.Errorf("a machine at an address that is known: %d", got)
	}
	now = now.Add(time.Minute)
	if got := try("198.51.100.1", true); got != 101 {
		t.Errorf("a minute later: %d", got)
	}
}

// --- The shared secret ---

func (s *keyServer) connectShared(t *testing.T, name string) (*websocket.Conn, *cmdsig.Verifier, *http.Response) {
	t.Helper()
	conn, resp, err := websocket.Dial(testContext(t), s.url+"?"+agentAuthQuery(name, testAuthToken), nil)
	if err != nil {
		return nil, nil, resp
	}
	t.Cleanup(func() { conn.CloseNow() })
	var ack struct{ SessionNonce string }
	read(t, conn, "hello_ack", &ack)
	return conn, cmdsig.NewVerifier(cmdsig.DeriveSessionKey(testAuthToken, ack.SessionNonce)), resp
}

func TestMigration(t *testing.T) {
	s := setupKeyServer(t)
	restricted := make(chan string, 1)
	s.handler.OnRestricted = func(id string) { restricted <- id }
	log := testLogger(t)
	conn, v, _ := s.connectShared(t, "old-server")
	offer := command(t, conn, v, "identity_offer")
	if offer["serverPublicKey"] != deviceauth.EncodeKey(s.devices.ServerKey()) {
		t.Fatalf("offer %v", offer)
	}
	if !SendSignedCommand(s.store, "old-server", "exec_request", nil, log) {
		t.Error("a machine on the shared secret works as before")
	}
	command(t, conn, v, "exec_request")
	if p := s.store.PublicClients()[0]; p.DeviceState != "" || p.DeviceScope != "" {
		t.Errorf("%+v", p)
	}

	// Nobody can take the name with a code meanwhile.
	code, _, err := s.devices.NewCode(deviceauth.ScopeFull, "ada", "ada")
	if err != nil {
		t.Fatal(err)
	}
	_, key, _ := ed25519.GenerateKey(nil)
	reg, _ := deviceauth.NewRegistration(key, "old-server", code, time.Now())
	if _, _, err := s.devices.Register(reg); err != database.ErrNameTaken {
		t.Errorf("registering a connected name: %v", err)
	}

	send(t, conn, "identity_register", map[string]any{
		"publicKey": deviceauth.EncodeKey(key.Public().(ed25519.PublicKey)),
		"sig":       deviceauth.SignMigration(key, "old-server", offer["nonce"].(string)),
	})
	accepted := command(t, conn, v, "identity_accepted")
	if accepted["state"] != "pending" || accepted["nonce"] == "" || accepted["serverPublicKey"] != offer["serverPublicKey"] {
		t.Errorf("accepted %v", accepted)
	}
	<-restricted
	if SendSignedCommand(s.store, "old-server", "exec_request", nil, log) {
		t.Error("a command was sent to a pending machine, over its old connection")
	}
	all, _ := s.devices.Devices()
	if len(all) != 1 || all[0].State != "pending" || all[0].Source != database.SourceMigrated || all[0].MaxScope != "full" {
		t.Fatalf("%+v", all)
	}
	number := deviceauth.CheckNumber(key.Public().(ed25519.PublicKey), s.devices.ServerKey(), accepted["nonce"].(string))
	if s.devices.CheckNumber(all[0]) != number {
		t.Error("the check numbers differ")
	}

	if _, _, resp := s.connectShared(t, "old-server"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the shared secret still works for the name: %d", resp.StatusCode)
	}
	_, _, st := s.connect(t, "old-server", key)
	if st != "pending" {
		t.Errorf("state %s", st)
	}
	closedWith(t, conn, websocket.StatusGoingAway, "superseded by a newer connection")
	if got := s.handler.SharedSecretClients(); len(got) != 0 {
		t.Errorf("still on the shared secret: %v", got)
	}
}

func TestMigration_BadProof(t *testing.T) {
	s := setupKeyServer(t)
	_, key, _ := ed25519.GenerateKey(nil)
	for name, sign := range map[string]func(nonce string) string{
		"another nonce": func(string) string { return deviceauth.SignMigration(key, "old-server", "aa") },
		"another name":  func(n string) string { return deviceauth.SignMigration(key, "shed-pc", n) },
		"none":          func(string) string { return "" },
	} {
		conn, v, _ := s.connectShared(t, "old-server")
		offer := command(t, conn, v, "identity_offer")
		answer := map[string]any{"publicKey": deviceauth.EncodeKey(key.Public().(ed25519.PublicKey)), "sig": sign(offer["nonce"].(string))}
		send(t, conn, "identity_register", answer)
		// An offer is good for one answer.
		answer["sig"] = deviceauth.SignMigration(key, "old-server", offer["nonce"].(string))
		send(t, conn, "identity_register", answer)
		send(t, conn, "stats", map[string]any{"name": name})
		waitFor(t, "the events to be read", func() bool { return s.store.GetStats("old-server")["name"] == name })
		if all, _ := s.devices.Devices(); len(all) != 0 {
			t.Fatalf("%s: registered %+v", name, all)
		}
	}
}

func TestSharedSecret_SwitchedOff(t *testing.T) {
	s := setupKeyServer(t)
	conn, _, _ := s.connectShared(t, "old-server")
	own, _, _ := s.connect(t, "attic-pc", s.register(t, "attic-pc"))
	if err := s.devices.SetSharedSecretAccepted(false); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(s.store.ClientIDs()); got != "[attic-pc]" {
		t.Errorf("connected: %s", got)
	}
	closedWith(t, conn, statusAuthFailed, "authentication failed")
	if _, _, resp := s.connectShared(t, "old-server"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status %d", resp.StatusCode)
	}
	send(t, own, "stats", map[string]any{"hostname": "attic"})
	waitFor(t, "the other machine to go on", func() bool { return s.store.GetStats("attic-pc") != nil })
	if err := s.devices.SetSharedSecretAccepted(true); err != nil {
		t.Fatal(err)
	}
	if conn, _, _ := s.connectShared(t, "old-server"); conn == nil {
		t.Error("switched on again, but refused")
	}
}

func TestSharedSecret_EmptyIsNone(t *testing.T) {
	s := setupKeyServer(t)
	s.handler.authToken = ""
	_, resp, err := websocket.Dial(testContext(t), s.url+"?"+agentAuthQuery("old-server", ""), nil)
	if err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("%v, %v", resp, err)
	}
}
