package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/reports"
)

func reportDeps(t *testing.T) (Deps, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "device-reports")
	store, err := reports.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	deps := testDeps(t)
	deps.Reports = store
	return deps, dir
}

func sendReport(h http.Handler, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, body)
	req.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func gzipOf(size int) io.Reader {
	return io.MultiReader(bytes.NewReader([]byte{0x1f, 0x8b}), bytes.NewReader(make([]byte, size-2)))
}

func TestDeviceReport_LargerThanOtherBodies(t *testing.T) {
	deps, dir := reportDeps(t)
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log, err := audit.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	deps.Audit = log

	const size = 3 << 20
	w := sendReport(NewRouter(deps, PassThrough), deviceReportsPath, "application/gzip", gzipOf(size))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body %s", w.Code, w.Body)
	}
	name, _ := decodeJSON(t, w)["name"].(string)
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil || info.Size() != size {
		t.Fatalf("stored %v, %v", info, err)
	}
	events, err := audit.Read(path, 0)
	if err != nil || len(events) != 1 || events[0].Type != audit.TypeDeviceReport || events[0].Detail["name"] != name {
		t.Fatalf("audit = %+v, %v", events, err)
	}
}

func TestDeviceReport_Refused(t *testing.T) {
	deps, dir := reportDeps(t)
	open := NewRouter(deps, PassThrough)
	for name, c := range map[string]struct {
		h           http.Handler
		contentType string
		body        io.Reader
		want        int
	}{
		"signed out":     {NewRouter(deps, nil), "application/gzip", gzipOf(10), http.StatusUnauthorized},
		"no store":       {NewRouter(testDeps(t), PassThrough), "application/gzip", gzipOf(10), http.StatusServiceUnavailable},
		"another type":   {open, "text/plain", gzipOf(10), http.StatusUnsupportedMediaType},
		"not compressed": {open, "application/gzip", strings.NewReader("plain"), http.StatusBadRequest},
		"too large":      {open, "application/gzip", gzipOf(reports.MaxBytes + 1), http.StatusRequestEntityTooLarge},
	} {
		if w := sendReport(c.h, deviceReportsPath, c.contentType, c.body); w.Code != c.want {
			t.Errorf("%s: status = %d, want %d", name, w.Code, c.want)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("left %v, %v", entries, err)
	}
}

// Only the report's own path may take more than the usual megabyte.
func TestLimitBody_OnePathTakesMore(t *testing.T) {
	h := LimitBody(4, map[string]int64{"/large": 8})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		}
	}))
	for path, sizes := range map[string][2]int{"/large": {8, 9}, "/large/": {4, 5}, "/other": {4, 5}} {
		for i, want := range []int{http.StatusOK, http.StatusRequestEntityTooLarge} {
			if w := doRequest(t, h, "POST", path, strings.Repeat("x", sizes[i])); w.Code != want {
				t.Errorf("%s with %d bytes: %d, want %d", path, sizes[i], w.Code, want)
			}
		}
	}
}

func TestDeviceReports_ReadByAdminsOnly(t *testing.T) {
	deps, _ := reportDeps(t)
	deps.AuditPath = filepath.Join(t.TempDir(), "audit.jsonl")
	log, err := audit.Open(deps.AuditPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	deps.Audit = log
	// Somebody signed in, who isn't an admin.
	deps.AdminMiddleware = DenyAll(http.StatusForbidden, "forbidden")
	person := NewRouter(deps, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = "192.0.2.7:1234"
			next.ServeHTTP(w, r)
		})
	})
	w := sendReport(person, deviceReportsPath, "application/gzip", gzipOf(10))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	path := deviceReportsPath + "/" + decodeJSON(t, w)["name"].(string)
	for _, p := range []string{deviceReportsPath, path} {
		if w := doRequest(t, person, "GET", p, ""); w.Code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", p, w.Code)
		}
	}

	deps.AdminMiddleware = PassThrough
	admin := NewRouter(deps, PassThrough)
	list := decodeJSON(t, doRequest(t, admin, "GET", deviceReportsPath, ""))["reports"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["remote"] != "192.0.2.7" || list[0].(map[string]any)["bytes"] != float64(10) {
		t.Fatalf("list = %v", list)
	}
	w = doRequest(t, admin, "GET", path, "")
	want, _ := io.ReadAll(gzipOf(10))
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("status = %d, body %q", w.Code, w.Body)
	}
	if kind, how := w.Header().Get("Content-Type"), w.Header().Get("Content-Disposition"); kind != "application/gzip" || !strings.HasPrefix(how, "attachment") {
		t.Errorf("sent as %q, %q", kind, how)
	}
	for _, name := range []string{"/other", "/..%2Faudit.jsonl"} {
		if w := doRequest(t, admin, "GET", deviceReportsPath+name, ""); w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", name, w.Code)
		}
	}
}

func TestDeviceReports_EmptyListIsAList(t *testing.T) {
	deps, _ := reportDeps(t)
	w := doRequest(t, NewRouter(deps, PassThrough), "GET", deviceReportsPath, "")
	if !strings.Contains(w.Body.String(), `"reports":[]`) {
		t.Errorf("body = %s", w.Body)
	}
}
