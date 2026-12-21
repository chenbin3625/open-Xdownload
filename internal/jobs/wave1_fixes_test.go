package jobs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestEventBusHasSubscribersAndNilGuards(t *testing.T) {
	t.Parallel()
	var nilBus *EventBus
	if nilBus.HasSubscribers() {
		t.Fatal("nil EventBus should report no subscribers")
	}
	if _, ok := nilBus.Subscribe(); ok {
		t.Fatal("nil EventBus Subscribe should fail")
	}
	nilBus.Unsubscribe(nil)

	bus := NewEventBus()
	if bus.HasSubscribers() {
		t.Fatal("new EventBus should report no subscribers")
	}
	ch, ok := bus.Subscribe()
	if !ok || !bus.HasSubscribers() {
		t.Fatal("expected subscriber count > 0 after Subscribe")
	}
	bus.Unsubscribe(ch)
	if bus.HasSubscribers() {
		t.Fatal("expected subscriber count == 0 after Unsubscribe")
	}
}

func TestSinceStopTweetIDPreventsOverflow(t *testing.T) {
	t.Parallel()
	if got := sinceStopTweetID(&config.ArchiveFilter{SinceDate: "2085-01-01"}); got != "" {
		t.Fatalf("expected empty boundary for year 2085 overflow, got %q", got)
	}
	if got := sinceStopTweetID(&config.ArchiveFilter{SinceDate: "2024-01-01"}); got == "" || strings.HasPrefix(got, "-") {
		t.Fatalf("expected positive snowflake boundary for 2024-01-01, got %q", got)
	}
}

func TestShouldSwitchMediaProxyHandlesRefusedConnections(t *testing.T) {
	t.Parallel()
	if !shouldSwitchMediaProxy(errors.New("dial tcp 127.0.0.1:8080: 连接被拒绝")) {
		t.Fatal("connection refused should allow proxy failover")
	}
	if shouldSwitchMediaProxy(errors.New("拒绝非 twimg.com 媒体 URL: example.com")) {
		t.Fatal("policy rejection should not fail over proxies")
	}
	if shouldSwitchMediaProxy(errors.New("拒绝非 HTTP 媒体 URL: file:///etc/passwd")) {
		t.Fatal("non-HTTP policy rejection should not fail over proxies")
	}
}

func TestEnhanceErrorContextStatusMatchingAndRuneTruncation(t *testing.T) {
	t.Parallel()
	got := enhanceErrorContext(storage.Job{Kind: storage.JobKindTweetLink}, "", errors.New("tweet id=123403404401 failed"))
	if strings.Contains(got, "提示:") {
		t.Fatalf("tweet ID digits should not trigger HTTP status hint: %q", got)
	}
	statusGot := enhanceErrorContext(storage.Job{Kind: storage.JobKindTweetLink}, "", errors.New("HTTP 403 Forbidden"))
	if !strings.Contains(statusGot, "访问被拒绝") {
		t.Fatalf("expected 403 hint, got %q", statusGot)
	}
	unicodeURL := "https://pbs.twimg.com/" + strings.Repeat("图", 120)
	trunc := enhanceErrorContext(storage.Job{Kind: storage.JobKindMediaURL}, unicodeURL, errors.New("boom"))
	if !strings.Contains(trunc, "...") || strings.ContainsRune(trunc, '\uFFFD') {
		t.Fatalf("expected rune-safe truncation, got %q", trunc)
	}
}

