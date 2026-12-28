package server

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/config"
	"github.com/austinkregel/compute-agent-server/internal/ws"
	"github.com/austinkregel/compute-agent/pkg/cmdsig"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

// controlPlane is a whole server, where everybody is an administrator.
type controlPlane struct {
	*Server
	http     *httptest.Server
	handlers *sync.WaitGroup
}

func start(t *testing.T, cfg *config.Config) *controlPlane {
	t.Helper()
	cfg.InsecureAllowUnauthenticated = true
	srv, err := New(context.Background(), cfg, testLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	var handlers sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		srv.httpServer.Handler.ServeHTTP(w, r)
	}))
	c := &controlPlane{srv, server, &handlers}
	t.Cleanup(c.stop)
	return c
}

func (c *controlPlane) stop() {
	c.http.CloseClientConnections()
	c.http.Close()
	// Close doesn't wait for WebSockets, whose handlers still write to the database.
	c.handlers.Wait()
	c.audit.Close()
}

func (c *controlPlane) call(t *testing.T, method, path string, body any, status int) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(method, c.http.URL+path, strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-For", "192.0.2.66, 198.51.100.7")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	if resp.StatusCode != status {
		t.Fatalf("%s %s: %d %v, want %d", method, path, resp.StatusCode, got, status)
	}
	return got
}

type peer struct {
	conn     *websocket.Conn
	verifier *cmdsig.Verifier
}

func dial(t *testing.T, c *controlPlane, path string) *peer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.http.URL, "http")+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(1 << 20)
	t.Cleanup(func() { conn.CloseNow() })
	return &peer{conn: conn}
}

// until reads up to the next message of this kind that is as wanted.
func (p *peer) until(t *testing.T, event string, ok func(map[string]any) bool) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, raw, err := p.conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", event, err)
		}
		msg, err := ws.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		var data map[string]any
		if err := json.Unmarshal(msg.Data, &data); err != nil {
			t.Fatal(err)
		}
		if msg.Event == event && (ok == nil || ok(data)) {
			return data
		}
	}
}

// command reads the next message, which has to be this command, signed by the server.
func (p *peer) command(t *testing.T, event string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, raw, err := p.conn.Read(ctx)
	if err != nil {
		t.Fatalf("waiting for %s: %v", event, err)
	}
	var msg struct {
		Event string
		Data  cmdsig.SignedEnvelope
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatal(err)
	}
	if err := p.verifier.Verify(&msg.Data); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	if msg.Event != "signed_command" || msg.Data.Event != event {
		t.Fatalf("got %s, want the command %s", raw, event)
	}
	var payload map[string]any
	if err := json.Unmarshal(msg.Data.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func (p *peer) send(t *testing.T, event string, data any) {
	t.Helper()
	raw, err := ws.Encode(event, data)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
}

func (p *peer) closedWith(t *testing.T, code websocket.StatusCode) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := p.conn.Read(ctx); err != nil {
			if websocket.CloseStatus(err) != code {
				t.Errorf("closed with %v, want %d", err, code)
			}
			return
		}
	}
}

// connect is what an agent does. server is the key it pinned.
func connect(t *testing.T, c *controlPlane, name string, key ed25519.PrivateKey, server ed25519.PublicKey) (*peer, string) {
	t.Helper()
	p := dial(t, c, "/ws/agent?auth=key")
	s := deviceauth.Session{Name: name, ServerNonce: p.until(t, "challenge", nil)["nonce"].(string)}
	var err error
	if s.AgentNonce, err = deviceauth.NewNonce(); err != nil {
		t.Fatal(err)
	}
	p.send(t, "hello", map[string]string{"clientId": name, "nonce": s.AgentNonce, "sig": s.SignConnect(key, server)})
	ack := p.until(t, "hello_ack", nil)
	state := ack["state"].(string)
	if err := s.VerifyWelcome(server, ack["sig"].(string), state, ack["scope"].(string)); err != nil {
		t.Fatal(err)
	}
	p.verifier = cmdsig.NewKeyVerifier(server, s.ID())
	return p, state
}

// listed waits for a client list in which a machine is as wanted.
func (p *peer) listed(t *testing.T, name string, connected bool, state, scope any) {
	t.Helper()
	p.until(t, "client_list", func(data map[string]any) bool {
		for _, entry := range data["clientIds"].([]any) {
			e := entry.(map[string]any)
			if e["clientId"] == name {
				return e["connected"] == connected && e["deviceState"] == state && e["deviceScope"] == scope
			}
		}
		return false
	})
}

func deviceOf(t *testing.T, c *controlPlane, name string) map[string]any {
	t.Helper()
	for _, d := range c.call(t, "GET", "/api/devices", nil, 200)["devices"].([]any) {
		if d := d.(map[string]any); d["clientId"] == name {
			return d
		}
	}
	return nil
}

