package jobs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// 关注归档逐用户记录首次采集量；第二次手动增量运行时有水位线的用户记为增量，
// 首次为 0 的用户仍按首次统计。
func TestFollowingArchiveRecordsPerUserRuns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		fmt.Fprint(w, r.URL.Path)
	}))
	defer server.Close()
	oldDelay := memberPageDelay
	memberPageDelay = 0
	defer func() { memberPageDelay = oldDelay }()

	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, IncrementalArchive: true}); err != nil {
		t.Fatal(err)
	}
	newest := map[string]string{"1": "100"}
	source := &progressSource{}
	source.walkMedia = func(_ context.Context, user xapi.User, _ xapi.UserMediaTimelineOptions, save func(xapi.UserMediaTimelinePage) error) (xapi.MediaFetchStats, error) {
		id, ok := newest[user.ID]
		if !ok {
			// 模拟账号限制：时间线为空。
			return xapi.MediaFetchStats{}, save(xapi.UserMediaTimelinePage{Complete: true})
		}
		tweet := parser.TweetData{ID: id, Media: []parser.Media{{Type: parser.MediaVideo, BestURL: server.URL + "/" + id + ".mp4"}}}
		return xapi.MediaFetchStats{LastSeenTweetID: id}, save(xapi.UserMediaTimelinePage{Complete: true, Tweets: []parser.TweetData{tweet}})
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) { return source, nil })
	run := func() storage.Job {
		t.Helper()
		job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindFollowing, Input: "owner", ArchiveMode: storage.ArchiveMedia})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 10; i++ {
			claimed, err := store.ClaimPendingJobs(ctx, 1)
			if err != nil || len(claimed) != 1 {
				t.Fatalf("claim: %v, %v", claimed, err)
			}
			manager.process(ctx, ctx, claimed[0])
			if job, err = store.GetJob(ctx, job.ID); err != nil || job.Status != storage.JobPending {
				break
			}
		}
		if job.Status != storage.JobCompleted {
			t.Fatalf("job = %+v", job)
		}
		return job
	}

	first := run()
	page, err := store.ListArchiveRuns(ctx, first.ID, 1, 20, storage.ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 || page.Summary.FirstDone != 3 || page.Summary.FirstZero != 2 || page.Summary.Media != 1 || page.Summary.Incremental != 0 {
		t.Fatalf("first summary = %+v total=%d items=%+v", page.Summary, page.Total, page.Items)
	}
	alice := page.Items[len(page.Items)-1]
	if alice.ScreenName != "alice" || alice.Media != 1 || alice.First == nil || alice.First.Media != 1 || alice.Incremental {
		t.Fatalf("alice = %+v", alice)
	}

	newest["1"] = "101"
	second := run()
	page, err = store.ListArchiveRuns(ctx, second.ID, 1, 20, storage.ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Summary.Incremental != 1 || page.Summary.FirstZero != 2 {
		t.Fatalf("second summary = %+v items=%+v", page.Summary, page.Items)
	}
	history, err := store.ListArchiveUserHistory(ctx, second.ID, "1", 10)
	if err != nil || len(history) != 2 || !history[0].Incremental || history[0].Media != 1 || history[1].JobID != first.ID || history[0].First.JobID != first.ID {
		t.Fatalf("alice history = %+v, %v", history, err)
	}
	bob, err := store.ListArchiveUserHistory(ctx, second.ID, "2", 10)
	if err != nil || len(bob) != 2 || bob[0].Incremental || bob[0].Prior {
		t.Fatalf("bob history = %+v, %v", bob, err)
	}
}
