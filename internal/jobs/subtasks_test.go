package jobs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

type splitProxyPool struct {
	mediaURL string
	count    int
}

func (p *splitProxyPool) Select(purpose proxy.Purpose) (string, error) { return p.mediaURL, nil }
func (p *splitProxyPool) SelectMedia() (string, error)                 { return p.mediaURL, nil }
func (p *splitProxyPool) AvailableMediaProxyCount() int                { return p.count }

func TestMediaQueueConcurrencyFollowsAvailableMediaProxies(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	if got := manager.mediaQueueConcurrency(config.AppConfig{}); got != 1 {
		t.Fatalf("default concurrency = %d, want 1", got)
	}
	manager.SetProxyPool(&splitProxyPool{count: 0})
	if got := manager.mediaQueueConcurrency(config.AppConfig{}); got != 1 {
		t.Fatalf("no available proxy concurrency = %d, want 1", got)
	}
	manager.SetProxyPool(&splitProxyPool{count: 3})
	if got := manager.mediaQueueConcurrency(config.AppConfig{}); got != 3 {
		t.Fatalf("available proxy concurrency = %d, want 3", got)
	}
}

func TestArchiveBothSplitsTweetAndMediaQueuesWithProxyConcurrency(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "split.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}

	gate := make(chan struct{})
	started := make(chan string, 8)
	var active, maxActive atomic.Int64
	var mediaRequests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaRequests.Add(1)
		current := active.Add(1)
		for {
			old := maxActive.Load()
			if current <= old || maxActive.CompareAndSwap(old, current) {
				break
			}
		}
		started <- r.URL.Path
		<-gate
		active.Add(-1)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("media:" + r.URL.Path))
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
	manager.SetProxyPool(&splitProxyPool{count: 2})

	users := []xapi.User{
		{ID: "u1", ScreenName: "alice", Name: "Alice"},
		{ID: "u2", ScreenName: "bob", Name: "Bob"},
		{ID: "u3", ScreenName: "carol", Name: "Carol"},
	}
	source := &stubXSource{}
	source.walkTweets = func(ctx context.Context, user xapi.User, opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		tweet := parser.TweetData{
			ID:     user.ID + "100",
			Text:   "tweet " + user.ID,
			Author: parser.Author{ID: user.ID, ScreenName: user.ScreenName},
			Media:  []parser.Media{{ID: "m-" + user.ID, Type: parser.MediaVideo, BestURL: server.URL + "/" + user.ID + ".mp4"}},
		}
		return save(xapi.TweetTimelinePage{Complete: true, HeadID: tweet.ID, Tweets: []parser.TweetData{tweet}})
	}

	type result struct {
		stats archiveStats
		err   error
	}
	done := make(chan result, 1)
	go func() {
		stats, err := manager.archiveUsers(ctx, ctx, job, cfg, source, users, nil, 0, 1)
		done <- result{stats: stats, err: err}
	}()

	// 两个可用媒体代理 => 媒体队列最多同时跑 2 个媒体子任务。
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case early := <-done:
			t.Fatalf("archiveUsers finished early before media download %d: stats=%+v err=%v", i, early.stats, early.err)
		case <-time.After(3 * time.Second):
			t.Fatalf("media downloads did not start concurrently (got %d)", i)
		}
	}
	select {
	case path := <-started:
		t.Fatalf("media concurrency exceeded available proxies: third download started (%s)", path)
	case <-time.After(150 * time.Millisecond):
	}
	if max := maxActive.Load(); max != 2 {
		t.Fatalf("max concurrent media downloads = %d, want 2", max)
	}

	// 任务面板数据：推文子任务已完成，媒体子任务进行中。
	eventually(t, func() bool {
		page, err := store.ListArchiveRuns(ctx, job.ID, 1, 20, storage.ArchiveRunFilter{})
		if err != nil {
			return false
		}
		downloading := 0
		for _, item := range page.Items {
			if item.TweetStage == storage.ArchiveStageCompleted && item.MediaStage == storage.ArchiveStageRunning &&
				item.Phase == storage.ArchivePhaseDownloadingMedia {
				downloading++
			}
		}
		return downloading == 2
	})

	close(gate)
	var got result
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("archiveUsers did not finish after releasing media downloads")
	}
	if got.err != nil {
		t.Fatalf("archiveUsers: %v", got.err)
	}
	if got.stats.Users != 3 || got.stats.Downloaded != 3 || got.stats.Failed != 0 {
		t.Fatalf("stats = %+v, want Users=3 Downloaded=3 Failed=0", got.stats)
	}
	if requests := mediaRequests.Load(); requests != 3 {
		t.Fatalf("media requests = %d, want 3", requests)
	}
	if max := maxActive.Load(); max != 2 {
		t.Fatalf("max concurrent media downloads = %d, want 2", max)
	}
	page, err := store.ListArchiveRuns(ctx, job.ID, 1, 20, storage.ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 {
		t.Fatalf("archive runs total = %d, want 3", page.Total)
	}
	for _, item := range page.Items {
		if item.Status != storage.ArchiveRunCompleted || item.Phase != storage.ArchivePhaseCompleted ||
			item.TweetStage != storage.ArchiveStageCompleted || item.MediaStage != storage.ArchiveStageCompleted ||
			item.Tweets != 1 || item.Media != 1 {
			t.Fatalf("final run detail = %+v", item)
		}
	}
}