func TestDevice_FromCodeToRevocation(t *testing.T) {
	cfg := minimalConfig(t)
	cfg.TrustedProxies = []string{"127.0.0.0/8", "::1/128"}
	c := start(t, cfg)
	dash := dial(t, c, "/ws/dashboard")
	dash.until(t, "client_list", nil)

	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	code := c.call(t, "POST", "/api/devices/codes", map[string]any{"scope": "full"}, 201)["code"].(string)
	reg, err := deviceauth.NewRegistration(key, "attic-pc", code, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	answer := c.call(t, "POST", "/api/devices/register", reg, 200)
	dash.until(t, "devices_changed", nil)
	server, err := deviceauth.DecodeKey(answer["serverPublicKey"].(string))
	if err != nil {
		t.Fatal(err)
	}

	agent, state := connect(t, c, "attic-pc", key, server)
	if state != "pending" {
		t.Fatalf("state %s", state)
	}
	dash.listed(t, "attic-pc", true, "pending", "full")
	d := deviceOf(t, c, "attic-pc")
	if d["connected"] != true || d["checkNumber"] != deviceauth.CheckNumber(key.Public().(ed25519.PublicKey), server, answer["nonce"].(string)) {
		t.Errorf("%v", d)
	}

	// Nothing gets through to a pending machine, and nobody waits for it to answer.
	asked := time.Now()
	c.call(t, "POST", "/api/server/restart", map[string]any{"clientId": "attic-pc"}, 409)
	c.call(t, "GET", "/api/client/attic-pc/cron", nil, 409)
	c.call(t, "GET", "/api/client/attic-pc/containers", nil, 409)
	c.call(t, "POST", "/api/client/attic-pc/sms/send", map[string]any{"to": "1", "body": "x"}, 409)
	if got := c.call(t, "POST", "/api/server/exec-allowlist", map[string]any{"add": []string{"uptime"}}, 200); got["agentsUpdated"] != 0.0 {
		t.Errorf("allowlist: %v", got)
	}
	dash.send(t, "shell_start", map[string]any{"clientId": "attic-pc"})
	dash.until(t, "shell_error", nil)
	if took := time.Since(asked); took > 3*time.Second {
		t.Errorf("the refusals took %v", took)
	}
	agent.send(t, "exec_result", map[string]any{"requestId": "r", "stdout": "forged"})
	agent.send(t, "stats", map[string]any{"data": map[string]any{"hostname": "attic"}})
	dash.until(t, "stats", nil)

	print := d["fingerprint"].(string)
	c.call(t, "POST", "/api/devices/attic-pc/approve", map[string]any{"scope": "reporting", "fingerprint": print}, 200)
	// The first command of all: none of those above were sent.
	if got := agent.command(t, "device_state"); got["state"] != "approved" || got["scope"] != "reporting" {
		t.Errorf("%v", got)
	}
	dash.listed(t, "attic-pc", true, "approved", "reporting")
	c.call(t, "POST", "/api/server/restart", map[string]any{"clientId": "attic-pc"}, 409)

	c.call(t, "POST", "/api/devices/attic-pc/approve", map[string]any{"scope": "full", "fingerprint": print}, 200)
	agent.command(t, "device_state")
	dash.listed(t, "attic-pc", true, "approved", "full")
	// It missed this one when it connected.
	if got := agent.command(t, "exec_allowlist"); !strings.Contains(fmt.Sprint(got["commands"]), "uptime") {
		t.Errorf("%v", got)
	}
	c.call(t, "POST", "/api/server/restart", map[string]any{"clientId": "attic-pc"}, 200)
	agent.command(t, "admin_run")

	// Less than before ends what is open.
	dash.send(t, "shell_start", map[string]any{"clientId": "attic-pc"})
	session := dash.until(t, "shell_started", nil)["session"]
	agent.command(t, "shell_start")
	c.call(t, "POST", "/api/devices/attic-pc/approve", map[string]any{"scope": "reporting", "fingerprint": print}, 200)
	agent.command(t, "device_state")
	dash.until(t, "shell_closed", func(data map[string]any) bool { return data["session"] == session })

	c.call(t, "POST", "/api/devices/attic-pc/revoke", nil, 200)
	agent.closedWith(t, 4403)
	dash.listed(t, "attic-pc", false, nil, nil)
	if d := deviceOf(t, c, "attic-pc"); d["state"] != "revoked" || d["connected"] != false {
		t.Errorf("%v", d)
	}

	events, err := audit.Read(cfg.AuditLogFile, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type == audit.TypeDeviceRegistered && e.Remote != "198.51.100.7" {
			t.Errorf("registered from %s", e.Remote)
		}
	}
}

func TestDevice_Migration(t *testing.T) {
	c := start(t, minimalConfig(t))
	dash := dial(t, c, "/ws/dashboard")
	ts := time.Now().UnixMilli()
	signed, _ := json.Marshal(map[string]any{"clientId": "old-server", "ts": ts})
	mac := hmac.New(sha256.New, []byte("test-token"))
	mac.Write(signed)
	query := fmt.Sprintf("/ws/agent?clientId=old-server&ts=%d&sig=%s", ts, hex.EncodeToString(mac.Sum(nil)))
	old := dial(t, c, query)
	old.verifier = cmdsig.NewVerifier(cmdsig.DeriveSessionKey("test-token", old.until(t, "hello_ack", nil)["sessionNonce"].(string)))
	old.command(t, "exec_allowlist")
	offer := old.command(t, "identity_offer")
	dash.listed(t, "old-server", true, nil, nil)
	if got := c.call(t, "GET", "/api/devices", nil, 200)["sharedSecret"].(map[string]any); fmt.Sprint(got["clients"]) != "[old-server]" {
		t.Errorf("%v", got)
	}

	_, key, _ := ed25519.GenerateKey(nil)
	old.send(t, "identity_register", map[string]any{
		"publicKey": deviceauth.EncodeKey(key.Public().(ed25519.PublicKey)),
		"sig":       deviceauth.SignMigration(key, "old-server", offer["nonce"].(string)),
	})
	server, err := deviceauth.DecodeKey(old.command(t, "identity_accepted")["serverPublicKey"].(string))
	if err != nil {
		t.Fatal(err)
	}
	dash.until(t, "devices_changed", nil)
	agent, state := connect(t, c, "old-server", key, server)
	if state != "pending" {
		t.Errorf("state %s", state)
	}
	d := deviceOf(t, c, "old-server")
	if d["source"] != "migrated" {
		t.Errorf("%v", d)
	}
	c.call(t, "POST", "/api/devices/old-server/approve", map[string]any{"scope": "full", "fingerprint": d["fingerprint"]}, 200)
	agent.command(t, "device_state")
	agent.command(t, "exec_allowlist")
	if got := c.call(t, "PUT", "/api/devices/shared-secret", map[string]any{"accepted": false}, 200); fmt.Sprint(got["clients"]) != "[]" {
		t.Errorf("%v", got)
	}
	c.call(t, "POST", "/api/server/restart", map[string]any{"clientId": "old-server"}, 200)
	agent.command(t, "admin_run")

	// Deleted, the name is free, and nothing of it is left.
	c.call(t, "DELETE", "/api/devices/old-server", nil, 204)
	agent.closedWith(t, 4401)
	if got := c.call(t, "GET", "/api/status", nil, 200)["clients"].([]any); len(got) != 0 {
		t.Errorf("%v", got)
	}
}

func TestDevice_SurvivesARestart(t *testing.T) {
	cfg := minimalConfig(t)
	cfg.AuthToken = ""
	c := start(t, cfg)
	_, key, _ := ed25519.GenerateKey(nil)
	code := c.call(t, "POST", "/api/devices/codes", map[string]any{"scope": "full"}, 201)["code"].(string)
	reg, _ := deviceauth.NewRegistration(key, "attic-pc", code, time.Now())
	server, err := deviceauth.DecodeKey(c.call(t, "POST", "/api/devices/register", reg, 200)["serverPublicKey"].(string))
	if err != nil {
		t.Fatal(err)
	}
	c.call(t, "POST", "/api/devices/attic-pc/approve", map[string]any{"scope": "full", "fingerprint": deviceOf(t, c, "attic-pc")["fingerprint"]}, 200)
	c.stop()

	c = start(t, cfg)
	agent, state := connect(t, c, "attic-pc", key, server)
	if state != "approved" {
		t.Errorf("state %s", state)
	}
	agent.command(t, "exec_allowlist")
}

func TestNew_NeedsIdentities(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, cfg *config.Config){
		"database": func(t *testing.T, cfg *config.Config) { cfg.DatabaseDSN = "sqlite://" + t.TempDir() },
		"key": func(t *testing.T, cfg *config.Config) {
			file := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cfg.IdentityKeyFile = filepath.Join(file, "server.key")
		},
		"key path": func(_ *testing.T, cfg *config.Config) { cfg.IdentityKeyFile = "" },
	} {
		cfg := minimalConfig(t)
		spoil(t, cfg)
		if _, err := New(context.Background(), cfg, testLogger(t)); err == nil {
			t.Errorf("started without its %s", name)
		} else {
			t.Log(err)
		}
	}
}
