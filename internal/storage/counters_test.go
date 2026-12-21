package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestDashboardCountersTrackJobAndFailedTweetMutations(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()

	assertMeta := func(want JobStats, wantFailed int) {
		t.Helper()
		stats, failed, err := store.DashboardMeta(ctx)
		if err != nil {
			t.Fatalf("DashboardMeta: %v", err)
		}
		if stats != want || failed != wantFailed {
			t.Fatalf("meta = %+v failed=%d, want %+v failed=%d", stats, failed, want, wantFailed)
		}
	}

	assertMeta(JobStats{}, 0)

	job, err := store.CreateJob(ctx, JobKindMediaURL, "https://example.com/a.mp4", "a")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	assertMeta(JobStats{Total: 1, Active: 1}, 0)

	job.Status = JobCompleted
	if err := store.UpdateJob(ctx, job); err != nil {
		t.Fatalf("complete job: %v", err)
	}
	assertMeta(JobStats{Total: 1, Completed: 1}, 0)

	if _, err := store.RetryJob(ctx, job.ID); err != nil {
		t.Fatalf("retry job: %v", err)
	}
	assertMeta(JobStats{Total: 2, Active: 1, Completed: 1}, 0)

	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice", Name: "Alice"}); err != nil {
		t.Fatalf("upsert user: %v", err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", t.TempDir(), "Alice(alice)")
	if err != nil {
		t.Fatalf("ensure entity: %v", err)
	}
	failedTweet := FailedTweet{JobID: job.ID, EntityID: entity.ID, TweetID: "t1", Payload: "{}", Error: "boom"}
	created, err := store.CreateFailedTweet(ctx, failedTweet)
	if err != nil {
		t.Fatalf("create failed tweet: %v", err)
	}
	assertMeta(JobStats{Total: 2, Active: 1, Completed: 1}, 1)

	if _, err := store.CreateFailedTweet(ctx, failedTweet); err != nil {
		t.Fatalf("upsert failed tweet: %v", err)
	}
	assertMeta(JobStats{Total: 2, Active: 1, Completed: 1}, 1)

	if err := store.DeleteFailedTweet(ctx, created.ID); err != nil {
		t.Fatalf("delete failed tweet: %v", err)
	}
	assertMeta(JobStats{Total: 2, Active: 1, Completed: 1}, 0)
}

func TestJobFilesReturnsNotFoundForMissingJob(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	_, _, _, err = store.JobFiles(context.Background(), 999)
	if err == nil {
		t.Fatal("expected error for missing job")
	}
}

func TestHasClaimablePendingJobsIncludesHiddenMediaLibraryJobs(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "hidden-queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	has, err := store.HasClaimablePendingJobs(ctx)
	if err != nil || has {
		t.Fatalf("empty queue HasClaimablePendingJobs = %v, err=%v; want false", has, err)
	}

	// Create ONLY a hidden media_library media_url job (history_cleared = 1).
	hidden, err := store.CreateArchiveJob(ctx, JobDraft{
		Kind:           JobKindMediaURL,
		Input:          "https://pbs.twimg.com/media/hidden.jpg",
		Title:          "媒体库补下载",
		Source:         JobSourceMediaLibrary,
		HistoryCleared: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// DashboardMeta must stay at Active == 0 (hidden from visible dashboard counters),
	// while HasClaimablePendingJobs MUST return true so workers never starve hidden jobs.
	meta, _, err := store.DashboardMeta(ctx)
	if err != nil || meta.Active != 0 || meta.Total != 0 {
		t.Fatalf("DashboardMeta with hidden job = %+v err=%v, want all zero", meta, err)
	}
	has, err = store.HasClaimablePendingJobs(ctx)
	if err != nil || !has {
		t.Fatalf("HasClaimablePendingJobs with hidden media_library job = %v err=%v, want true", has, err)
	}

	// Future available_ns must not be reported claimable yet.
	future := time.Now().UTC().Add(time.Hour)
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET available_at = ?, available_ns = ? WHERE id = ?`,
		formatSortableTime(future), future.UnixNano(), hidden.ID); err != nil {
		t.Fatal(err)
	}
	has, err = store.HasClaimablePendingJobs(ctx)
	if err != nil || has {
		t.Fatalf("HasClaimablePendingJobs with future available_ns = %v err=%v, want false", has, err)
	}

	// Make it claimable again, claim it, and confirm HasClaimablePendingJobs drops back to false.
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET available_at = NULL, available_ns = 0 WHERE id = ?`, hidden.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimPendingJobs(ctx, 1)
	if err != nil || len(claimed) != 1 || claimed[0].ID != hidden.ID {
		t.Fatalf("ClaimPendingJobs = %+v err=%v, want hidden job %d", claimed, err, hidden.ID)
	}
	has, err = store.HasClaimablePendingJobs(ctx)
	if err != nil || has {
		t.Fatalf("HasClaimablePendingJobs after claim = %v err=%v, want false", has, err)
	}
}

func TestDashboardCountersTriggerTotalSafeWithNonBinaryHistoryCleared(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "trigger-total.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	j1, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateJob(ctx, JobKindUser, "bob", "bob"); err != nil {
		t.Fatal(err)
	}
	// Simulate unexpected non-0/1 history_cleared transition (0 -> 2 -> 0);
	// CASE WHEN history_cleared = 0 keeps total accurate instead of subtracting 2.
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET history_cleared = 2 WHERE id = ?`, j1.ID); err != nil {
		t.Fatal(err)
	}
	meta, _, err := store.DashboardMeta(ctx)
	if err != nil || meta.Total != 1 || meta.Active != 1 {
		t.Fatalf("after 0->2 meta = %+v err=%v, want total=1 active=1", meta, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET history_cleared = 0 WHERE id = ?`, j1.ID); err != nil {
		t.Fatal(err)
	}
	meta, _, err = store.DashboardMeta(ctx)
	if err != nil || meta.Total != 2 || meta.Active != 2 {
		t.Fatalf("after 2->0 meta = %+v err=%v, want total=2 active=2", meta, err)
	}
}