func TestArchiveUsersBothInlinesSuspendedAndRestoresStagedStats(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "split-staged.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}

	if err := store.MarkTargetSuspended(ctx, "susp1", "suspended_user"); err != nil {
		t.Fatal(err)
	}
	mediaHits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaHits++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(archiveTestPNG(t))
	}))
	defer server.Close()

	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindFollowing, Input: "owner", Title: "following", ArchiveMode: storage.ArchiveBoth,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)

	users := []xapi.User{
		{ID: "susp1", ScreenName: "suspended_user"},
		{ID: "u1", ScreenName: "alice", Name: "Alice"},
	}
	source := &stubXSource{
		walkTweets: func(ctx context.Context, user xapi.User, opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
			tweets := []parser.TweetData{
				{
					ID: "t1", Text: "one", Author: parser.Author{ID: user.ID, ScreenName: user.ScreenName},
					Media: []parser.Media{{ID: "m1", Type: parser.MediaPhoto, BestURL: server.URL + "/1.png"}},
				},
				{
					ID: "t2", Text: "two", Author: parser.Author{ID: user.ID, ScreenName: user.ScreenName},
					Media: []parser.Media{{ID: "m2", Type: parser.MediaPhoto, BestURL: server.URL + "/2.png"}},
				},
			}
			return save(xapi.TweetTimelinePage{Complete: true, HeadID: "t2", Tweets: tweets})
		},
	}

	// Pre-seed checkpoint so suspended target is encountered inlined after resume.
	tasks := []archiveUserTask{
		{index: 0, order: 0, user: users[0]},
		{index: 1, order: 1, user: users[1]},
	}
	if err := manager.saveArchiveCheckpoint(ctx, job.ID, tasks, 0, archiveStats{}); err != nil {
		t.Fatal(err)
	}
	// Seed prior staged stats for u1 as if slice 1 already saved tweets & yielded before finalize.
	if err := manager.updateArchiveCheckpointProgress(ctx, job.ID, func(cp *archiveCheckpoint) {
		cp.setReplay("u1", &tweetMediaReplay{UserID: "u1", ArchivedBefore: time.Now().UTC(), Complete: false})
		cp.addUserStats("u1", archiveStats{Tweets: 5}, true, true, true)
	}); err != nil {
		t.Fatal(err)
	}

	stats, err := manager.archiveUsers(ctx, ctx, job, cfg, source, nil, nil, 0, 1)
	if err != nil {
		t.Fatalf("archiveUsers: %v", err)
	}
	if stats.SuspendedUsers != 1 || stats.Users != 2 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	page, err := store.ListArchiveRuns(ctx, job.ID, 1, 10, storage.ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var aliceRun *storage.ArchiveUserRun
	for i := range page.Items {
		if page.Items[i].UserID == "u1" {
			aliceRun = &page.Items[i]
		}
	}
	if aliceRun == nil || aliceRun.Tweets != 5 || !aliceRun.Prior || !aliceRun.Incremental {
		t.Fatalf("expected restored staged stats for alice, got %+v", aliceRun)
	}
}

func TestMediaBatchSkipsReplayForDeterministicNonRetryableAndDedupesFailedTweet(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "media-batch-h8.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	user := xapi.User{ID: "u1", ScreenName: "alice"}
	if _, err := store.UpsertUser(ctx, storageUser(user)); err != nil {
		t.Fatal(err)
	}
	entity, dir, err := manager.ensureUserEntity(ctx, cfg, user)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertUnavailableMedia(ctx, storage.UnavailableMedia{MediaURL: server.URL + "/gone.png", TweetID: "t-unavail", Error: "HTTP 404"}); err != nil {
		t.Fatal(err)
	}

	tweets := []parser.TweetData{
		{
			ID: "t-unavail", Author: parser.Author{ID: "u1", ScreenName: "alice"},
			Media: []parser.Media{{ID: "m1", Type: parser.MediaPhoto, BestURL: server.URL + "/gone.png"}},
		},
		{
			ID: "t-empty", Author: parser.Author{ID: "u1", ScreenName: "alice"},
			Media: []parser.Media{{ID: "m2", Type: parser.MediaVideo}},
		},
		{
			ID: "t-retry", Author: parser.Author{ID: "u1", ScreenName: "alice"},
			Media: []parser.Media{
				{ID: "m3", Type: parser.MediaPhoto, BestURL: server.URL + "/err1.png"},
				{ID: "m4", Type: parser.MediaPhoto, BestURL: server.URL + "/err2.png"},
			},
		},
	}
	prepared, _, err := manager.prepareTweetMediaBatch(ctx, ctx, job, cfg, user, entity, dir, tweets)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := manager.downloadPreparedTweetMediaBatch(ctx, ctx, prepared, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.SkippedUnavailable != 1 || stats.Failed != 3 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	for _, id := range []string{"t-unavail", "t-empty"} {
		archived, err := store.GetTweet(ctx, id)
		if err != nil || archived.MediaStatus != "completed" {
			t.Fatalf("tweet %s MediaStatus = %q (err=%v), want completed to avoid endless replay", id, archived.MediaStatus, err)
		}
	}
	retryArchived, err := store.GetTweet(ctx, "t-retry")
	if err != nil || retryArchived.MediaStatus != "failed" {
		t.Fatalf("t-retry MediaStatus = %q (err=%v), want failed", retryArchived.MediaStatus, err)
	}
	failed, err := store.ListFailedTweets(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(failed) != 1 || failed[0].TweetID != "t-retry" {
		t.Fatalf("expected 1 deduplicated failed_tweets row for t-retry, got %+v", failed)
	}
}
