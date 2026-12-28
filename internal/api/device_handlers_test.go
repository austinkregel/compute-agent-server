package api

import (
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

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/database"
	"github.com/austinkregel/compute-agent-server/internal/devices"
	"github.com/austinkregel/compute-agent-server/internal/ratelimit"
	"github.com/austinkregel/compute-agent-server/internal/ws"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

func deviceDeps(t *testing.T) Deps {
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
	deps := testDeps(t)
	ws.NewAgentHandler(deps.Store, deps.Log, "secret", time.Minute).SetDevices(reg)
	deps.Devices = reg
	deps.AuditPath = filepath.Join(dir, "audit.jsonl")
	if deps.Audit, err = audit.Open(deps.AuditPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deps.Audit.Close() })
	deps.RegisterAttempts = ratelimit.New(time.Minute, 1000, 1000, time.Now)
	return deps
}

func registration(t *testing.T, name, code string) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := deviceauth.NewRegistration(key, name, code, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(reg)
	return string(raw)
}

func expect(t *testing.T, w *httptest.ResponseRecorder, status int, reason string) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Errorf("status %d, want %d: %s", w.Code, status, w.Body)
	}
	if status == http.StatusNoContent {
		return nil
	}
	got := decodeJSON(t, w)
	if reason != "" && got["error"] != reason {
		t.Errorf("error %v, want %s", got["error"], reason)
	}
	return got
}

func newCode(t *testing.T, h http.Handler, scope string) string {
	t.Helper()
	got := expect(t, doRequest(t, h, "POST", "/api/devices/codes", `{"scope":"`+scope+`"}`), http.StatusCreated, "")
	return got["code"].(string)
}

func TestDevices_WhoMayDoWhat(t *testing.T) {
	deps := deviceDeps(t)
	deps.AdminMiddleware = DenyAll(http.StatusForbidden, "forbidden")
	member := NewRouter(deps, PassThrough)
	nobody := NewRouter(deps, nil)
	got := expect(t, doRequest(t, member, "POST", "/api/devices/codes", `{"scope":"reporting"}`), http.StatusCreated, "")
	if got["scope"] != "reporting" || got["expiresAt"].(float64) < float64(time.Now().UnixMilli()) {
		t.Errorf("%v", got)
	}
	expect(t, doRequest(t, member, "POST", "/api/devices/codes", `{"scope":"full"}`), http.StatusForbidden, "")
	expect(t, doRequest(t, member, "POST", "/api/devices/codes", `{"scope":"root"}`), http.StatusBadRequest, "bad_request")
	for _, c := range [][3]string{
		{"GET", "/api/devices", ""},
		{"POST", "/api/devices/attic-pc/approve", `{"scope":"full","fingerprint":"x"}`},
		{"POST", "/api/devices/attic-pc/revoke", ""},
		{"DELETE", "/api/devices/attic-pc", ""},
		{"PUT", "/api/devices/shared-secret", `{"accepted":false}`},
	} {
		expect(t, doRequest(t, member, c[0], c[1], c[2]), http.StatusForbidden, "")
		expect(t, doRequest(t, nobody, c[0], c[1], c[2]), http.StatusUnauthorized, "")
	}
	expect(t, doRequest(t, nobody, "POST", "/api/devices/codes", `{"scope":"reporting"}`), http.StatusUnauthorized, "")
	// A machine has nobody signed in.
	expect(t, doRequest(t, nobody, "POST", "/api/devices/register", registration(t, "attic-pc", got["code"].(string))), http.StatusOK, "")
}

