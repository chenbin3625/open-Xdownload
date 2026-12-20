package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func cleanupRequest(method, path, body string) *http.Request {
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := newLoopbackRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func TestCleanupEndpointsRequireAuth(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := NewServer(db, nil, nil, nil).Routes()
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/maintenance/cleanup/options", ""},
		{http.MethodPost, "/api/maintenance/cleanup/preview", `{"mode":"media","kinds":["images"]}`},
		{http.MethodPost, "/api/maintenance/cleanup/execute", `{"mode":"cache","cacheTargets":["thumbnails"],"confirm":true}`},
	} {
		req := cleanupRequest(tc.method, tc.path, tc.body)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s status=%d body=%s, want 401", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestCleanupEndpointsOptionsPreviewExecute(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "downloads")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(filepath.Join(base, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := db.CreateJob(ctx, storage.JobKindMediaURL, "https://x.test/media", "api cleanup")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "old.jpg")
	if err := os.WriteFile(file, []byte(strings.Repeat("a", 123)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateDownload(ctx, storage.DownloadRecord{
		JobID: job.ID, MediaURL: "https://x.test/old.jpg", FilePath: file, Bytes: 123, ContentHash: "h",
	}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(db, nil, nil, nil)
	handler := authenticatedRoutes(t, server)

	// options
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodGet, "/api/maintenance/cleanup/options", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("options status=%d body=%s", rec.Code, rec.Body.String())
	}
	var options storage.CleanupOptions
	if err := json.Unmarshal(rec.Body.Bytes(), &options); err != nil {
		t.Fatal(err)
	}
	foundLegacy := false
	for _, target := range options.Targets {
		if target.ID == storage.LegacyLocalTargetID {
			foundLegacy = true
			if target.Count != 1 || target.Bytes != 123 {
				t.Fatalf("legacy target = %+v", target)
			}
		}
	}
	if !foundLegacy {
		t.Fatalf("options targets missing legacy: %+v", options.Targets)
	}

	// preview empty conditions -> 400
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/preview", `{"mode":"media"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("preview empty status=%d body=%s", rec.Code, rec.Body.String())
	}

	// preview valid
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/preview", `{"mode":"media","kinds":["images"]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var preview storage.CleanupPreview
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.RecordCount != 1 || preview.FileCount != 1 || preview.ReclaimableBytes != 123 {
		t.Fatalf("preview = %+v", preview)
	}

	// execute without confirm -> 400 and nothing deleted
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/execute", `{"mode":"media","kinds":["images"]}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("execute without confirm status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("file deleted despite missing confirm: %v", err)
	}

	// execute with confirm -> 200
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/execute", `{"mode":"media","kinds":["images"],"confirm":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("execute status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result storage.CleanupResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.DeletedRecords != 1 || result.DeletedFiles != 1 || result.ReclaimedBytes != 123 {
		t.Fatalf("execute result = %+v", result)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("file should be removed: %v", err)
	}
}

func TestCleanupExecuteConflict(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	db, err := storage.Open(filepath.Join(base, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.UpdateConfig(ctx, config.AppConfig{DownloadDir: filepath.Join(base, "downloads")}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(db, nil, nil, nil)
	handler := authenticatedRoutes(t, server)

	releaseCleanup, msg := server.tryBeginCleanup(false)
	if releaseCleanup == nil {
		t.Fatalf("tryBeginCleanup(false) failed unexpectedly: %s", msg)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/execute", `{"mode":"cache","cacheTargets":["thumbnails"],"confirm":true}`))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "正在执行") {
		t.Fatalf("cleanup conflict status=%d body=%s", rec.Code, rec.Body.String())
	}
	releaseCleanup()

	// Active vacuum blocks backup with 409 Conflict.
	releaseVacuum, msg := server.tryBeginCleanup(true)
	if releaseVacuum == nil {
		t.Fatalf("tryBeginCleanup(true) failed unexpectedly: %s", msg)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/api/maintenance/backup", nil))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "压缩") {
		t.Fatalf("vacuum->backup conflict status=%d body=%s", rec.Code, rec.Body.String())
	}
	releaseVacuum()

	// Active backup blocks cache vacuum with 409 Conflict, but allows media cleanup carrying stale cacheTargets.
	releaseBackup, msg := server.tryBeginBackup()
	if releaseBackup == nil {
		t.Fatalf("tryBeginBackup failed unexpectedly: %s", msg)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/execute", `{"mode":"cache","cacheTargets":["vacuum"],"confirm":true}`))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "备份") {
		t.Fatalf("backup conflict status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/execute", `{"mode":"media","kinds":["images"],"cacheTargets":["vacuum"],"confirm":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("media cleanup with stale cacheTargets during backup status=%d body=%s", rec.Code, rec.Body.String())
	}
	releaseBackup()

	// 恢复后可正常执行。
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/execute", `{"mode":"cache","cacheTargets":["thumbnails"],"confirm":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("after conflict status=%d body=%s", rec.Code, rec.Body.String())
	}
}
