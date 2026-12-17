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
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestUserCleanupHTTPListPreviewAndCleanup(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "http-cleanup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, storage.User{ID: "u1", ScreenName: "alice", Name: "Alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, storage.User{ID: "u2", ScreenName: "bob", Name: "Bob"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", filepath.Join(root, "users"), "Alice(alice)")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "users", entity.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mediaPath := filepath.Join(dir, "pic.jpg")
	if err := os.WriteFile(mediaPath, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "tw1", Text: "hello world", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
		CreatedAt: time.Now().UTC(),
	}, "archived"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID: job.ID, TweetID: "tw1", MediaURL: "https://pbs.twimg.com/media/pic.jpg", FilePath: mediaPath, Bytes: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateArchiveSchedule(ctx, storage.ArchiveSchedule{
		Name: "daily", Enabled: true, IntervalMinutes: 60,
		Items: []storage.ArchiveScheduleItem{{Kind: storage.JobKindUser, Input: "alice"}},
	}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(store, nil, nil, nil)
	handler := authenticatedRoutes(t, server)

	// 列表：搜索与分页
	listReq := newLoopbackRequest(http.MethodGet, "/api/archive/users?q=ali&page=1&pageSize=10", nil)
	listRes := httptest.NewRecorder()
	handler.ServeHTTP(listRes, listReq)
	if listRes.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", listRes.Code, listRes.Body.String())
	}
	var listPage struct {
		Items      []storage.ArchivedUserSummary `json:"items"`
		Pagination storage.Pagination            `json:"pagination"`
	}
	if err := json.Unmarshal(listRes.Body.Bytes(), &listPage); err != nil {
		t.Fatal(err)
	}
	if listPage.Pagination.Total != 1 || len(listPage.Items) != 1 || listPage.Items[0].ScreenName != "alice" || listPage.Items[0].TweetCount != 1 || listPage.Items[0].MediaCount != 1 {
		t.Fatalf("list page = %+v", listPage)
	}

	// 预览：统计与定时计划提示
	previewReq := newLoopbackRequest(http.MethodGet, "/api/archive/users/cleanup-preview?user=alice&userId=u1", nil)
	previewRes := httptest.NewRecorder()
	handler.ServeHTTP(previewRes, previewReq)
	if previewRes.Code != http.StatusOK {
		t.Fatalf("preview status = %d body=%s", previewRes.Code, previewRes.Body.String())
	}
	var preview storage.UserCleanupPreview
	if err := json.Unmarshal(previewRes.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.TweetCount != 1 || preview.DownloadRecords != 1 || preview.LocalFileCount != 1 || len(preview.MatchedSchedules) != 1 {
		t.Fatalf("preview = %+v", preview)
	}

	// 非法参数 400
	badReq := newLoopbackRequest(http.MethodGet, "/api/archive/users/cleanup-preview?user=all", nil)
	badRes := httptest.NewRecorder()
	handler.ServeHTTP(badRes, badReq)
	if badRes.Code != http.StatusBadRequest {
		t.Fatalf("bad user status = %d body=%s", badRes.Code, badRes.Body.String())
	}

	// 活跃任务冲突 409
	activeJob, err := store.CreateJob(ctx, storage.JobKindUser, "https://x.com/alice", "alice archive")
	if err != nil {
		t.Fatal(err)
	}
	conflictBody := `{"user":"alice","userId":"u1","deleteFiles":true,"resetSync":true}`
	conflictReq := newLoopbackRequest(http.MethodPost, "/api/archive/users/cleanup", strings.NewReader(conflictBody))
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictRes := httptest.NewRecorder()
	handler.ServeHTTP(conflictRes, conflictReq)
	if conflictRes.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d body=%s", conflictRes.Code, conflictRes.Body.String())
	}
	var conflictPayload struct {
		Error      string                      `json:"error"`
		ActiveJobs []storage.UserCleanupJobRef `json:"activeJobs"`
	}
	if err := json.Unmarshal(conflictRes.Body.Bytes(), &conflictPayload); err != nil {
		t.Fatal(err)
	}
	if conflictPayload.Error == "" || len(conflictPayload.ActiveJobs) != 1 || conflictPayload.ActiveJobs[0].ID != activeJob.ID {
		t.Fatalf("conflict payload = %+v", conflictPayload)
	}
	if _, err := store.CancelJob(ctx, activeJob.ID); err != nil {
		t.Fatal(err)
	}

	// 正常清理 200
	cleanupReq := newLoopbackRequest(http.MethodPost, "/api/archive/users/cleanup", strings.NewReader(conflictBody))
	cleanupReq.Header.Set("Content-Type", "application/json")
	cleanupRes := httptest.NewRecorder()
	handler.ServeHTTP(cleanupRes, cleanupReq)
	if cleanupRes.Code != http.StatusOK {
		t.Fatalf("cleanup status = %d body=%s", cleanupRes.Code, cleanupRes.Body.String())
	}
	var result storage.UserCleanupResult
	if err := json.Unmarshal(cleanupRes.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.DeletedTweets != 1 || result.DeletedDownloads != 1 || result.DeletedLocalFiles != 1 {
		t.Fatalf("cleanup result = %+v", result)
	}
	if _, err := os.Stat(mediaPath); !os.IsNotExist(err) {
		t.Fatalf("media file still exists: %v", err)
	}
	// 缓存失效后列表与预览反映清理结果
	listAfter := httptest.NewRecorder()
	handler.ServeHTTP(listAfter, newLoopbackRequest(http.MethodGet, "/api/archive/users", nil))
	if listAfter.Code != http.StatusOK {
		t.Fatalf("list after status = %d", listAfter.Code)
	}
	var afterPage struct {
		Items []storage.ArchivedUserSummary `json:"items"`
	}
	_ = json.Unmarshal(listAfter.Body.Bytes(), &afterPage)
	if len(afterPage.Items) != 0 {
		t.Fatalf("archived users after cleanup = %+v", afterPage.Items)
	}
	previewAfter := httptest.NewRecorder()
	handler.ServeHTTP(previewAfter, newLoopbackRequest(http.MethodGet, "/api/archive/users/cleanup-preview?user=alice", nil))
	if previewAfter.Code != http.StatusOK {
		t.Fatalf("preview after status = %d", previewAfter.Code)
	}
	var preview2 storage.UserCleanupPreview
	_ = json.Unmarshal(previewAfter.Body.Bytes(), &preview2)
	if preview2.TweetCount != 0 || preview2.DownloadRecords != 0 || preview2.OrphanFileCount != 0 || preview2.HasSyncState {
		t.Fatalf("preview after cleanup = %+v", preview2)
	}
}
