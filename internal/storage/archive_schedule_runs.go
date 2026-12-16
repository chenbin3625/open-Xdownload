package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jmoiron/sqlx"
)

// ArchiveScheduleStats 是某个定时归档计划的历史累计统计。它独立于执行明细表保存，
// 因此清理已完成的执行记录（明细/日志）不会影响统计汇总。
type ArchiveScheduleStats struct {
	ScheduleID     int64      `json:"-" db:"schedule_id"`
	Runs           int        `json:"runs" db:"runs"`
	SuccessRuns    int        `json:"successRuns" db:"success_runs"`
	FailedRuns     int        `json:"failedRuns" db:"failed_runs"`
	CanceledRuns   int        `json:"canceledRuns" db:"canceled_runs"`
	Jobs           int        `json:"jobs" db:"jobs"`
	SuccessJobs    int        `json:"successJobs" db:"success_jobs"`
	FailedJobs     int        `json:"failedJobs" db:"failed_jobs"`
	CanceledJobs   int        `json:"canceledJobs" db:"canceled_jobs"`
	Tweets         int        `json:"tweets" db:"tweets"`
	Media          int        `json:"media" db:"media"`
	LastRunAt      *time.Time `json:"lastRunAt,omitempty" db:"last_run_at"`
	LastFinishedAt *time.Time `json:"lastFinishedAt,omitempty" db:"last_finished_at"`
	UpdatedAt      time.Time  `json:"updatedAt,omitzero" db:"updated_at"`
}

// ArchiveScheduleRun 是定时归档计划的一次执行。每次触发（定时到期或手动立即运行）
// 生成一条记录，并关联这次执行创建的任务明细。
type ArchiveScheduleRun struct {
	ID           int64                   `json:"id" db:"id"`
	ScheduleID   int64                   `json:"scheduleId" db:"schedule_id"`
	ScheduleName string                  `json:"scheduleName" db:"schedule_name"`
	Trigger      string                  `json:"trigger" db:"trigger_source"`
	Status       string                  `json:"status" db:"status"`
	StartedAt    time.Time               `json:"startedAt" db:"started_at"`
	FinishedAt   *time.Time              `json:"finishedAt,omitempty" db:"finished_at"`
	JobCount     int                     `json:"jobCount" db:"job_count"`
	SuccessJobs  int                     `json:"successJobs" db:"success_jobs"`
	FailedJobs   int                     `json:"failedJobs" db:"failed_jobs"`
	CanceledJobs int                     `json:"canceledJobs" db:"canceled_jobs"`
	RunningJobs  int                     `json:"runningJobs" db:"running_jobs"`
	Tweets       int                     `json:"tweets" db:"tweets"`
	Media        int                     `json:"media" db:"media"`
	Message      string                  `json:"message,omitempty" db:"message"`
	Error        string                  `json:"error,omitempty" db:"error"`
	UpdatedAt    time.Time               `json:"updatedAt" db:"updated_at"`
	Jobs         []ArchiveScheduleRunJob `json:"jobs" db:"-"`
}

// ArchiveScheduleRunJob 是调度执行创建的一个任务明细快照。job_id 不设外键：
// 任务在任务中心被删除后，执行记录仍保留当时的统计与日志；清理执行记录也不会
// 反向删除 jobs / downloads / tweets。
type ArchiveScheduleRunJob struct {
	ID          int64       `json:"id" db:"id"`
	RunID       int64       `json:"runId" db:"run_id"`
	ScheduleID  int64       `json:"scheduleId" db:"schedule_id"`
	JobID       int64       `json:"jobId" db:"job_id"`
	Position    int         `json:"position" db:"position"`
	Kind        JobKind     `json:"kind" db:"kind"`
	Input       string      `json:"input" db:"input"`
	Title       string      `json:"title" db:"title"`
	ArchiveMode ArchiveMode `json:"archiveMode,omitempty" db:"archive_mode"`
	Status      JobStatus   `json:"status" db:"status"`
	Tweets      int         `json:"tweets" db:"tweets"`
	Media       int         `json:"media" db:"media"`
	Message     string      `json:"message,omitempty" db:"message"`
	Error       string      `json:"error,omitempty" db:"error"`
	CreatedAt   time.Time   `json:"createdAt" db:"created_at"`
	UpdatedAt   time.Time   `json:"updatedAt" db:"updated_at"`
	FinishedAt  *time.Time  `json:"finishedAt,omitempty" db:"finished_at"`
}

