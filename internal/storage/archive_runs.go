package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ArchiveRunStatus 是单个目标用户在一次归档任务里的结果。
type ArchiveRunStatus string

// 目标子任务阶段（推文获取 / 媒体获取）的取值。任务面板据此展示
// “推文获取完成，媒体采集中”等执行细节。
const (
	ArchivePhaseQueued           = "queued"
	ArchivePhaseFetchingTweets   = "fetching_tweets"
	ArchivePhaseTweetsDone       = "tweets_done"
	ArchivePhaseDownloadingMedia = "downloading_media"
	ArchivePhaseCompleted        = "completed"

	ArchiveStageNotRequested = "not_requested"
	ArchiveStagePending      = "pending"
	ArchiveStageQueued       = "queued"
	ArchiveStageRunning      = "running"
	ArchiveStageCompleted    = "completed"
	ArchiveStagePartial      = "partial"
	ArchiveStageFailed       = "failed"
	ArchiveStageSkipped      = "skipped"
)

const (
	// ArchiveRunRunning 表示该用户已开始但尚未结束（分段让出、限流重排或任务中断）。
	ArchiveRunRunning   ArchiveRunStatus = "running"
	ArchiveRunCompleted ArchiveRunStatus = "completed"
	// ArchiveRunPartial 表示完成但有部分媒体/推文失败。
	ArchiveRunPartial ArchiveRunStatus = "partial"
	ArchiveRunFailed  ArchiveRunStatus = "failed"
	// ArchiveRunUnchanged 是定时增量发现媒体数没有变化、未请求时间线。
	ArchiveRunUnchanged ArchiveRunStatus = "unchanged"
	ArchiveRunSkipped   ArchiveRunStatus = "skipped"
	ArchiveRunSuspended ArchiveRunStatus = "suspended"
)

// maxArchiveUserRunsPerUser 限制每个用户（每条管线）保留的运行记录条数。每次完成一个
// 用户都会裁剪一次，因此表大小上限约为“用户数 × 该值”。
const maxArchiveUserRunsPerUser = 100

// ArchiveRunUpdate 是归档流程每处理完一个用户（或一个分段）写入的增量。计数按
// (job_id, user_id) 累加，分段续跑不会重复计数。
type ArchiveRunUpdate struct {
	JobID       int64
	UserID      string
	ScreenName  string
	Name        string
	Pipeline    string
	Incremental bool
	// Prior 表示开始前已有成功水位线；为 false 的完成运行记为首次归档。
	Prior    bool
	Status   ArchiveRunStatus
	Tweets   int
	Media    int
	Existing int
	Failed   int
	Error    string
	// Phase/TweetStage/MediaStage 非空时更新对应阶段字段；空值保留原值（兼容旧调用）。
	Phase      string
	TweetStage string
	MediaStage string
	// Absolute 为 true 时表示本次传入的是该用户在当前任务中的绝对累计值，
	// 冲突更新时用 excluded.* 覆盖 tweets/media/existing/failed 而非累加。
	Absolute bool
}

// ArchiveUserFirst 是某个用户首次全量归档完成时的采集量。它不随任务删除，
// 用于在后续增量任务里继续提示“首次采集为 0”。
type ArchiveUserFirst struct {
	JobID       int64     `json:"jobId" db:"job_id"`
	Tweets      int       `json:"tweets" db:"tweets"`
	Media       int       `json:"media" db:"media"`
	Existing    int       `json:"existing" db:"existing"`
	CompletedAt time.Time `json:"completedAt" db:"completed_at"`
}

// ArchiveUserRun 是任务详情里的一行。
type ArchiveUserRun struct {
	JobID       int64             `json:"jobId" db:"job_id"`
	UserID      string            `json:"userId" db:"user_id"`
	ScreenName  string            `json:"screenName" db:"screen_name"`
	Name        string            `json:"name" db:"name"`
	Pipeline    string            `json:"pipeline" db:"pipeline"`
	Incremental bool              `json:"incremental" db:"incremental"`
	Prior       bool              `json:"prior" db:"prior"`
	Status      ArchiveRunStatus  `json:"status" db:"status"`
	Tweets      int               `json:"tweets" db:"tweets"`
	Media       int               `json:"media" db:"media"`
	Existing    int               `json:"existing" db:"existing"`
	Failed      int               `json:"failed" db:"failed"`
	Error       string            `json:"error,omitempty" db:"error"`
	Phase       string            `json:"phase,omitempty" db:"phase"`
	TweetStage  string            `json:"tweetStage,omitempty" db:"tweet_stage"`
	MediaStage  string            `json:"mediaStage,omitempty" db:"media_stage"`
	StartedAt   time.Time         `json:"startedAt" db:"started_at"`
	FinishedAt  *time.Time        `json:"finishedAt,omitempty" db:"finished_at"`
	First       *ArchiveUserFirst `json:"first,omitempty" db:"-"`
	JobKind     JobKind           `json:"jobKind,omitempty" db:"job_kind"`
	JobSource   JobSource         `json:"jobSource,omitempty" db:"job_source"`
}

