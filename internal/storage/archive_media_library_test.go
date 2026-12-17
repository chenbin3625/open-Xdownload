package storage

import (
	"context"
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
	page, err := store.ListArchivedMedia(ctx, "", "alice", "", "missing", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Counts.Total != 2 || page.Counts.Missing != 2 || len(page.Items) != 2 {
		t.Fatalf("missing page = %+v", page)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "1", MediaURL: "https://pbs.twimg.com/media/one.jpg", FilePath: "/tmp/one.jpg"}); err != nil {
		t.Fatal(err)
	}
	page, err = store.ListArchivedMedia(ctx, "", "alice", "", "", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Counts.Total != 2 || page.Counts.Downloaded != 1 || page.Counts.Missing != 1 {
		t.Fatalf("mixed page = %+v", page)
	}
}