type ArchiveScheduleRunPage struct {
	Items    []ArchiveScheduleRun `json:"items"`
	Page     int                  `json:"page"`
	PageSize int                  `json:"pageSize"`
	Total    int                  `json:"total"`
	Stats    ArchiveScheduleStats `json:"stats"`
}

// ArchiveScheduleCleanupResult 是清理已完成执行记录的结果。DeletedJobs 是删除的
// 任务明细条数（archive_schedule_run_jobs），不是 jobs 表中的任务。
type ArchiveScheduleCleanupResult struct {
	OK          bool                 `json:"ok"`
	DeletedRuns int                  `json:"deletedRuns"`
	DeletedJobs int                  `json:"deletedJobs"`
	Stats       ArchiveScheduleStats `json:"stats"`
}

func (s *Store) migrateArchiveScheduleRuns() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS archive_schedule_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	schedule_id INTEGER NOT NULL REFERENCES archive_schedules(id) ON DELETE CASCADE,
	schedule_name TEXT NOT NULL DEFAULT '',
	trigger_source TEXT NOT NULL DEFAULT 'schedule',
	status TEXT NOT NULL DEFAULT 'running',
	started_at DATETIME NOT NULL,
	finished_at DATETIME,
	job_count INTEGER NOT NULL DEFAULT 0,
	success_jobs INTEGER NOT NULL DEFAULT 0,
	failed_jobs INTEGER NOT NULL DEFAULT 0,
	canceled_jobs INTEGER NOT NULL DEFAULT 0,
	running_jobs INTEGER NOT NULL DEFAULT 0,
	tweets INTEGER NOT NULL DEFAULT 0,
	media INTEGER NOT NULL DEFAULT 0,
	message TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	updated_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_archive_schedule_runs_schedule ON archive_schedule_runs (schedule_id, started_at DESC, id DESC);
CREATE TABLE IF NOT EXISTS archive_schedule_run_jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id INTEGER NOT NULL REFERENCES archive_schedule_runs(id) ON DELETE CASCADE,
	schedule_id INTEGER NOT NULL,
	job_id INTEGER NOT NULL UNIQUE,
	position INTEGER NOT NULL DEFAULT 0,
	kind TEXT NOT NULL,
	input TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	archive_mode TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	tweets INTEGER NOT NULL DEFAULT 0,
	media INTEGER NOT NULL DEFAULT 0,
	message TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL,
	finished_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_archive_schedule_run_jobs_run ON archive_schedule_run_jobs (run_id, position, id);
CREATE TABLE IF NOT EXISTS archive_schedule_stats (
	schedule_id INTEGER PRIMARY KEY REFERENCES archive_schedules(id) ON DELETE CASCADE,
	runs INTEGER NOT NULL DEFAULT 0,
	success_runs INTEGER NOT NULL DEFAULT 0,
	failed_runs INTEGER NOT NULL DEFAULT 0,
	canceled_runs INTEGER NOT NULL DEFAULT 0,
	jobs INTEGER NOT NULL DEFAULT 0,
	success_jobs INTEGER NOT NULL DEFAULT 0,
	failed_jobs INTEGER NOT NULL DEFAULT 0,
	canceled_jobs INTEGER NOT NULL DEFAULT 0,
	tweets INTEGER NOT NULL DEFAULT 0,
	media INTEGER NOT NULL DEFAULT 0,
	last_run_at DATETIME,
	last_finished_at DATETIME,
	updated_at DATETIME NOT NULL
);
`)
	return err
}

// insertArchiveScheduleRunTx 在计划领取事务内记录一次执行及其生成的任务明细，
// 并累加计划的累计执行次数与任务数。只有执行真正生成任务时才创建记录。
func insertArchiveScheduleRunTx(ctx context.Context, tx *sqlx.Tx, schedule ArchiveSchedule, jobs []Job, trigger string, runAt time.Time) error {
	if len(jobs) == 0 {
		return nil
	}
	now := time.Now().UTC()
	var runID int64
	if err := tx.GetContext(ctx, &runID, `