func TestDevices_Register(t *testing.T) {
	deps := deviceDeps(t)
	h := NewRouter(deps, PassThrough)
	post := func(body string) *httptest.ResponseRecorder {
		return doRequest(t, h, "POST", "/api/devices/register", body)
	}
	code := newCode(t, h, "full")
	expect(t, post(`{`), http.StatusBadRequest, "bad_request")
	expect(t, post(`{"clientId":"attic-pc"}`), http.StatusBadRequest, "bad_request")
	expect(t, post(`{"more":"`+strings.Repeat("x", maxRegistration)+`"}`), http.StatusBadRequest, "bad_request")
	good := registration(t, "attic-pc", code)
	expect(t, post(strings.Replace(good, "attic-pc", "cellar-pc", 1)), http.StatusBadRequest, "bad_request")
	expect(t, post(registration(t, "attic-pc", "00000-00000")), http.StatusForbidden, "bad_code")

	answer := expect(t, post(good), http.StatusOK, "")
	if answer["state"] != "pending" || answer["nonce"] == "" || answer["serverPublicKey"] != deviceauth.EncodeKey(deps.Devices.ServerKey()) {
		t.Errorf("%v", answer)
	}
	// Used up looks like never made, to the byte.
	used, never := post(good), post(registration(t, "attic-pc", "00000-00000"))
	if used.Code != http.StatusForbidden || used.Body.String() != never.Body.String() {
		t.Errorf("%d %s, %d %s", used.Code, used.Body, never.Code, never.Body)
	}
	code = newCode(t, h, "full")
	expect(t, post(registration(t, "attic-pc", code)), http.StatusConflict, "name_taken")
	expect(t, post(registration(t, "cellar-pc", code)), http.StatusOK, "")

	if raw, _ := json.Marshal(auditTypes(t, deps)); !strings.Contains(string(raw), audit.TypeDeviceCode) || !strings.Contains(string(raw), audit.TypeDeviceRegistered) {
		t.Errorf("audit: %s", raw)
	}
	for _, e := range auditEvents(t, deps) {
		if raw, _ := json.Marshal(e); strings.Contains(string(raw), code) || strings.Contains(string(raw), strings.ReplaceAll(code, "-", "")) {
			t.Errorf("the code is in the audit log: %s", raw)
		}
	}
}

