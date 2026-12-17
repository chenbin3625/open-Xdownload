package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	if queued.Jobs[0].TargetStatus != "77" || !queued.Jobs[0].HistoryCleared || queued.Jobs[0].Source != storage.JobSourceMediaLibrary {
		t.Fatalf("queued hidden job metadata = %+v", queued.Jobs[0])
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
