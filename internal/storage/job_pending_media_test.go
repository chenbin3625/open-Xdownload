package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestJobPendingMediaListsCollectedMediaUntilDownloaded(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "pending.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "用户 alice")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	tweet := parser.TweetData{
		ID:        "t-1",
		Text:      "hello",
		Author:    parser.Author{ID: "u-1", ScreenName: "alice"},
		CreatedAt: time.Now().UTC(),
		Media: []parser.Media{
			{ID: "m-1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/one.jpg", PreviewURL: "https://pbs.twimg.com/media/one-preview.jpg"},
			{ID: "m-2", Type: parser.MediaVideo, URL: "https://pbs.twimg.com/ext_tw_video_thumb/two.jpg", BestURL: "https://video.twimg.com/video/two.mp4"},
		},
	}
	if err := store.ArchiveTweet(ctx, job.ID, tweet, "pending"); err != nil {
		t.Fatalf("archive tweet: %v", err)
	}

	pending, truncated, err := store.JobPendingMedia(ctx, job.ID, 10)
	if err != nil {
		t.Fatalf("pending media: %v", err)
	}
	if truncated {
		t.Fatal("unexpected truncation")
	}
	if len(pending) != 2 {
		t.Fatalf("pending = %d, want 2 (%+v)", len(pending), pending)
	}
	if pending[0].TweetID != "t-1" || pending[0].ScreenName != "alice" || pending[0].Body != "hello" || pending[0].MediaCount != 2 {
		t.Fatalf("pending[0] = %+v", pending[0])
	}
	if pending[0].PreviewURL != "https://pbs.twimg.com/media/one-preview.jpg" {
		t.Fatalf("preview url = %q", pending[0].PreviewURL)
	}
	if pending[1].Type != parser.MediaVideo || pending[1].MediaURL != "https://video.twimg.com/video/two.mp4" {
		t.Fatalf("pending[1] = %+v", pending[1])
	}
	limited, truncated, err := store.JobPendingMedia(ctx, job.ID, 1)
	if err != nil || !truncated || len(limited) != 1 {
		t.Fatalf("limited pending = %+v, truncated = %v, err = %v", limited, truncated, err)
	}

	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID:    job.ID,
		TweetID:  tweet.ID,
		MediaURL: pending[0].MediaURL,
		FilePath: "/tmp/one.jpg",
		Bytes:    10,
	}); err != nil {
		t.Fatalf("create download: %v", err)
	}
	pending, truncated, err = store.JobPendingMedia(ctx, job.ID, 10)
	if err != nil {
		t.Fatalf("pending after download: %v", err)
	}
	if truncated || len(pending) != 1 || pending[0].MediaID != "m-2" {
		t.Fatalf("pending after download = %+v, truncated = %v", pending, truncated)
	}
	if err := store.SetTweetMediaResult(ctx, job.ID, tweet.ID, "completed", ""); err != nil {
		t.Fatalf("finalize media: %v", err)
	}
	pending, truncated, err = store.JobPendingMedia(ctx, job.ID, 10)
	if err != nil || truncated || len(pending) != 0 {
		t.Fatalf("pending after finalize = %+v, truncated = %v, err = %v", pending, truncated, err)
	}
}
