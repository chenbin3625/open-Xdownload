package httpapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestDeleteDownloadAssociatedTweetAPI(t *testing.T) {
	ctx := t.Context()
	store, handler, root := newLibraryTestServer(t)
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	for _, tweetID := range []string{"301", "302"} {
		tweet := parser.TweetData{ID: tweetID, Text: "archived", Author: parser.Author{ID: "u1", ScreenName: "alice"}, CreatedAt: time.Now()}
		if err := store.ArchiveTweet(ctx, job.ID, tweet, "completed"); err != nil {
			t.Fatal(err)
		}
	}
	addDownload := func(tweetID, name, path string) int64 {
		t.Helper()
		if err := os.WriteFile(path, []byte("photo"), 0o600); err != nil {
			t.Fatal(err)
		}
		download, err := store.CreateDownload(ctx, storage.DownloadRecord{
			JobID: job.ID, TweetID: tweetID, MediaURL: "https://pbs.twimg.com/media/" + name, FilePath: path,
		})
		if err != nil {
			t.Fatal(err)
		}
		return download.ID
	}
	sharedPath := filepath.Join(root, "shared.jpg")
	keepTweetPath := filepath.Join(root, "keep-tweet.jpg")
	keepTweetID := addDownload("301", "keep-tweet.jpg", keepTweetPath)
	siblingID := addDownload("301", "sibling.jpg", filepath.Join(root, "sibling.jpg"))
	otherTweetID := addDownload("302", "shared.jpg", sharedPath)
	targetID := addDownload("301", "shared.jpg", sharedPath)
	unarchivedID := addDownload("303", "unarchived.jpg", filepath.Join(root, "unarchived.jpg"))
	libraryIDs := func() []int64 {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, newLoopbackRequest(http.MethodGet, "/api/library/downloads?page=1", nil))
		var page storage.LibraryPage
		if err := json.Unmarshal(response.Body.Bytes(), &page); response.Code != http.StatusOK || err != nil {
			t.Fatalf("library GET = %d %s (%v)", response.Code, response.Body, err)
		}
		var ids []int64
		for _, item := range page.Items {
			ids = append(ids, item.ID)
		}
		return ids
	}
	deleteDownload := func(id int64, query string) storage.DeleteResult {
		t.Helper()
		request := newLoopbackRequest(http.MethodDelete, fmt.Sprintf("/api/library/downloads/%d?%s", id, query), nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var result storage.DeleteResult
		if err := json.Unmarshal(response.Body.Bytes(), &result); response.Code != http.StatusOK || err != nil {
			t.Fatalf("download DELETE = %d %s (%v)", response.Code, response.Body, err)
		}
		return result
	}

	if ids := libraryIDs(); !slices.Contains(ids, targetID) || slices.Contains(ids, otherTweetID) {
		t.Fatalf("expected latest shared download in library, got %v", ids)
	}
	checkResult := func(got, want storage.DeleteResult) {
		t.Helper()
		if got.DeletedRecords != want.DeletedRecords || got.DeletedFiles != want.DeletedFiles ||
			got.SkippedFiles != want.SkippedFiles || got.DeletedTweetID != want.DeletedTweetID {
			t.Fatalf("delete result = %+v, want %+v", got, want)
		}
	}
	checkResult(deleteDownload(keepTweetID, ""), storage.DeleteResult{DeletedRecords: 1})
	if _, err := os.Stat(keepTweetPath); err != nil {
		t.Fatalf("retained media file missing: %v", err)
	}
	if tweet, err := store.GetTweet(ctx, "301"); err != nil || len(tweet.Downloads) != 2 {
		t.Fatalf("expected archive with two remaining downloads, got %+v (%v)", tweet.Downloads, err)
	}
	checkResult(deleteDownload(targetID, "deleteFiles=1&deleteTweet=1"), storage.DeleteResult{DeletedRecords: 1, SkippedFiles: 1, DeletedTweetID: "301"})
	if _, err := store.GetTweet(ctx, "301"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected associated tweet to be deleted, got %v", err)
	}
	if _, err := store.GetTweet(ctx, "302"); err != nil {
		t.Fatalf("unrelated archive missing: %v", err)
	}
	if _, err := os.Stat(sharedPath); err != nil {
		t.Fatalf("shared file missing: %v", err)
	}
	checkResult(deleteDownload(unarchivedID, "deleteFiles=1&deleteTweet=true"), storage.DeleteResult{DeletedRecords: 1, DeletedFiles: 1})
	if ids := libraryIDs(); len(ids) != 2 || !slices.Contains(ids, siblingID) || !slices.Contains(ids, otherTweetID) {
		t.Fatalf("expected sibling and unrelated downloads in refreshed library, got %v", ids)
	}
}
