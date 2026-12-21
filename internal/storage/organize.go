package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// DeleteResult 汇报删除记录与关联物理文件的结果。
type DeleteResult struct {
	DeletedRecords int    `json:"deletedRecords"`
	DeletedFiles   int    `json:"deletedFiles"`
	SkippedFiles   int    `json:"skippedFiles"`
	DeletedTweetID string `json:"deletedTweetId,omitempty"`
}

// migrateOrganize 保留旧版标签与合集表结构，确保已有数据库升级/回滚时 schema 维持兼容。
// 标签与合集功能本身已移除，新代码不再读写这些表。
func (s *Store) migrateOrganize() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS tags (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE COLLATE NOCASE,
  color TEXT NOT NULL DEFAULT 'blue',
  created_at DATETIME NOT NULL
);
CREATE TABLE IF NOT EXISTS tweet_tags (
  tweet_id TEXT NOT NULL REFERENCES tweets(id) ON DELETE CASCADE,
  tag_id INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
  created_at DATETIME NOT NULL,
  PRIMARY KEY(tweet_id, tag_id)
);
CREATE INDEX IF NOT EXISTS idx_tweet_tags_tag ON tweet_tags(tag_id, tweet_id);
CREATE TABLE IF NOT EXISTS download_tags (
  download_id INTEGER NOT NULL REFERENCES downloads(id) ON DELETE CASCADE,
  tag_id INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
  created_at DATETIME NOT NULL,
  PRIMARY KEY(download_id, tag_id)
);
CREATE INDEX IF NOT EXISTS idx_download_tags_tag ON download_tags(tag_id, download_id);
CREATE TABLE IF NOT EXISTS collections (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE COLLATE NOCASE,
  description TEXT NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL
);
CREATE TABLE IF NOT EXISTS collection_items (
  collection_id INTEGER NOT NULL REFERENCES collections(id) ON DELETE CASCADE,
  item_type TEXT NOT NULL,
  item_id TEXT NOT NULL,
  created_at DATETIME NOT NULL,
  PRIMARY KEY(collection_id, item_type, item_id)
);
CREATE INDEX IF NOT EXISTS idx_collection_items_lookup ON collection_items(item_type, item_id);
CREATE TABLE IF NOT EXISTS library_hidden_files (
  file_path TEXT PRIMARY KEY
);
`)
	return err
}

func (s *Store) SetTweetStarred(ctx context.Context, tweetID string, starred bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tweets SET starred = ?, updated_at = ? WHERE id = ?`,
		starred, formatSortableTime(time.Now().UTC()), tweetID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound("推文未归档", sql.ErrNoRows)
	}
	return nil
}

