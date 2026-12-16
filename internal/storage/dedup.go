package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/jmoiron/sqlx"
)

// 去重扫描与清理的状态。扫描任务（media_dedup + input=scan）与后台任务队列共用
// 单执行槽：扫描只读文件，清理阶段先在事务里改写引用、再删除文件，避免与下载并发。
const (
	DedupScanRunning   = "running"
	DedupScanCompleted = "completed"
	DedupScanFailed    = "failed"
	DedupScanCanceled  = "canceled"

	DedupPhaseListing  = "listing"
	DedupPhaseHashing  = "hashing"
	DedupPhaseGrouping = "grouping"
	DedupPhaseDone     = "done"

	DedupGroupPending  = "pending"
	DedupGroupPlanned  = "planned"
	DedupGroupResolved = "resolved"
	DedupGroupSkipped  = "skipped"
	DedupGroupFailed   = "failed"

	DedupFilePresent      = "present"
	DedupFileKept         = "kept"
	DedupFileDeleted      = "deleted"
	DedupFileSkipped      = "skipped"
	DedupFileDeleteFailed = "delete_failed"
)

type DedupScan struct {
	JobID            int64      `db:"job_id" json:"jobId"`
	Status           string     `db:"status" json:"status"`
	Phase            string     `db:"phase" json:"phase"`
	Roots            string     `db:"roots" json:"-"`
	Files            int        `db:"files" json:"files"`
	Candidates       int        `db:"candidates" json:"candidates"`
	Groups           int        `db:"groups" json:"groups"`
	DuplicateFiles   int        `db:"duplicate_files" json:"duplicateFiles"`
	ReclaimableBytes int64      `db:"reclaimable_bytes" json:"reclaimableBytes"`
	FreedBytes       int64      `db:"freed_bytes" json:"freedBytes"`
	StartedAt        time.Time  `db:"started_at" json:"startedAt"`
	FinishedAt       *time.Time `db:"finished_at" json:"finishedAt,omitempty"`
	Error            string     `db:"error" json:"error"`
}

// DedupRoots 返回本次扫描覆盖的目录，便于界面说明扫描范围。
func (s DedupScan) RootList() []string {
	var roots []string
	_ = json.Unmarshal([]byte(s.Roots), &roots)
	if roots == nil {
		roots = []string{}
	}
	return roots
}

type DedupCandidate struct {
	Path  string `db:"path"`
	Size  int64  `db:"size"`
	ModNS int64  `db:"mod_ns"`
	Hash  string `db:"hash"`
}

type DedupFile struct {
	ID               int64  `db:"id" json:"id"`
	GroupID          int64  `db:"group_id" json:"-"`
	Path             string `db:"path" json:"path"`
	Aliases          string `db:"aliases" json:"-"`
	Spellings        string `db:"spellings" json:"-"`
	Size             int64  `db:"size" json:"size"`
	ModNS            int64  `db:"mod_ns" json:"modNs"`
	DownloadRefs     int    `db:"download_refs" json:"downloadRefs"`
	AssetRefs        int    `db:"asset_refs" json:"assetRefs"`
	SampleDownloadID int64  `db:"sample_download_id" json:"sampleDownloadId,omitempty"`
	SampleTweetID    string `db:"sample_tweet_id" json:"sampleTweetId,omitempty"`
	SampleUsername   string `db:"sample_username" json:"sampleUsername,omitempty"`
	Status           string `db:"status" json:"status"`
}

// AliasPaths 返回与 Path 指向同一 inode 的其它路径（硬链接）。删除该成员时必须一并
// 处理这些目录项，否则残留的硬链接仍会占用同一个文件名。
func (f DedupFile) AliasPaths() []string {
	var aliases []string
	_ = json.Unmarshal([]byte(f.Aliases), &aliases)
	if aliases == nil {
		aliases = []string{}
	}
	return aliases
}

// SpellingPaths 返回同一目录项的不同路径拼写（例如下载目录是符号链接时，配置里的
// 原始路径与解析后的真实路径）。它们指向同一个目录项，改写引用时应一并处理，但不能
// 像硬链接那样逐个删除。
func (f DedupFile) SpellingPaths() []string {
	var spellings []string
	_ = json.Unmarshal([]byte(f.Spellings), &spellings)
	if spellings == nil {
		spellings = []string{}
	}
	return spellings
}

// AllPaths 返回成员的全部路径写法（主路径 + 硬链接别名 + 符号链接拼写）。
func (f DedupFile) AllPaths() []string {
	paths := append([]string{f.Path}, f.AliasPaths()...)
	return append(paths, f.SpellingPaths()...)
}

// DeletePaths 返回删除该成员时需要移除的目录项：主路径与硬链接别名。符号链接拼写
// 与主路径是同一个目录项，不能作为独立文件删除。
func (f DedupFile) DeletePaths() []string {
	return append([]string{f.Path}, f.AliasPaths()...)
}

