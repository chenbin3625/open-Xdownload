package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
	"github.com/chenbin3625/open-Xdownload/internal/xclient"
)

// C2: hidden media_library jobs must not be starved by runOnce: DashboardMeta.Active
// is still 0, but HasClaimablePendingJobs makes the scheduler claim and process them.
func TestRunOnceClaimsHiddenMediaLibraryJob(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "hidden-runonce.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	png := archiveTestPNG(t)
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	mediaURL := server.URL + "/hidden.png"
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindMediaURL, Input: mediaURL, Title: "hidden media", Source: storage.JobSourceMediaLibrary, HistoryCleared: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	meta, _, err := store.DashboardMeta(ctx)
	if err != nil || meta.Active != 0 {
		t.Fatalf("DashboardMeta before run = %+v err=%v, want Active=0", meta, err)
	}
	manager.runOnce(ctx)
	manager.wg.Wait()
	got, err := store.GetJob(ctx, job.ID)
	if err != nil || got.Status != storage.JobCompleted {
		t.Fatalf("hidden job after runOnce = %+v err=%v, want completed", got, err)
	}
	if hits.Load() == 0 {
		t.Fatal("hidden media_library job was never downloaded")
	}
	record, err := store.GetDownloadByTweetMedia(ctx, "", mediaURL)
	if err != nil || record == nil {
		t.Fatalf("hidden job download record=%+v err=%v", record, err)
	}
}