func auditEvents(t *testing.T, deps Deps) []audit.Event {
	t.Helper()
	events, err := audit.Read(deps.AuditPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func auditTypes(t *testing.T, deps Deps) []string {
	t.Helper()
	var types []string
	for _, e := range auditEvents(t, deps) {
		if e.Type != audit.TypeFirstSeen {
			types = append(types, e.Type)
		}
	}
	return types
}

func TestDevices_RegisterLimits(t *testing.T) {
	deps := deviceDeps(t)
	now := time.UnixMilli(1_798_000_000_000)
	deps.RegisterAttempts = ratelimit.New(time.Minute, 2, 3, func() time.Time { return now })
	h := NewRouter(deps, PassThrough)
	sent := 0
	post := func(address string) *httptest.ResponseRecorder {
		sent++
		req := httptest.NewRequest("POST", "/api/devices/register", strings.NewReader(`{}`))
		req.RemoteAddr = address + ":1000"
		// Without a trusted proxy this is nobody's word but the sender's.
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", sent))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	post("198.51.100.1")
	post("198.51.100.1")
	now = now.Add(15 * time.Second)
	w := post("198.51.100.1")
	expect(t, w, http.StatusTooManyRequests, "rate_limited")
	if w.Header().Get("Retry-After") != "45" {
		t.Errorf("Retry-After %q", w.Header().Get("Retry-After"))
	}
	expect(t, post("198.51.100.2"), http.StatusBadRequest, "bad_request")
	expect(t, post("198.51.100.3"), http.StatusTooManyRequests, "rate_limited")
	now = now.Add(45 * time.Second)
	expect(t, post("198.51.100.1"), http.StatusBadRequest, "bad_request")
}

func TestDevices_OneCodeManyMachines(t *testing.T) {
	deps := deviceDeps(t)
	h := NewRouter(deps, PassThrough)
	code := newCode(t, h, "full")
	statuses := make([]int, 10)
	var wg sync.WaitGroup
	for i := range statuses {
		body := registration(t, fmt.Sprintf("pc-%d", i), code)
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/api/devices/register", strings.NewReader(body)))
			statuses[i] = w.Code
		}()
	}
	wg.Wait()
	won := 0
	for _, s := range statuses {
		if s == http.StatusOK {
			won++
		} else if s != http.StatusForbidden {
			t.Errorf("status %d", s)
		}
	}
	if won != 1 {
		t.Errorf("%d machines registered with one code", won)
	}
}

func TestDevices_Manage(t *testing.T) {
	deps := deviceDeps(t)
	h := NewRouter(deps, PassThrough)
	list := func() map[string]any {
		return expect(t, doRequest(t, h, "GET", "/api/devices", ""), http.StatusOK, "")
	}
	if raw, _ := json.Marshal(list()); string(raw) != `{"devices":[],"sharedSecret":{"accepted":true,"clients":[],"configured":true}}` {
		t.Errorf("%s", raw)
	}
	expect(t, doRequest(t, h, "POST", "/api/devices/register", registration(t, "attic-pc", newCode(t, h, "reporting"))), http.StatusOK, "")
	d := list()["devices"].([]any)[0].(map[string]any)
	for _, key := range strings.Fields("clientId state scope maxScope source owner fingerprint checkNumber connected sharedSecretPresent createdAt lastSeenAt approvedAt approvedBy") {
		if _, ok := d[key]; !ok {
			t.Errorf("%s is missing", key)
		}
	}
	if d["state"] != "pending" || d["scope"] != "reporting" || d["source"] != "self" || d["lastSeenAt"] != 0.0 || len(d["checkNumber"].(string)) != 7 {
		t.Errorf("%v", d)
	}
	print := d["fingerprint"].(string)
	approve := func(name, scope, print string) *httptest.ResponseRecorder {
		return doRequest(t, h, "POST", "/api/devices/"+name+"/approve", `{"scope":"`+scope+`","fingerprint":"`+print+`"}`)
	}
	expect(t, approve("attic-pc", "full", print), http.StatusBadRequest, "scope_too_wide")
	expect(t, approve("attic-pc", "reporting", "00"), http.StatusConflict, "key_changed")
	expect(t, approve("attic-pc", "pending", print), http.StatusBadRequest, "bad_request")
	expect(t, approve("shed-pc", "reporting", print), http.StatusNotFound, "not_found")
	if got := expect(t, approve("attic-pc", "reporting", print), http.StatusOK, ""); got["state"] != "approved" || got["approvedAt"] == 0.0 {
		t.Errorf("%v", got)
	}
	expect(t, approve("attic-pc", "reporting", print), http.StatusOK, "")
	if got := expect(t, doRequest(t, h, "POST", "/api/devices/attic-pc/revoke", ""), http.StatusOK, ""); got["state"] != "revoked" {
		t.Errorf("%v", got)
	}
	expect(t, doRequest(t, h, "DELETE", "/api/devices/attic-pc", ""), http.StatusNoContent, "")
	expect(t, doRequest(t, h, "DELETE", "/api/devices/attic-pc", ""), http.StatusNotFound, "not_found")
	expect(t, doRequest(t, h, "PUT", "/api/devices/shared-secret", `{}`), http.StatusBadRequest, "bad_request")
	if got := expect(t, doRequest(t, h, "PUT", "/api/devices/shared-secret", `{"accepted":false}`), http.StatusOK, ""); got["accepted"] != false || got["configured"] != true {
		t.Errorf("%v", got)
	}
	want := "device_code device_registered device_approved device_scope_change device_revoked device_deleted shared_secret_switch"
	if got := strings.Join(auditTypes(t, deps), " "); got != want {
		t.Errorf("audit: %s", got)
	}

	// Names that are part of other paths can be managed like any other.
	for _, name := range []string{"codes", "register", "shared-secret"} {
		expect(t, doRequest(t, h, "POST", "/api/devices/register", registration(t, name, newCode(t, h, "full"))), http.StatusOK, "")
		expect(t, doRequest(t, h, "POST", "/api/devices/"+name+"/revoke", ""), http.StatusOK, "")
		expect(t, doRequest(t, h, "DELETE", "/api/devices/"+name, ""), http.StatusNoContent, "")
	}
}

func TestDevices_SixthCode(t *testing.T) {
	h := NewRouter(deviceDeps(t), PassThrough)
	for range devices.MaxCodes {
		newCode(t, h, "full")
	}
	expect(t, doRequest(t, h, "POST", "/api/devices/codes", `{"scope":"reporting"}`), http.StatusTooManyRequests, "too_many_codes")
}