type DedupGroup struct {
	CleanupJobID     int64       `db:"cleanup_job_id" json:"-"`
	ID               int64       `db:"id" json:"id"`
	JobID            int64       `db:"job_id" json:"scanId"`
	Hash             string      `db:"hash" json:"hash"`
	Size             int64       `db:"size" json:"size"`
	Kind             string      `db:"kind" json:"kind"`
	FileCount        int         `db:"file_count" json:"fileCount"`
	ReclaimableBytes int64       `db:"reclaimable_bytes" json:"reclaimableBytes"`
	Status           string      `db:"status" json:"status"`
	KeepPath         string      `db:"keep_path" json:"keepPath"`
	FreedBytes       int64       `db:"freed_bytes" json:"freedBytes"`
	Error            string      `db:"error" json:"error"`
	CreatedAt        time.Time   `db:"created_at" json:"createdAt"`
	Files            []DedupFile `db:"-" json:"files"`
}

type DedupGroupDraft struct {
	Hash  string
	Size  int64
	Kind  string
	Files []DedupFile
}

func (s *Store) migrateDedup() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS media_file_hashes(
 path TEXT PRIMARY KEY,size INTEGER NOT NULL,mod_ns INTEGER NOT NULL,hash TEXT NOT NULL,checked_at DATETIME NOT NULL
);
CREATE TABLE IF NOT EXISTS media_dedup_scans(
 job_id INTEGER PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,status TEXT NOT NULL,phase TEXT NOT NULL DEFAULT 'listing',
 roots TEXT NOT NULL DEFAULT '',files INTEGER NOT NULL DEFAULT 0,candidates INTEGER NOT NULL DEFAULT 0,
 groups INTEGER NOT NULL DEFAULT 0,duplicate_files INTEGER NOT NULL DEFAULT 0,
 reclaimable_bytes INTEGER NOT NULL DEFAULT 0,freed_bytes INTEGER NOT NULL DEFAULT 0,
 started_at DATETIME NOT NULL,finished_at DATETIME,error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS media_dedup_candidates(
 job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,path TEXT NOT NULL,size INTEGER NOT NULL,
 mod_ns INTEGER NOT NULL,hash TEXT NOT NULL DEFAULT '',PRIMARY KEY(job_id,path)
);
CREATE INDEX IF NOT EXISTS idx_media_dedup_candidates_hash ON media_dedup_candidates(job_id,hash);
CREATE INDEX IF NOT EXISTS idx_media_dedup_candidates_unhashed ON media_dedup_candidates(job_id, size DESC, path) WHERE hash = '';
CREATE TABLE IF NOT EXISTS media_dedup_groups(
 id INTEGER PRIMARY KEY AUTOINCREMENT,job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
 hash TEXT NOT NULL,size INTEGER NOT NULL,kind TEXT NOT NULL,file_count INTEGER NOT NULL,
 reclaimable_bytes INTEGER NOT NULL,status TEXT NOT NULL DEFAULT 'pending',keep_path TEXT NOT NULL DEFAULT '',
 freed_bytes INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '',created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_media_dedup_groups_job ON media_dedup_groups(job_id,status,reclaimable_bytes DESC);
CREATE TABLE IF NOT EXISTS media_dedup_files(
 id INTEGER PRIMARY KEY AUTOINCREMENT,group_id INTEGER NOT NULL REFERENCES media_dedup_groups(id) ON DELETE CASCADE,
 path TEXT NOT NULL,aliases TEXT NOT NULL DEFAULT '[]',spellings TEXT NOT NULL DEFAULT '[]',size INTEGER NOT NULL,mod_ns INTEGER NOT NULL,
 download_refs INTEGER NOT NULL DEFAULT 0,asset_refs INTEGER NOT NULL DEFAULT 0,
 sample_download_id INTEGER NOT NULL DEFAULT 0,sample_tweet_id TEXT NOT NULL DEFAULT '',
 sample_username TEXT NOT NULL DEFAULT '',status TEXT NOT NULL DEFAULT 'present'
);
CREATE INDEX IF NOT EXISTS idx_media_dedup_files_group ON media_dedup_files(group_id);
CREATE INDEX IF NOT EXISTS idx_media_dedup_files_path ON media_dedup_files(path);
`)
	return err
}

// BeginDedupScan 幂等创建扫描行：分段任务被重新入队后会继续同一个扫描。
func (s *Store) BeginDedupScan(ctx context.Context, jobID int64, roots []string) (DedupScan, error) {
	raw, err := json.Marshal(roots)
	if err != nil {
		return DedupScan{}, err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO media_dedup_scans(job_id,status,phase,roots,started_at) VALUES(?,?,?,?,?)
ON CONFLICT(job_id) DO NOTHING`, jobID, DedupScanRunning, DedupPhaseListing, string(raw), time.Now().UTC()); err != nil {
		return DedupScan{}, err
	}
	return s.GetDedupScan(ctx, jobID)
}

func (s *Store) GetDedupScan(ctx context.Context, jobID int64) (DedupScan, error) {
	var scan DedupScan
	err := s.reader().GetContext(ctx, &scan, `SELECT * FROM media_dedup_scans WHERE job_id=?`, jobID)
	return scan, err
}

func (s *Store) LatestDedupScan(ctx context.Context) (*DedupScan, error) {
	var scan DedupScan
	err := s.reader().GetContext(ctx, &scan, `SELECT * FROM media_dedup_scans ORDER BY started_at DESC, job_id DESC LIMIT 1`)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &scan, nil
}