INSERT INTO archive_schedule_runs (
	schedule_id, schedule_name, trigger_source, status, started_at, job_count, running_jobs, updated_at
) VALUES (?, ?, ?, 'running', ?, ?, ?, ?)
RETURNING id`,
		schedule.ID, schedule.Name, trigger, runAt.UTC(), len(jobs), len(jobs), now); err != nil {
		return err
	}
	for position, job := range jobs {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO archive_schedule_run_jobs (
	run_id, schedule_id, job_id, position, kind, input, title, archive_mode, status, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			runID, schedule.ID, job.ID, position, job.Kind, job.Input, job.Title,
			job.ArchiveMode.Normalized(), job.Status, runAt.UTC(), now); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO archive_schedule_stats (schedule_id, runs, jobs, last_run_at, updated_at)
VALUES (?, 1, ?, ?, ?)
ON CONFLICT(schedule_id) DO UPDATE SET
	runs = runs + 1,
	jobs = jobs + excluded.jobs,
	last_run_at = excluded.last_run_at,
	updated_at = excluded.updated_at`,
		schedule.ID, len(jobs), runAt.UTC(), now)
	return err
}

// syncArchiveScheduleRunJobTx 在任务进入终态的事务里同步调度执行记录。它只更新
// 调度侧的执行明细与统计表，不触碰 jobs 之外的归档数据。
//
// statsKnown 为 true 时使用任务完成路径给出的精确采集量；否则按数据库中的
// tweet_jobs / downloads 做保守估算（用于取消、失败等没有采集统计的路径）。
func (s *Store) syncArchiveScheduleRunJobTx(ctx context.Context, tx *sqlx.Tx, job *Job, statsKnown bool, tweets, media int) error {
	if job == nil || !IsTerminalJobStatus(job.Status) {
		return nil
	}
	var current struct {
		ID         int64      `db:"id"`
		RunID      int64      `db:"run_id"`
		ScheduleID int64      `db:"schedule_id"`
		Status     JobStatus  `db:"status"`
		Tweets     int        `db:"tweets"`
		Media      int        `db:"media"`
		FinishedAt *time.Time `db:"finished_at"`
	}
	err := tx.GetContext(ctx, &current, `
SELECT id, run_id, schedule_id, status, tweets, media, finished_at
FROM archive_schedule_run_jobs WHERE job_id = ?`, job.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	oldTerminal := IsTerminalJobStatus(current.Status)
	if !statsKnown {
		if oldTerminal {
			// 已经是终态的快照不因重复保存而改写采集量。
			tweets, media = current.Tweets, current.Media
		} else {
			tweets, media, err = scheduleJobCollectedCountsTx(ctx, tx, job.ID)
			if err != nil {
				return err
			}
		}
	}
	now := time.Now().UTC()
	finishedAt := current.FinishedAt
	if finishedAt == nil {
		finishedAt = &now
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE archive_schedule_run_jobs
SET status = ?, tweets = ?, media = ?, message = ?, error = ?, updated_at = ?, finished_at = ?
WHERE id = ?`,
		job.Status, tweets, media, job.Message, job.Error, now, finishedAt, current.ID); err != nil {
		return err
	}

	var deltaSuccessJobs, deltaFailedJobs, deltaCanceledJobs int
	if !oldTerminal && IsTerminalJobStatus(job.Status) {
		switch {
		case job.Status == JobCompleted:
			deltaSuccessJobs = 1
		case slices.Contains(FailedJobStatuses, job.Status):
			deltaFailedJobs = 1
		case job.Status == JobCanceled:
			deltaCanceledJobs = 1
		}
	}
	deltaTweets := tweets - current.Tweets
	deltaMedia := media - current.Media

	var agg struct {
		JobCount     int `db:"job_count"`
		SuccessJobs  int `db:"success_jobs"`
		FailedJobs   int `db:"failed_jobs"`
		CanceledJobs int `db:"canceled_jobs"`
		RunningJobs  int `db:"running_jobs"`
		Tweets       int `db:"tweets"`
		Media        int `db:"media"`
	}
	if err := tx.GetContext(ctx, &agg, `
SELECT COUNT(*) AS job_count,
	COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0) AS success_jobs,
	COALESCE(SUM(CASE WHEN status IN ('failed','completed_with_errors') THEN 1 ELSE 0 END), 0) AS failed_jobs,
	COALESCE(SUM(CASE WHEN status = 'canceled' THEN 1 ELSE 0 END), 0) AS canceled_jobs,
	COALESCE(SUM(CASE WHEN status IN (`+activeJobStatusesSQL+`) THEN 1 ELSE 0 END), 0) AS running_jobs,
	COALESCE(SUM(tweets), 0) AS tweets,
	COALESCE(SUM(media), 0) AS media
FROM archive_schedule_run_jobs WHERE run_id = ?`, current.RunID); err != nil {
		return err
	}
	runStatus := "success"
	switch {
	case agg.RunningJobs > 0:
		runStatus = "running"
	case agg.FailedJobs > 0:
		runStatus = "failed"
	case agg.CanceledJobs > 0:
		runStatus = "canceled"
	}
	var oldRun struct {
		Status     string     `db:"status"`
		FinishedAt *time.Time `db:"finished_at"`
	}
	if err := tx.GetContext(ctx, &oldRun, `SELECT status, finished_at FROM archive_schedule_runs WHERE id = ?`, current.RunID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	runFinishedAt := oldRun.FinishedAt
	if runStatus == "running" {
		runFinishedAt = nil
	} else if runFinishedAt == nil {
		runFinishedAt = &now
	}
	var runMessage string
	_ = tx.GetContext(ctx, &runMessage, `
SELECT COALESCE(NULLIF(error, ''), message)
FROM archive_schedule_run_jobs
WHERE run_id = ?
ORDER BY CASE WHEN status IN ('failed','completed_with_errors') THEN 0 ELSE 1 END, position, id
LIMIT 1`, current.RunID)
	var runError string
	_ = tx.GetContext(ctx, &runError, `
SELECT COALESCE(error, '')
FROM archive_schedule_run_jobs
WHERE run_id = ? AND status IN ('failed','completed_with_errors') AND error <> ''
ORDER BY position, id LIMIT 1`, current.RunID)
	if _, err := tx.ExecContext(ctx, `
UPDATE archive_schedule_runs SET
	status = ?, finished_at = ?, job_count = ?, success_jobs = ?, failed_jobs = ?, canceled_jobs = ?, running_jobs = ?,
	tweets = ?, media = ?, message = ?, error = ?, updated_at = ?
WHERE id = ?`,
		runStatus, runFinishedAt, agg.JobCount, agg.SuccessJobs, agg.FailedJobs, agg.CanceledJobs, agg.RunningJobs,
		agg.Tweets, agg.Media, runMessage, runError, now, current.RunID); err != nil {
		return err
	}

	var deltaSuccessRuns, deltaFailedRuns, deltaCanceledRuns int
	runFinishedNow := oldRun.Status == "running" && runStatus != "running"
	if runFinishedNow {
		switch runStatus {
		case "success":
			deltaSuccessRuns = 1
		case "failed":
			deltaFailedRuns = 1
		case "canceled":
			deltaCanceledRuns = 1
		}
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO archive_schedule_stats (schedule_id, runs, jobs, updated_at)
VALUES (?,
	(SELECT COUNT(*) FROM archive_schedule_runs WHERE schedule_id = ?),
	(SELECT COUNT(*) FROM archive_schedule_run_jobs WHERE schedule_id = ?),
	?)
ON CONFLICT(schedule_id) DO NOTHING`, current.ScheduleID, current.ScheduleID, current.ScheduleID, now); err != nil {
		return err
	}
	if runFinishedNow {
		_, err = tx.ExecContext(ctx, `
UPDATE archive_schedule_stats SET
	success_runs = success_runs + ?,
	failed_runs = failed_runs + ?,
	canceled_runs = canceled_runs + ?,
	success_jobs = success_jobs + ?,
	failed_jobs = failed_jobs + ?,
	canceled_jobs = canceled_jobs + ?,
	tweets = tweets + ?,
	media = media + ?,
	last_finished_at = ?,
	updated_at = ?
WHERE schedule_id = ?`,
			deltaSuccessRuns, deltaFailedRuns, deltaCanceledRuns,
			deltaSuccessJobs, deltaFailedJobs, deltaCanceledJobs,
			deltaTweets, deltaMedia, now, now, current.ScheduleID)
		return err
	}
	_, err = tx.ExecContext(ctx, `
UPDATE archive_schedule_stats SET
	success_runs = success_runs + ?,
	failed_runs = failed_runs + ?,
	canceled_runs = canceled_runs + ?,
	success_jobs = success_jobs + ?,
	failed_jobs = failed_jobs + ?,
	canceled_jobs = canceled_jobs + ?,
	tweets = tweets + ?,
	media = media + ?,
	updated_at = ?
WHERE schedule_id = ?`,
		deltaSuccessRuns, deltaFailedRuns, deltaCanceledRuns,
		deltaSuccessJobs, deltaFailedJobs, deltaCanceledJobs,
		deltaTweets, deltaMedia, now, current.ScheduleID)
	return err
}