func TestSingleUserArchiveBothUsesAvailableMediaProxyConcurrency(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "single-split.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}

	gate := make(chan struct{})
	started := make(chan string, 4)
	var active, maxActive atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		for {
			old := maxActive.Load()
			if current <= old || maxActive.CompareAndSwap(old, current) {
				break
			}
		}
		started <- r.URL.Path
		<-gate
		active.Add(-1)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("media:" + r.URL.Path))
	}))
	defer server.Close()

	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindUser, Input: "alice", Title: "user alice", ArchiveMode: storage.ArchiveBoth,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	manager.SetProxyPool(&splitProxyPool{count: 2})

	user := xapi.User{ID: "u1", ScreenName: "alice", Name: "Alice"}
	source := &stubXSource{}
	source.walkTweets = func(ctx context.Context, u xapi.User, opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		tweet := parser.TweetData{
			ID:     "t1",
			Text:   "two videos",
			Author: parser.Author{ID: u.ID, ScreenName: u.ScreenName},
			Media: []parser.Media{
				{ID: "m1", Type: parser.MediaVideo, BestURL: server.URL + "/1.mp4"},
				{ID: "m2", Type: parser.MediaVideo, BestURL: server.URL + "/2.mp4"},
				{ID: "m3", Type: parser.MediaVideo, BestURL: server.URL + "/3.mp4"},
			},
		}
		return save(xapi.TweetTimelinePage{Complete: true, HeadID: tweet.ID, Tweets: []parser.TweetData{tweet}})
	}

	done := make(chan error, 1)
	go func() {
		_, err := manager.archiveUsers(ctx, ctx, job, cfg, source, []xapi.User{user}, nil, 0, 1)
		done <- err
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("finished early before concurrent media: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("expected 2 concurrent downloads, got %d", i)
		}
	}
	select {
	case path := <-started:
		t.Fatalf("exceeded 2 concurrent media downloads: %s", path)
	case <-time.After(150 * time.Millisecond):
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatalf("archiveUsers: %v", err)
	}
	if max := maxActive.Load(); max != 2 {
		t.Fatalf("maxActive = %d, want 2", max)
	}
}

func TestArchiveBothYieldResumeAndMediaStageStatuses(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "yield-split.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/fail") {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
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
		{ID: "u1", ScreenName: "alice", Name: "Alice"},
		{ID: "u2", ScreenName: "bob", Name: "Bob"},
	}
	var tweetActive, tweetMaxActive, timelineCalls atomic.Int64
	source := &stubXSource{}
	source.walkTweets = func(ctx context.Context, user xapi.User, opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		timelineCalls.Add(1)
		cur := tweetActive.Add(1)
		for {
			old := tweetMaxActive.Load()
			if cur <= old || tweetMaxActive.CompareAndSwap(old, cur) {
				break
			}
		}
		defer tweetActive.Add(-1)

		var media []parser.Media
		if user.ID == "u1" {
			media = []parser.Media{
				{ID: "m1", Type: parser.MediaVideo, BestURL: server.URL + "/ok.mp4"},
				{ID: "m2", Type: parser.MediaVideo, BestURL: server.URL + "/fail-1.mp4"},
			}
		} else {
			media = []parser.Media{
				{ID: "m3", Type: parser.MediaVideo, BestURL: server.URL + "/fail-2.mp4"},
			}
		}
		tweet := parser.TweetData{
			ID:     user.ID + "10",
			Text:   "tweet " + user.ID,
			Author: parser.Author{ID: user.ID, ScreenName: user.ScreenName},
			Media:  media,
		}
		return save(xapi.TweetTimelinePage{Complete: true, HeadID: tweet.ID, Tweets: []parser.TweetData{tweet}})
	}

	oldBudget := archiveSliceBudget
	archiveSliceBudget = 0
	defer func() { archiveSliceBudget = oldBudget }()

	stats, err := manager.archiveUsers(ctx, ctx, job, cfg, source, users, nil, 0, 1)
	if !errors.Is(err, errYieldExecution) {
		t.Fatalf("first slice err = %v, want errYieldExecution", err)
	}
	if stats.Users != 1 {
		t.Fatalf("first slice stats.Users = %d, want 1", stats.Users)
	}
	stats, err = manager.archiveUsers(ctx, ctx, job, cfg, source, nil, nil, 0, 1)
	if err != nil {
		t.Fatalf("resumed slice err = %v", err)
	}
	if stats.Users != 2 || stats.Downloaded != 1 || stats.Failed != 2 {
		t.Fatalf("final stats = %+v, want Users=2 Downloaded=1 Failed=2", stats)
	}
	if calls := timelineCalls.Load(); calls != 2 {
		t.Fatalf("timeline calls = %d, want 2 (no duplicate tweet fetch after resume)", calls)
	}
	if max := tweetMaxActive.Load(); max != 1 {
		t.Fatalf("tweet stage max concurrency = %d, want 1", max)
	}

	page, err := store.ListArchiveRuns(ctx, job.ID, 1, 20, storage.ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]storage.ArchiveUserRun{}
	for _, item := range page.Items {
		byID[item.UserID] = item
	}
	if byID["u1"].MediaStage != storage.ArchiveStagePartial || byID["u1"].TweetStage != storage.ArchiveStageCompleted || byID["u1"].Status != storage.ArchiveRunPartial {
		t.Fatalf("u1 run = %+v, want partial media stage", byID["u1"])
	}
	if byID["u2"].MediaStage != storage.ArchiveStageFailed || byID["u2"].TweetStage != storage.ArchiveStageCompleted || byID["u2"].Status != storage.ArchiveRunPartial {
		t.Fatalf("u2 run = %+v, want failed media stage", byID["u2"])
	}
}