func (s *Store) SetDownloadStarred(ctx context.Context, downloadID int64, starred bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE downloads SET starred = ? WHERE id = ?`, starred, downloadID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound("媒体记录不存在", sql.ErrNoRows)
	}
	s.markLibraryDownloadsCacheStale()
	return nil
}

const deleteChunkSize = 500

// DeleteDownloads 删除指定的下载记录，并在 deleteFiles=true 时安全清理不再被其他记录引用的本地文件。
func (s *Store) DeleteDownloads(ctx context.Context, ids []int64, deleteFiles bool) (DeleteResult, error) {
	if len(ids) == 0 {
		return DeleteResult{}, nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return DeleteResult{}, err
	}
	defer tx.Rollback()
	result, safeToRemove, err := deleteDownloadsTx(ctx, tx, ids, deleteFiles)
	if err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	s.removeDeletedDownloadFiles(ctx, safeToRemove, &result)
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

// DeleteLibraryDownload 删除一条媒体库下载，可同时删除关联推文归档。
func (s *Store) DeleteLibraryDownload(ctx context.Context, id int64, deleteFiles, deleteTweet bool) (DeleteResult, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return DeleteResult{}, err
	}
	defer tx.Rollback()
	var tweetID string
	if deleteTweet {
		if err := tx.GetContext(ctx, &tweetID, `SELECT t.id FROM downloads d JOIN tweets t ON t.id = d.tweet_id WHERE d.id = ? AND d.tweet_id <> ''`, id); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return DeleteResult{}, err
		}
	}
	result, safeToRemove, err := deleteDownloadsTx(ctx, tx, []int64{id}, deleteFiles)
	if err != nil {
		return DeleteResult{}, err
	}
	if tweetID != "" && result.DeletedRecords > 0 {
		deleted, err := deleteTweetsTx(ctx, tx, []string{tweetID})
		if err != nil {
			return DeleteResult{}, err
		}
		if deleted > 0 {
			result.DeletedTweetID = tweetID
		}
	}
	if err := tx.Commit(); err != nil {
		return DeleteResult{}, err
	}
	if result.DeletedTweetID != "" {
		s.invalidateTweetAuthorsCache()
		s.invalidateTweetSummaryCache()
	}
	s.removeDeletedDownloadFiles(ctx, safeToRemove, &result)
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

// deleteDownloadsTx 在调用方事务内删除下载记录，返回提交后可安全删除的本地文件。
// 文件必须等事务提交成功后再删：回滚时记录仍在，文件也必须还在。
func deleteDownloadsTx(ctx context.Context, tx *sqlx.Tx, ids []int64, deleteFiles bool) (DeleteResult, []string, error) {
	result := DeleteResult{}
	pathSet := map[string]bool{}
	var paths []string
	for start := 0; start < len(ids); start += deleteChunkSize {
		chunk := ids[start:min(start+deleteChunkSize, len(ids))]
		idArgs := make([]any, len(chunk))
		for i, id := range chunk {
			idArgs[i] = id
		}
		ph := sqlPlaceholders(len(chunk))

		var chunkPaths []string
		if err := tx.SelectContext(ctx, &chunkPaths, `SELECT DISTINCT file_path FROM downloads WHERE id IN (`+ph+`) AND file_path <> ''`, idArgs...); err != nil {
			return result, nil, err
		}
		for _, p := range chunkPaths {
			if !pathSet[p] {
				pathSet[p] = true
				paths = append(paths, p)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM download_assets WHERE download_id IN (`+ph+`)`, idArgs...); err != nil {
			return result, nil, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM downloads WHERE id IN (`+ph+`)`, idArgs...)
		if err != nil {
			return result, nil, err
		}
		if n, err := res.RowsAffected(); err == nil {
			result.DeletedRecords += int(n)
		}
	}

	// 只删除已无任何其他下载记录引用的本地文件，避免误删跨推文去重共享的实体文件。
	safeToRemove := []string{}
	if len(paths) > 0 {
		stillReferenced := make(map[string]bool, len(paths))
		for start := 0; start < len(paths); start += deleteChunkSize {
			chunk := paths[start:min(start+deleteChunkSize, len(paths))]
			pArgs := make([]any, len(chunk))
			for i, p := range chunk {
				pArgs[i] = p
			}
			var refPaths []string
			if err := tx.SelectContext(ctx, &refPaths, `SELECT file_path FROM downloads WHERE file_path IN (`+sqlPlaceholders(len(chunk))+`) GROUP BY file_path`, pArgs...); err != nil {
				return result, nil, err
			}
			for _, rp := range refPaths {
				stillReferenced[rp] = true
			}
		}
		if !deleteFiles {
			for _, p := range paths {
				if stillReferenced[p] || !filepath.IsAbs(p) || strings.HasPrefix(p, "asset:") || !IsLibraryMediaPath(p) {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO library_hidden_files(file_path) VALUES (?)`, filepath.Clean(p)); err != nil {
					return result, nil, err
				}
			}
			return result, safeToRemove, nil
		}
		// 历史迁移或跨记录复用后，其他记录可能只通过 download_assets 关联到同一本地文件，
		// file_path 指向别处；这类共享文件同样不能删。
		documents, err := loadStorageDocumentsWith(ctx, tx)
		if err != nil {
			return result, nil, err
		}
		for _, p := range paths {
			if !stillReferenced[p] {
				linked, err := assetPathReferencedWith(ctx, tx, documents, p, true)
				if err != nil {
					return result, nil, err
				}
				if linked {
					stillReferenced[p] = true
				}
			}
			if !stillReferenced[p] {
				safeToRemove = append(safeToRemove, p)
			} else {
				result.SkippedFiles++
			}
		}
	}
	return result, safeToRemove, nil
}