func (s *Store) UpdateDedupScanPhase(ctx context.Context, jobID int64, phase string, files, candidates int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media_dedup_scans SET phase=?,files=?,candidates=? WHERE job_id=?`, phase, files, candidates, jobID)
	return err
}

// failDedupScan 只更新失败/取消状态：已完成扫描的摘要保持不变。
func (s *Store) failDedupScan(ctx context.Context, jobID int64, status, message string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media_dedup_scans SET status=?,error=?,finished_at=? WHERE job_id=?`, status, message, time.Now().UTC(), jobID)
	return err
}

// FailDedupScan 标记扫描失败但保留已统计的进度，便于界面说明失败前扫描了多少文件。
func (s *Store) FailDedupScan(ctx context.Context, jobID int64, message string) error {
	return s.failDedupScan(ctx, jobID, DedupScanFailed, message)
}

// CancelDedupScan 由任务取消路径调用，避免扫描行永远停在 running。
func (s *Store) CancelDedupScan(ctx context.Context, jobID int64) {
	_ = s.failDedupScan(ctx, jobID, DedupScanCanceled, "扫描已取消")
}

func (s *Store) AddDedupCandidates(ctx context.Context, jobID int64, items []DedupCandidate) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PreparexContext(ctx, `INSERT INTO media_dedup_candidates(job_id,path,size,mod_ns) VALUES(?,?,?,?) ON CONFLICT(job_id,path) DO NOTHING`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, item := range items {
		if _, err := stmt.ExecContext(ctx, jobID, item.Path, item.Size, item.ModNS); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TrimDedupCandidates 丢弃大小唯一的文件：它们不可能有重复，无需读取内容。
func (s *Store) TrimDedupCandidates(ctx context.Context, jobID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM media_dedup_candidates WHERE job_id=? AND size NOT IN (
SELECT size FROM media_dedup_candidates WHERE job_id=? GROUP BY size HAVING COUNT(*)>1)`, jobID, jobID)
	return err
}

func (s *Store) ListDedupCandidates(ctx context.Context, jobID int64) ([]DedupCandidate, error) {
	items := []DedupCandidate{}
	err := s.reader().SelectContext(ctx, &items, `SELECT path,size,mod_ns,hash FROM media_dedup_candidates WHERE job_id=? ORDER BY path`, jobID)
	return items, err
}

func (s *Store) CountDedupCandidates(ctx context.Context, jobID int64) (int, error) {
	var count int
	err := s.reader().GetContext(ctx, &count, `SELECT COUNT(*) FROM media_dedup_candidates WHERE job_id=?`, jobID)
	return count, err
}

func (s *Store) ListUnhashedDedupCandidates(ctx context.Context, jobID int64, limit int) ([]DedupCandidate, error) {
	if limit <= 0 {
		limit = 200
	}
	items := []DedupCandidate{}
	err := s.reader().SelectContext(ctx, &items, `SELECT path,size,mod_ns,hash FROM media_dedup_candidates WHERE job_id=? AND hash='' ORDER BY size DESC,path LIMIT ?`, jobID, limit)
	return items, err
}

func (s *Store) SetDedupCandidateHashes(ctx context.Context, jobID int64, hashes map[string]string) error {
	if len(hashes) == 0 {
		return nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PreparexContext(ctx, `UPDATE media_dedup_candidates SET hash=? WHERE job_id=? AND path=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for path, hash := range hashes {
		if _, err := stmt.ExecContext(ctx, hash, jobID, path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteDedupCandidate(ctx context.Context, jobID int64, path string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM media_dedup_candidates WHERE job_id=? AND path=?`, jobID, path)
	return err
}

func (s *Store) ListDedupHashGroups(ctx context.Context, jobID int64) ([]DedupCandidate, error) {
	items := []DedupCandidate{}
	err := s.reader().SelectContext(ctx, &items, `
SELECT MIN(path) AS path,size,COUNT(*) AS mod_ns,hash FROM media_dedup_candidates
WHERE job_id=? AND hash<>'' GROUP BY hash,size HAVING COUNT(*)>1 ORDER BY size DESC,hash`, jobID)
	return items, err
}

func (s *Store) DedupCandidatesByHash(ctx context.Context, jobID int64, hash string) ([]DedupCandidate, error) {
	items := []DedupCandidate{}
	err := s.reader().SelectContext(ctx, &items, `SELECT path,size,mod_ns,hash FROM media_dedup_candidates WHERE job_id=? AND hash=? ORDER BY path`, jobID, hash)
	return items, err
}

func (s *Store) ClearDedupCandidates(ctx context.Context, jobID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM media_dedup_candidates WHERE job_id=?`, jobID)
	return err
}

// GetDedupFileHash 读取哈希缓存。调用方必须同时核对 size/mod_ns；任一变化都视为缓存失效。
func (s *Store) GetDedupFileHash(ctx context.Context, path string) (DedupCandidate, bool, error) {
	var item DedupCandidate
	err := s.reader().GetContext(ctx, &item, `SELECT path,size,mod_ns,hash FROM media_file_hashes WHERE path=?`, path)
	if errors.Is(err, sql.ErrNoRows) {
		return DedupCandidate{}, false, nil
	}
	return item, err == nil, err
}

// GetDedupFileHashes 批量读取多个路径的哈希缓存，避免扫描批次内 N+1 查询。
func (s *Store) GetDedupFileHashes(ctx context.Context, paths []string) (map[string]DedupCandidate, error) {
	result := make(map[string]DedupCandidate, len(paths))
	if len(paths) == 0 {
		return result, nil
	}
	const chunkSize = 400
	for start := 0; start < len(paths); start += chunkSize {
		end := min(start+chunkSize, len(paths))
		chunk := paths[start:end]
		args := make([]any, len(chunk))
		for i, p := range chunk {
			args[i] = p
		}
		var rows []DedupCandidate
		if err := s.reader().SelectContext(ctx, &rows, `SELECT path,size,mod_ns,hash FROM media_file_hashes WHERE path IN (`+dedupPlaceholders(len(chunk))+`)`, args...); err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.Path] = row
		}
	}
	return result, nil
}

func (s *Store) PutDedupFileHash(ctx context.Context, item DedupCandidate) error {
	return s.PutDedupFileHashes(ctx, []DedupCandidate{item})
}

// PutDedupFileHashes 批量写入哈希缓存：扫描一页候选只需一次事务，避免每个文件
// 一次提交把大媒体库的扫描拖慢。
func (s *Store) PutDedupFileHashes(ctx context.Context, items []DedupCandidate) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PreparexContext(ctx, `INSERT INTO media_file_hashes(path,size,mod_ns,hash,checked_at) VALUES(?,?,?,?,?)
ON CONFLICT(path) DO UPDATE SET size=excluded.size,mod_ns=excluded.mod_ns,hash=excluded.hash,checked_at=excluded.checked_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().UTC()
	for _, item := range items {
		if _, err := stmt.ExecContext(ctx, item.Path, item.Size, item.ModNS, item.Hash, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PruneDedupFileHashes 限制缓存条目数，避免长期运行后无限增长。
func (s *Store) PruneDedupFileHashes(ctx context.Context, keep int) error {
	if keep < 1000 {
		keep = 1000
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM media_file_hashes WHERE path IN (
SELECT path FROM media_file_hashes ORDER BY checked_at DESC LIMIT -1 OFFSET ?)`, keep)
	return err
}

// ReplaceDedupResults 用本次分组结果替换旧结果。分组阶段可重复执行（任务恢复时重跑），
// 因此先删除同一扫描的旧分组，保证不会出现重复条目。
func (s *Store) ReplaceDedupResults(ctx context.Context, jobID int64, drafts []DedupGroupDraft, scan DedupScan) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM media_dedup_groups WHERE job_id=?`, jobID); err != nil {
		return err
	}
	groupStmt, err := tx.PreparexContext(ctx, `
INSERT INTO media_dedup_groups(job_id,hash,size,kind,file_count,reclaimable_bytes,status,created_at)
VALUES(?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer groupStmt.Close()
	fileStmt, err := tx.PreparexContext(ctx, `
INSERT INTO media_dedup_files(group_id,path,aliases,spellings,size,mod_ns,download_refs,asset_refs,sample_download_id,sample_tweet_id,sample_username,status)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer fileStmt.Close()
	now := time.Now().UTC()
	for _, draft := range drafts {
		if len(draft.Files) < 2 {
			continue
		}
		aliases, err := json.Marshal([]string{})
		if err != nil {
			return err
		}
		reclaimable := draft.Size * int64(len(draft.Files)-1)
		result, err := groupStmt.ExecContext(ctx, jobID, draft.Hash, draft.Size, draft.Kind, len(draft.Files), reclaimable, DedupGroupPending, now)
		if err != nil {
			return err
		}
		groupID, err := result.LastInsertId()
		if err != nil {
			return err
		}
		emptyList := string(aliases)
		for _, file := range draft.Files {
			if file.Aliases == "" {
				file.Aliases = emptyList
			}
			if file.Spellings == "" {
				file.Spellings = emptyList
			}
			if _, err := fileStmt.ExecContext(ctx, groupID, file.Path, file.Aliases, file.Spellings, draft.Size, file.ModNS, file.DownloadRefs, file.AssetRefs, file.SampleDownloadID, file.SampleTweetID, file.SampleUsername, DedupFilePresent); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media_dedup_scans SET status=?,phase=?,files=?,candidates=?,groups=?,duplicate_files=?,reclaimable_bytes=?,finished_at=?,error='' WHERE job_id=?`,
		DedupScanCompleted, DedupPhaseDone, scan.Files, scan.Candidates, scan.Groups, scan.DuplicateFiles, scan.ReclaimableBytes, now, jobID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM media_dedup_candidates WHERE job_id=?`, jobID); err != nil {
		return err
	}
	return tx.Commit()
}

func dedupPlaceholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

// ListDedupGroups 返回分组及成员。openOnly 为 true 时只返回仍待处理（pending/planned）的组。
func (s *Store) ListDedupGroups(ctx context.Context, jobID int64, openOnly bool, limit, offset int) ([]DedupGroup, int, error) {
	where := `job_id=?`
	if openOnly {
		where += ` AND status IN ('pending','planned')`
	}
	var total int
	if err := s.reader().GetContext(ctx, &total, `SELECT COUNT(*) FROM media_dedup_groups WHERE `+where, jobID); err != nil {
		return nil, 0, err
	}
	groups := []DedupGroup{}
	if err := s.reader().SelectContext(ctx, &groups, `SELECT * FROM media_dedup_groups WHERE `+where+` ORDER BY reclaimable_bytes DESC,size DESC,id ASC LIMIT ? OFFSET ?`, jobID, limit, offset); err != nil {
		return nil, 0, err
	}
	if err := s.loadDedupFiles(ctx, groups); err != nil {
		return nil, 0, err
	}
	return groups, total, nil
}

// DedupGroupCounts 返回各状态的分组数，供界面显示"待处理/已解决"。
func (s *Store) DedupGroupCounts(ctx context.Context, jobID int64) (map[string]int, error) {
	type row struct {
		Status string `db:"status"`
		Count  int    `db:"count"`
	}
	rows := []row{}
	if err := s.reader().SelectContext(ctx, &rows, `SELECT status,COUNT(*) AS count FROM media_dedup_groups WHERE job_id=? GROUP BY status`, jobID); err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, item := range rows {
		counts[item.Status] = item.Count
	}
	return counts, nil
}

type sqlxContextSelector interface {
	SelectContext(ctx context.Context, dest any, query string, args ...any) error
}

func (s *Store) loadDedupFiles(ctx context.Context, groups []DedupGroup) error {
	return loadDedupFilesWith(ctx, s.reader(), groups)
}

func loadDedupFilesWith(ctx context.Context, q sqlxContextSelector, groups []DedupGroup) error {
	if len(groups) == 0 {
		return nil
	}
	ids := make([]any, len(groups))
	byID := make(map[int64]*DedupGroup, len(groups))
	for i := range groups {
		groups[i].Files = []DedupFile{}
		ids[i] = groups[i].ID
		byID[groups[i].ID] = &groups[i]
	}
	files := []DedupFile{}
	if err := q.SelectContext(ctx, &files, `SELECT * FROM media_dedup_files WHERE group_id IN (`+dedupPlaceholders(len(ids))+`) ORDER BY id`, ids...); err != nil {
		return err
	}
	for _, file := range files {
		if group := byID[file.GroupID]; group != nil {
			group.Files = append(group.Files, file)
		}
	}
	return nil
}

// PlannedDedupGroups 返回清理任务要处理的分组快照。
func (s *Store) PlannedDedupGroups(ctx context.Context, jobID int64, cleanupID ...int64) ([]DedupGroup, error) {
	groups := []DedupGroup{}
	query := `SELECT * FROM media_dedup_groups WHERE job_id=? AND status=?`
	args := []any{jobID, DedupGroupPlanned}
	if len(cleanupID) > 0 {
		query += " AND cleanup_job_id=?"
		args = append(args, cleanupID[0])
	}
	if err := s.reader().SelectContext(ctx, &groups, query+" ORDER BY reclaimable_bytes DESC,id ASC", args...); err != nil {
		return nil, err
	}
	if err := s.loadDedupFiles(ctx, groups); err != nil {
		return nil, err
	}
	return groups, nil
}

// ChooseDedupKeeper 选择保留的成员。strategy 为空或未知时按引用数优先。
// 引用多、资产托管、更旧的文件更适合作为保留副本：新记录继续指向它，
// 也更可能被媒体库现有条目直接引用。
func ChooseDedupKeeper(files []DedupFile, strategy, manualPath string) string {
	candidates := make([]DedupFile, 0, len(files))
	for _, file := range files {
		if file.Status == "" || file.Status == DedupFilePresent || file.Status == DedupFileKept {
			candidates = append(candidates, file)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	if manualPath != "" {
		manualPath = filepath.Clean(manualPath)
		for _, file := range candidates {
			for _, path := range file.AllPaths() {
				if filepath.Clean(path) == manualPath {
					return file.Path
				}
			}
		}
	}
	less := func(i, j int) bool { return dedupFileRank(candidates[i], candidates[j], strategy) }
	sort.SliceStable(candidates, func(i, j int) bool { return less(i, j) })
	return candidates[0].Path
}

func dedupFileRank(a, b DedupFile, strategy string) bool {
	switch strategy {
	case "oldest":
		if a.ModNS != b.ModNS {
			return a.ModNS < b.ModNS
		}
	case "newest":
		if a.ModNS != b.ModNS {
			return a.ModNS > b.ModNS
		}
	case "shortest":
		if len(a.Path) != len(b.Path) {
			return len(a.Path) < len(b.Path)
		}
	default: // referenced
		scoreA, scoreB := a.DownloadRefs*2+a.AssetRefs, b.DownloadRefs*2+b.AssetRefs
		if scoreA != scoreB {
			return scoreA > scoreB
		}
		if a.DownloadRefs != b.DownloadRefs {
			return a.DownloadRefs > b.DownloadRefs
		}
		if a.AssetRefs != b.AssetRefs {
			return a.AssetRefs > b.AssetRefs
		}
		if a.ModNS != b.ModNS {
			return a.ModNS < b.ModNS
		}
	}
	if len(a.Path) != len(b.Path) {
		return len(a.Path) < len(b.Path)
	}
	return a.Path < b.Path
}

// PlanDedupCleanup 把选中的分组标记为 planned 并记录保留路径。groupIDs 为空表示
// 所有待处理分组；manualKeep 以分组 ID 为键覆盖策略选择。
func (s *Store) PlanDedupCleanup(ctx context.Context, jobID int64, groupIDs []int64, strategy string, manualKeep map[int64]string) (int, int64, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	n, bytes, err := planDedupCleanup(ctx, tx, jobID, 0, groupIDs, strategy, manualKeep)
	if err != nil {
		return 0, 0, err
	}
	return n, bytes, tx.Commit()
}

func (s *Store) EnqueueDedupCleanup(ctx context.Context, scanID int64, title string, groupIDs []int64, strategy string, manualKeep map[int64]string) (Job, int, int64, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Job{}, 0, 0, err
	}
	defer tx.Rollback()
	draft := JobDraft{Kind: JobKindMediaDedup, Input: fmt.Sprintf("clean:%d", scanID), Title: title, Source: JobSourceManual}
	jobs, err := s.insertJobs(ctx, tx, []JobDraft{draft}, "排队中", time.Now().UTC(), true)
	if err != nil {
		return Job{}, 0, 0, err
	}
	if len(jobs) == 0 {
		return Job{}, 0, 0, &UserFacingError{Status: 409, Message: "同类去重任务已在队列中，请等待完成"}
	}
	n, bytes, err := planDedupCleanup(ctx, tx, scanID, jobs[0].ID, groupIDs, strategy, manualKeep)
	if err != nil {
		return Job{}, 0, 0, err
	}
	return jobs[0], n, bytes, tx.Commit()
}

func planDedupCleanup(ctx context.Context, tx *sqlx.Tx, jobID, cleanupID int64, groupIDs []int64, strategy string, manualKeep map[int64]string) (int, int64, error) {
	query := `SELECT * FROM media_dedup_groups WHERE job_id=? AND status IN ('pending','planned')`
	args := []any{jobID}
	if len(groupIDs) > 0 {
		query += ` AND id IN (` + dedupPlaceholders(len(groupIDs)) + `)`
		for _, id := range groupIDs {
			args = append(args, id)
		}
	}
	query += ` ORDER BY reclaimable_bytes DESC,id ASC`
	groups := []DedupGroup{}
	if err := tx.SelectContext(ctx, &groups, query, args...); err != nil {
		return 0, 0, err
	}
	if err := loadDedupFilesWith(ctx, tx, groups); err != nil {
		return 0, 0, err
	}
	planned, bytes := 0, int64(0)
	for _, group := range groups {
		keep := ChooseDedupKeeper(group.Files, strategy, manualKeep[group.ID])
		if keep == "" || len(group.Files) < 2 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE media_dedup_groups SET status=?,keep_path=?,cleanup_job_id=?,error='' WHERE id=?`, DedupGroupPlanned, keep, cleanupID, group.ID); err != nil {
			return 0, 0, err
		}
		planned++
		bytes += group.Size * int64(len(group.Files)-1)
	}
	if planned == 0 {
		return 0, 0, ErrValidation("没有可清理的重复分组")
	}
	return planned, bytes, nil
}