// C3: media filtering must not mutate tweet.Media before ingest; only download selection
// is filtered while original media indices (and filenames) are preserved.
func TestPrepareTweetMediaBatchKeepsFullMediaAndFiltersDownloads(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "filter-split.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	var photoHits, videoHits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/photo.png":
			photoHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(archiveTestPNG(t))
		case "/video.mp4":
			videoHits.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("video-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth,
		Filter: &config.ArchiveFilter{MediaTypes: []string{"video"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	user := xapi.User{ID: "u1", ScreenName: "alice", Name: "Alice"}
	if _, err := store.UpsertUser(ctx, storageUser(user)); err != nil {
		t.Fatal(err)
	}
	entity, dir, err := manager.ensureUserEntity(ctx, cfg, user)
	if err != nil {
		t.Fatal(err)
	}
	tweet := parser.TweetData{
		ID: "t1", Text: "mixed media", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
		Media: []parser.Media{
			{ID: "m-photo", Type: parser.MediaPhoto, BestURL: server.URL + "/photo.png", Width: 1200, Height: 800},
			{ID: "m-video", Type: parser.MediaVideo, BestURL: server.URL + "/video.mp4", Width: 1920, Height: 1080},
		},
	}
	prepared, stats, err := manager.prepareTweetMediaBatch(ctx, ctx, job, cfg, user, entity, dir, []parser.TweetData{tweet})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Tweets != 1 || prepared == nil || len(prepared.tweets) != 1 || len(prepared.tweets[0].Media) != 2 {
		t.Fatalf("prepared batch mutated tweet media: stats=%+v prepared=%+v", stats, prepared)
	}
	if len(prepared.works) != 1 || prepared.works[0].mediaIdx != 1 {
		t.Fatalf("works = %+v, want only original video mediaIdx=1", prepared.works)
	}
	if !strings.HasSuffix(prepared.works[0].filenameHint, "-02") {
		t.Fatalf("filename hint = %q, want original media index suffix -02", prepared.works[0].filenameHint)
	}
	part, err := manager.downloadPreparedTweetMediaBatch(ctx, ctx, prepared, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if part.Downloaded != 1 || part.Failed != 0 {
		t.Fatalf("download stats = %+v", part)
	}
	if photoHits.Load() != 0 || videoHits.Load() != 1 {
		t.Fatalf("hits photo=%d video=%d, want 0/1", photoHits.Load(), videoHits.Load())
	}
	archived, err := store.GetTweet(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(archived.Media) != 2 || archived.Media[0].ID != "m-photo" || archived.Media[1].ID != "m-video" {
		t.Fatalf("archived media payload lost original entries: %+v", archived.Media)
	}
	if rec, _ := store.GetDownloadByTweetMedia(ctx, "t1", server.URL+"/photo.png"); rec != nil {
		t.Fatalf("filtered photo should not be downloaded: %+v", rec)
	}
	if rec, _ := store.GetDownloadByTweetMedia(ctx, "t1", server.URL+"/video.mp4"); rec == nil {
		t.Fatal("allowed video download record missing")
	}
}

// H14: pending terminal/requeue flush must use an independent context and refill on failure.
func TestFlushPendingOnceUsesBackgroundContextAndRefills(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "flush.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	manager := NewManager(store, parser.NewService(), NewEventBus())
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "https://pbs.twimg.com/media/a.jpg", "terminal")
	if err != nil {
		t.Fatal(err)
	}
	terminal := job
	terminal.Status = storage.JobCompleted
	terminal.Progress = 1
	terminal.Message = "done"
	manager.pendingTerminal = &terminal
	if !manager.flushPendingOnce(canceledCtx) {
		t.Fatal("flushPendingOnce did not handle pendingTerminal")
	}
	if manager.pendingTerminal != nil {
		t.Fatal("pendingTerminal should be flushed even with canceled parent context")
	}
	if got, err := store.GetJob(ctx, job.ID); err != nil || got.Status != storage.JobCompleted {
		t.Fatalf("terminal status=%q err=%v, want completed", got.Status, err)
	}
	// runOnce itself must also flush pending state even when its scheduling ctx is canceled.
	directJob, err := store.CreateJob(ctx, storage.JobKindMediaURL, "https://pbs.twimg.com/media/b.jpg", "terminal2")
	if err != nil {
		t.Fatal(err)
	}
	directTerminal := directJob
	directTerminal.Status = storage.JobCompleted
	directTerminal.Progress = 1
	manager.pendingTerminal = &directTerminal
	manager.runOnce(canceledCtx)
	if manager.pendingTerminal != nil {
		t.Fatal("runOnce(canceled) did not flush pendingTerminal")
	}
	if got, err := store.GetJob(ctx, directJob.ID); err != nil || got.Status != storage.JobCompleted {
		t.Fatalf("runOnce canceled flush status=%q err=%v, want completed", got.Status, err)
	}

	// Failure refill: a rejected requeue must keep pendingRequeue when parent ctx is canceled.
	requeueJob, err := store.CreateJob(ctx, storage.JobKindFollowing, "owner", "following")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimPendingJobs(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	var claimedJob storage.Job
	for _, item := range claimed {
		if item.ID == requeueJob.ID {
			claimedJob = item
		}
	}
	if claimedJob.ID == 0 {
		// job above may already be claimed by first ClaimPendingJobs call; reload status.
		if claimedJob, err = store.GetJob(ctx, requeueJob.ID); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER reject_flush_requeue BEFORE UPDATE OF deferred_seconds ON jobs BEGIN SELECT RAISE(ABORT, 'cannot requeue'); END`); err != nil {
		t.Fatal(err)
	}
	manager.pendingRequeue = &pendingJobRequeue{job: claimedJob, rateLimited: true, deferBy: time.Minute}
	if !manager.flushPendingOnce(canceledCtx) {
		t.Fatal("flushPendingOnce did not handle pendingRequeue")
	}
	if manager.pendingRequeue == nil {
		t.Fatal("failed pendingRequeue flush must refill pendingRequeue")
	}
}

// H15: CancelJob while worker is active publishes canceled immediately, clears checkpoint,
// and rejected requeue/yield cannot resurrect a canceled job.
func TestCancelJobActivePublishesCanceledAndRequeueCannotResurrect(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "cancel-race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, server.URL+"/slow.mp4", "slow")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveJobCheckpoint(ctx, job.ID, []byte(`{"next":1}`)); err != nil {
		t.Fatal(err)
	}
	bus := NewEventBus()
	ch, _ := bus.Subscribe()
	defer bus.Unsubscribe(ch)
	manager := NewManager(store, parser.NewService(), bus)
	useLegacyTestDownloader(t, manager)
	manager.metricsMu.Lock()
	if manager.metrics == nil {
		manager.metrics = map[int64]jobMetrics{}
	}
	manager.metrics[job.ID] = jobMetrics{Pages: 1}
	manager.metricsMu.Unlock()
	manager.Start(ctx)
	manager.Notify()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}
	got, err := manager.CancelJob(ctx, job.ID)
	if err != nil || got.Status != storage.JobCanceled {
		t.Fatalf("CancelJob = %+v err=%v, want canceled", got, err)
	}
	sawCanceled := false
	deadline := time.After(2 * time.Second)
	for !sawCanceled {
		select {
		case ev := <-ch:
			if ev.Type == "job.updated" {
				if j, ok := ev.Payload.(storage.Job); ok && j.ID == job.ID && j.Status == storage.JobCanceled {
					sawCanceled = true
				}
			}
		case <-deadline:
			t.Fatal("CancelJob active did not publish canceled job.updated event")
		}
	}
	if _, exists, err := store.LoadJobCheckpoint(ctx, job.ID); err != nil || exists {
		t.Fatalf("checkpoint survived cancel: exists=%v err=%v", exists, err)
	}
	if !manager.Stop() {
		t.Fatal("manager did not drain after cancel")
	}
	// Requeue attempts on an already canceled job must not resurrect it or leak metrics.
	if err := manager.requeueOrDefer(ctx, pendingJobRequeue{job: got, rateLimited: true, deferBy: time.Minute}); err != nil {
		t.Fatalf("requeueOrDefer canceled: %v", err)
	}
	manager.yieldJobAfter(ctx, got, "yield after cancel", 0)
	if after, err := store.GetJob(ctx, job.ID); err != nil || after.Status != storage.JobCanceled {
		t.Fatalf("canceled job resurrected: %+v err=%v", after, err)
	}
	manager.metricsMu.Lock()
	_, leaked := manager.metrics[job.ID]
	manager.metricsMu.Unlock()
	if leaked {
		t.Fatal("metrics leaked after canceled job rejection")
	}
}

func TestCancelAutomaticRetryPreventsReserveResurrection(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "auto-cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, AutoRetryFailed: true}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, storage.User{ID: "u1", ScreenName: "alice"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", cfg.DownloadDir, "alice")
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindFailedRetry, Input: automaticRetryJobInput, Title: "auto", Source: storage.JobSourceAutoRetry,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateFailedTweet(ctx, storage.FailedTweet{JobID: job.ID, EntityID: entity.ID, TweetID: "1", Payload: "invalid"}); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	// Cancel the active automatic retry job, then immediately try to reserve again.
	if _, err := manager.CancelJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if manager.reserveAutomaticRetryIfDue(ctx) {
		t.Fatal("reserveAutomaticRetryIfDue resurrected canceled automatic retry job")
	}
	if got, err := store.GetJob(ctx, job.ID); err != nil || got.Status != storage.JobCanceled {
		t.Fatalf("automatic retry job after reserve = %+v err=%v, want canceled", got, err)
	}
	if _, exists, err := store.LoadJobCheckpoint(ctx, job.ID); err != nil || exists {
		t.Fatalf("canceled auto retry checkpoint exists=%v err=%v", exists, err)
	}
}

// H16: staged stats of later targets are merged once across yields; Absolute run writes
// avoid O(K^2) inflation; runStatus/runNote survive into archive_user_runs.
func TestArchiveUsersBothStagedAccountingAcrossYieldAndRunMeta(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "h16.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindFollowing, Input: "owner", Title: "following", ArchiveMode: storage.ArchiveBoth,
	})
	if err != nil {
		t.Fatal(err)
	}
	users := []xapi.User{
		{ID: "u1", ScreenName: "alice", Name: "Alice"},
		{ID: "u2", ScreenName: "bob", Name: "Bob"},
	}
	tasks := []archiveUserTask{
		{index: 0, order: 0, user: users[0]},
		{index: 1, order: 1, user: users[1]},
	}
	if err := managerSaveCheckpointForTest(t, store, job.ID, tasks); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	if err := manager.updateArchiveCheckpointProgress(ctx, job.ID, func(cp *archiveCheckpoint) {
		cp.addUserStats("u2", archiveStats{
			Tweets: 2, Downloaded: 1, Failed: 1, SkippedUsers: 1, IncrementalUsers: 1,
			Issues: []string{"staged issue"},
		}, true, true, true)
		cp.setUserRunMeta("u2", storage.ArchiveRunSkipped, "跳过原因")
		cp.markUserMediaWork("u2")
	}); err != nil {
		t.Fatal(err)
	}
	var u1Calls atomic.Int64
	source := &stubXSource{
		walkTweets: func(ctx context.Context, user xapi.User, opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
			if user.ID == "u1" && u1Calls.Add(1) == 1 {
				return errYieldExecution
			}
			return save(xapi.TweetTimelinePage{Complete: true})
		},
	}
	first, err := manager.archiveUsers(ctx, ctx, job, cfg, source, nil, nil, 0, 1)
	if !errors.Is(err, errYieldExecution) {
		t.Fatalf("first slice err=%v, want errYieldExecution", err)
	}
	if first.Tweets != 2 || first.Downloaded != 1 || first.Failed != 1 || first.SkippedUsers != 1 {
		t.Fatalf("first slice stats lost later staged counters: %+v", first)
	}
	if len(first.Issues) != 1 || first.Issues[0] != "staged issue" {
		t.Fatalf("first slice stats lost later staged issues: %+v", first.Issues)
	}
	second, err := manager.archiveUsers(ctx, ctx, job, cfg, source, nil, nil, 0, 1)
	if err != nil {
		t.Fatalf("second slice: %v", err)
	}
	if second.Users != 2 || second.Tweets != 2 || second.Downloaded != 1 || second.Failed != 1 || second.SkippedUsers != 1 {
		t.Fatalf("second slice stats inflated/lost: %+v", second)
	}
	if len(second.Issues) != 1 || second.Issues[0] != "staged issue" {
		t.Fatalf("staged issues = %+v, want [staged issue]", second.Issues)
	}
	page, err := store.ListArchiveRuns(ctx, job.ID, 1, 20, storage.ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var bob *storage.ArchiveUserRun
	for i := range page.Items {
		if page.Items[i].UserID == "u2" {
			bob = &page.Items[i]
		}
	}
	if bob == nil || bob.Tweets != 2 || bob.Media != 1 || bob.Failed != 1 || bob.Status != storage.ArchiveRunSkipped ||
		bob.Error != "跳过原因" || bob.TweetStage != storage.ArchiveStageSkipped || bob.MediaStage != storage.ArchiveStagePartial {
		t.Fatalf("u2 run = %+v, want absolute stats with skipped meta and partial media stage", bob)
	}
}

func managerSaveCheckpointForTest(t *testing.T, store *storage.Store, jobID int64, tasks []archiveUserTask) error {
	t.Helper()
	manager := NewManager(store, parser.NewService(), NewEventBus())
	return manager.saveArchiveCheckpoint(context.Background(), jobID, tasks, 0, archiveStats{})
}

// H17: replay pending must include rows still pending for the current job even when an
// older job completed the [shared] tweet; cancellation finalizes completed entries first.
func TestReplayPendingForJobClosesCurrentJobPendingRows(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "h17-replay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	png := archiveTestPNG(t)
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	oldJob, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	newJob, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	tweet := parser.TweetData{ID: "t-old", Author: parser.Author{ID: "u1", ScreenName: "alice"}, Media: []parser.Media{{ID: "m1", Type: parser.MediaPhoto, BestURL: server.URL + "/1.png"}}}
	if err := store.PrepareArchiveTweetsBatch(ctx, oldJob.ID, []storage.ArchiveTweetBatchItem{{Tweet: tweet, BodyStatus: "archived", MediaStatus: "pending"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizeTweetMediaResultsBatch(ctx, oldJob.ID, []storage.TweetMediaResultItem{{Tweet: tweet, Status: "completed"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.PrepareArchiveTweetsBatch(ctx, newJob.ID, []storage.ArchiveTweetBatchItem{{Tweet: tweet, BodyStatus: "archived", MediaStatus: "pending"}}); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(time.Minute)
	legacy, err := store.ListTweetReplayPending(ctx, "u1", "", before, 100)
	if err != nil || len(legacy) != 0 {
		t.Fatalf("legacy pending query = %+v err=%v, want empty due to old completed job", legacy, err)
	}
	forJob, err := store.ListTweetReplayPendingForJob(ctx, "u1", "", before, newJob.ID, 100)
	if err != nil || len(forJob) != 1 || forJob[0].ID != tweet.ID {
		t.Fatalf("pending-for-job = %+v err=%v, want tweet %s", forJob, err, tweet.ID)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	user := xapi.User{ID: "u1", ScreenName: "alice", Name: "Alice"}
	if _, err := store.UpsertUser(ctx, storageUser(user)); err != nil {
		t.Fatal(err)
	}
	entity, dir, err := manager.ensureUserEntity(ctx, cfg, user)
	if err != nil {
		t.Fatal(err)
	}
	target := &splitTargetContext{user: user, entity: entity, dir: dir, collected: map[string]bool{}}
	state := &tweetMediaReplay{UserID: "u1", ArchivedBefore: before}
	stats, worked, err := manager.replayArchivedTweetMediaSplit(ctx, ctx, newJob, cfg, target, state, 1, nil, nil)
	if err != nil {
		t.Fatalf("replay split: %v", err)
	}
	if !worked || stats.Downloaded != 1 || hits.Load() != 1 {
		t.Fatalf("replay stats=%+v worked=%v hits=%d, want 1 download", stats, worked, hits.Load())
	}
	remaining, err := store.ListTweetReplayPendingForJob(ctx, "u1", "", before, newJob.ID, 100)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("current job pending rows remain after replay: %+v err=%v", remaining, err)
	}
}

func TestDownloadPreparedMediaBatchFinalizesCompletedBeforeCancel(t *testing.T) {
	saveCtx := context.Background()
	ctx, cancel := context.WithCancel(saveCtx)
	defer cancel()
	store, err := storage.Open(filepath.Join(t.TempDir(), "h17-cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}
	if _, err := store.UpdateConfig(saveCtx, cfg); err != nil {
		t.Fatal(err)
	}
	secondStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/2.png") {
			close(secondStarted)
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(archiveTestPNG(t))
	}))
	defer server.Close()
	job, err := store.CreateArchiveJob(saveCtx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	user := xapi.User{ID: "u9", ScreenName: "alice", Name: "Alice"}
	if _, err := store.UpsertUser(saveCtx, storageUser(user)); err != nil {
		t.Fatal(err)
	}
	entity, dir, err := manager.ensureUserEntity(saveCtx, cfg, user)
	if err != nil {
		t.Fatal(err)
	}
	tweets := []parser.TweetData{
		{ID: "t1", Author: parser.Author{ID: "u9", ScreenName: "alice"}, Media: []parser.Media{{ID: "m1", Type: parser.MediaPhoto, BestURL: server.URL + "/1.png"}}},
		{ID: "t2", Author: parser.Author{ID: "u9", ScreenName: "alice"}, Media: []parser.Media{{ID: "m2", Type: parser.MediaPhoto, BestURL: server.URL + "/2.png"}}},
	}
	prepared, _, err := manager.prepareTweetMediaBatch(ctx, saveCtx, job, cfg, user, entity, dir, tweets)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := manager.downloadPreparedTweetMediaBatch(ctx, saveCtx, prepared, 1, nil)
		done <- err
	}()
	select {
	case <-secondStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("second media download did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("downloadPreparedTweetMediaBatch err=%v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("downloadPreparedTweetMediaBatch did not stop after cancel")
	}
	remaining, err := store.ListTweetReplayPendingForJob(saveCtx, "u9", "", time.Now().Add(time.Minute), job.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range remaining {
		if item.ID == "t1" {
			t.Fatalf("completed tweet t1 was not finalized before cancellation: %+v", remaining)
		}
	}
	archived, err := store.GetTweet(saveCtx, "t1")
	if err != nil || archived.MediaStatus != "completed" {
		t.Fatalf("t1 MediaStatus=%q err=%v, want completed", archived.MediaStatus, err)
	}
}

// H18: retryFailedTweets must mark persisted progress on non-force retry loops.
func TestRetryFailedTweetsMarksProgress(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "h18.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	png := archiveTestPNG(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120, AutoRetryFailed: true}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, storage.JobKindFailedRetry, "manual", "retry")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, storage.User{ID: "u1", ScreenName: "alice"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", cfg.DownloadDir, "alice")
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(parser.TweetData{ID: "t1", Author: parser.Author{ID: "u1", ScreenName: "alice"}, Media: []parser.Media{{ID: "m1", Type: parser.MediaPhoto, BestURL: server.URL + "/1.png"}}})
	if _, err := store.CreateFailedTweet(ctx, storage.FailedTweet{JobID: job.ID, EntityID: entity.ID, TweetID: "t1", Payload: string(payload)}); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	retried, err := manager.retryFailedTweets(ctx, ctx, job, cfg, false)
	if err != nil || retried != 1 {
		t.Fatalf("retried=%d err=%v, want 1", retried, err)
	}
	if !manager.hasProgress(job.ID) {
		t.Fatal("retryFailedTweets did not mark persisted progress")
	}
}

// M19: yield must not swallow checkpoint save errors; single-user ArchiveBoth resume
// keeps accumulated progress instead of resetting to zero.
func TestArchiveBothYieldPropagatesCheckpointError(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "m19-err.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER reject_checkpoint BEFORE INSERT ON job_checkpoints BEGIN SELECT RAISE(ABORT, 'simulated checkpoint failure'); END`); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	tasks := []archiveUserTask{{index: 0, order: 0, user: xapi.User{ID: "u1", ScreenName: "alice"}}}
	source := &stubXSource{walkTweets: func(context.Context, xapi.User, xapi.TweetTimelineOptions, func(xapi.TweetTimelinePage) error) error {
		return errYieldExecution
	}}
	_, err = manager.archiveUsersBoth(ctx, ctx, job, cfg, source, tasks, nil, 0, archiveStats{}, 0, 1)
	if err == nil || errors.Is(err, errYieldExecution) || !strings.Contains(err.Error(), "simulated checkpoint failure") {
		t.Fatalf("archiveUsersBoth err=%v, want checkpoint save error not errYieldExecution", err)
	}
}

func TestSingleUserArchiveBothResumeKeepsProgress(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m19-resume.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	oldBudget := archiveSliceBudget
	archiveSliceBudget = 0
	defer func() { archiveSliceBudget = oldBudget }()
	var calls atomic.Int64
	source := &stubXSource{}
	source.walkTweets = func(ctx context.Context, user xapi.User, opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		if calls.Add(1) == 1 {
			page := xapi.TweetTimelinePage{Complete: false, Cursor: "cursor-2", HeadID: "201", Tweets: []parser.TweetData{{ID: "201", Text: "one", Author: parser.Author{ID: "u1", ScreenName: "alice"}}}}
			return save(page)
		}
		return save(xapi.TweetTimelinePage{Complete: true, HeadID: "202", Tweets: []parser.TweetData{{ID: "202", Text: "two", Author: parser.Author{ID: "u1", ScreenName: "alice"}}}})
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	user := xapi.User{ID: "u1", ScreenName: "alice", Name: "Alice"}
	first, err := manager.archiveUsers(ctx, ctx, job, cfg, source, []xapi.User{user}, nil, 0, 1)
	if !errors.Is(err, errYieldExecution) {
		t.Fatalf("first slice err=%v, want errYieldExecution", err)
	}
	if first.Tweets != 1 {
		t.Fatalf("first slice Tweets=%d, want 1", first.Tweets)
	}
	second, err := manager.archiveUsers(ctx, ctx, job, cfg, source, nil, nil, 0, 1)
	if err != nil {
		t.Fatalf("second slice: %v", err)
	}
	if second.Tweets != 2 || second.Users != 1 {
		t.Fatalf("resume stats=%+v, want Tweets=2 Users=1 (progress must not reset)", second)
	}
}

// M20(1): media_sync cursors must be isolated per job.
func TestMediaTimelineCursorIsolatedPerJob(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m20-sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	jobA, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveMedia})
	if err != nil {
		t.Fatal(err)
	}
	jobB, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveMedia})
	if err != nil {
		t.Fatal(err)
	}
	user := xapi.User{ID: "u1", ScreenName: "alice", Name: "Alice"}
	if _, err := store.UpsertUser(ctx, storageUser(user)); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	entity, dir, err := manager.ensureUserEntity(ctx, cfg, user)
	if err != nil {
		t.Fatal(err)
	}
	var seenA []string
	sourceA := &stubXSource{walkMedia: func(_ context.Context, _ xapi.User, opts xapi.UserMediaTimelineOptions, save func(xapi.UserMediaTimelinePage) error) (xapi.MediaFetchStats, error) {
		seenA = append(seenA, opts.Cursor)
		if opts.Cursor == "" {
			return xapi.MediaFetchStats{}, save(xapi.UserMediaTimelinePage{Tweets: []parser.TweetData{{ID: "300", Author: parser.Author{ID: "u1", ScreenName: "alice"}}}, Cursor: "page-2", Complete: false})
		}
		return xapi.MediaFetchStats{LastSeenTweetID: "300"}, save(xapi.UserMediaTimelinePage{Complete: true})
	}}
	_, err = manager.archiveMediaTimeline(ctx, ctx, jobA, cfg, sourceA, user, entity, dir, parser.ParseOptions{}, nil, func() bool { return true })
	if !errors.Is(err, errYieldExecution) {
		t.Fatalf("jobA first slice err=%v, want yield", err)
	}
	var seenB []string
	sourceB := &stubXSource{walkMedia: func(_ context.Context, _ xapi.User, opts xapi.UserMediaTimelineOptions, save func(xapi.UserMediaTimelinePage) error) (xapi.MediaFetchStats, error) {
		seenB = append(seenB, opts.Cursor)
		return xapi.MediaFetchStats{LastSeenTweetID: "200"}, save(xapi.UserMediaTimelinePage{Complete: true})
	}}
	if _, err := manager.archiveMediaTimeline(ctx, ctx, jobB, cfg, sourceB, user, entity, dir, parser.ParseOptions{}, nil, nil); err != nil {
		t.Fatalf("jobB: %v", err)
	}
	if len(seenB) != 1 || seenB[0] != "" {
		t.Fatalf("jobB cursors=%q, want fresh empty cursor (not jobA page-2)", seenB)
	}
	if _, err := manager.archiveMediaTimeline(ctx, ctx, jobA, cfg, sourceA, user, entity, dir, parser.ParseOptions{}, nil, nil); err != nil {
		t.Fatalf("jobA resume: %v", err)
	}
	if len(seenA) != 2 || seenA[0] != "" || seenA[1] != "page-2" {
		t.Fatalf("jobA cursors=%q, want [\"\" page-2]", seenA)
	}
}

// M20(2): filtered jobs must not advance shared last_seen_tweet_id/last_full_scan_at.
func TestFilteredMediaTimelineDoesNotAdvanceSharedCursor(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m20-cursor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	user := xapi.User{ID: "u1", ScreenName: "alice", Name: "Alice"}
	if _, err := store.UpsertUser(ctx, storageUser(user)); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	entity, _, err := manager.ensureUserEntity(ctx, cfg, user)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AdvanceUserEntityLastSeenTweet(ctx, entity.ID, "100"); err != nil {
		t.Fatal(err)
	}
	oldScan := time.Now().UTC().Add(-30 * 24 * time.Hour)
	if err := store.UpdateUserEntityLastFullScan(ctx, entity.ID, oldScan); err != nil {
		t.Fatal(err)
	}
	filteredJob, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveMedia,
		Filter: &config.ArchiveFilter{MediaTypes: []string{"photo"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pageTweet := parser.TweetData{ID: "200", Author: parser.Author{ID: "u1", ScreenName: "alice"}}
	filteredSource := &stubXSource{walkMedia: func(_ context.Context, _ xapi.User, _ xapi.UserMediaTimelineOptions, save func(xapi.UserMediaTimelinePage) error) (xapi.MediaFetchStats, error) {
		return xapi.MediaFetchStats{LastSeenTweetID: "200"}, save(xapi.UserMediaTimelinePage{Complete: true, Tweets: []parser.TweetData{pageTweet}})
	}}
	if _, err := manager.archiveUserWithBudget(ctx, ctx, filteredJob, cfg, filteredSource, user, nil, nil, nil); err != nil {
		t.Fatalf("filtered job: %v", err)
	}
	gotEntity, err := store.GetUserEntity(ctx, entity.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotEntity.LastSeenTweetID != "100" {
		t.Fatalf("filtered job advanced shared last_seen_tweet_id to %q, want 100", gotEntity.LastSeenTweetID)
	}
	if gotEntity.LastFullScanAt.Valid && gotEntity.LastFullScanAt.Time.After(oldScan.Add(time.Hour)) {
		t.Fatalf("filtered job updated shared last_full_scan_at: %v (old %v)", gotEntity.LastFullScanAt.Time, oldScan)
	}
	// Next unfiltered incremental job must still see the original shared cursor (100).
	cfg.IncrementalArchive = true
	unfilteredJob, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveMedia})
	if err != nil {
		t.Fatal(err)
	}
	var stopIDs []string
	unfilteredSource := &stubXSource{walkMedia: func(_ context.Context, _ xapi.User, opts xapi.UserMediaTimelineOptions, save func(xapi.UserMediaTimelinePage) error) (xapi.MediaFetchStats, error) {
		stopIDs = append(stopIDs, opts.StopID)
		return xapi.MediaFetchStats{}, save(xapi.UserMediaTimelinePage{Complete: true})
	}}
	if _, err := manager.archiveUserWithBudget(ctx, ctx, unfilteredJob, cfg, unfilteredSource, user, nil, nil, nil); err != nil {
		t.Fatalf("unfiltered job: %v", err)
	}
	if len(stopIDs) != 1 || stopIDs[0] != "100" {
		t.Fatalf("unfiltered job stopIDs=%q, want [100] (shared cursor preserved)", stopIDs)
	}
}

// M20(3): MinBytes filtered media must not be reported as downloaded/completed.
func TestProcessTweetLinkMinBytesFilteredNotCompleted(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m20-minbytes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{
		DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120,
		ArchiveFilter: &config.ArchiveFilter{MinBytes: 100},
	}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("tiny"))
	}))
	defer server.Close()
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) {
		return &stubXSource{fetchTweet: func(_ context.Context, id string, _ parser.ParseOptions) (parser.TweetData, error) {
			return parser.TweetData{ID: id, Text: "small", Author: parser.Author{ID: "u1", ScreenName: "alice"}, Media: []parser.Media{{ID: "m1", Type: parser.MediaPhoto, BestURL: server.URL + "/small.png"}}}, nil
		}}, nil
	})
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindTweetLink, Input: "https://x.com/alice/status/777", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	manager.processTweetLink(ctx, ctx, job)
	got, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits=%d, want 1 (download path must run)", hits.Load())
	}
	if strings.Contains(got.Message, "下载完成") {
		t.Fatalf("MinBytes filtered job message=%q, must not claim 下载完成", got.Message)
	}
	archived, err := store.GetTweet(ctx, "777")
	if err != nil {
		t.Fatal(err)
	}
	if archived.MediaStatus == "completed" {
		t.Fatalf("MinBytes filtered tweet MediaStatus=%q, want non-completed", archived.MediaStatus)
	}
	downloads, err := store.ListDownloads(ctx, 10)
	if err != nil || len(downloads) != 0 {
		t.Fatalf("filtered media left download records: %+v err=%v", downloads, err)
	}
}