func scheduleJobCollectedCountsTx(ctx context.Context, tx *sqlx.Tx, jobID int64) (int, int, error) {
	var tweets int
	if err := tx.GetContext(ctx, &tweets, `
SELECT COUNT(*) FROM tweet_jobs tj
JOIN tweets t ON t.id = tj.tweet_id
WHERE tj.job_id = ? AND t.is_root = 1`, jobID); err != nil {
		return 0, 0, err
	}
	var media int
	if err := tx.GetContext(ctx, &media, `SELECT COUNT(*) FROM downloads WHERE job_id = ?`, jobID); err != nil {
		return 0, 0, err
	}
	return tweets, media, nil
}

func (s *Store) getArchiveScheduleStats(ctx context.Context, getter sqlxContextGetter, scheduleID int64) (ArchiveScheduleStats, error) {
	stats := ArchiveScheduleStats{}
	err := getter.GetContext(ctx, &stats, `SELECT * FROM archive_schedule_stats WHERE schedule_id = ?`, scheduleID)
	if errors.Is(err, sql.ErrNoRows) {
		return ArchiveScheduleStats{}, nil
	}
	return stats, err
}

func (s *Store) archiveScheduleStatsByIDs(ctx context.Context, ids []int64) (map[int64]ArchiveScheduleStats, error) {
	result := make(map[int64]ArchiveScheduleStats, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	query, args, err := sqlx.In(`SELECT * FROM archive_schedule_stats WHERE schedule_id IN (?)`, ids)
	if err != nil {
		return nil, err
	}
	rows := []ArchiveScheduleStats{}
	if err := s.reader().SelectContext(ctx, &rows, s.db.Rebind(query), args...); err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.ScheduleID] = row
	}
	return result, nil
}

