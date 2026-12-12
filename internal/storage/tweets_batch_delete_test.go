package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestDeleteTweetsByFilterAndCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	downloadDir := filepath.Join(dir, "downloads")
	if err := os.MkdirAll(downloadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: downloadDir}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", Title: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	tweets := []parser.TweetData{
		{ID: "a1", Text: "hello from alice 1", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"}, CreatedAt: now.Add(-3 * time.Hour)},
		{ID: "a2", Text: "hello from alice 2", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"}, CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "b1", Text: "hello from bob 1", Author: parser.Author{ID: "u2", ScreenName: "bob", Name: "Bob"}, CreatedAt: now.Add(-1 * time.Hour)},
	}
	for _, tw := range tweets {
		if err := store.ArchiveTweet(ctx, job.ID, tw, "completed"); err != nil {
			t.Fatal(err)
		}
	}

	// Create files: aliceOnlyFile is only referenced by alice; sharedFile is referenced by both alice and bob.
	aliceOnlyFile := filepath.Join(downloadDir, "alice_only.jpg")
	sharedFile := filepath.Join(downloadDir, "shared.jpg")
	for _, p := range []string{aliceOnlyFile, sharedFile} {
		if err := os.WriteFile(p, []byte("img"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "a1", MediaURL: "https://pbs.twimg.com/media/1.jpg", FilePath: aliceOnlyFile, Bytes: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "a2", MediaURL: "https://pbs.twimg.com/media/shared.jpg", FilePath: sharedFile, Bytes: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "b1", MediaURL: "https://pbs.twimg.com/media/shared.jpg", FilePath: sharedFile, Bytes: 3}); err != nil {
		t.Fatal(err)
	}

	// Prime authors cache.
	authors, err := store.ListTweetAuthors(ctx)
	if err != nil || len(authors) != 2 {
		t.Fatalf("expected 2 authors, got %+v err=%v", authors, err)
	}

	// Delete all tweets by @alice with deleteFiles=true.
	res, err := store.DeleteTweetsByFilter(ctx, TweetFilter{Author: "@alice"}, true)
	if err != nil {
		t.Fatalf("DeleteTweetsByFilter: %v", err)
	}
	if res.DeletedRecords != 2 || res.DeletedFiles != 1 || res.SkippedFiles != 1 {
		t.Fatalf("unexpected DeleteResult: %+v", res)
	}
	if _, err := os.Stat(aliceOnlyFile); !os.IsNotExist(err) {
		t.Fatalf("expected aliceOnlyFile to be removed, stat err=%v", err)
	}
	if _, err := os.Stat(sharedFile); err != nil {
		t.Fatalf("expected sharedFile to remain, stat err=%v", err)
	}

	// Verify only bob's tweet remains and authors cache was invalidated.
	page, err := store.ListTweets(ctx, TweetFilter{})
	if err != nil || page.Pagination.Total != 1 || page.Items[0].ID != "b1" {
		t.Fatalf("unexpected remaining tweets: %+v err=%v", page, err)
	}
	authorsAfter, err := store.ListTweetAuthors(ctx)
	if err != nil || len(authorsAfter) != 1 || authorsAfter[0].Value != "bob" {
		t.Fatalf("expected only bob in authors cache, got %+v err=%v", authorsAfter, err)
	}
}

func TestDeleteTweetsChunkingOver500(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "bulkuser", Title: "bulkuser", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}

	const total = 620
	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < total; i++ {
		tw := parser.TweetData{
			ID:        fmt.Sprintf("bulk-%04d", i),
			Text:      fmt.Sprintf("bulk tweet #%d", i),
			Author:    parser.Author{ID: "ubulk", ScreenName: "bulkuser", Name: "Bulk User"},
			CreatedAt: now.Add(time.Duration(i) * time.Second),
		}
		if err := store.ArchiveTweet(ctx, job.ID, tw, "not_requested"); err != nil {
			t.Fatal(err)
		}
	}

	res, err := store.DeleteTweetsByFilter(ctx, TweetFilter{Author: "bulkuser"}, false)
	if err != nil {
		t.Fatalf("DeleteTweetsByFilter(>500): %v", err)
	}
	if res.DeletedRecords != total {
		t.Fatalf("expected %d deleted records, got %+v", total, res)
	}
	page, err := store.ListTweets(ctx, TweetFilter{})
	if err != nil || page.Pagination.Total != 0 {
		t.Fatalf("expected 0 remaining tweets, got %+v err=%v", page, err)
	}
}