// M20(4): global ArchiveFilter.SkipFollowingOverlap must be honored.
func TestFollowingOverlapHonorsGlobalFilter(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m20-overlap.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CreateJob(ctx, storage.JobKindUser, "alice", "alice"); err != nil {
		t.Fatal(err)
	}
	cfg := config.AppConfig{
		DownloadDir: t.TempDir(), StorageType: config.StorageLocal,
		ArchiveFilter: &config.ArchiveFilter{SkipFollowingOverlap: true},
	}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindFollowing, Input: "@owner", ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	var requested []string
	source := &stubXSource{walkTweets: func(_ context.Context, user xapi.User, _ xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		requested = append(requested, user.ScreenName)
		return save(xapi.TweetTimelinePage{Complete: true})
	}}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	stats, err := manager.archiveUsers(ctx, ctx, job, cfg, source, []xapi.User{
		{ID: "u1", ScreenName: "alice", Name: "Alice"},
		{ID: "u2", ScreenName: "bob", Name: "Bob"},
	}, nil, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if stats.OverlapCount != 1 || stats.SkippedUsers != 1 || stats.Users != 1 {
		t.Fatalf("stats=%+v, want overlap=1 skipped=1 users=1", stats)
	}
	if len(requested) != 1 || requested[0] != "bob" {
		t.Fatalf("requested users=%v, want only bob", requested)
	}
}

// H27: private List ViewerKey must survive checkpoint serialization/restore.
type listViewerTestSource struct {
	*stubXSource
	gotViewerKey string
}

func (s *listViewerTestSource) GetUserByInput(context.Context, string) (xapi.User, error) {
	return xapi.User{ID: "u1", ScreenName: "alice", Name: "Alice"}, nil
}
func (s *listViewerTestSource) GetListByID(context.Context, string) (xapi.List, error) {
	return xapi.List{ID: "123", Name: "List", ViewerKey: "private-viewer"}, nil
}
func (s *listViewerTestSource) GetUserByIDAsPrimary(ctx context.Context, id string) (xapi.User, error) {
	return s.GetUserByInput(ctx, id)
}
func (s *listViewerTestSource) FollowUserAsPrimary(context.Context, xapi.User) error { return nil }
func (s *listViewerTestSource) GetListMembersPage(_ context.Context, list xapi.List, cursor, viewerKey string) (xapi.UserPage, error) {
	if list.ViewerKey != "" {
		s.gotViewerKey = list.ViewerKey
	} else {
		s.gotViewerKey = viewerKey
	}
	return xapi.UserPage{}, nil
}
func (s *listViewerTestSource) GetFollowingPage(context.Context, xapi.User, string, string) (xapi.UserPage, error) {
	return xapi.UserPage{}, nil
}
func (s *listViewerTestSource) CheckAll(context.Context) xapi.PoolDiagnostics {
	return xapi.PoolDiagnostics{}
}
func (s *listViewerTestSource) Diagnostics() xapi.PoolDiagnostics {
	return xapi.PoolDiagnostics{Available: 1}
}

func TestPrivateListCheckpointRestoresViewerKey(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "h27.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindList, Input: "123", ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	source := &listViewerTestSource{stubXSource: &stubXSource{}}
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) { return source, nil })
	list := xapi.List{ID: "123", Name: "Private List", ViewerKey: "private-viewer"}
	if err := manager.updateArchiveCheckpointProgress(ctx, job.ID, func(cp *archiveCheckpoint) {
		cp.TargetList = &list
		cp.TargetListViewerKey = "private-viewer"
	}); err != nil {
		t.Fatal(err)
	}
	loaded, ok, err := manager.loadArchiveCheckpoint(ctx, job.ID)
	if err != nil || !ok || loaded.TargetListViewerKey != "private-viewer" || loaded.TargetList == nil || loaded.TargetList.ViewerKey != "" {
		t.Fatalf("checkpoint viewer persistence ok=%v cp=%+v err=%v", ok, loaded, err)
	}
	manager.processList(ctx, ctx, job)
	if source.gotViewerKey != "private-viewer" {
		t.Fatalf("restored ViewerKey=%q, want private-viewer", source.gotViewerKey)
	}
}

