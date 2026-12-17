package storage

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

func TestCleanupCompletedJobsPreservesArchivesAndScheduleState(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	schedule, err := store.CreateArchiveSchedule(ctx, ArchiveSchedule{
		Name: "daily", Enabled: true, IntervalMinutes: 60,
		Items: []ArchiveScheduleItem{{Kind: JobKindUser, Input: "alice"}, {Kind: JobKindUser, Input: "bob"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	runAt := time.Now().UTC()
	first, err := store.CreateJobsForArchiveSchedule(ctx, schedule, runAt)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range first {
		completeScheduledJob(t, store, job, JobCompleted, "done", "", 3, 1)
	}
	schedule, err = store.GetArchiveSchedule(ctx, schedule.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateJobsForArchiveSchedule(ctx, schedule, runAt.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	completeScheduledJob(t, store, second[0], JobCompleted, "done", "", 1, 0)
	scheduleBefore, err := store.GetArchiveSchedule(ctx, schedule.ID)
	if err != nil {
		t.Fatal(err)
	}

	filename := filepath.Join(dir, "kept.jpg")
	if err := os.WriteFile(filename, []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	doc, err := store.SaveStorageDocument(ctx, config.DefaultStorage(dir))
	if err != nil {
		t.Fatal(err)
	}
	asset, err := store.CreateAsset(ctx, Asset{
		ID: "kept-image", Kind: config.AssetImage, PolicyVersion: doc.Version,
		TargetID: "local", TargetVersion: doc.Targets[0].Version, Key: "kept.jpg", ContentType: "image/jpeg",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMediaAsset(ctx, MediaAsset{MediaKey: "kept-media", Kind: config.AssetImage, AssetID: asset.ID, Status: "ready", JobID: first[0].ID}); err != nil {
		t.Fatal(err)
	}
	download, err := store.CreateDownload(ctx, DownloadRecord{JobID: first[0].ID, TweetID: "kept-tweet", MediaURL: "https://example.com/kept.jpg", FilePath: filename, Bytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LinkDownloadAsset(ctx, download.ID, config.AssetImage, asset.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tweets (id, author_id, screen_name, author_name, body, published_at, payload, archived_at, updated_at) VALUES ('kept-tweet', '1', 'alice', 'Alice', 'hello', ?, '{}', ?, ?)`, runAt, runAt, runAt); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tweet_jobs (tweet_id, job_id) VALUES ('kept-tweet', ?)`, first[0].ID); err != nil {
		t.Fatal(err)
	}

	result, err := store.CleanupCompletedJobs(ctx)
	if err != nil || result != (CompletedJobCleanupResult{DeletedJobs: 3, DeletedRuns: 1}) {
		t.Fatalf("cleanup = %+v, err=%v", result, err)
	}
	scheduleAfter, err := store.GetArchiveSchedule(ctx, schedule.ID)
	if err != nil || !scheduleAfter.Enabled || !reflect.DeepEqual(scheduleAfter.Items, scheduleBefore.Items) ||
		!scheduleAfter.NextRunAt.Equal(scheduleBefore.NextRunAt) || !reflect.DeepEqual(scheduleAfter.Stats, scheduleBefore.Stats) ||
		!slices.Equal(scheduleAfter.LastJobIDs, []int64{second[1].ID}) || scheduleAfter.LastRunStatus != "running" {
		t.Fatalf("schedule after cleanup = %+v, err=%v", scheduleAfter, err)
	}
	page, err := store.ListArchiveScheduleRuns(ctx, schedule.ID, 1, 10)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Status != "running" || len(page.Items[0].Jobs) != 2 {
		t.Fatalf("schedule history = %+v, err=%v", page, err)
	}
	completeScheduledJob(t, store, second[1], JobCompletedWithErrors, "partial", "failed", 1, 0)
	if result, err := store.CleanupCompletedJobs(ctx); err != nil || result != (CompletedJobCleanupResult{}) {
		t.Fatalf("cleanup of mixed run = %+v, err=%v", result, err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	stats, _, err := reopened.DashboardMeta(ctx)
	if err != nil || stats != (JobStats{Total: 1, WithErrors: 1}) {
		t.Fatalf("reopened task counts = %+v, err=%v", stats, err)
	}
	if data, err := os.ReadFile(filename); err != nil || string(data) != "image" {
		t.Fatalf("downloaded file = %q, err=%v", data, err)
	}
	media, err := reopened.GetMediaAsset(ctx, "kept-media", config.AssetImage)
	if err != nil || media == nil || media.ID != asset.ID {
		t.Fatalf("preserved media = %+v, err=%v", media, err)
	}
	var preserved int
	err = reopened.db.GetContext(ctx, &preserved, `
SELECT COUNT(*) FROM downloads d JOIN download_assets da ON da.download_id = d.id
JOIN tweet_jobs tj ON tj.job_id = d.job_id AND tj.tweet_id = d.tweet_id
JOIN tweets t ON tj.tweet_id = t.id WHERE da.asset_id = ?`, asset.ID)
	if err != nil || preserved != 1 {
		t.Fatalf("preserved archive associations = %d, err=%v", preserved, err)
	}
}