const archiveScheduleRunJobSelect = `
SELECT rj.id, rj.run_id, rj.schedule_id, rj.job_id, rj.position, rj.kind, rj.input, rj.title, rj.archive_mode,
	CASE WHEN rj.finished_at IS NULL AND j.id IS NOT NULL THEN j.status ELSE rj.status END AS status,
	rj.tweets, rj.media,
	CASE WHEN rj.finished_at IS NULL AND j.id IS NOT NULL THEN j.message ELSE rj.message END AS message,
	CASE WHEN rj.finished_at IS NULL AND j.id IS NOT NULL THEN j.error ELSE rj.error END AS error,
	rj.created_at, rj.updated_at, rj.finished_at
FROM archive_schedule_run_jobs rj
LEFT JOIN jobs j ON j.id = rj.job_id`

// ListArchiveScheduleRuns 分页列出某个计划的执行记录（含每次执行生成的任务明细）
// 与该计划的累计统计。运行中的任务会叠加 jobs 表的实时状态与消息。
func (s *Store) ListArchiveScheduleRuns(ctx context.Context, scheduleID int64, page, pageSize int) (ArchiveScheduleRunPage, error) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 10
	}
	var exists int
	if err := s.reader().GetContext(ctx, &exists, `SELECT COUNT(*) FROM archive_schedules WHERE id = ?`, scheduleID); err != nil {
		return ArchiveScheduleRunPage{}, err
	}
	if exists == 0 {
		return ArchiveScheduleRunPage{}, sql.ErrNoRows
	}
	result := ArchiveScheduleRunPage{Items: []ArchiveScheduleRun{}, Page: page, PageSize: pageSize}
	if err := s.reader().GetContext(ctx, &result.Total, `SELECT COUNT(*) FROM archive_schedule_runs WHERE schedule_id = ?`, scheduleID); err != nil {
		return result, err
	}
	if err := s.reader().SelectContext(ctx, &result.Items, `
SELECT * FROM archive_schedule_runs
WHERE schedule_id = ?
ORDER BY started_at DESC, id DESC
LIMIT ? OFFSET ?`, scheduleID, pageSize, (page-1)*pageSize); err != nil {
		return result, err
	}
	if result.Items == nil {
		result.Items = []ArchiveScheduleRun{}
	}
	stats, err := s.getArchiveScheduleStats(ctx, s.reader(), scheduleID)
	if err != nil {
		return result, err
	}
	result.Stats = stats
	if len(result.Items) == 0 {
		return result, nil
	}
	runIDs := make([]int64, 0, len(result.Items))
	for _, run := range result.Items {
		runIDs = append(runIDs, run.ID)
	}
	query, args, err := sqlx.In(archiveScheduleRunJobSelect+`
WHERE rj.run_id IN (?)
ORDER BY rj.run_id, rj.position, rj.id`, runIDs)
	if err != nil {
		return result, err
	}
	jobs := []ArchiveScheduleRunJob{}
	if err := s.reader().SelectContext(ctx, &jobs, s.db.Rebind(query), args...); err != nil {
		return result, err
	}
	byRun := make(map[int64][]ArchiveScheduleRunJob, len(result.Items))
	for _, job := range jobs {
		byRun[job.RunID] = append(byRun[job.RunID], job)
	}
	for i := range result.Items {
		result.Items[i].Jobs = byRun[result.Items[i].ID]
		if result.Items[i].Jobs == nil {
			result.Items[i].Jobs = []ArchiveScheduleRunJob{}
		}
	}
	return result, nil
}

