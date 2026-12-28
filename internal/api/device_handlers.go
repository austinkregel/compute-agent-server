package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/auth"
	"github.com/austinkregel/compute-agent-server/internal/database"
	"github.com/austinkregel/compute-agent-server/internal/devices"
	"github.com/austinkregel/compute-agent-server/internal/ratelimit"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

const (
	devicesPath        = "/api/devices"
	deviceRegisterPath = devicesPath + "/register"
	// maxRegistration is far more than a registration has.
	maxRegistration = 4 << 10

	// Attempts to register in a minute. A code is 50 random bits, so this is about load.
	registerPerAddress = 10
	registerOverall    = 100

	// tooManyPendingWait is what a machine is told when too many wait for approval.
	tooManyPendingWait = time.Hour
)

func deviceError(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, map[string]any{"error": reason})
}

// needDevices answers 503 where there is no registry. The server doesn't start without one.
func needDevices(deps Deps, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Devices == nil {
			deviceError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		next(w, r)
	}
}

func deviceFailure(w http.ResponseWriter, deps Deps, err error) {
	switch {
	case errors.Is(err, database.ErrNoDevice):
		deviceError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, devices.ErrKeyChanged):
		deviceError(w, http.StatusConflict, "key_changed")
	case errors.Is(err, devices.ErrScopeTooWide):
		deviceError(w, http.StatusBadRequest, "scope_too_wide")
	case errors.Is(err, devices.ErrNotConfigured):
		deviceError(w, http.StatusConflict, "not_configured")
	default:
		deps.Log.Error("device request failed", "error", err)
		deviceError(w, http.StatusInternalServerError, "internal")
	}
}

// person is who a request is from: the subject, and the name to show.
func person(r *http.Request) (sub, name string) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		return "", ""
	}
	if user.Email != "" {
		return user.Sub, user.Email
	}
	// Not user.Name, which people choose themselves.
	return user.Sub, user.Sub
}

func auditDevice(deps Deps, r *http.Request, kind, clientID string, detail map[string]any) {
	if deps.Audit == nil {
		return
	}
	event := audit.Event{
		Type: kind, Outcome: audit.OutcomeAllow, ClientID: clientID,
		Remote: audit.RemoteIP(r), UserAgent: r.UserAgent(),
		Action: r.Method + " " + r.URL.Path, Detail: detail,
	}
	if user := auth.UserFromContext(r.Context()); user != nil {
		event.Actor, event.ActorName, event.Groups = user.Sub, user.Email, user.Groups
	}
	deps.Audit.EmitAccess(event)
}

func validScope(scope string) bool {
	return scope == deviceauth.ScopeReporting || scope == deviceauth.ScopeFull
}

