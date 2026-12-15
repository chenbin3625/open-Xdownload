package jobs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

type progressSource struct{ stubXSource }

func (*progressSource) GetUserByInput(context.Context, string) (xapi.User, error) {
	return xapi.User{ID: "42", ScreenName: "owner"}, nil
}

func (*progressSource) GetFollowingPage(_ context.Context, _ xapi.User, cursor, _ string) (xapi.UserPage, error) {
	alice := xapi.User{ID: "1", ScreenName: "alice"}
	if cursor == "" {
		return xapi.UserPage{Users: []xapi.User{alice, alice}, Cursor: "next"}, nil
	}
	return xapi.UserPage{Users: []xapi.User{alice, {ID: "2", ScreenName: "bob"}, {ID: "3", ScreenName: "carol"}}}, nil
}

func runProgressJob(t *testing.T, draft storage.JobDraft, source *progressSource) (*storage.Store, []storage.Job) {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	bus := NewEventBus()
	events, _ := bus.Subscribe()
	manager := NewManager(store, parser.NewService(), bus)
	useLegacyTestDownloader(t, manager)
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) { return source, nil })
	for i := 0; i < 5; i++ {
		claimed, err := store.ClaimPendingJobs(ctx, 1)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim: %v, %v", claimed, err)
		}
		manager.process(ctx, ctx, claimed[0])
		job, err = store.GetJob(ctx, job.ID)
		if err != nil || job.Status != storage.JobPending {
			break
		}
	}
	if err != nil || job.Status != storage.JobCompleted {
		t.Fatalf("job = %+v, err = %v", job, err)
	}
	bus.Unsubscribe(events)
	var updates []storage.Job
	for event := range events {
		if event.Type == "job.updated" {
			updates = append(updates, event.Payload.(storage.Job))
		}
	}
	return store, updates
}

func TestFollowingArchiveProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		fmt.Fprint(w, r.URL.Path)
	}))
	defer server.Close()
	oldDelay, oldBudget := memberPageDelay, archiveSliceBudget
	defer func() { memberPageDelay, archiveSliceBudget = oldDelay, oldBudget }()
	memberPageDelay = 0
	for _, segmented := range []bool{false, true} {
		t.Run(fmt.Sprintf("segmented=%t", segmented), func(t *testing.T) {
			if segmented {
				archiveSliceBudget = 0
			}
			source := &progressSource{}
			source.walkTweets = func(_ context.Context, user xapi.User, _ xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
				tweet := parser.TweetData{ID: user.ID, Media: []parser.Media{{Type: parser.MediaVideo, BestURL: server.URL + "/" + user.ID + ".mp4"}}}
				return save(xapi.TweetTimelinePage{Complete: true, Tweets: []parser.TweetData{tweet}})
			}
			_, updates := runProgressJob(t, storage.JobDraft{Kind: storage.JobKindFollowing, Input: "owner", ArchiveMode: storage.ArchiveBoth, BatchSize: 2}, source)
			want := []string{
				"已获取 1 个关注用户",
				"已获取 3 个关注用户，准备归档",
				"已获取 3 个关注用户，已处理用户 0/2，正在采集 @alice",
				"已获取 3 个关注用户，已处理用户 1/2，正在采集 @bob",
				"已获取 3 个关注用户，已处理用户 2/2",
			}
			var downloads int
			var previous float64
			for _, job := range updates {
				if job.Progress < previous {
					t.Fatalf("progress regressed from %v: %+v", previous, job)
				}
				previous = job.Progress
				if job.Progress != 0 && job.Progress != 0.5 && job.Progress != 1 {
					t.Fatalf("unexpected progress: %+v", job)
				}
				if len(want) > 0 && strings.Contains(job.Message, want[0]) {
					want = want[1:]
				}
				if job.Status == storage.JobDownloading {
					if downloads >= 2 || job.Progress != float64(downloads)/2 || !strings.Contains(job.Message, []string{"0/2，正在采集 @alice", "1/2，正在采集 @bob"}[downloads]) {
						t.Fatalf("wrong user progress: %+v", job)
					}
					downloads++
				}
			}
			if len(want) != 0 || downloads != 2 || !strings.Contains(updates[len(updates)-1].Message, "已获取 3 个关注用户，已处理用户 2/2") {
				t.Fatalf("missing %v, updates: %+v", want, updates)
			}
		})
	}
}

func TestSingleArchiveProgress(t *testing.T) {
	oldBudget := archiveSliceBudget
	archiveSliceBudget = 0
	defer func() { archiveSliceBudget = oldBudget }()
	source := &progressSource{}
	source.walkTweets = func(_ context.Context, _ xapi.User, opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		if opts.Cursor == "" {
			return save(xapi.TweetTimelinePage{Cursor: "next", Tweets: []parser.TweetData{{ID: "4"}, {ID: "4"}, {ID: "3", ReplyToID: "1"}}})
		}
		return save(xapi.TweetTimelinePage{Complete: true, Tweets: []parser.TweetData{{ID: "4"}, {ID: "2"}}})
	}
	store, updates := runProgressJob(t, storage.JobDraft{Kind: storage.JobKindUser, Input: "owner", ArchiveMode: storage.ArchiveTweets, Filter: &config.ArchiveFilter{ExcludeReplies: true}}, source)
	var counts []string
	for _, job := range updates {
		if job.Status == storage.JobDownloading {
			counts = append(counts, job.Message)
		}
	}
	last := updates[len(updates)-1]
	page, err := store.ListTweets(context.Background(), storage.TweetFilter{JobID: last.ID})
	if err != nil || len(page.Items) != 2 || strings.Join(counts, ",") != "已归档 1 条推文,已归档 2 条推文" || !strings.Contains(last.Message, "已归档 2 条推文") {
		t.Fatalf("tweets=%d err=%v counts=%v final=%s", len(page.Items), err, counts, last.Message)
	}
}

func TestSingleMediaProgressCountsFiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		fmt.Fprint(w, r.URL.Path)
	}))
	defer server.Close()
	tweet := parser.TweetData{ID: "5", Media: []parser.Media{
		{Type: parser.MediaVideo, BestURL: server.URL + "/a.mp4"},
		{Type: parser.MediaVideo, BestURL: server.URL + "/b.mp4"},
	}}
	source := &progressSource{}
	source.walkMedia = func(_ context.Context, _ xapi.User, _ xapi.UserMediaTimelineOptions, save func(xapi.UserMediaTimelinePage) error) (xapi.MediaFetchStats, error) {
		return xapi.MediaFetchStats{}, save(xapi.UserMediaTimelinePage{Complete: true, Tweets: []parser.TweetData{tweet}})
	}
	source.walkTweets = func(_ context.Context, _ xapi.User, _ xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		return save(xapi.TweetTimelinePage{Complete: true, Tweets: []parser.TweetData{tweet}})
	}
	for mode, want := range map[storage.ArchiveMode]string{
		storage.ArchiveMedia: "已归档 2 个媒体文件",
		storage.ArchiveBoth:  "已归档 1 条推文，已下载 2 个媒体文件",
	} {
		store, updates := runProgressJob(t, storage.JobDraft{Kind: storage.JobKindUser, Input: "owner", ArchiveMode: mode}, source)
		last := updates[len(updates)-1]
		files, err := store.ListDownloadsForJobs(context.Background(), []int64{last.ID})
		if err != nil || len(files) != 2 || !strings.Contains(last.Message, want) {
			t.Fatalf("files=%d err=%v final=%s", len(files), err, last.Message)
		}
	}
}