// DedupCleanup 描述一次单组清理。AllVictimPaths 含硬链接别名，DeletedPaths 只含
// 成员主路径（用于更新成员状态）；二者分开避免把别名误当成独立成员。
type DedupCleanup struct {
	GroupID        int64
	CleanupJobID   int64
	ScanJobID      int64
	KeepPath       string
	KeepMemberPath string
	KeepAssetID    string
	VictimAssetIDs []string
	AllVictimPaths []string
	KeepAliasPaths []string
	DeletedPaths   []string
	Size           int64
	Hash           string
	FreedBytes     int64
	Note           string
	// DeferPostActions 为 true 时在批量清理循环内跳过每组全量 RefreshDedupScanSummary
	// 与媒体库缓存失效（改为事务内增量扣减扫描摘要，由批量任务在让出/完成时统一刷新）。
	DeferPostActions bool
}

// ApplyDedupCleanup 在单个写事务中改写所有引用，再交给调用方删除文件。先提交数据库
// 再删文件：崩溃后最多留下一个无人引用的孤儿文件（下次扫描会重新发现），不会出现
// 记录指向已删除文件的情况。
func (s *Store) ApplyDedupCleanup(ctx context.Context, cleanup DedupCleanup) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if cleanup.CleanupJobID != 0 {
		var owned int
		if err := tx.GetContext(ctx, &owned, `SELECT COUNT(*) FROM media_dedup_groups g JOIN jobs j ON j.id=g.cleanup_job_id
WHERE g.id=? AND g.cleanup_job_id=? AND g.status='planned' AND j.status IN (`+activeJobStatusesSQL+`)`, cleanup.GroupID, cleanup.CleanupJobID); err != nil {
			return err
		}
		if owned != 1 {
			return ErrValidation("清理任务已取消或分组已重新规划")
		}
	}
	repoint := append(append([]string{}, cleanup.AllVictimPaths...), cleanup.KeepAliasPaths...)
	if len(repoint) > 0 {
		args := []any{cleanup.KeepPath, cleanup.Size, cleanup.Hash}
		for _, path := range repoint {
			args = append(args, path)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE downloads SET file_path=?,bytes=?,content_hash=? WHERE file_path IN (`+dedupPlaceholders(len(repoint))+`)`, args...); err != nil {
			return err
		}
	}
	for _, assetID := range cleanup.VictimAssetIDs {
		if assetID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE downloads SET file_path=?,bytes=?,content_hash=? WHERE id IN (SELECT download_id FROM download_assets WHERE asset_id=?)`, cleanup.KeepPath, cleanup.Size, cleanup.Hash, assetID); err != nil {
			return err
		}
		if cleanup.KeepAssetID != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE OR REPLACE download_assets SET asset_id=? WHERE asset_id=?`, cleanup.KeepAssetID, assetID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE OR REPLACE media_assets SET asset_id=? WHERE asset_id=?`, cleanup.KeepAssetID, assetID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM download_assets WHERE asset_id=?`, assetID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM media_assets WHERE asset_id=?`, assetID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM assets WHERE id=?`, assetID); err != nil {
			return err
		}
	}
	keepMemberPath := cleanup.KeepMemberPath
	if keepMemberPath == "" {
		keepMemberPath = cleanup.KeepPath
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media_dedup_files SET status=? WHERE group_id=? AND path=?`, DedupFileKept, cleanup.GroupID, keepMemberPath); err != nil {
		return err
	}
	for _, path := range cleanup.DeletedPaths {
		if _, err := tx.ExecContext(ctx, `UPDATE media_dedup_files SET status=? WHERE group_id=? AND path=?`, DedupFileDeleted, cleanup.GroupID, path); err != nil {
			return err
		}
	}
	var oldGroup struct {
		Status    string `db:"status"`
		FileCount int    `db:"file_count"`
		Size      int64  `db:"size"`
	}
	hasOldGroup := false
	if cleanup.ScanJobID != 0 {
		if err := tx.GetContext(ctx, &oldGroup, `SELECT status, file_count, size FROM media_dedup_groups WHERE id=?`, cleanup.GroupID); err == nil {
			hasOldGroup = true
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media_dedup_groups SET status=?,keep_path=?,freed_bytes=?,error=? WHERE id=?`,
		DedupGroupResolved, keepMemberPath, cleanup.FreedBytes, cleanup.Note, cleanup.GroupID); err != nil {
		return err
	}
	if cleanup.ScanJobID != 0 {
		if hasOldGroup && (oldGroup.Status == DedupGroupPending || oldGroup.Status == DedupGroupPlanned) {
			reclaimDelta := oldGroup.Size * int64(max(0, oldGroup.FileCount-1))
			if _, err := tx.ExecContext(ctx, `UPDATE media_dedup_scans SET
				freed_bytes = freed_bytes + ?,
				groups = MAX(0, groups - 1),
				duplicate_files = MAX(0, duplicate_files - ?),
				reclaimable_bytes = MAX(0, reclaimable_bytes - ?)
			WHERE job_id=?`, cleanup.FreedBytes, oldGroup.FileCount, reclaimDelta, cleanup.ScanJobID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE media_dedup_scans SET freed_bytes=freed_bytes+? WHERE job_id=?`, cleanup.FreedBytes, cleanup.ScanJobID); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if cleanup.DeferPostActions {
		return nil
	}
	s.invalidateLibraryDownloadsCache()
	return s.RefreshDedupScanSummary(ctx, cleanup.ScanJobID)
}