type archiveUserRunRow struct {
	ArchiveUserRun
	FirstJobID       sql.NullInt64 `db:"first_job_id"`
	FirstTweets      sql.NullInt64 `db:"first_tweets"`
	FirstMedia       sql.NullInt64 `db:"first_media"`
	FirstExisting    sql.NullInt64 `db:"first_existing"`
	FirstCompletedAt sql.NullTime  `db:"first_completed_at"`
}

func (r archiveUserRunRow) run() ArchiveUserRun {
	run := r.ArchiveUserRun
	if r.FirstJobID.Valid {
		run.First = &ArchiveUserFirst{
			JobID:       r.FirstJobID.Int64,
			Tweets:      int(r.FirstTweets.Int64),
			Media:       int(r.FirstMedia.Int64),
			Existing:    int(r.FirstExisting.Int64),
			CompletedAt: r.FirstCompletedAt.Time,
		}
	}
	return run
}

// ArchiveRunSummary 是任务内全部目标用户的汇总，与筛选/分页无关。
type ArchiveRunSummary struct {
	Users       int `json:"users" db:"users"`
	Completed   int `json:"completed" db:"completed"`
	Running     int `json:"running" db:"running"`
	Failed      int `json:"failed" db:"failed"`
	Skipped     int `json:"skipped" db:"skipped"`
	Incremental int `json:"incremental" db:"incremental"`
	FirstDone   int `json:"firstDone" db:"first_done"`
	FirstZero   int `json:"firstZero" db:"first_zero"`
	Tweets      int `json:"tweets" db:"tweets"`
	Media       int `json:"media" db:"media"`
	Existing    int `json:"existing" db:"existing"`
}

// ArchiveRunFilter 是任务详情用户列表的筛选项。
type ArchiveRunFilter struct {
	Keyword string
	// Show: ""/all、zero（首次采集为 0）、failed（失败/部分失败/封禁）、no_first（尚未完成首次归档）。
	Show string
}

type ArchiveRunPage struct {
	Items    []ArchiveUserRun  `json:"items"`
	Page     int               `json:"page"`
	PageSize int               `json:"pageSize"`
	Total    int               `json:"total"`
	Summary  ArchiveRunSummary `json:"summary"`
}

