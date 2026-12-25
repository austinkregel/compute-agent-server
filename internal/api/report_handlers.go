package api

import (
	"errors"
	"mime"
	"net/http"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/auth"
	"github.com/austinkregel/compute-agent-server/internal/reports"
)

// deviceReportsPath takes diagnostics reports. It has a body limit of its own
// (see NewRouter).
const deviceReportsPath = "/api/device-reports"

// handleDeviceReport stores a gzip-compressed diagnostics report that a signed-in
// person sends from their device. It needs no admin role: it only adds a file, and
// nothing here reads one back.
//
// The content type is required because a web page elsewhere can't send it with
// somebody's cookie without asking this server first.
func handleDeviceReport(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Reports == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "device reports can't be stored here"})
			return
		}
		if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/gzip" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "a report is sent as application/gzip"})
			return
		}
		saved, err := deps.Reports.Save(r.Body)
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "report too large", "maxBytes": tooLarge.Limit})
			return
		case errors.Is(err, reports.ErrNotGzip):
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "the report isn't gzip"})
			return
		case err != nil && saved.Name == "":
			deps.Log.Error("device report not stored", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "the report couldn't be stored"})
			return
		case err != nil:
			// It is stored; making room for the next one failed.
			deps.Log.Error("old device reports not removed", "error", err)
		}

		deps.Log.Info("device report stored", "name", saved.Name, "bytes", saved.Size, "removed", saved.Removed)
		if deps.Audit != nil {
			event := audit.Event{
				Type:      audit.TypeDeviceReport,
				Outcome:   audit.OutcomeAllow,
				Remote:    audit.RemoteIP(r),
				UserAgent: r.UserAgent(),
				Action:    r.Method + " " + r.URL.Path,
				Detail:    map[string]any{"name": saved.Name, "bytes": saved.Size},
			}
			if len(saved.Removed) > 0 {
				event.Detail["removed"] = saved.Removed
			}
			if user := auth.UserFromContext(r.Context()); user != nil {
				event.Actor, event.ActorName, event.Groups = user.Sub, user.Email, user.Groups
			}
			deps.Audit.EmitAccess(event)
		}
		writeJSON(w, http.StatusCreated, map[string]any{"name": saved.Name, "bytes": saved.Size})
	}
}
