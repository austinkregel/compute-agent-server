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