// CleanupArchiveScheduleRuns 清理某个计划已结束（成功/失败/取消）的执行明细与日志。
//
// 只删除 archive_schedule_runs / archive_schedule_run_jobs 中已完成执行的记录：
//   - 运行中的执行记录保留；
//   - archive_schedule_stats 的累计统计保持不变；
//   - 不删除 jobs、downloads、tweets、媒体文件或 archive_user_runs。
func (s *Store) CleanupArchiveScheduleRuns(ctx context.Context, scheduleID int64) (ArchiveScheduleCleanupResult, error) {
	result := ArchiveScheduleCleanupResult{OK: true}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.GetContext(ctx, &exists, `SELECT COUNT(*) FROM archive_schedules WHERE id = ?`, scheduleID); err != nil {
		return result, err
	}
	if exists == 0 {
		return result, sql.ErrNoRows
	}
	runIDs := []int64{}
	if err := tx.SelectContext(ctx, &runIDs, `
SELECT r.id FROM archive_schedule_runs r
WHERE r.schedule_id = ?
	AND r.status IN ('success', 'failed', 'canceled')
	AND NOT EXISTS (
		SELECT 1 FROM archive_schedule_run_jobs rj
		WHERE rj.run_id = r.id
			AND rj.status NOT IN ('completed', 'completed_with_errors', 'failed', 'canceled')
	)
	AND NOT EXISTS (
		SELECT 1 FROM archive_schedule_run_jobs rj
		JOIN jobs j ON j.id = rj.job_id
		WHERE rj.run_id = r.id AND j.status IN (`+activeJobStatusesSQL+`)
	)
ORDER BY r.id`, scheduleID); err != nil {
		return result, err
	}
	if len(runIDs) > 0 {
		deleteJobsQuery, deleteJobsArgs, err := sqlx.In(`DELETE FROM archive_schedule_run_jobs WHERE run_id IN (?)`, runIDs)
		if err != nil {
			return result, err
		}
		deletedJobs, err := tx.ExecContext(ctx, s.db.Rebind(deleteJobsQuery), deleteJobsArgs...)
		if err != nil {
			return result, err
		}
		if affected, err := deletedJobs.RowsAffected(); err == nil {
			result.DeletedJobs = int(affected)
		}
		deleteRunsQuery, deleteRunsArgs, err := sqlx.In(`DELETE FROM archive_schedule_runs WHERE id IN (?)`, runIDs)
		if err != nil {
			return result, err
		}
		deletedRuns, err := tx.ExecContext(ctx, s.db.Rebind(deleteRunsQuery), deleteRunsArgs...)
		if err != nil {
			return result, err
		}
		if affected, err := deletedRuns.RowsAffected(); err == nil {
			result.DeletedRuns = int(affected)
		}
	}
	stats, err := s.getArchiveScheduleStats(ctx, tx, scheduleID)
	if err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	result.Stats = stats
	return result, nil
}