type openDeleteRoot struct {
	absRoot string
	dir     *os.Root
}

func openDeleteRoots(roots []string) []openDeleteRoot {
	opened := make([]openDeleteRoot, 0, len(roots))
	seen := make(map[string]struct{}, len(roots))
	for _, root := range roots {
		trimmed := strings.TrimSpace(root)
		if trimmed == "" {
			continue
		}
		absRoot, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		absRoot = filepath.Clean(absRoot)
		if _, dup := seen[absRoot]; dup {
			continue
		}
		seen[absRoot] = struct{}{}
		dir, err := os.OpenRoot(absRoot)
		if err != nil {
			continue
		}
		opened = append(opened, openDeleteRoot{absRoot: absRoot, dir: dir})
	}
	return opened
}

func removeFileWithinOpenRoots(target string, roots []openDeleteRoot) (removed bool, notExist bool) {
	if strings.TrimSpace(target) == "" || len(roots) == 0 {
		return false, false
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return false, false
	}
	absTarget = filepath.Clean(absTarget)
	for _, root := range roots {
		rel, err := filepath.Rel(root.absRoot, absTarget)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		removeErr := root.dir.Remove(rel)
		if removeErr == nil {
			return true, false
		}
		if errors.Is(removeErr, os.ErrNotExist) {
			return false, true
		}
		return false, false
	}
	return false, false
}

// removeDeletedDownloadFiles 删除已提交事务确认无人引用的本地文件及其 JSON sidecar、
// 视频海报（.preview.jpg）。
func (s *Store) removeDeletedDownloadFiles(ctx context.Context, paths []string, result *DeleteResult) {
	if len(paths) == 0 {
		return
	}
	roots, err := s.DownloadRoots(ctx)
	if err != nil {
		result.SkippedFiles += len(paths)
		return
	}
	opened := openDeleteRoots(roots)
	defer func() {
		for _, root := range opened {
			_ = root.dir.Close()
		}
	}()
	for _, p := range paths {
		removed, notExist := removeFileWithinOpenRoots(p, opened)
		if removed {
			result.DeletedFiles++
		} else {
			result.SkippedFiles++
		}
		if removed || notExist {
			// 同步清理伴随 JSON sidecar 与视频海报（即使主文件已不存在）。
			_, _ = removeFileWithinOpenRoots(p+".json", opened)
			_, _ = removeFileWithinOpenRoots(p+videoPosterSuffix, opened)
		}
	}
}