// handleDeviceCode makes a pairing code. Anybody signed in may have one for a machine that
// only reports; the administrators' middleware decides about the others.
func handleDeviceCode(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Scope string `json:"scope"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !validScope(body.Scope) {
			deviceError(w, http.StatusBadRequest, "bad_request")
			return
		}
		var make http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sub, name := person(r)
			code, expires, err := deps.Devices.NewCode(body.Scope, sub, name)
			if errors.Is(err, database.ErrTooManyCodes) {
				deviceError(w, http.StatusTooManyRequests, "too_many_codes")
				return
			}
			if err != nil {
				deviceFailure(w, deps, err)
				return
			}
			auditDevice(deps, r, audit.TypeDeviceCode, "", map[string]any{"scope": body.Scope, "expiresAt": expires.UnixMilli()})
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusCreated, map[string]any{"code": code, "scope": body.Scope, "expiresAt": expires.UnixMilli()})
		})
		if body.Scope != deviceauth.ScopeReporting {
			make = deps.AdminMiddleware(make)
		}
		make.ServeHTTP(w, r)
	}
}

// handleDeviceRegister takes the registration of a machine that has a pairing code. Nobody
// is signed in there, so it says no more than docs/DEVICE-IDENTITY.md in compute-agent.
func handleDeviceRegister(deps Deps, attempts *ratelimit.Limiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		refused := func(reason string) {
			if deps.Audit != nil {
				deps.Audit.EmitThrottled(audit.Event{
					Type: audit.TypeDeviceRefused, Outcome: audit.OutcomeDeny,
					Remote: audit.RemoteIP(r), UserAgent: r.UserAgent(), Detail: map[string]any{"reason": reason},
				})
			}
		}
		if wait, ok := attempts.Take(audit.RemoteIP(r)); !ok {
			refused("rate_limited")
			ratelimit.Refuse(w, wait)
			return
		}
		var reg deviceauth.Registration
		if err := json.NewDecoder(r.Body).Decode(&reg); err != nil {
			refused("bad_request")
			deviceError(w, http.StatusBadRequest, "bad_request")
			return
		}
		answer, device, err := deps.Devices.Register(reg)
		switch {
		case err == nil:
		case errors.Is(err, devices.ErrBadRequest):
			refused("bad_request")
			deviceError(w, http.StatusBadRequest, "bad_request")
			return
		case errors.Is(err, database.ErrBadCode):
			refused("bad_code")
			deviceError(w, http.StatusForbidden, "bad_code")
			return
		case errors.Is(err, database.ErrNameTaken):
			refused("name_taken")
			deviceError(w, http.StatusConflict, "name_taken")
			return
		case errors.Is(err, database.ErrTooManyPending):
			deps.Log.Warn("a machine can't register: too many wait for approval", "clientId", reg.Name, "max", devices.MaxPending)
			refused("too_many_pending")
			ratelimit.Refuse(w, tooManyPendingWait)
			return
		default:
			deviceFailure(w, deps, err)
			return
		}
		deps.Log.Info("machine registered; it waits for approval", "clientId", device.ClientID, "source", device.Source, "owner", device.Owner)
		if deps.Audit != nil {
			deps.Audit.EmitAccess(audit.Event{
				Type: audit.TypeDeviceRegistered, Outcome: audit.OutcomeAllow,
				Actor: "agent:" + device.ClientID, ClientID: device.ClientID,
				Remote: audit.RemoteIP(r), UserAgent: r.UserAgent(),
				Detail: map[string]any{
					"fingerprint": deps.Devices.Fingerprint(device), "maxScope": device.MaxScope,
					"source": device.Source, "owner": device.Owner,
				},
			})
		}
		writeJSON(w, http.StatusOK, answer)
	}
}

// deviceItem is a machine as the dashboard gets it.
type deviceItem struct {
	ClientID            string `json:"clientId"`
	State               string `json:"state"`
	Scope               string `json:"scope"`
	MaxScope            string `json:"maxScope"`
	Source              string `json:"source"`
	Owner               string `json:"owner"`
	Fingerprint         string `json:"fingerprint"`
	CheckNumber         string `json:"checkNumber"`
	Connected           bool   `json:"connected"`
	SharedSecretPresent bool   `json:"sharedSecretPresent"`
	CreatedAt           int64  `json:"createdAt"`
	LastSeenAt          int64  `json:"lastSeenAt"`
	ApprovedAt          int64  `json:"approvedAt"`
	ApprovedBy          string `json:"approvedBy"`
}

func itemOf(deps Deps, d database.Device) deviceItem {
	item := deviceItem{
		ClientID: d.ClientID, State: d.State, Scope: d.Scope, MaxScope: d.MaxScope,
		Source: d.Source, Owner: d.Owner,
		Fingerprint: deps.Devices.Fingerprint(d), CheckNumber: deps.Devices.CheckNumber(d),
		SharedSecretPresent: d.SharedSecretPresent,
		CreatedAt:           d.CreatedAt, LastSeenAt: d.LastSeenAt, ApprovedAt: d.ApprovedAt, ApprovedBy: d.ApprovedBy,
	}
	if entry := deps.Store.GetClient(d.ClientID); entry != nil {
		entry.Mu.Lock()
		item.Connected, item.LastSeenAt = true, max(d.LastSeenAt, entry.LastPong.UnixMilli())
		entry.Mu.Unlock()
	}
	return item
}

type sharedSecretItem struct {
	Configured bool     `json:"configured"`
	Accepted   bool     `json:"accepted"`
	Clients    []string `json:"clients"`
}

func sharedSecretOf(deps Deps) sharedSecretItem {
	item := sharedSecretItem{Clients: []string{}}
	item.Configured, item.Accepted = deps.Devices.SharedSecret()
	for _, entry := range deps.Store.AllClients() {
		entry.Mu.Lock()
		if entry.Access.SharedSecret {
			item.Clients = append(item.Clients, entry.ClientID)
		}
		entry.Mu.Unlock()
	}
	slices.Sort(item.Clients)
	return item
}

func handleDeviceList(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		all, err := deps.Devices.Devices()
		if err != nil {
			deviceFailure(w, deps, err)
			return
		}
		items := make([]deviceItem, 0, len(all))
		for _, d := range all {
			items = append(items, itemOf(deps, d))
		}
		writeJSON(w, http.StatusOK, map[string]any{"devices": items, "sharedSecret": sharedSecretOf(deps)})
	}
}

func handleDeviceApprove(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Scope       string `json:"scope"`
			Fingerprint string `json:"fingerprint"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !validScope(body.Scope) {
			deviceError(w, http.StatusBadRequest, "bad_request")
			return
		}
		_, by := person(r)
		before, after, err := deps.Devices.Approve(chi.URLParam(r, "clientId"), body.Scope, body.Fingerprint, by)
		if err != nil {
			deviceFailure(w, deps, err)
			return
		}
		detail := map[string]any{"fingerprint": body.Fingerprint, "scope": after.Scope}
		if before.State == deviceauth.StateApproved {
			detail["from"] = before.Scope
			auditDevice(deps, r, audit.TypeDeviceScope, after.ClientID, detail)
		} else {
			detail["from"] = before.State
			auditDevice(deps, r, audit.TypeDeviceApproved, after.ClientID, detail)
		}
		writeJSON(w, http.StatusOK, itemOf(deps, after))
	}
}

func handleDeviceRevoke(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d, err := deps.Devices.Revoke(chi.URLParam(r, "clientId"))
		if err != nil {
			deviceFailure(w, deps, err)
			return
		}
		auditDevice(deps, r, audit.TypeDeviceRevoked, d.ClientID, map[string]any{"fingerprint": deps.Devices.Fingerprint(d)})
		writeJSON(w, http.StatusOK, itemOf(deps, d))
	}
}

func handleDeviceDelete(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		clientID := chi.URLParam(r, "clientId")
		if err := deps.Devices.Delete(clientID); err != nil {
			deviceFailure(w, deps, err)
			return
		}
		auditDevice(deps, r, audit.TypeDeviceDeleted, clientID, nil)
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleSharedSecret(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Accepted *bool `json:"accepted"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Accepted == nil {
			deviceError(w, http.StatusBadRequest, "bad_request")
			return
		}
		if err := deps.Devices.SetSharedSecretAccepted(*body.Accepted); err != nil {
			deviceFailure(w, deps, err)
			return
		}
		auditDevice(deps, r, audit.TypeSharedSecret, "", map[string]any{"accepted": *body.Accepted})
		writeJSON(w, http.StatusOK, sharedSecretOf(deps))
	}
}
