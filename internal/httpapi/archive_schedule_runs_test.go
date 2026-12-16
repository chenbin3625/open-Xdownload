package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestArchiveScheduleRunsEndpoints(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	schedule, err := db.CreateArchiveSchedule(ctx, storage.ArchiveSchedule{
		Name: "daily", Enabled: true, IntervalMinutes: 60,
		Items: []storage.ArchiveScheduleItem{{Kind: storage.JobKindUser, Input: "alice"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := db.CreateJobsForArchiveSchedule(ctx, schedule, time.Now().UTC())
	if err != nil || len(jobs) != 1 {
		t.Fatalf("create schedule jobs = %+v, %v", jobs, err)
	}
	job := jobs[0]
	job.Status = storage.JobCompleted
	job.Progress = 1
	job.Message = "已归档 5 条推文，已下载 3 个媒体文件"
	job.CollectedStatsKnown = true
	job.CollectedTweets = 5
	job.CollectedMedia = 3
	if _, err := db.UpdateJobAndGet(ctx, job); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateDownload(ctx, storage.DownloadRecord{JobID: job.ID, TweetID: "tweet-1", MediaURL: "https://example.com/a.jpg", FilePath: "/tmp/a.jpg", Bytes: 10}); err != nil {
		t.Fatal(err)
	}

	handler := authenticatedRoutes(t, NewServer(db, nil, nil, nil))
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, newLoopbackRequest(http.MethodGet, path, nil))
		return response
	}
	base := "/api/archive-schedules/" + strconv.FormatInt(schedule.ID, 10)

	response := get(base + "/runs?page=1&pageSize=10")
	if response.Code != http.StatusOK {
		t.Fatalf("runs status = %d body=%s", response.Code, response.Body)
	}
	var page storage.ArchiveScheduleRunPage
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Stats.Runs != 1 || page.Stats.Tweets != 5 || page.Stats.Media != 3 {
		t.Fatalf("runs page = %+v", page)
	}
	run := page.Items[0]
	if run.Status != "success" || run.Trigger != "manual" || len(run.Jobs) != 1 || run.Jobs[0].JobID != job.ID || run.Jobs[0].Tweets != 5 || run.Jobs[0].Media != 3 {
		t.Fatalf("run = %+v", run)
	}

	response = get("/api/archive-schedules")
	var schedules []storage.ArchiveSchedule
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &schedules) != nil || len(schedules) != 1 || schedules[0].Stats.Tweets != 5 {
		t.Fatalf("schedules status=%d body=%s", response.Code, response.Body)
	}

	cleanup := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, newLoopbackRequest(http.MethodPost, base+"/runs/cleanup", nil))
		return response
	}
	response = cleanup()
	if response.Code != http.StatusOK {
		t.Fatalf("cleanup status = %d body=%s", response.Code, response.Body)
	}
	var result storage.ArchiveScheduleCleanupResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.DeletedRuns != 1 || result.DeletedJobs != 1 || result.Stats.Runs != 1 || result.Stats.Tweets != 5 || result.Stats.Media != 3 {
		t.Fatalf("cleanup result = %+v", result)
	}
	if _, err := db.GetJob(ctx, job.ID); err != nil {
		t.Fatalf("job deleted by cleanup: %v", err)
	}
	downloads, err := db.ListDownloads(ctx, 10)
	if err != nil || len(downloads) != 1 || downloads[0].JobID != job.ID {
		t.Fatalf("downloads after cleanup = %+v, %v", downloads, err)
	}
	response = get(base + "/runs")
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil || page.Total != 0 || page.Stats.Runs != 1 || page.Stats.Tweets != 5 {
		t.Fatalf("runs after cleanup status=%d body=%s", response.Code, response.Body)
	}

	if response := get("/api/archive-schedules/999999/runs"); response.Code != http.StatusNotFound {
		t.Fatalf("missing schedule runs status = %d", response.Code)
	}
	missingCleanup := httptest.NewRecorder()
	handler.ServeHTTP(missingCleanup, newLoopbackRequest(http.MethodPost, "/api/archive-schedules/999999/runs/cleanup", nil))
	if missingCleanup.Code != http.StatusNotFound {
		t.Fatalf("missing schedule cleanup status = %d", missingCleanup.Code)
	}
}
