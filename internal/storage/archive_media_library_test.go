package storage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestListArchivedMediaIncludesMissingAndDownloaded(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindTweetLink, Input: "https://x.com/a/status/1", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	tweet := parser.TweetData{ID: "1", Author: parser.Author{ScreenName: "alice"}, Media: []parser.Media{
		{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/one.jpg"},
		{ID: "m2", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/two.jpg"},
	}}
	if err := store.ArchiveTweet(ctx, job.ID, tweet, "not_requested"); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListArchivedMedia(ctx, "", 0, "alice", "", "missing", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Counts.Total != 2 || page.Counts.Missing != 2 || len(page.Items) != 2 {
		t.Fatalf("missing page = %+v", page)
	}
	page, err = store.ListArchivedMedia(ctx, "", job.ID, "alice", "", "", 1, 20)
	if err != nil || page.Pagination.Total != 2 {
		t.Fatalf("job-scoped page = %+v, err=%v", page, err)
	}
	page, err = store.ListArchivedMedia(ctx, "", job.ID+1, "alice", "", "", 1, 20)
	if err != nil || page.Pagination.Total != 0 {
		t.Fatalf("unrelated job page = %+v, err=%v", page, err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "1", MediaURL: "https://pbs.twimg.com/media/one.jpg", FilePath: "/tmp/one.jpg"}); err != nil {
		t.Fatal(err)
	}
	page, err = store.ListArchivedMedia(ctx, "", 0, "alice", "", "", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Counts.Total != 2 || page.Counts.Downloaded != 1 || page.Counts.Missing != 1 {
		t.Fatalf("mixed page = %+v", page)
	}
}

func TestHiddenMediaDownloadJobRunsOutsideTaskHistory(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "hidden-media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateHiddenMediaURLJob(ctx, "https://pbs.twimg.com/media/hidden.jpg", "tweet-77")
	if err != nil {
		t.Fatal(err)
	}
	visible, err := store.ListJobs(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range visible {
		if item.ID == job.ID {
			t.Fatalf("hidden media job leaked into task history: %+v", item)
		}
	}
	claimed, err := store.ClaimPendingJobs(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].ID != job.ID || !claimed[0].HistoryCleared {
		t.Fatalf("hidden media job was not claimable: %+v", claimed)
	}
	if claimed[0].TargetStatus != "tweet-77" {
		t.Fatalf("hidden media job tweet ID = %q, want tweet-77", claimed[0].TargetStatus)
	}
	claimed[0].Message = "下载完成"
	claimed[0].Status = JobCompleted
	if err := store.UpdateJob(ctx, claimed[0]); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenMediaDownloadJobDeduplicatesInsideQueueTransaction(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "hidden-media-dedupe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	const mediaURL = "https://pbs.twimg.com/media/duplicate.jpg"
	first, err := store.CreateHiddenMediaURLJob(ctx, mediaURL, "tweet-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateHiddenMediaURLJob(ctx, mediaURL, "tweet-2"); !errors.Is(err, ErrJobAlreadyActive) {
		t.Fatalf("duplicate error = %v, want ErrJobAlreadyActive", err)
	}
	jobs, err := store.ListJobs(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("hidden duplicate leaked into visible jobs: %+v", jobs)
	}
	if got, err := store.GetJob(ctx, first.ID); err != nil || got.TargetStatus != "tweet-1" {
		t.Fatalf("stored hidden job = %+v, err=%v", got, err)
	}
}
