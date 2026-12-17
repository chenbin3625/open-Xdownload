package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func newDeleteJobTestServer(t *testing.T) (*storage.Store, http.Handler) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db, authenticatedRoutes(t, NewServer(db, nil, nil, nil))
}

func TestDeleteTerminalJobSucceeds(t *testing.T) {
	db, handler := newDeleteJobTestServer(t)
	ctx := context.Background()

	job, err := db.CreateJob(ctx, storage.JobKindUser, "someone", "用户 @someone")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	job.Status = storage.JobFailed
	job.Progress = 1
	if err := db.UpdateJob(ctx, job); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, newLoopbackRequest(http.MethodDelete, "/api/jobs/"+strconv.FormatInt(job.ID, 10), nil))

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", response.Code, response.Body.String())
	}
	if _, err := db.GetJob(ctx, job.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("job still present after delete: %v", err)
	}
}

func TestDeleteActiveJobReturnsConflict(t *testing.T) {
	db, handler := newDeleteJobTestServer(t)
	ctx := context.Background()

	job, err := db.CreateJob(ctx, storage.JobKindUser, "someone", "")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, newLoopbackRequest(http.MethodDelete, "/api/jobs/"+strconv.FormatInt(job.ID, 10), nil))

	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, body = %s, want 409", response.Code, response.Body.String())
	}
	if _, err := db.GetJob(ctx, job.ID); err != nil {
		t.Fatalf("active job must survive delete: %v", err)
	}
}

func TestDeleteMissingJobReturnsNotFound(t *testing.T) {
	_, handler := newDeleteJobTestServer(t)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, newLoopbackRequest(http.MethodDelete, "/api/jobs/999999", nil))

	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s, want 404", response.Code, response.Body.String())
	}
}

func TestCleanupCompletedJobsAcrossPages(t *testing.T) {
	db, handler := newDeleteJobTestServer(t)
	ctx := t.Context()
	var completedID int64
	for _, status := range []storage.JobStatus{
		storage.JobCompleted, storage.JobCompletedWithErrors, storage.JobFailed,
		storage.JobCanceled, storage.JobPending, storage.JobDownloading, storage.JobCompleted,
	} {
		job, err := db.CreateJob(ctx, storage.JobKindUser, "cleanup-test", "cleanup history")
		if err != nil {
			t.Fatal(err)
		}
		job.Status = status
		if err := db.UpdateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if status == storage.JobCompleted {
			completedID = job.ID
		}
	}
	if _, err := db.CreateDownload(ctx, storage.DownloadRecord{
		JobID: completedID, MediaURL: "https://example.com/kept.jpg", FilePath: "/downloads/kept.jpg",
	}); err != nil {
		t.Fatal(err)
	}

	request := func(method, path string, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, newLoopbackRequest(method, path, nil))
		if response.Code != wantStatus {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, response.Code, wantStatus, response.Body.String())
		}
		return response
	}

	for _, wantJobs := range []int64{2, 0} {
		// 页面和搜索只影响 GET。即使同样的参数带入清理请求，也要清理所有已完成任务。
		response := request(http.MethodPost, "/api/jobs/completed/cleanup?page=2&pageSize=1&q=other", http.StatusOK)
		var result storage.CompletedJobCleanupResult
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.DeletedJobs != wantJobs {
			t.Fatalf("cleanup result = %+v, err=%v, want %d deleted jobs", result, err, wantJobs)
		}
	}
	for _, query := range []string{"?pageSize=1", "?q=cleanup&page=2&pageSize=1"} {
		response := request(http.MethodGet, "/api/jobs"+query, http.StatusOK)
		var page jobListPage
		want := storage.JobListCounts{All: 5, Active: 2, Failed: 1, WithErrors: 1}
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || page.Total != 5 || page.Counts != want || len(page.Items) != 1 || page.Items[0].Status == storage.JobCompleted {
			t.Fatalf("list %s = %+v, err=%v", query, page, err)
		}
	}
	path := "/api/jobs/" + strconv.FormatInt(completedID, 10)
	request(http.MethodGet, path, http.StatusNotFound)
	request(http.MethodGet, path+"/files", http.StatusNotFound)
	request(http.MethodPost, path+"/retry", http.StatusNotFound)
	request(http.MethodDelete, path, http.StatusNotFound)
	if rows, _, err := db.ListLibraryDownloadsWithStatus(ctx, 20); err != nil || len(rows) != 1 {
		t.Fatalf("library downloads = %+v, err=%v", rows, err)
	}
}