// H26: S3 virtual parent_dir plan keeps the s3:<target>/ prefix (storage normalizes it unchanged).
func TestS3UserEntityPlanKeepsVirtualPrefix(t *testing.T) {
	root := t.TempDir()
	cfg := config.AppConfig{DownloadDir: root, StorageType: config.StorageLocal}
	target, err := filestore.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(nil, nil, nil)
	doc := config.StorageDocument{
		Enabled: true,
		Targets: []config.StorageTarget{{ID: "s3-main", Name: "S3", Type: "s3", Endpoint: "https://s3.example.com", Bucket: "bkt"}},
		Default: config.AssetRule{TargetID: "s3-main", DirectoryTemplate: "{kind}/{username}", FilenameTemplate: "{tweet_id}_{media_id}_{index}.{ext}"},
		Rules:   map[config.AssetKind]config.AssetRule{},
	}
	plans, err := manager.userEntityPlansWithDocument(target, doc, xapi.User{ID: "u1", ScreenName: "alice", Name: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 2 {
		t.Fatalf("plans = %+v, want image+video", plans)
	}
	for _, plan := range plans {
		want := "s3:s3-main/" + string(plan.kind)
		if !plan.remote || plan.parent != want {
			t.Fatalf("s3 plan = %+v, want remote parent %q", plan, want)
		}
		if filepath.IsAbs(plan.parent) {
			t.Fatalf("s3 parent became absolute path: %q", plan.parent)
		}
	}
}

// Ensure xclient import is retained for future helpers in this file.
var _ = xclient.User{}

// M16: thread/timeline extra jobs must default to the same Normalized() ArchiveMode as
// storage (media), not the dead ArchiveBoth default.
type threadDefaultTestSource struct {
	*listViewerTestSource
	thread []parser.TweetData
}

func (s *threadDefaultTestSource) WalkBookmarks(context.Context, string, xapi.TweetTimelineOptions, func(xapi.TweetTimelinePage) error) error {
	return nil
}
func (s *threadDefaultTestSource) WalkLikes(context.Context, xapi.User, xapi.TweetTimelineOptions, func(xapi.TweetTimelinePage) error) error {
	return nil
}
func (s *threadDefaultTestSource) FetchTweetThread(context.Context, string, bool, parser.ParseOptions) ([]parser.TweetData, error) {
	return s.thread, nil
}
func (s *threadDefaultTestSource) WalkSearchTimeline(context.Context, string, string, xapi.TweetTimelineOptions, func(xapi.TweetTimelinePage) error) error {
	return nil
}

func TestThreadJobDefaultsToMediaModeNotDeadBothDefault(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m16.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, MaxFilenameLength: 120}
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	png := archiveTestPNG(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	source := &threadDefaultTestSource{
		listViewerTestSource: &listViewerTestSource{stubXSource: &stubXSource{}},
		thread: []parser.TweetData{{
			ID: "321", Text: "thread root", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
			Media: []parser.Media{{ID: "m1", Type: parser.MediaPhoto, BestURL: server.URL + "/thread.png"}},
		}},
	}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindThread, Input: "https://x.com/alice/status/321"})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useLegacyTestDownloader(t, manager)
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) { return source, nil })
	manager.processThread(ctx, ctx, job)
	archived, err := store.GetTweet(ctx, "321")
	if err != nil {
		t.Fatal(err)
	}
	if archived.BodyStatus == "archived" || archived.MediaStatus != "completed" {
		t.Fatalf("thread default mode archived body or missed media: body=%q media=%q", archived.BodyStatus, archived.MediaStatus)
	}
	if rec, _ := store.GetDownloadByTweetMedia(ctx, "321", server.URL+"/thread.png"); rec == nil {
		t.Fatal("thread default media-only mode did not download media")
	}
}