// DeleteTweets 删除归档推文及其关联索引；当 deleteFiles=true 时同时删除其关联的下载记录和无共享引用的本地文件。
func (s *Store) DeleteTweets(ctx context.Context, tweetIDs []string, deleteFiles bool) (DeleteResult, error) {
	result := DeleteResult{}
	clean := make([]string, 0, len(tweetIDs))
	seen := map[string]bool{}
	for _, raw := range tweetIDs {
		id := strings.TrimSpace(raw)
		if id != "" && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return result, nil
	}

	// 下载记录与推文在同一事务中删除，文件等提交成功后再清理：任一步失败都整体回滚，
	// 不会出现推文还在、媒体记录和文件却已删除的半完成状态。
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var safeToRemove []string
	if deleteFiles {
		var downloadIDs []int64
		for start := 0; start < len(clean); start += deleteChunkSize {
			chunk := clean[start:min(start+deleteChunkSize, len(clean))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			ph := sqlPlaceholders(len(chunk))
			var chunkDownloadIDs []int64
			if err := tx.SelectContext(ctx, &chunkDownloadIDs, `SELECT id FROM downloads WHERE tweet_id IN (`+ph+`) AND tweet_id <> ''`, args...); err != nil {
				return result, err
			}
			downloadIDs = append(downloadIDs, chunkDownloadIDs...)
		}
		if len(downloadIDs) > 0 {
			dlRes, paths, err := deleteDownloadsTx(ctx, tx, downloadIDs, true)
			if err != nil {
				return result, err
			}
			result.SkippedFiles += dlRes.SkippedFiles
			safeToRemove = paths
		}
	}

	result.DeletedRecords, err = deleteTweetsTx(ctx, tx, clean)
	if err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	s.invalidateTweetAuthorsCache()
	s.invalidateTweetSummaryCache()
	s.removeDeletedDownloadFiles(ctx, safeToRemove, &result)
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

func deleteTweetsTx(ctx context.Context, tx *sqlx.Tx, ids []string) (int, error) {
	deleted := 0
	for start := 0; start < len(ids); start += deleteChunkSize {
		chunk := ids[start:min(start+deleteChunkSize, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		ph := sqlPlaceholders(len(chunk))
		var rowIDs []int64
		if err := tx.SelectContext(ctx, &rowIDs, `SELECT rowid FROM tweets WHERE id IN (`+ph+`)`, args...); err != nil {
			return deleted, err
		}
		for _, stmt := range []string{
			`DELETE FROM tweet_relations WHERE tweet_id IN (` + ph + `)`,
			`DELETE FROM tweet_relations WHERE related_id IN (` + ph + `)`,
			`DELETE FROM tweet_jobs WHERE tweet_id IN (` + ph + `)`,
			`DELETE FROM tweet_media WHERE tweet_id IN (` + ph + `)`,
			`DELETE FROM media_context WHERE tweet_id IN (` + ph + `)`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
				return deleted, err
			}
		}
		if len(rowIDs) > 0 {
			rowArgs := make([]any, len(rowIDs))
			for i, rid := range rowIDs {
				rowArgs[i] = rid
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM tweets_fts WHERE rowid IN (`+sqlPlaceholders(len(rowIDs))+`)`, rowArgs...); err != nil {
				return deleted, err
			}
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM tweets WHERE id IN (`+ph+`)`, args...)
		if err != nil {
			return deleted, err
		}
		if n, err := res.RowsAffected(); err == nil {
			deleted += int(n)
		}
	}
	return deleted, nil
}

// DeleteTweetsByFilter 删除所有命中筛选条件的归档推文；deleteFiles=true 时同步删除关联下载记录与无共享引用的本地文件。
func (s *Store) DeleteTweetsByFilter(ctx context.Context, filter TweetFilter, deleteFiles bool) (DeleteResult, error) {
	clause, args, _ := s.buildTweetWhere(ctx, filter)
	var ids []string
	if err := s.reader().SelectContext(ctx, &ids, `SELECT t.id FROM tweets t WHERE `+clause, args...); err != nil {
		return DeleteResult{}, err
	}
	if len(ids) == 0 {
		return DeleteResult{}, nil
	}
	return s.DeleteTweets(ctx, ids, deleteFiles)
}

// removeFileWithinRoots 仅在路径严格位于可信下载根内时删除文件，防止路径穿越删除系统文件。
func removeFileWithinRoots(target string, roots []string) bool {
	if strings.TrimSpace(target) == "" || len(roots) == 0 {
		return false
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	absTarget = filepath.Clean(absTarget)
	for _, root := range roots {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		absRoot = filepath.Clean(absRoot)
		rel, err := filepath.Rel(absRoot, absTarget)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		dir, err := os.OpenRoot(absRoot)
		if err != nil {
			continue
		}
		err = dir.Remove(rel)
		_ = dir.Close()
		return err == nil
	}
	return false
}
