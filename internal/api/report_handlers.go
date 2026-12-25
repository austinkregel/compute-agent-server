package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/auth"
	"github.com/austinkregel/compute-agent-server/internal/reports"
)

// deviceReportsPath takes diagnostics reports. It has a body limit of its own
// (see NewRouter).
const deviceReportsPath = "/api/device-reports"

// noReports is said when the directory couldn't be opened at startup.
const noReports = "device reports can't be stored here"

// handleDeviceReport stores a gzip-compressed diagnostics report that a signed-in
// person sends from their device. It needs no admin role, because it only adds a
// file. Reading them does.
//
// The content type is required because a web page elsewhere can't send it with
// somebody's cookie without asking this server first.
func handleDeviceReport(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Reports == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": noReports})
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

// handleDeviceReportList lists the stored reports, newest first. Who sent one, and
// from where, is what the audit log says; it is left out when that says nothing.
func handleDeviceReportList(deps Deps) http.HandlerFunc {
	type item struct {
		Name       string `json:"name"`
		Bytes      int64  `json:"bytes"`
		ReceivedAt string `json:"receivedAt"`
		SentBy     string `json:"sentBy,omitempty"`
		Remote     string `json:"remote,omitempty"`
		UserAgent  string `json:"userAgent,omitempty"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Reports == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": noReports})
			return
		}
		list, err := deps.Reports.List()
		if err != nil {
			deps.Log.Error("device reports not listed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "the reports couldn't be listed"})
			return
		}
		sent := map[string]audit.Event{}
		if deps.Audit != nil && deps.AuditPath != "" {
			events, err := audit.Read(deps.AuditPath, 0)
			if err != nil {
				deps.Log.Error("audit log unreadable", "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "audit log unreadable"})
				return
			}
			for _, e := range events {
				if name, ok := e.Detail["name"].(string); ok && e.Type == audit.TypeDeviceReport {
					sent[name] = e
				}
			}
		}
		items := make([]item, 0, len(list))
		for _, report := range list {
			e := sent[report.Name]
			by := e.ActorName
			if by == "" {
				by = e.Actor
			}
			items = append(items, item{
				Name: report.Name, Bytes: report.Size, ReceivedAt: report.ReceivedAt.Format(isoMillis),
				SentBy: by, Remote: e.Remote, UserAgent: e.UserAgent,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"reports": items, "keep": reports.Keep})
	}
}

// handleDeviceReportRead hands out a report as it was sent: compressed, and as a
// download, so that nothing in it is ever taken for a page. The dashboard
// decompresses it, because only the reader can stop at a size it can show.
func handleDeviceReportRead(deps Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Reports == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": noReports})
			return
		}
		name := chi.URLParam(r, "name")
		f, err := deps.Reports.Read(name)
		if errors.Is(err, reports.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such report"})
			return
		}
		if err == nil {
			defer f.Close()
		}
		var size int64
		if err == nil {
			info, statErr := f.Stat()
			if err = statErr; err == nil {
				size = info.Size()
			}
		}
		if err != nil {
			deps.Log.Error("device report not read", "name", name, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "the report couldn't be read"})
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.Header().Set("Cache-Control", "no-store")
		if _, err := io.Copy(w, f); err != nil {
			deps.Log.Warn("device report not sent whole", "name", name, "error", err)
		}
	}
}
