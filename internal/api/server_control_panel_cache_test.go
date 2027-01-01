package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// The fork keeps the control panel revalidating on every load so a cached SPA
// build cannot call management endpoints the binary no longer serves.
func TestManagementControlPanelSendsNoCacheHeader(t *testing.T) {
	dir := t.TempDir()
	if errWrite := os.WriteFile(filepath.Join(dir, "management.html"), []byte("<html>panel</html>"), 0o644); errWrite != nil {
		t.Fatalf("write management.html: %v", errWrite)
	}
	t.Setenv("MANAGEMENT_STATIC_PATH", dir)

	server := newTestServer(t)
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/management.html", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("Cache-Control = %q, want %q", got, "no-cache")
	}
}
