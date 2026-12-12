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
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestBatchDeleteTweetsAPI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	downloadDir := filepath.Join(dir, "downloads")
	if err := os.MkdirAll(downloadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: downloadDir}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", Title: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	for _, tw := range []parser.TweetData{
		{ID: "t1", Text: "alpha one", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"}, CreatedAt: now.Add(-4 * time.Hour)},
		{ID: "t2", Text: "alpha two", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"}, CreatedAt: now.Add(-3 * time.Hour)},
		{ID: "t3", Text: "beta three", Author: parser.Author{ID: "u2", ScreenName: "bob", Name: "Bob"}, CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "t4", Text: "gamma four", Author: parser.Author{ID: "u3", ScreenName: "carol", Name: "Carol"}, CreatedAt: now.Add(-1 * time.Hour)},
	} {
		if err := store.ArchiveTweet(ctx, job.ID, tw, "completed"); err != nil {
			t.Fatal(err)
		}
	}

	bus := jobs.NewEventBus()
	mgr := jobs.NewManager(store, parser.NewService(), bus)
	srv := NewServer(store, parser.NewService(), mgr, bus)
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	// Setup local account & login
	reqSetup, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/setup", strings.NewReader(`{"username":"admin","password":"password123"}`))
	reqSetup.Header.Set("Content-Type", "application/json")
	reqSetup.Header.Set("X-XDownload-Request", "1")
	respSetup, err := http.DefaultClient.Do(reqSetup)
	if err != nil || respSetup.StatusCode != http.StatusCreated {
		t.Fatalf("setup failed: status=%v err=%v", respSetup, err)
	}
	cookies := respSetup.Cookies()
	respSetup.Body.Close()

	postBatchDelete := func(body string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/archive/tweets/batch-delete", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-XDownload-Request", "1")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// 1. Empty filter without deleteAll=true must be rejected (400).
	res := postBatchDelete(`{"filter":{}}`)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty filter without deleteAll, got %d", res.StatusCode)
	}

	// 2. Providing both ids and filter must be rejected (400).
	res = postBatchDelete(`{"ids":["t1"],"filter":{"author":"alice"}}`)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when both ids and filter are supplied, got %d", res.StatusCode)
	}

	// 3. Invalid date in filter must be rejected (400).
	res = postBatchDelete(`{"filter":{"from":"not-a-date"}}`)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid date, got %d", res.StatusCode)
	}

	// 4. Filter delete by author removes only alice's tweets (t1, t2).
	res = postBatchDelete(`{"filter":{"author":"alice"},"deleteFiles":false}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for author filter delete, got %d", res.StatusCode)
	}
	var delRes storage.DeleteResult
	if err := json.NewDecoder(res.Body).Decode(&delRes); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if delRes.DeletedRecords != 2 {
		t.Fatalf("expected 2 deleted records for alice, got %+v", delRes)
	}

	// 5. Explicit IDs delete still works (t3).
	res = postBatchDelete(`{"ids":["t3"],"deleteFiles":false}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for ids delete, got %d", res.StatusCode)
	}
	delRes = storage.DeleteResult{}
	if err := json.NewDecoder(res.Body).Decode(&delRes); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if delRes.DeletedRecords != 1 {
		t.Fatalf("expected 1 deleted record for t3, got %+v", delRes)
	}

	// 6. deleteAll=true with empty filter deletes remaining tweet (t4).
	res = postBatchDelete(`{"filter":{},"deleteAll":true,"deleteFiles":false}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for deleteAll=true, got %d", res.StatusCode)
	}
	delRes = storage.DeleteResult{}
	if err := json.NewDecoder(res.Body).Decode(&delRes); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if delRes.DeletedRecords != 1 {
		t.Fatalf("expected 1 deleted record for remaining tweet, got %+v", delRes)
	}

	page, err := store.ListTweets(ctx, storage.TweetFilter{})
	if err != nil || page.Pagination.Total != 0 {
		t.Fatalf("expected 0 remaining tweets, got %+v err=%v", page, err)
	}
}