func (s *Store) MarkDedupGroupFailed(ctx context.Context, groupID, cleanupID int64, message string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media_dedup_groups SET status=?,error=? WHERE id=? AND cleanup_job_id=?`, DedupGroupFailed, message, groupID, cleanupID)
	return err
}

func (s *Store) MarkDedupGroupNote(ctx context.Context, groupID int64, note string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media_dedup_groups SET error=? WHERE id=?`, note, groupID)
	return err
}

func (s *Store) MarkDedupFileStatus(ctx context.Context, groupID, cleanupID int64, path, status string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media_dedup_files SET status=? WHERE group_id=? AND path=?
AND EXISTS (SELECT 1 FROM media_dedup_groups WHERE id=? AND cleanup_job_id=?)`, status, groupID, path, groupID, cleanupID)
	return err
}

func (s *Store) RefreshDedupScanSummary(ctx context.Context, jobID int64) error {
	if jobID == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE media_dedup_scans SET
 groups=(SELECT COUNT(*) FROM media_dedup_groups WHERE job_id=? AND status IN ('pending','planned')),
 duplicate_files=(SELECT COALESCE(SUM(file_count),0) FROM media_dedup_groups WHERE job_id=? AND status IN ('pending','planned')),
 reclaimable_bytes=(SELECT COALESCE(SUM(size*(file_count-1)),0) FROM media_dedup_groups WHERE job_id=? AND status IN ('pending','planned'))
WHERE job_id=?`, jobID, jobID, jobID, jobID)
	return err
}

