package jobs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestFilterTweetByRules(t *testing.T) {
	filter := &config.ArchiveFilter{
		MediaTypes:      []string{"photo"},
		ExcludeRetweets: true,
		ExcludeReplies:  true,
		MinWidth:        800,
		SinceDate:       "2026-01-01",
	}
	rt := parser.TweetData{ID: "1", RetweetedTweetID: "99", CreatedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	if _, ok := filterTweetByRules(rt, filter); ok {
		t.Fatal("expected retweet to be excluded")
	}
	reply := parser.TweetData{ID: "2", ReplyToID: "88", CreatedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	if _, ok := filterTweetByRules(reply, filter); ok {
		t.Fatal("expected reply to be excluded")
	}
	old := parser.TweetData{ID: "3", CreatedAt: time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)}
	if _, ok := filterTweetByRules(old, filter); ok {
		t.Fatal("expected tweet before sinceDate to be excluded")
	}
	mixed := parser.TweetData{
		ID:        "4",
		CreatedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		Media: []parser.Media{
			{ID: "small", Type: parser.MediaPhoto, Width: 400, Height: 300},
			{ID: "big", Type: parser.MediaPhoto, Width: 1200, Height: 900},
			{ID: "vid", Type: parser.MediaVideo, Width: 1920, Height: 1080},
		},
	}
	kept, ok := filterTweetByRules(mixed, filter)
	if !ok || len(kept.Media) != len(mixed.Media) || kept.Media[0].ID != "small" || kept.Media[1].ID != "big" || kept.Media[2].ID != "vid" {
		t.Fatalf("tweet-level filter must not mutate media: ok=%v media=%+v", ok, kept.Media)
	}
	for i, media := range mixed.Media {
		want := i == 1
		if got := mediaAllowedByFilter(filter, media); got != want {
			t.Fatalf("mediaAllowedByFilter(%s) = %v, want %v", media.ID, got, want)
		}
	}
}

func TestRetryFailedTweetsSkipsTweetsExcludedByGlobalFilter(t *testing.T) {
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

	cfg, err := store.UpdateConfig(ctx, config.AppConfig{
		DownloadDir:   downloadDir,
		ArchiveFilter: &config.ArchiveFilter{ExcludeRetweets: true, ExcludeReplies: true},
	})
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if _, err := store.UpsertUser(ctx, storage.User{ID: "u1", ScreenName: "alice", Name: "Alice"}); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", "users", "alice")
	if err != nil {
		t.Fatalf("EnsureUserEntity: %v", err)
	}
	job, err := store.CreateJob(ctx, storage.JobKindFailedRetry, "manual", "retry")
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	rtPayload, _ := json.Marshal(parser.TweetData{
		ID:               "rt-1",
		RetweetedTweetID: "orig-1",
		CreatedAt:        time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		Media:            []parser.Media{{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/rt.jpg"}},
	})
	replyPayload, _ := json.Marshal(parser.TweetData{
		ID:        "reply-1",
		ReplyToID: "parent-1",
		CreatedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		Media:     []parser.Media{{ID: "m2", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/reply.jpg"}},
	})
	if _, err := store.CreateFailedTweet(ctx, storage.FailedTweet{JobID: job.ID, EntityID: entity.ID, TweetID: "rt-1", Payload: string(rtPayload), Error: "net"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateFailedTweet(ctx, storage.FailedTweet{JobID: job.ID, EntityID: entity.ID, TweetID: "reply-1", Payload: string(replyPayload), Error: "net"}); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(store, nil, NewEventBus())
	retried, err := mgr.retryFailedTweets(ctx, ctx, job, cfg, true)
	if err != nil {
		t.Fatalf("retryFailedTweets: %v", err)
	}
	if retried != 0 {
		t.Fatalf("expected 0 retried for filtered tweets, got %d", retried)
	}
	remaining, err := store.CountFailedTweets(ctx)
	if err != nil || remaining != 0 {
		t.Fatalf("expected filtered failed tweets to be cleared, remaining=%d err=%v", remaining, err)
	}
}
