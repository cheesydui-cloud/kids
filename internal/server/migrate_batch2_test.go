package server

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"nft/internal/db"
)

// B-6 + B-8: after a web import, the audit row lives in the staged
// (incoming) DB — not the live DB that is about to be replaced — and
// the staged snapshot can be cancelled through the API.
func TestMigrateImportAuditLandsInStagedDBAndCancelWorks(t *testing.T) {
	tmp := t.TempDir()
	docsDir := filepath.Join(tmp, "docs-assets")
	d, err := db.Open(filepath.Join(tmp, "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	s, err := NewWithDocsDir(d, docsDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Stop() })
	admin := loginAsAdmin(t, d)

	// Export a sealed archive from this very panel.
	req := newTestRequest("GET", "/api/settings/migrate", nil)
	req.Header.Set("X-Migrate-Passphrase", "batch2-pass")
	req.AddCookie(admin)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	archive := rec.Body.Bytes()

	old := restartPanelFn
	restartPanelFn = func() error { return nil }
	t.Cleanup(func() { restartPanelFn = old })

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("confirm", "覆盖本机数据")
	_ = w.WriteField("passphrase", "batch2-pass")
	part, err := w.CreateFormFile("file", "kids-migrate.tgz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(archive); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	req = newTestRequest("POST", "/api/settings/migrate", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.AddCookie(admin)
	up := httptest.NewRecorder()
	s.Router().ServeHTTP(up, req)
	if up.Code != http.StatusOK {
		t.Fatalf("import: %d %s", up.Code, up.Body.String())
	}

	// B-6: audit row is inside the staged DB file.
	stagedDB := filepath.Join(tmp, "migrate-incoming", "panel.db")
	sd, err := db.Open(stagedDB)
	if err != nil {
		t.Fatal(err)
	}
	_, total, err := db.ListAuditLogs(sd, db.AuditFilter{Query: "migrate_import"})
	sd.Close()
	if err != nil || total < 1 {
		t.Fatalf("staged db audit rows = %d, err = %v", total, err)
	}
	// And the live DB must NOT carry a migrate_import success row that
	// would be silently overwritten (it may carry none at all).
	_, liveTotal, err := db.ListAuditLogs(d, db.AuditFilter{Query: "settings.migrate_import"})
	if err != nil {
		t.Fatal(err)
	}
	if liveTotal != 0 {
		t.Fatalf("live db should not hold the import audit, got %d rows", liveTotal)
	}

	// B-8: cancel removes the staged snapshot.
	req = newTestRequest("DELETE", "/api/settings/migrate", nil)
	req.AddCookie(admin)
	del := httptest.NewRecorder()
	s.Router().ServeHTTP(del, req)
	if del.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", del.Code, del.Body.String())
	}
	if _, err := os.Stat(filepath.Join(tmp, "migrate-incoming")); !os.IsNotExist(err) {
		t.Fatalf("staged snapshot should be gone after cancel, stat err = %v", err)
	}
}

// B-6 failure branch: a rejected import is audited in the live DB.
func TestMigrateImportFailureAudited(t *testing.T) {
	tmp := t.TempDir()
	d, err := db.Open(filepath.Join(tmp, "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	s, err := NewWithDocsDir(d, filepath.Join(tmp, "docs-assets"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Stop() })
	admin := loginAsAdmin(t, d)

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("confirm", "覆盖本机数据")
	part, err := w.CreateFormFile("file", "x.tgz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("not a migrate package")); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	req := newTestRequest("POST", "/api/settings/migrate", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.AddCookie(admin)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad package: %d %s", rec.Code, rec.Body.String())
	}
	_, total, err := db.ListAuditLogs(d, db.AuditFilter{Query: "migrate_import_failed"})
	if err != nil || total < 1 {
		t.Fatalf("failure audit rows = %d, err = %v", total, err)
	}
}