// DedupDownloadRef 是去重扫描需要的下载引用摘要：引用计数与一个可跳转的样例。
type DedupDownloadRef struct {
	ID       int64  `db:"id"`
	TweetID  string `db:"tweet_id"`
	FilePath string `db:"file_path"`
	Username string `db:"username"`
}

func (s *Store) DedupDownloadRefs(ctx context.Context, paths []string) ([]DedupDownloadRef, error) {
	result := []DedupDownloadRef{}
	const chunkSize = 400
	for start := 0; start < len(paths); start += chunkSize {
		end := min(start+chunkSize, len(paths))
		chunk := paths[start:end]
		args := make([]any, len(chunk))
		for i, path := range chunk {
			args[i] = path
		}
		rows := []DedupDownloadRef{}
		if err := s.reader().SelectContext(ctx, &rows, `
SELECT d.id AS id,d.tweet_id AS tweet_id,d.file_path AS file_path,COALESCE(t.screen_name,'') AS username
FROM downloads d LEFT JOIN tweets t ON t.id=d.tweet_id
WHERE d.file_path IN (`+dedupPlaceholders(len(chunk))+`) ORDER BY d.id`, args...); err != nil {
			return nil, err
		}
		result = append(result, rows...)
	}
	return result, nil
}

// PruneDedupScans 只保留最近 keep 次扫描结果，避免分组表无限增长。
func (s *Store) PruneDedupScans(ctx context.Context, keep int) error {
	if keep < 1 {
		keep = 1
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM media_dedup_scans WHERE job_id NOT IN (
SELECT job_id FROM media_dedup_scans ORDER BY started_at DESC, job_id DESC LIMIT ?)
AND job_id NOT IN (SELECT DISTINCT job_id FROM media_dedup_groups WHERE status='planned')`, keep)
	return err
}

// LocalAsset 把资产解析到本地文件路径。S3 目标没有可扫描的本地路径，不在去重范围内。
type LocalAsset struct {
	Asset
	Path string
}

func (s *Store) LocalAssets(ctx context.Context) ([]LocalAsset, error) {
	result, _, err := resolveAssetsWith(ctx, s.reader(), `SELECT * FROM assets ORDER BY created_at,id`)
	return result, err
}

// resolveAssetsWith 按 query 选出资产行并解析到本地路径。S3 目标或找不到对应策略/目标
// 版本的资产无法在本地校验，放进 unresolved 由调用方按保守策略处理。
func resolveAssetsWith(ctx context.Context, q sqlxContextSelector, query string, args ...any) ([]LocalAsset, map[string]struct{}, error) {
	documents, err := loadStorageDocumentsWith(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	assets := []Asset{}
	if err := q.SelectContext(ctx, &assets, query, args...); err != nil {
		return nil, nil, err
	}
	result := make([]LocalAsset, 0, len(assets))
	unresolved := map[string]struct{}{}
	for _, asset := range assets {
		if path, ok := localAssetPath(documents, asset); ok {
			result = append(result, LocalAsset{Asset: asset, Path: path})
		} else {
			unresolved[asset.ID] = struct{}{}
		}
	}
	return result, unresolved, nil
}

func loadStorageDocumentsWith(ctx context.Context, q sqlxContextSelector) (map[int64]config.StorageDocument, error) {
	type versionRow struct {
		Version  int64  `db:"version"`
		Document string `db:"document"`
	}
	rows := []versionRow{}
	if err := q.SelectContext(ctx, &rows, `SELECT version,document FROM storage_versions ORDER BY version`); err != nil {
		return nil, err
	}
	documents := make(map[int64]config.StorageDocument, len(rows))
	for _, row := range rows {
		var document config.StorageDocument
		if err := json.Unmarshal([]byte(row.Document), &document); err != nil {
			return nil, err
		}
		document.Version = row.Version
		documents[row.Version] = document
	}
	return documents, nil
}

// localAssetPath 把资产解析到所属策略版本里本地/NAS 目标下的文件路径。
func localAssetPath(documents map[int64]config.StorageDocument, asset Asset) (string, bool) {
	for _, target := range documents[asset.PolicyVersion].Targets {
		if target.ID != asset.TargetID || target.Version != asset.TargetVersion {
			continue
		}
		if target.Type == "s3" || strings.TrimSpace(target.Root) == "" {
			return "", false
		}
		return filepath.Join(target.Root, filepath.FromSlash(asset.Key)), true
	}
	return "", false
}

// AllStorageTargetRoots 返回所有策略版本中的本地/NAS 目标根目录，用于扫描历史资产。
func (s *Store) AllStorageTargetRoots(ctx context.Context) ([]string, error) {
	type versionRow struct {
		Document string `db:"document"`
	}
	rows := []versionRow{}
	if err := s.reader().SelectContext(ctx, &rows, `SELECT document FROM storage_versions ORDER BY version`); err != nil {
		return nil, err
	}
	var roots []string
	seen := map[string]struct{}{}
	for _, row := range rows {
		var document config.StorageDocument
		if err := json.Unmarshal([]byte(row.Document), &document); err != nil {
			return nil, err
		}
		for _, target := range document.Targets {
			if target.Type == "s3" || strings.TrimSpace(target.Root) == "" {
				continue
			}
			root := filepath.Clean(target.Root)
			if _, exists := seen[root]; exists {
				continue
			}
			seen[root] = struct{}{}
			roots = append(roots, root)
		}
	}
	return roots, nil
}