func (s *Store) migrateArchiveRuns() error {
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
CREATE TABLE IF NOT EXISTS archive_user_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	user_id TEXT NOT NULL,
	screen_name TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	pipeline TEXT NOT NULL,
	incremental BOOLEAN NOT NULL DEFAULT 0,
	prior BOOLEAN NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	tweets INTEGER NOT NULL DEFAULT 0,
	media INTEGER NOT NULL DEFAULT 0,
	existing INTEGER NOT NULL DEFAULT 0,
	failed INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	phase TEXT NOT NULL DEFAULT '',
	tweet_stage TEXT NOT NULL DEFAULT '',
	media_stage TEXT NOT NULL DEFAULT '',
	started_at DATETIME NOT NULL,
	finished_at DATETIME,
	UNIQUE(job_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_archive_user_runs_user ON archive_user_runs (user_id, pipeline, id DESC);
CREATE TABLE IF NOT EXISTS archive_user_firsts (
	user_id TEXT NOT NULL,
	pipeline TEXT NOT NULL,
	job_id INTEGER NOT NULL,
	tweets INTEGER NOT NULL DEFAULT 0,
	media INTEGER NOT NULL DEFAULT 0,
	existing INTEGER NOT NULL DEFAULT 0,
	completed_at DATETIME NOT NULL,
	PRIMARY KEY(user_id, pipeline)
);
`)
	if err != nil {
		return err
	}
	// 兼容 v27 及更早的库：archive_user_runs 已存在时补齐目标子任务阶段列。
	for _, column := range []struct {
		name      string
		statement string
	}{
		{"phase", `ALTER TABLE archive_user_runs ADD COLUMN phase TEXT NOT NULL DEFAULT ''`},
		{"tweet_stage", `ALTER TABLE archive_user_runs ADD COLUMN tweet_stage TEXT NOT NULL DEFAULT ''`},
		{"media_stage", `ALTER TABLE archive_user_runs ADD COLUMN media_stage TEXT NOT NULL DEFAULT ''`},
	} {
		var exists int
		if err := tx.Get(&exists, `SELECT COUNT(*) FROM pragma_table_info('archive_user_runs') WHERE name = ?`, column.name); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := tx.Exec(column.statement); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

const recordArchiveRunUpsertSQL = `
INSERT INTO archive_user_runs (job_id, user_id, screen_name, name, pipeline, incremental, prior, status, tweets, media, existing, failed, error, phase, tweet_stage, media_stage, started_at, finished_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(job_id, user_id) DO UPDATE SET
	screen_name = CASE WHEN excluded.screen_name <> '' THEN excluded.screen_name ELSE archive_user_runs.screen_name END,
	name = CASE WHEN excluded.name <> '' THEN excluded.name ELSE archive_user_runs.name END,
	incremental = archive_user_runs.incremental OR excluded.incremental,
	prior = archive_user_runs.prior OR excluded.prior,
	status = CASE
		WHEN excluded.status = 'completed' AND archive_user_runs.failed + excluded.failed > 0 THEN 'partial'
		ELSE excluded.status
	END,
	tweets = archive_user_runs.tweets + excluded.tweets,
	media = archive_user_runs.media + excluded.media,
	existing = archive_user_runs.existing + excluded.existing,
	failed = archive_user_runs.failed + excluded.failed,
	error = CASE
		WHEN excluded.error <> '' THEN excluded.error
		WHEN excluded.status IN ('completed', 'unchanged') AND archive_user_runs.failed + excluded.failed = 0 THEN ''
		ELSE archive_user_runs.error
	END,
	phase = CASE WHEN excluded.phase <> '' THEN excluded.phase ELSE archive_user_runs.phase END,
	tweet_stage = CASE WHEN excluded.tweet_stage <> '' THEN excluded.tweet_stage ELSE archive_user_runs.tweet_stage END,
	media_stage = CASE WHEN excluded.media_stage <> '' THEN excluded.media_stage ELSE archive_user_runs.media_stage END,
	finished_at = excluded.finished_at`

const recordArchiveRunAbsoluteUpsertSQL = `
INSERT INTO archive_user_runs (job_id, user_id, screen_name, name, pipeline, incremental, prior, status, tweets, media, existing, failed, error, phase, tweet_stage, media_stage, started_at, finished_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(job_id, user_id) DO UPDATE SET
	screen_name = CASE WHEN excluded.screen_name <> '' THEN excluded.screen_name ELSE archive_user_runs.screen_name END,
	name = CASE WHEN excluded.name <> '' THEN excluded.name ELSE archive_user_runs.name END,
	incremental = archive_user_runs.incremental OR excluded.incremental,
	prior = archive_user_runs.prior OR excluded.prior,
	status = CASE
		WHEN excluded.status = 'completed' AND excluded.failed > 0 THEN 'partial'
		ELSE excluded.status
	END,
	tweets = excluded.tweets,
	media = excluded.media,
	existing = excluded.existing,
	failed = excluded.failed,
	error = CASE
		WHEN excluded.error <> '' THEN excluded.error
		WHEN excluded.status IN ('completed', 'unchanged') AND excluded.failed = 0 THEN ''
		ELSE archive_user_runs.error
	END,
	phase = CASE WHEN excluded.phase <> '' THEN excluded.phase ELSE archive_user_runs.phase END,
	tweet_stage = CASE WHEN excluded.tweet_stage <> '' THEN excluded.tweet_stage ELSE archive_user_runs.tweet_stage END,
	media_stage = CASE WHEN excluded.media_stage <> '' THEN excluded.media_stage ELSE archive_user_runs.media_stage END,
	finished_at = excluded.finished_at`

func archiveRunFinal(status ArchiveRunStatus) bool {
	return status != ArchiveRunRunning
}

// RecordArchiveRun 累加（或当 Absolute=true 时覆盖）一个用户本分段的采集量并更新状态。终态时：
//   - 开始前没有水位线的完成运行写入首次归档记录（已有记录且采集量为 0 时，用新的非 0 全量覆盖，
//     这样修复账号限制后重跑能清掉“首次为 0”提示）；
//   - 裁剪该用户超出上限的旧记录。
func (s *Store) RecordArchiveRun(ctx context.Context, update ArchiveRunUpdate) error {
	if update.JobID == 0 || strings.TrimSpace(update.UserID) == "" {
		return nil
	}
	if update.Status == "" {
		update.Status = ArchiveRunRunning
	}
	if update.Status == ArchiveRunCompleted && update.Failed > 0 {
		update.Status = ArchiveRunPartial
	}
	if (update.Status == ArchiveRunCompleted || update.Status == ArchiveRunUnchanged) && update.Failed == 0 {
		update.Error = ""
	}
	if characters := []rune(update.Error); len(characters) > 500 {
		update.Error = string(characters[:500])
	}
	now := time.Now().UTC()
	var finishedAt *time.Time
	isFinal := archiveRunFinal(update.Status)
	if isFinal {
		finishedAt = &now
	}
	upsertSQL := recordArchiveRunUpsertSQL
	if update.Absolute {
		upsertSQL = recordArchiveRunAbsoluteUpsertSQL
	}
	args := []any{
		update.JobID, update.UserID, update.ScreenName, update.Name, update.Pipeline, update.Incremental, update.Prior, update.Status,
		update.Tweets, update.Media, update.Existing, update.Failed, update.Error, update.Phase, update.TweetStage, update.MediaStage, now, finishedAt,
	}
	if !isFinal {
		_, err := s.db.ExecContext(ctx, upsertSQL, args...)
		return err
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var totals struct {
		Prior    bool             `db:"prior"`
		Status   ArchiveRunStatus `db:"status"`
		Tweets   int              `db:"tweets"`
		Media    int              `db:"media"`
		Existing int              `db:"existing"`
	}
	if err := tx.GetContext(ctx, &totals, upsertSQL+`
RETURNING prior, status, tweets, media, existing`, args...); err != nil {
		return err
	}
	if !totals.Prior && (totals.Status == ArchiveRunCompleted || totals.Status == ArchiveRunPartial) {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO archive_user_firsts (user_id, pipeline, job_id, tweets, media, existing, completed_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(user_id, pipeline) DO UPDATE SET
	job_id = excluded.job_id,
	tweets = excluded.tweets,
	media = excluded.media,
	existing = excluded.existing,
	completed_at = excluded.completed_at
WHERE archive_user_firsts.tweets + archive_user_firsts.media + archive_user_firsts.existing = 0
	AND excluded.tweets + excluded.media + excluded.existing > 0`,
			update.UserID, update.Pipeline, update.JobID, totals.Tweets, totals.Media, totals.Existing, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM archive_user_runs
WHERE user_id = ? AND pipeline = ?
  AND id < COALESCE((
	SELECT id FROM archive_user_runs
	WHERE user_id = ? AND pipeline = ?
	ORDER BY id DESC LIMIT 1 OFFSET ?
  ), -1)`, update.UserID, update.Pipeline, update.UserID, update.Pipeline, maxArchiveUserRunsPerUser-1); err != nil {
		return err
	}
	return tx.Commit()
}

const archiveRunSelect = `
SELECT r.job_id, r.user_id, r.screen_name, r.name, r.pipeline, r.incremental, r.prior, r.status, r.tweets, r.media, r.existing,
	r.failed, r.error, r.phase, r.tweet_stage, r.media_stage, r.started_at, r.finished_at, j.kind AS job_kind, j.source AS job_source,
	f.job_id AS first_job_id, f.tweets AS first_tweets, f.media AS first_media, f.existing AS first_existing,
	f.completed_at AS first_completed_at
FROM archive_user_runs r
JOIN jobs j ON j.id = r.job_id
LEFT JOIN archive_user_firsts f ON f.user_id = r.user_id AND f.pipeline = r.pipeline`

// prior 说明首次归档早已成功完成（可能早于本功能上线，没有采集量记录）。
const archiveRunFirstDoneSQL = `(f.user_id IS NOT NULL OR r.prior = 1)`
const archiveRunFirstZeroSQL = `(f.user_id IS NOT NULL AND f.tweets + f.media + f.existing = 0)`

// ListArchiveRuns 分页列出某个任务的目标用户；问题用户（首次为 0、失败）排在前面。
func (s *Store) ListArchiveRuns(ctx context.Context, jobID int64, page, pageSize int, filter ArchiveRunFilter) (ArchiveRunPage, error) {
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 20
	}
	if page <= 0 {
		page = 1
	}
	result := ArchiveRunPage{Items: []ArchiveUserRun{}, Page: page, PageSize: pageSize}
	tx, err := s.reader().BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	if err := tx.GetContext(ctx, &result.Summary, `
SELECT COUNT(*) AS users,
	COALESCE(SUM(CASE WHEN r.status IN ('completed','unchanged') THEN 1 ELSE 0 END), 0) AS completed,
	COALESCE(SUM(CASE WHEN r.status = 'running' THEN 1 ELSE 0 END), 0) AS running,
	COALESCE(SUM(CASE WHEN r.status IN ('failed','partial','suspended') THEN 1 ELSE 0 END), 0) AS failed,
	COALESCE(SUM(CASE WHEN r.status = 'skipped' THEN 1 ELSE 0 END), 0) AS skipped,
	COALESCE(SUM(CASE WHEN r.incremental = 1 THEN 1 ELSE 0 END), 0) AS incremental,
	COALESCE(SUM(CASE WHEN `+archiveRunFirstDoneSQL+` THEN 1 ELSE 0 END), 0) AS first_done,
	COALESCE(SUM(CASE WHEN `+archiveRunFirstZeroSQL+` THEN 1 ELSE 0 END), 0) AS first_zero,
	COALESCE(SUM(r.tweets), 0) AS tweets,
	COALESCE(SUM(r.media), 0) AS media,
	COALESCE(SUM(r.existing), 0) AS existing
FROM archive_user_runs r
LEFT JOIN archive_user_firsts f ON f.user_id = r.user_id AND f.pipeline = r.pipeline
WHERE r.job_id = ?`, jobID); err != nil {
		return result, err
	}
	where := []string{"r.job_id = ?"}
	args := []any{jobID}
	if keyword := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(filter.Keyword), "@")); keyword != "" {
		lower := strings.ToLower(keyword)
		where = append(where, `(instr(LOWER(r.screen_name), ?) > 0 OR instr(LOWER(r.name), ?) > 0 OR r.user_id = ?)`)
		args = append(args, lower, lower, keyword)
	}
	switch filter.Show {
	case "zero":
		where = append(where, archiveRunFirstZeroSQL)
	case "failed":
		where = append(where, `r.status IN ('failed','partial','suspended')`)
	case "no_first":
		where = append(where, `NOT `+archiveRunFirstDoneSQL)
	}
	clause := " WHERE " + strings.Join(where, " AND ")
	if len(where) == 1 {
		result.Total = result.Summary.Users
	} else {
		if err := tx.GetContext(ctx, &result.Total, `
SELECT COUNT(*) FROM archive_user_runs r
LEFT JOIN archive_user_firsts f ON f.user_id = r.user_id AND f.pipeline = r.pipeline`+clause, args...); err != nil {
			return result, err
		}
	}
	rows := []archiveUserRunRow{}
	query := archiveRunSelect + clause + `
ORDER BY CASE WHEN ` + archiveRunFirstZeroSQL + ` THEN 0 WHEN r.status IN ('failed','partial','suspended') THEN 1 ELSE 2 END, r.id
LIMIT ? OFFSET ?`
	args = append(args, pageSize, (page-1)*pageSize)
	if err := tx.SelectContext(ctx, &rows, query, args...); err != nil {
		return result, err
	}
	for _, row := range rows {
		result.Items = append(result.Items, row.run())
	}
	return result, nil
}

// ListArchiveUserHistory 返回某个任务里某个用户所在管线的最近运行记录（含其他任务），
// 新的在前。用户在该任务中没有记录时返回 sql.ErrNoRows。
func (s *Store) ListArchiveUserHistory(ctx context.Context, jobID int64, userID string, limit int) ([]ArchiveUserRun, error) {
	if limit <= 0 || limit > maxArchiveUserRunsPerUser {
		limit = 30
	}
	var pipeline string
	if err := s.reader().GetContext(ctx, &pipeline, `SELECT pipeline FROM archive_user_runs WHERE job_id = ? AND user_id = ?`, jobID, userID); err != nil {
		return nil, err
	}
	rows := []archiveUserRunRow{}
	if err := s.reader().SelectContext(ctx, &rows, archiveRunSelect+`
WHERE r.user_id = ? AND r.pipeline = ?
ORDER BY r.id DESC
LIMIT ?`, userID, pipeline, limit); err != nil {
		return nil, err
	}
	items := make([]ArchiveUserRun, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.run())
	}
	return items, nil
}

// IsArchiveRunNotFound 用于 HTTP 层把“该任务没有这个用户”映射为 404。
func IsArchiveRunNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }
