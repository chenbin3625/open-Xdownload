package storage

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func completeScheduledJob(t *testing.T, store *Store, job Job, status JobStatus, message, errText string, tweets, media int) {
	t.Helper()
	job.Status = status
	job.Progress = 1
	job.Message = message
	job.Error = errText
	job.CollectedStatsKnown = true
	job.CollectedTweets = tweets
	job.CollectedMedia = media
	updated, err := store.UpdateJobAndGet(context.Background(), job)
	if err != nil {
		t.Fatalf("update job %d: %v", job.ID, err)
	}
	if updated == nil {
		t.Fatalf("update job %d rejected", job.ID)
	}
}

func TestArchiveScheduleRunHistoryAndStats(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	schedule, err := store.CreateArchiveSchedule(ctx, ArchiveSchedule{
		Name: "每日归档", Enabled: true, IntervalMinutes: 60,
		Items: []ArchiveScheduleItem{
			{Kind: JobKindUser, Input: "alice"},
			{Kind: JobKindUser, Input: "bob"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runAt := time.Now().UTC().Truncate(time.Second)
	jobs, err := store.CreateJobsForArchiveSchedule(ctx, schedule, runAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 {
		t.Fatalf("jobs = %d, want 2", len(jobs))
	}
	page, err := store.ListArchiveScheduleRuns(ctx, schedule.ID, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("runs page = %+v", page)
	}
	run := page.Items[0]
	if run.Trigger != "manual" || run.Status != "running" || run.JobCount != 2 || run.RunningJobs != 2 || len(run.Jobs) != 2 {
		t.Fatalf("initial run = %+v", run)
	}
	if run.Jobs[0].JobID != jobs[0].ID || run.Jobs[0].Input != "alice" || run.Jobs[0].Status != JobPending {
		t.Fatalf("run job[0] = %+v", run.Jobs[0])
	}
	if page.Stats.Runs != 1 || page.Stats.Jobs != 2 || page.Stats.Tweets != 0 {
		t.Fatalf("initial stats = %+v", page.Stats)
	}

	completeScheduledJob(t, store, jobs[0], JobCompleted, "已归档 3 条推文，已下载 2 个媒体文件", "", 3, 2)
	page, err = store.ListArchiveScheduleRuns(ctx, schedule.ID, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	run = page.Items[0]
	if run.Status != "running" || run.SuccessJobs != 1 || run.RunningJobs != 1 || run.Tweets != 3 || run.Media != 2 {
		t.Fatalf("run after first job = %+v", run)
	}
	if page.Stats.SuccessJobs != 1 || page.Stats.Tweets != 3 || page.Stats.Media != 2 || page.Stats.SuccessRuns != 0 {
		t.Fatalf("stats after first job = %+v", page.Stats)
	}

	completeScheduledJob(t, store, jobs[1], JobCompletedWithErrors, "部分失败", "media failed", 1, 0)
	page, err = store.ListArchiveScheduleRuns(ctx, schedule.ID, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	run = page.Items[0]
	if run.Status != "failed" || run.SuccessJobs != 1 || run.FailedJobs != 1 || run.RunningJobs != 0 || run.FinishedAt == nil {
		t.Fatalf("run after second job = %+v", run)
	}
	if run.Tweets != 4 || run.Media != 2 || run.Error != "media failed" {
		t.Fatalf("run summary = %+v", run)
	}
	if page.Stats.Runs != 1 || page.Stats.FailedRuns != 1 || page.Stats.SuccessRuns != 0 || page.Stats.FailedJobs != 1 || page.Stats.SuccessJobs != 1 || page.Stats.Tweets != 4 || page.Stats.Media != 2 {
		t.Fatalf("stats after first run = %+v", page.Stats)
	}

	// 第二次定时触发，生成新的 run，触发来源为 schedule。
	schedule, err = store.GetArchiveSchedule(ctx, schedule.ID)
	if err != nil {
		t.Fatal(err)
	}
	secondRunAt := runAt.Add(time.Hour)
	secondJobs, err := store.CreateScheduledArchiveJobs(ctx, schedule, secondRunAt)
	if err != nil {
		t.Fatal(err)
	}
	page, err = store.ListArchiveScheduleRuns(ctx, schedule.ID, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || page.Items[0].Trigger != "schedule" || page.Items[0].JobCount != 2 {
		t.Fatalf("second run page = %+v", page)
	}
	if page.Stats.Runs != 2 || page.Stats.Jobs != 4 {
		t.Fatalf("stats after second claim = %+v", page.Stats)
	}

	// 取消第二个 run 的两个任务（其中第一个先进入 downloading 再取消）。
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET status = ? WHERE id = ?`, JobDownloading, secondJobs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CancelJob(ctx, secondJobs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CancelJob(ctx, secondJobs[1].ID); err != nil {
		t.Fatal(err)
	}
	page, err = store.ListArchiveScheduleRuns(ctx, schedule.ID, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Items[0].Status != "canceled" || page.Items[0].CanceledJobs != 2 || page.Items[0].FinishedAt == nil {
		t.Fatalf("canceled run = %+v", page.Items[0])
	}
	if page.Stats.CanceledRuns != 1 || page.Stats.CanceledJobs != 2 || page.Stats.FailedRuns != 1 || page.Stats.Tweets != 4 {
		t.Fatalf("stats after cancel = %+v", page.Stats)
	}
	if _, err := store.ListArchiveScheduleRuns(context.Background(), 9999, 1, 10); err == nil {
		t.Fatal("expected error for unknown schedule")
	}
}

func TestBackfillArchiveScheduleRunsFromLastRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	schedule, err := store.CreateArchiveSchedule(ctx, newTestSchedule("历史计划", 60, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	job.Status = JobCompleted
	job.Message = "已归档 2 条推文，已下载 1 个媒体文件"
	job.CollectedStatsKnown = true
	job.CollectedTweets = 2
	job.CollectedMedia = 1
	if _, err := store.UpdateJobAndGet(ctx, job); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "tweet-old", MediaURL: "https://example.com/old.jpg", FilePath: "/tmp/old.jpg", Bytes: 5}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tweets (id, author_id, screen_name, author_name, body, published_at, payload, archived_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"tweet-old", "1", "alice", "Alice", "old", now, "{}", now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tweet_jobs (tweet_id, job_id, body_status, media_status) VALUES (?, ?, 'archived', 'completed')`, "tweet-old", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tweets (id, author_id, screen_name, author_name, body, published_at, payload, archived_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"tweet-old-2", "1", "alice", "Alice", "old 2", now, "{}", now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tweet_jobs (tweet_id, job_id, body_status, media_status) VALUES (?, ?, 'archived', 'not_requested')`, "tweet-old-2", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET source = ? WHERE id = ?`, JobSourceSchedule, job.ID); err != nil {
		t.Fatal(err)
	}
	lastRunAt := now.Add(-time.Minute).Truncate(time.Second)
	if _, err := store.db.ExecContext(ctx, `UPDATE archive_schedules SET last_job_ids = ?, last_run_at = ? WHERE id = ?`,
		`[`+strconv.FormatInt(job.ID, 10)+`]`, lastRunAt, schedule.ID); err != nil {
		t.Fatal(err)
	}
	// 模拟 v21 旧库：删除新表与一次性迁移记录后重新打开。
	if _, err := store.db.ExecContext(ctx, `
DROP TABLE archive_schedule_stats;
DROP TABLE archive_schedule_run_jobs;
DROP TABLE archive_schedule_runs;
DELETE FROM schema_migrations WHERE name = 'backfill_archive_schedule_runs';
PRAGMA user_version = 21;`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	page, err := store.ListArchiveScheduleRuns(ctx, schedule.ID, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("backfilled runs = %+v", page)
	}
	run := page.Items[0]
	if run.Trigger != "schedule" || run.Status != "success" || run.JobCount != 1 || run.SuccessJobs != 1 {
		t.Fatalf("backfilled run = %+v", run)
	}
	if run.Tweets != 2 || run.Media != 1 || len(run.Jobs) != 1 || run.Jobs[0].JobID != job.ID || run.Jobs[0].Status != JobCompleted {
		t.Fatalf("backfilled run jobs = %+v", run)
	}
	if !run.StartedAt.Equal(lastRunAt) {
		t.Fatalf("backfilled startedAt = %v, want %v", run.StartedAt, lastRunAt)
	}
	if page.Stats.Runs != 1 || page.Stats.SuccessRuns != 1 || page.Stats.Jobs != 1 || page.Stats.SuccessJobs != 1 || page.Stats.Tweets != 2 || page.Stats.Media != 1 {
		t.Fatalf("backfilled stats = %+v", page.Stats)
	}
	saved, err := store.GetArchiveSchedule(ctx, schedule.ID)
	if err != nil || saved.Stats.Runs != 1 || saved.Stats.Tweets != 2 {
		t.Fatalf("schedule stats = %+v, %v", saved.Stats, err)
	}
}
