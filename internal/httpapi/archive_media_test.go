package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestArchivedMediaDownloadQueuesHiddenJobAndDeduplicates(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "media-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	source, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindTweetLink, Input: "https://x.com/alice/status/77", ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, source.ID, parser.TweetData{ID: "77", Author: parser.Author{ScreenName: "alice"}, Media: []parser.Media{{ID: "photo-77", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/77.jpg"}}}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	handler := authenticatedRoutes(t, NewServer(store, nil, nil, nil))
	body := bytes.NewBufferString(`{"items":[{"tweetId":"77","mediaId":"photo-77"}]}`)
	response := httptest.NewRecorder()
	request := newLoopbackRequest(http.MethodPost, "/api/archive/media/download", body)
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("queue status = %d, body = %s", response.Code, response.Body.String())
	}
	var queued struct {
		Jobs []storage.Job `json:"jobs"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	if len(queued.Jobs) != 1 {
		t.Fatalf("queued jobs = %+v", queued.Jobs)
	}
	stored, err := store.GetJob(ctx, queued.Jobs[0].ID)
	if err != nil || stored.TargetStatus != "77" || !stored.HistoryCleared || stored.Source != storage.JobSourceMediaLibrary {
		t.Fatalf("queued hidden job metadata = %+v, err=%v", stored, err)
	}
	if _, err := store.GetVisibleJob(ctx, queued.Jobs[0].ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("hidden job visible, err=%v", err)
	}
	response = httptest.NewRecorder()
	request = newLoopbackRequest(http.MethodPost, "/api/archive/media/download", bytes.NewBufferString(`{"items":[{"tweetId":"77","mediaId":"photo-77"}]}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("duplicate status = %d, body = %s", response.Code, response.Body.String())
	}
	queued = struct {
		Jobs []storage.Job `json:"jobs"`
	}{}
	if err := json.Unmarshal(response.Body.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	if len(queued.Jobs) != 0 {
		t.Fatalf("duplicate queued jobs = %+v", queued.Jobs)
	}
}

func TestArchivedMediaDownloadRejectsInvalidBatchAndRepairsMissingFiles(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "media-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	source, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindTweetLink, ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	tweet := parser.TweetData{ID: "77", Media: []parser.Media{
		{ID: "missing", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/missing.jpg"},
		{ID: "short", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/short.jpg"},
		{ID: "no-url", Type: parser.MediaVideo},
	}}
	if err := store.ArchiveTweet(ctx, source.ID, tweet, "not_requested"); err != nil {
		t.Fatal(err)
	}
	for _, media := range tweet.Media[:2] {
		path := filepath.Join(root, media.ID+".jpg")
		if media.ID == "short" {
			if err := os.WriteFile(path, []byte("short"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: source.ID, TweetID: tweet.ID, MediaURL: media.URL, FilePath: path, Bytes: 128}); err != nil {
			t.Fatal(err)
		}
	}
	handler := authenticatedRoutes(t, NewServer(store, nil, nil, nil))
	post := func(second string) *httptest.ResponseRecorder {
		return doRequest(t, handler, http.MethodPost, "/api/archive/media/download",
			`{"items":[{"tweetId":"77","mediaId":"missing"},{"tweetId":"77","mediaId":"`+second+`"}]}`,
			map[string]string{"Content-Type": "application/json"})
	}
	for _, test := range []struct {
		mediaID string
		status  int
	}{{"absent", http.StatusNotFound}, {"no-url", http.StatusUnprocessableEntity}} {
		if response := post(test.mediaID); response.Code != test.status {
			t.Fatalf("POST %s = %d, body = %s", test.mediaID, response.Code, response.Body.String())
		}
	}
	claimed, err := store.ClaimPendingJobs(ctx, 10)
	if err != nil || len(claimed) != 1 || claimed[0].ID != source.ID {
		t.Fatalf("invalid batch left jobs: %+v, err=%v", claimed, err)
	}

	response := doRequest(t, handler, http.MethodGet, "/api/archive/media?status=missing", "", nil)
	var page storage.ArchivedMediaPage
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || response.Code != http.StatusOK || page.Counts.Missing != 3 || len(page.Items) != 3 {
		t.Fatalf("missing page = %+v, status=%d, err=%v", page, response.Code, err)
	}
	if response := post("short"); response.Code != http.StatusCreated {
		t.Fatalf("repair queue = %d, body = %s", response.Code, response.Body.String())
	}
	response = doRequest(t, handler, http.MethodGet, "/api/archive/media?status=missing", "", nil)
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || response.Code != http.StatusOK || !page.HasActiveDownloads {
		t.Fatalf("active downloads page = %+v, status=%d, err=%v", page, response.Code, err)
	}
	claimed, err = store.ClaimPendingJobs(ctx, 10)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("repair batch = %+v, err=%v", claimed, err)
	}
	for _, job := range claimed {
		if !job.HistoryCleared || job.Source != storage.JobSourceMediaLibrary || job.TargetStatus != tweet.ID {
			t.Fatalf("repair job = %+v", job)
		}
	}
}

func TestArchivedMediaDownloadByFilterQueuesAllMissingMedia(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "media-filter-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	source, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindTweetLink, ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	for _, tweet := range []parser.TweetData{
		{ID: "81", Author: parser.Author{ScreenName: "alice"}, Media: []parser.Media{
			{ID: "a1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/a1.jpg"},
			{ID: "a2", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/a2.jpg"},
		}},
		{ID: "82", Author: parser.Author{ScreenName: "bob"}, Media: []parser.Media{
			{ID: "b1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/b1.jpg"},
		}},
	} {
		if err := store.ArchiveTweet(ctx, source.ID, tweet, "not_requested"); err != nil {
			t.Fatal(err)
		}
	}
	handler := authenticatedRoutes(t, NewServer(store, nil, nil, nil))
	response := doRequest(t, handler, http.MethodPost, "/api/archive/media/download",
		`{"filter":{"author":"alice"}}`, map[string]string{"Content-Type": "application/json"})
	if response.Code != http.StatusCreated {
		t.Fatalf("filter queue status = %d, body = %s", response.Code, response.Body.String())
	}
	var queued storage.ArchivedMediaBatchResult
	if err := json.Unmarshal(response.Body.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	if queued.Total != 2 || queued.Remaining != 0 || len(queued.Jobs) != 2 {
		t.Fatalf("filter queue = %+v", queued)
	}
	for _, job := range queued.Jobs {
		stored, err := store.GetJob(ctx, job.ID)
		if err != nil || stored.Source != storage.JobSourceMediaLibrary || !stored.HistoryCleared || stored.TargetStatus != "81" {
			t.Fatalf("filter queue job = %+v, stored = %+v, err=%v", job, stored, err)
		}
	}

	response = doRequest(t, handler, http.MethodPost, "/api/archive/media/download",
		`{"items":[{"tweetId":"81","mediaId":"a1"}],"filter":{"author":"alice"}}`,
		map[string]string{"Content-Type": "application/json"})
	if response.Code != http.StatusBadRequest {
		t.Fatalf("mixed batch status = %d, body = %s", response.Code, response.Body.String())
	}
}