// backfillArchiveScheduleRuns 为升级前已有的计划补录最近一次执行（来自
// archive_schedules.last_job_ids）。更早的历史任务没有与计划的关联，无法可靠补录。
func (s *Store) backfillArchiveScheduleRuns(exec migrationExecutor) error {
	type scheduleRow struct {
		ID         int64      `db:"id"`
		Name       string     `db:"name"`
		LastRunAt  *time.Time `db:"last_run_at"`
		LastJobIDs string     `db:"last_job_ids"`
	}
	schedules := []scheduleRow{}
	if err := exec.Select(&schedules, `SELECT id, name, last_run_at, last_job_ids FROM archive_schedules`); err != nil {
		return err
	}
	for _, schedule := range schedules {
		var rawIDs []int64
		if err := json.Unmarshal([]byte(schedule.LastJobIDs), &rawIDs); err != nil || len(rawIDs) == 0 {
			continue
		}
		ids := make([]int64, 0, len(rawIDs))
		seen := map[int64]struct{}{}
		for _, id := range rawIDs {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		type jobRow struct {
			ID          int64       `db:"id"`
			Kind        JobKind     `db:"kind"`
			Status      JobStatus   `db:"status"`
			Input       string      `db:"input"`
			Title       string      `db:"title"`
			ArchiveMode ArchiveMode `db:"archive_mode"`
			Source      JobSource   `db:"source"`
			Message     string      `db:"message"`
			Error       string      `db:"error"`
			CreatedAt   time.Time   `db:"created_at"`
			UpdatedAt   time.Time   `db:"updated_at"`
		}
		query, args, err := sqlx.In(`
SELECT id, kind, status, input, title, archive_mode, source, message, error, created_at, updated_at
FROM jobs WHERE id IN (?)`, ids)
		if err != nil {
			return err
		}
		rows := []jobRow{}
		if err := exec.Select(&rows, query, args...); err != nil {
			return err
		}
		byID := make(map[int64]jobRow, len(rows))
		for _, row := range rows {
			byID[row.ID] = row
		}
		jobs := make([]jobRow, 0, len(ids))
		for _, id := range ids {
			if row, ok := byID[id]; ok {
				jobs = append(jobs, row)
			}
		}
		if len(jobs) == 0 {
			continue
		}
		startedAt := jobs[0].CreatedAt
		if schedule.LastRunAt != nil {
			startedAt = *schedule.LastRunAt
		}
		trigger := "manual"
		if jobs[0].Source.Normalized() == JobSourceSchedule {
			trigger = "schedule"
		}
		successJobs, failedJobs, canceledJobs, runningJobs := 0, 0, 0, 0
		totalTweets, totalMedia := 0, 0
		jobTweets := make([]int, len(jobs))
		jobMedia := make([]int, len(jobs))
		for i, job := range jobs {
			var tweets, media int
			if err := exec.Get(&tweets, `SELECT COUNT(*) FROM tweet_jobs tj JOIN tweets t ON t.id = tj.tweet_id WHERE tj.job_id = ? AND t.is_root = 1`, job.ID); err != nil {
				return err
			}
			if err := exec.Get(&media, `SELECT COUNT(*) FROM downloads WHERE job_id = ?`, job.ID); err != nil {
				return err
			}
			jobTweets[i], jobMedia[i] = tweets, media
			totalTweets += tweets
			totalMedia += media
			switch {
			case IsActiveJobStatus(job.Status):
				runningJobs++
			case job.Status == JobCompleted:
				successJobs++
			case slices.Contains(FailedJobStatuses, job.Status):
				failedJobs++
			case job.Status == JobCanceled:
				canceledJobs++
			}
		}
		runStatus := "success"
		switch {
		case runningJobs > 0:
			runStatus = "running"
		case failedJobs > 0:
			runStatus = "failed"
		case canceledJobs > 0:
			runStatus = "canceled"
		}
		var finishedAt *time.Time
		if runStatus != "running" {
			latest := jobs[0].UpdatedAt
			for _, job := range jobs[1:] {
				if job.UpdatedAt.After(latest) {
					latest = job.UpdatedAt
				}
			}
			finishedAt = &latest
		}
		runMessage := ""
		runError := ""
		for _, job := range jobs {
			if job.Error != "" || job.Message != "" {
				runMessage = job.Error
				if runMessage == "" {
					runMessage = job.Message
				}
				break
			}
		}
		for _, job := range jobs {
			if slices.Contains(FailedJobStatuses, job.Status) && job.Error != "" {
				runError = job.Error
				break
			}
		}
		now := time.Now().UTC()
		var runID int64
		if err := exec.Get(&runID, `
INSERT INTO archive_schedule_runs (
	schedule_id, schedule_name, trigger_source, status, started_at, finished_at, job_count,
	success_jobs, failed_jobs, canceled_jobs, running_jobs, tweets, media, message, error, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id`,
			schedule.ID, schedule.Name, trigger, runStatus, startedAt.UTC(), finishedAt,
			len(jobs), successJobs, failedJobs, canceledJobs, runningJobs, totalTweets, totalMedia,
			runMessage, runError, now); err != nil {
			return err
		}
		for position, job := range jobs {
			var jobFinishedAt *time.Time
			if IsTerminalJobStatus(job.Status) {
				finished := job.UpdatedAt
				jobFinishedAt = &finished
			}
			if _, err := exec.Exec(`
INSERT INTO archive_schedule_run_jobs (
	run_id, schedule_id, job_id, position, kind, input, title, archive_mode, status,
	tweets, media, message, error, created_at, updated_at, finished_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				runID, schedule.ID, job.ID, position, job.Kind, job.Input, job.Title, job.ArchiveMode.Normalized(),
				job.Status, jobTweets[position], jobMedia[position], job.Message, job.Error,
				job.CreatedAt.UTC(), job.UpdatedAt.UTC(), jobFinishedAt); err != nil {
				return err
			}
		}
		var lastFinishedAt *time.Time
		if finishedAt != nil {
			lastFinishedAt = finishedAt
		}
		if _, err := exec.Exec(`
INSERT INTO archive_schedule_stats (
	schedule_id, runs, success_runs, failed_runs, canceled_runs, jobs,
	success_jobs, failed_jobs, canceled_jobs, tweets, media,
	last_run_at, last_finished_at, updated_at
) VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(schedule_id) DO NOTHING`,
			schedule.ID, boolToInt(runStatus == "success"), boolToInt(runStatus == "failed"), boolToInt(runStatus == "canceled"),
			len(jobs), successJobs, failedJobs, canceledJobs, totalTweets, totalMedia,
			startedAt.UTC(), lastFinishedAt, now); err != nil {
			return err
		}
	}
	return nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
