package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/jmoiron/sqlx"
)

// DeleteResult 汇报删除记录与关联物理文件的结果。
type DeleteResult struct {
	DeletedRecords     int     `json:"deletedRecords"`
	DeletedFiles       int     `json:"deletedFiles"`
	SkippedFiles       int     `json:"skippedFiles"`
	DeletedTweetID     string  `json:"deletedTweetId,omitempty"`
	DeletedDownloadIDs []int64 `json:"-"`
}

type deletedRemoteAsset struct {
	id            string
	targetID      string
	targetVersion int64
	target        config.StorageTarget
	key           string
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

// DeleteDownloads 删除指定的下载记录，并在 deleteFiles=true 时安全清理不再被其他记录引用的本地文件与远端资产。
func (s *Store) DeleteDownloads(ctx context.Context, ids []int64, deleteFiles bool) (DeleteResult, error) {
	if len(ids) == 0 {
		return DeleteResult{}, nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return DeleteResult{}, err
	}
	defer tx.Rollback()
	result, safeToRemove, remoteAssets, err := deleteDownloadsTx(ctx, tx, ids, deleteFiles)
	if err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	s.removeDeletedDownloadFiles(ctx, safeToRemove, &result)
	s.removeDeletedRemoteAssets(ctx, remoteAssets, &result)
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
	result, safeToRemove, remoteAssets, err := deleteDownloadsTx(ctx, tx, []int64{id}, deleteFiles)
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
	s.removeDeletedRemoteAssets(ctx, remoteAssets, &result)
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

func assetIDFromFilePath(filePath string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(filePath), "asset:")
	if !ok || rest == "" {
		return ""
	}
	if idx := strings.IndexByte(rest, '/'); idx >= 0 {
		return rest[:idx]
	}
	return rest
}

// deleteDownloadsTx 在调用方事务内删除下载记录，返回提交后可安全删除的本地文件与远端资产。
// 文件与远端对象必须等事务提交成功后再删：回滚时记录仍在，物理资源也必须还在。
func deleteDownloadsTx(ctx context.Context, tx *sqlx.Tx, ids []int64, deleteFiles bool) (DeleteResult, []string, []deletedRemoteAsset, error) {
	result := DeleteResult{}
	pathSet := map[string]bool{}
	var paths []string
	assetPathRefIDs := map[string]bool{}
	candidateAssetSet := map[string]bool{}
	var candidateAssetIDs []string
	addCandidateAsset := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || candidateAssetSet[id] {
			return
		}
		candidateAssetSet[id] = true
		candidateAssetIDs = append(candidateAssetIDs, id)
	}
	for start := 0; start < len(ids); start += deleteChunkSize {
		chunk := ids[start:min(start+deleteChunkSize, len(ids))]
		idArgs := make([]any, len(chunk))
		for i, id := range chunk {
			idArgs[i] = id
		}
		ph := sqlPlaceholders(len(chunk))

		var chunkPaths []string
		if err := tx.SelectContext(ctx, &chunkPaths, `SELECT DISTINCT file_path FROM downloads WHERE id IN (`+ph+`) AND file_path <> ''`, idArgs...); err != nil {
			return result, nil, nil, err
		}
		for _, p := range chunkPaths {
			if !pathSet[p] {
				pathSet[p] = true
				paths = append(paths, p)
			}
			if aid := assetIDFromFilePath(p); aid != "" {
				assetPathRefIDs[aid] = true
				addCandidateAsset(aid)
			}
		}
		var chunkAssetIDs []string
		if err := tx.SelectContext(ctx, &chunkAssetIDs, `SELECT DISTINCT asset_id FROM download_assets WHERE download_id IN (`+ph+`)`, idArgs...); err != nil {
			return result, nil, nil, err
		}
		for _, aid := range chunkAssetIDs {
			addCandidateAsset(aid)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM download_assets WHERE download_id IN (`+ph+`)`, idArgs...); err != nil {
			return result, nil, nil, err
		}
		var deletedIDs []int64
		if err := tx.SelectContext(ctx, &deletedIDs, `DELETE FROM downloads WHERE id IN (`+ph+`) RETURNING id`, idArgs...); err != nil {
			return result, nil, nil, err
		}
		result.DeletedDownloadIDs = append(result.DeletedDownloadIDs, deletedIDs...)
		result.DeletedRecords += len(deletedIDs)
	}

	var documents map[int64]config.StorageDocument
	var aliases []cleanupRootAlias
	loadDocsAndAliases := func() error {
		if documents != nil {
			return nil
		}
		var err error
		documents, err = loadStorageDocumentsWith(ctx, tx)
		if err != nil {
			return err
		}
		aliases = collectReferenceRootAliases(ctx, tx, documents, nil)
		return nil
	}

	var remoteAssets []deletedRemoteAsset
	var assetLocalPaths []string
	if deleteFiles && len(candidateAssetIDs) > 0 {
		stillLinked := make(map[string]bool)
		for start := 0; start < len(candidateAssetIDs); start += deleteChunkSize {
			chunk := candidateAssetIDs[start:min(start+deleteChunkSize, len(candidateAssetIDs))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			var linked []string
			if err := tx.SelectContext(ctx, &linked, `SELECT DISTINCT asset_id FROM download_assets WHERE asset_id IN (`+sqlPlaceholders(len(chunk))+`)`, args...); err != nil {
				return result, nil, nil, err
			}
			for _, id := range linked {
				stillLinked[id] = true
			}
		}
		unreferencedIDs := make([]string, 0, len(candidateAssetIDs))
		for _, id := range candidateAssetIDs {
			if !stillLinked[id] {
				// Also check if another remaining download references "asset:<id>/..." via file_path.
				var pathRef bool
				if err := tx.GetContext(ctx, &pathRef, `SELECT EXISTS(SELECT 1 FROM downloads WHERE file_path = ? OR file_path LIKE ?)`, "asset:"+id, "asset:"+id+"/%"); err != nil {
					return result, nil, nil, err
				}
				if pathRef {
					stillLinked[id] = true
					continue
				}
				unreferencedIDs = append(unreferencedIDs, id)
			}
		}
		if len(unreferencedIDs) > 0 {
			if err := loadDocsAndAliases(); err != nil {
				return result, nil, nil, err
			}
			targetIdx := newCleanupTargetIndex(documents)
			type assetMetaRow struct {
				ID            string `db:"id"`
				PolicyVersion int64  `db:"policy_version"`
				TargetID      string `db:"target_id"`
				TargetVersion int64  `db:"target_version"`
				ObjectKey     string `db:"object_key"`
			}
			var metaRows []assetMetaRow
			for start := 0; start < len(unreferencedIDs); start += deleteChunkSize {
				chunk := unreferencedIDs[start:min(start+deleteChunkSize, len(unreferencedIDs))]
				args := make([]any, len(chunk))
				for i, id := range chunk {
					args[i] = id
				}
				ph := sqlPlaceholders(len(chunk))
				var rows []assetMetaRow
				if err := tx.SelectContext(ctx, &rows, `SELECT id, policy_version, target_id, target_version, object_key FROM assets WHERE id IN (`+ph+`)`, args...); err != nil {
					return result, nil, nil, err
				}
				metaRows = append(metaRows, rows...)
				if _, err := tx.ExecContext(ctx, `DELETE FROM media_assets WHERE asset_id IN (`+ph+`)`, args...); err != nil {
					return result, nil, nil, err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM assets WHERE id IN (`+ph+`)`, args...); err != nil {
					return result, nil, nil, err
				}
			}
			for _, row := range metaRows {
				target, ok := targetIdx.resolve(row.PolicyVersion, row.TargetID, row.TargetVersion)
				if !ok {
					continue
				}
				if target.Type == "s3" {
					remoteAssets = append(remoteAssets, deletedRemoteAsset{
						id:            row.ID,
						targetID:      row.TargetID,
						targetVersion: row.TargetVersion,
						target:        target,
						key:           row.ObjectKey,
					})
				} else if assetPathRefIDs[row.ID] && (target.Type == "local" || target.Type == "nas") && strings.TrimSpace(target.Root) != "" && strings.TrimSpace(row.ObjectKey) != "" {
					ca := &cleanupAsset{
						ID:        row.ID,
						Key:       row.ObjectKey,
						Target:    target,
						HasTarget: true,
					}
					if lp := ca.localPath(); lp != "" {
						assetLocalPaths = append(assetLocalPaths, lp)
					}
				}
			}
		}
	}

	// 只删除已无任何其他下载记录引用的本地文件，避免误删跨推文去重共享的实体文件（含软链接别名）。
	localCandidates := make([]string, 0, len(paths)+len(assetLocalPaths))
	localSeen := make(map[string]bool, len(paths)+len(assetLocalPaths))
	for _, p := range paths {
		if strings.HasPrefix(p, "asset:") {
			continue
		}
		if !localSeen[p] {
			localSeen[p] = true
			localCandidates = append(localCandidates, p)
		}
	}
	for _, p := range assetLocalPaths {
		if !localSeen[p] {
			localSeen[p] = true
			localCandidates = append(localCandidates, p)
		}
	}

	safeToRemove := []string{}
	if len(localCandidates) > 0 {
		if err := loadDocsAndAliases(); err != nil {
			return result, nil, nil, err
		}
		expandedByPath := make(map[string][]string, len(localCandidates))
		allQueryPaths := make([]string, 0, len(localCandidates))
		allQuerySeen := make(map[string]bool, len(localCandidates))
		for _, p := range localCandidates {
			cands := expandPathCandidates(p, aliases)
			expandedByPath[p] = cands
			for _, c := range cands {
				if !allQuerySeen[c] {
					allQuerySeen[c] = true
					allQueryPaths = append(allQueryPaths, c)
				}
			}
		}
		refSet := make(map[string]bool)
		for start := 0; start < len(allQueryPaths); start += deleteChunkSize {
			chunk := allQueryPaths[start:min(start+deleteChunkSize, len(allQueryPaths))]
			pArgs := make([]any, len(chunk))
			for i, p := range chunk {
				pArgs[i] = p
			}
			var refPaths []string
			if err := tx.SelectContext(ctx, &refPaths, `SELECT file_path FROM downloads WHERE file_path IN (`+sqlPlaceholders(len(chunk))+`) GROUP BY file_path`, pArgs...); err != nil {
				return result, nil, nil, err
			}
			for _, rp := range refPaths {
				refSet[rp] = true
			}
		}
		isReferenced := func(p string) (bool, error) {
			for _, c := range expandedByPath[p] {
				if refSet[c] {
					return true, nil
				}
			}
			for _, c := range expandedByPath[p] {
				linked, err := assetPathReferencedWith(ctx, tx, documents, c, true)
				if err != nil {
					return false, err
				}
				if linked {
					return true, nil
				}
			}
			return false, nil
		}
		if !deleteFiles {
			for _, p := range localCandidates {
				if !filepath.IsAbs(p) || !IsLibraryMediaPath(p) {
					continue
				}
				ref, err := isReferenced(p)
				if err != nil {
					return result, nil, nil, err
				}
				if ref {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO library_hidden_files(file_path) VALUES (?)`, filepath.Clean(p)); err != nil {
					return result, nil, nil, err
				}
			}
			return result, safeToRemove, nil, nil
		}
		for _, p := range localCandidates {
			ref, err := isReferenced(p)
			if err != nil {
				return result, nil, nil, err
			}
			if !ref {
				safeToRemove = append(safeToRemove, p)
			} else {
				result.SkippedFiles++
			}
		}
	}
	return result, safeToRemove, remoteAssets, nil
}

type openDeleteRoot struct {
	absRoot string
	dir     *os.Root
}

func openDeleteRoots(roots []string) []openDeleteRoot {
	cleanRoots := make([]string, 0, len(roots))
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
		cleanRoots = append(cleanRoots, absRoot)
	}
	sort.SliceStable(cleanRoots, func(i, j int) bool { return len(cleanRoots[i]) > len(cleanRoots[j]) })
	opened := make([]openDeleteRoot, 0, len(cleanRoots))
	for _, absRoot := range cleanRoots {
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
	sawNotExist := false
	for _, root := range roots {
		rel, err := filepath.Rel(root.absRoot, absTarget)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		info, statErr := root.dir.Lstat(rel)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				sawNotExist = true
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		removeErr := root.dir.Remove(rel)
		if removeErr == nil {
			return true, false
		}
		if errors.Is(removeErr, os.ErrNotExist) {
			sawNotExist = true
		}
		continue
	}
	return false, sawNotExist
}

// removeDeletedDownloadFiles 删除已提交事务确认无人引用的本地文件及其 JSON sidecar、
// 视频海报（.preview.jpg）。提交后删除前再次核验引用，防止与并发新下载竞争误删。
func (s *Store) removeDeletedDownloadFiles(ctx context.Context, paths []string, result *DeleteResult) {
	if len(paths) == 0 {
		return
	}
	roots, err := s.DownloadRoots(ctx)
	if err != nil {
		result.SkippedFiles += len(paths)
		return
	}
	documents, docErr := s.loadStorageDocuments(ctx, s.reader())
	if docErr != nil {
		result.SkippedFiles += len(paths)
		return
	}
	aliases := collectReferenceRootAliases(ctx, s.reader(), documents, roots)
	opened := openDeleteRoots(roots)
	defer func() {
		for _, root := range opened {
			_ = root.dir.Close()
		}
	}()
	for _, p := range paths {
		if referenced, refErr := pathStillReferencedWithAliases(ctx, s.reader(), documents, aliases, p); refErr != nil || referenced {
			result.SkippedFiles++
			continue
		}
		removed, notExist := removeFileWithinOpenRoots(p, opened)
		if removed {
			result.DeletedFiles++
		} else {
			result.SkippedFiles++
		}
		if removed || notExist {
			// 同步清理伴随 JSON sidecar 与视频海报（清理前核验无人引用）。
			for _, sidecar := range []string{p + ".json", p + videoPosterSuffix} {
				if sideRef, sideErr := pathStillReferencedWithAliases(ctx, s.reader(), documents, aliases, sidecar); sideErr == nil && !sideRef {
					_, _ = removeFileWithinOpenRoots(sidecar, opened)
				}
			}
		}
	}
}

func (s *Store) removeDeletedRemoteAssets(ctx context.Context, assets []deletedRemoteAsset, result *DeleteResult) {
	if len(assets) == 0 {
		return
	}
	for _, item := range assets {
		var refCount int
		if err := s.reader().GetContext(ctx, &refCount, `SELECT COUNT(*) FROM assets WHERE id = ? OR (target_id = ? AND target_version = ? AND object_key = ?)`,
			item.id, item.targetID, item.targetVersion, item.key); err != nil || refCount > 0 {
			result.SkippedFiles++
			continue
		}
		if err := s.reader().GetContext(ctx, &refCount, `SELECT COUNT(*) FROM download_assets WHERE asset_id = ?`, item.id); err != nil || refCount > 0 {
			result.SkippedFiles++
			continue
		}
		if err := filestore.RemoveAsset(ctx, item.target, item.key); err != nil {
			result.SkippedFiles++
			continue
		}
		result.DeletedFiles++
	}
}

// DeleteTweets 删除归档推文及其关联索引；当 deleteFiles=true 时同时删除其关联的下载记录和无共享引用的本地文件与远端资产。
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
	var remoteAssets []deletedRemoteAsset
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
			dlRes, paths, remotes, err := deleteDownloadsTx(ctx, tx, downloadIDs, true)
			if err != nil {
				return result, err
			}
			result.SkippedFiles += dlRes.SkippedFiles
			result.DeletedDownloadIDs = dlRes.DeletedDownloadIDs
			safeToRemove = paths
			remoteAssets = remotes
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
	s.removeDeletedRemoteAssets(ctx, remoteAssets, &result)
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

// removeFileWithinRoots 仅在路径严格位于可信下载根内时删除普通文件，防止路径穿越或误删软链接/目录。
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
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		dir, err := os.OpenRoot(absRoot)
		if err != nil {
			continue
		}
		info, statErr := dir.Lstat(rel)
		if statErr != nil || !info.Mode().IsRegular() {
			_ = dir.Close()
			continue
		}
		removeErr := dir.Remove(rel)
		_ = dir.Close()
		if removeErr == nil {
			return true
		}
	}
	return false
}
