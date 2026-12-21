package storage

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestArchiveRunsFirstAndIncremental(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "runs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first, err := store.CreateJob(ctx, JobKindFollowing, "owner", "following")
	if err != nil {
		t.Fatal(err)
	}
	// 分段：同一任务同一用户的两次写入累加。
	for _, update := range []ArchiveRunUpdate{
		{JobID: first.ID, UserID: "1", ScreenName: "alice", Pipeline: "media", Status: ArchiveRunRunning, Media: 2},
		{JobID: first.ID, UserID: "1", ScreenName: "alice", Pipeline: "media", Status: ArchiveRunCompleted, Media: 3, Existing: 1},
		{JobID: first.ID, UserID: "2", ScreenName: "bob", Pipeline: "media", Status: ArchiveRunCompleted},
		{JobID: first.ID, UserID: "3", ScreenName: "carol", Pipeline: "media", Status: ArchiveRunFailed, Error: "boom"},
	} {
		if err := store.RecordArchiveRun(ctx, update); err != nil {
			t.Fatal(err)
		}
	}
	page, err := store.ListArchiveRuns(ctx, first.ID, 1, 10, ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 || page.Summary.FirstDone != 2 || page.Summary.FirstZero != 1 || page.Summary.Media != 5 || page.Summary.Failed != 1 {
		t.Fatalf("summary = %+v total=%d", page.Summary, page.Total)
	}
	// 首次为 0 的排最前，失败其次。
	if page.Items[0].ScreenName != "bob" || page.Items[1].ScreenName != "carol" || page.Items[2].ScreenName != "alice" {
		t.Fatalf("order = %+v", page.Items)
	}
	if alice := page.Items[2]; alice.Media != 5 || alice.Existing != 1 || alice.First == nil || alice.First.Media != 5 || alice.FinishedAt == nil {
		t.Fatalf("alice = %+v first=%+v", alice, alice.First)
	}
	zero, err := store.ListArchiveRuns(ctx, first.ID, 1, 10, ArchiveRunFilter{Show: "zero"})
	if err != nil || zero.Total != 1 || zero.Items[0].UserID != "2" {
		t.Fatalf("zero filter = %+v, %v", zero, err)
	}
	search, err := store.ListArchiveRuns(ctx, first.ID, 1, 10, ArchiveRunFilter{Keyword: "@ALI"})
	if err != nil || search.Total != 1 || search.Items[0].UserID != "1" {
		t.Fatalf("search = %+v, %v", search, err)
	}

	// 第二次任务：alice 增量，bob 修复限制后重新全量拿到数据，首次记录被非 0 覆盖。
	second, err := store.CreateJob(ctx, JobKindFollowing, "owner", "following")
	if err != nil {
		t.Fatal(err)
	}
	for _, update := range []ArchiveRunUpdate{
		{JobID: second.ID, UserID: "1", Pipeline: "media", Incremental: true, Prior: true, Status: ArchiveRunCompleted, Media: 1},
		{JobID: second.ID, UserID: "2", Pipeline: "media", Status: ArchiveRunCompleted, Media: 4},
	} {
		if err := store.RecordArchiveRun(ctx, update); err != nil {
			t.Fatal(err)
		}
	}
	history, err := store.ListArchiveUserHistory(ctx, second.ID, "1", 10)
	if err != nil || len(history) != 2 || !history[0].Incremental || history[0].Media != 1 || history[1].Media != 5 || history[0].First.JobID != first.ID {
		t.Fatalf("history = %+v, %v", history, err)
	}
	bob, err := store.ListArchiveRuns(ctx, second.ID, 1, 10, ArchiveRunFilter{Keyword: "2"})
	if err != nil || bob.Total != 1 || bob.Items[0].First == nil || bob.Items[0].First.Media != 4 || bob.Items[0].First.JobID != second.ID {
		t.Fatalf("bob = %+v, %v", bob, err)
	}
	if _, err := store.ListArchiveUserHistory(ctx, second.ID, "3", 10); !IsArchiveRunNotFound(err) {
		t.Fatalf("missing user err = %v", err)
	}

	// 删除任务时清掉运行记录，但保留首次归档基线。
	if _, err := store.db.Exec(`UPDATE jobs SET status = 'completed' WHERE id = ?`, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteJob(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	var runs, firsts int
	if err := store.db.Get(&runs, `SELECT COUNT(*) FROM archive_user_runs WHERE job_id = ?`, first.ID); err != nil || runs != 0 {
		t.Fatalf("runs after delete = %d, %v", runs, err)
	}
	if err := store.db.Get(&firsts, `SELECT COUNT(*) FROM archive_user_firsts`); err != nil || firsts != 2 {
		t.Fatalf("firsts after delete = %d, %v", firsts, err)
	}
}

func TestArchiveRunsPrunedPerUser(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "prune.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	total := maxArchiveUserRunsPerUser + 5
	var last int64
	for i := 0; i < total; i++ {
		job, err := store.CreateJob(ctx, JobKindUser, fmt.Sprintf("alice-%d", i), "user")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`UPDATE jobs SET status = 'completed' WHERE id = ?`, job.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordArchiveRun(ctx, ArchiveRunUpdate{JobID: job.ID, UserID: "1", Pipeline: "tweets", Prior: i > 0, Status: ArchiveRunCompleted, Tweets: 1}); err != nil {
			t.Fatal(err)
		}
		last = job.ID
	}
	var count int
	if err := store.db.Get(&count, `SELECT COUNT(*) FROM archive_user_runs WHERE user_id = '1'`); err != nil || count != maxArchiveUserRunsPerUser {
		t.Fatalf("runs = %d, %v", count, err)
	}
	history, err := store.ListArchiveUserHistory(ctx, last, "1", 0)
	if err != nil || len(history) != 30 || history[0].JobID != last {
		t.Fatalf("history len=%d err=%v", len(history), err)
	}
}

func TestMigrationFromV18AddsArchiveRuns(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v18.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DROP TABLE archive_user_runs; DROP TABLE archive_user_firsts; PRAGMA user_version = 18;`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var version int
	if err := store.db.Get(&version, "PRAGMA user_version"); err != nil || version != schemaVersion {
		t.Fatalf("user_version = %d, %v", version, err)
	}
	if got, err := store.GetJob(ctx, job.ID); err != nil || got.Input != "alice" {
		t.Fatalf("job after migration = %+v, %v", got, err)
	}
	if err := store.RecordArchiveRun(ctx, ArchiveRunUpdate{JobID: job.ID, UserID: "1", Pipeline: "media", Status: ArchiveRunCompleted}); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListArchiveRuns(ctx, job.ID, 1, 20, ArchiveRunFilter{})
	if err != nil || page.Total != 1 || page.Summary.FirstZero != 1 {
		t.Fatalf("page = %+v, %v", page, err)
	}
}

func TestArchiveRunsSummaryDisjointAndErrorLifecycle(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "runs-fixes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	job, err := store.CreateJob(ctx, JobKindFollowing, "owner", "following")
	if err != nil {
		t.Fatal(err)
	}
	// Partial user (completed with cumulative failed > 0 stays partial) + stale error cleared on clean completed.
	for _, update := range []ArchiveRunUpdate{
		{JobID: job.ID, UserID: "u1", ScreenName: "one", Pipeline: "media", Status: ArchiveRunRunning, Failed: 1, Error: "temp err"},
		{JobID: job.ID, UserID: "u1", ScreenName: "one", Pipeline: "media", Status: ArchiveRunCompleted, Media: 2},
		{JobID: job.ID, UserID: "u2", ScreenName: "two", Pipeline: "media", Status: ArchiveRunRunning, Error: "transient"},
		{JobID: job.ID, UserID: "u2", ScreenName: "two", Pipeline: "media", Status: ArchiveRunCompleted, Media: 1},
		{JobID: job.ID, UserID: "u3", ScreenName: "three", Pipeline: "media", Status: ArchiveRunSuspended},
	} {
		if err := store.RecordArchiveRun(ctx, update); err != nil {
			t.Fatal(err)
		}
	}
	page, err := store.ListArchiveRuns(ctx, job.ID, 1, 20, ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	s := page.Summary
	if s.Users != 3 || s.Completed != 1 || s.Failed != 2 || s.Running != 0 || s.Skipped != 0 {
		t.Fatalf("disjoint summary = %+v, want users=3 completed=1 failed=2", s)
	}
	failedPage, err := store.ListArchiveRuns(ctx, job.ID, 1, 20, ArchiveRunFilter{Show: "failed"})
	if err != nil || failedPage.Total != s.Failed {
		t.Fatalf("show=failed total=%d summary.Failed=%d err=%v", failedPage.Total, s.Failed, err)
	}
	byID := map[string]ArchiveUserRun{}
	for _, item := range page.Items {
		byID[item.UserID] = item
	}
	if byID["u1"].Status != ArchiveRunPartial {
		t.Fatalf("u1 status = %q, want partial", byID["u1"].Status)
	}
	if byID["u2"].Status != ArchiveRunCompleted || byID["u2"].Error != "" {
		t.Fatalf("u2 stale error not cleared: %+v", byID["u2"])
	}
}

func TestArchiveRunsAbsoluteAndSingleShotNormalization(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "runs-abs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	job, err := store.CreateJob(ctx, JobKindFollowing, "owner", "following")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Single-shot INSERT with Status=completed and Failed>0 must normalize to partial before INSERT.
	if err := store.RecordArchiveRun(ctx, ArchiveRunUpdate{
		JobID:      job.ID,
		UserID:     "single-partial",
		ScreenName: "p1",
		Pipeline:   "media",
		Status:     ArchiveRunCompleted,
		Media:      3,
		Failed:     2,
		Error:      "2 media failed",
	}); err != nil {
		t.Fatal(err)
	}
	// 2. Single-shot INSERT with Status=completed and Failed=0 must clear Error before INSERT.
	if err := store.RecordArchiveRun(ctx, ArchiveRunUpdate{
		JobID:      job.ID,
		UserID:     "single-clean",
		ScreenName: "c1",
		Pipeline:   "media",
		Status:     ArchiveRunCompleted,
		Media:      4,
		Error:      "stale warning",
	}); err != nil {
		t.Fatal(err)
	}
	// 3. Single-shot INSERT with Status=unchanged must clear Error before INSERT.
	if err := store.RecordArchiveRun(ctx, ArchiveRunUpdate{
		JobID:      job.ID,
		UserID:     "single-unchanged",
		ScreenName: "u0",
		Pipeline:   "media",
		Status:     ArchiveRunUnchanged,
		Error:      "stale warning",
	}); err != nil {
		t.Fatal(err)
	}
	// 4. Absolute=true overwrites prior running totals instead of adding.
	if err := store.RecordArchiveRun(ctx, ArchiveRunUpdate{
		JobID:      job.ID,
		UserID:     "abs-user",
		ScreenName: "abs",
		Pipeline:   "both",
		Status:     ArchiveRunRunning,
		Tweets:     5,
		Media:      10,
		Existing:   2,
		Failed:     1,
		Error:      "transient",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordArchiveRun(ctx, ArchiveRunUpdate{
		JobID:      job.ID,
		UserID:     "abs-user",
		ScreenName: "abs",
		Pipeline:   "both",
		Status:     ArchiveRunCompleted,
		Tweets:     8,
		Media:      12,
		Existing:   3,
		Failed:     0,
		Absolute:   true,
	}); err != nil {
		t.Fatal(err)
	}

	page, err := store.ListArchiveRuns(ctx, job.ID, 1, 20, ArchiveRunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ArchiveUserRun{}
	for _, item := range page.Items {
		byID[item.UserID] = item
	}
	if r := byID["single-partial"]; r.Status != ArchiveRunPartial || r.Failed != 2 || r.Error != "2 media failed" {
		t.Fatalf("single-partial = %+v", r)
	}
	if r := byID["single-clean"]; r.Status != ArchiveRunCompleted || r.Error != "" {
		t.Fatalf("single-clean = %+v", r)
	}
	if r := byID["single-unchanged"]; r.Status != ArchiveRunUnchanged || r.Error != "" {
		t.Fatalf("single-unchanged = %+v", r)
	}
	if r := byID["abs-user"]; r.Status != ArchiveRunCompleted || r.Tweets != 8 || r.Media != 12 || r.Existing != 3 || r.Failed != 0 || r.Error != "" {
		t.Fatalf("abs-user = %+v, want absolute 8/12/3/0 completed with empty error", r)
	}
}
