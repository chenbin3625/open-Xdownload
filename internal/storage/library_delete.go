package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

// DeleteLibraryItems 删除媒体库卡片。同一文件路径可能对应多条下载记录，未登记文件则由路径标识。
func (s *Store) DeleteLibraryItems(ctx context.Context, ids []int64, orphanPaths []string, deleteFiles bool) (DeleteResult, error) {
	var result DeleteResult
	var root string
	localPaths := make(map[string]struct{}, len(orphanPaths))
	if len(orphanPaths) > 0 {
		cfg, err := s.GetConfig(ctx)
		if err != nil {
			return result, err
		}
		if cfg.StorageType != config.StorageLocal || cfg.DownloadDir == "" {
			return result, ErrValidation("未登记媒体必须位于当前下载目录")
		}
		root, err = filepath.Abs(cfg.DownloadDir)
		if err != nil {
			return result, err
		}
		for _, path := range orphanPaths {
			path = filepath.Clean(path)
			rel, err := filepath.Rel(root, path)
			if err != nil || !filepath.IsAbs(path) || !filepath.IsLocal(rel) || rel == "." || !IsLibraryMediaPath(path) {
				return result, ErrValidation("未登记媒体必须位于当前下载目录")
			}
			localPaths[path] = struct{}{}
		}
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var downloadIDs []int64
	if len(ids) > 0 {
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		var downloads []struct {
			ID   int64  `db:"id"`
			Path string `db:"file_path"`
		}
		if err := tx.SelectContext(ctx, &downloads, `
WITH selected AS (SELECT id, file_path FROM downloads WHERE id IN (`+sqlPlaceholders(len(args))+`))
SELECT id, file_path FROM selected WHERE file_path = ''
UNION ALL
SELECT id, file_path FROM downloads WHERE file_path IN (SELECT file_path FROM selected WHERE file_path <> '')`, args...); err != nil {
			return result, err
		}
		downloadIDs = make([]int64, 0, len(downloads))
		for _, download := range downloads {
			downloadIDs = append(downloadIDs, download.ID)
			if !deleteFiles && IsLibraryMediaPath(download.Path) {
				if path, err := filepath.Abs(download.Path); err == nil {
					localPaths[path] = struct{}{}
				}
			}
		}
	}
	result, safeToRemove, err := deleteDownloadsTx(ctx, tx, downloadIDs, deleteFiles)
	if err != nil {
		return result, err
	}
	if !deleteFiles {
		for path := range localPaths {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO library_hidden_files(file_path) VALUES (?)`, path); err != nil {
				return result, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	s.removeDeletedDownloadFiles(ctx, safeToRemove, &result)
	if deleteFiles && len(localPaths) > 0 {
		s.removeLibraryOrphanFiles(ctx, root, localPaths, &result)
	}
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

func (s *Store) removeLibraryOrphanFiles(ctx context.Context, root string, paths map[string]struct{}, result *DeleteResult) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		result.SkippedFiles += len(paths)
		return
	}
	defer dir.Close()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		result.SkippedFiles += len(paths)
		return
	}
	// 磁盘扫描和用户确认之间可能已登记新下载。持有写事务，直到引用核验和磁盘删除结束。
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		result.SkippedFiles += len(paths)
		return
	}
	defer tx.Rollback()
	documents, err := loadStorageDocumentsWith(ctx, tx)
	if err != nil {
		result.SkippedFiles += len(paths)
		return
	}
	for path := range paths {
		rel, _ := filepath.Rel(root, path)
		info, err := dir.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		resolved, resolveErr := filepath.EvalSymlinks(path)
		if err != nil || !info.Mode().IsRegular() || resolveErr != nil || resolved != filepath.Join(resolvedRoot, rel) {
			result.SkippedFiles++
			continue
		}
		referenced, err := pathStillReferencedWith(ctx, tx, documents, path)
		if err != nil || referenced || dir.Remove(rel) != nil {
			result.SkippedFiles++
			continue
		}
		result.DeletedFiles++
		sidecar := rel + ".json"
		if info, err := dir.Lstat(sidecar); err == nil && info.Mode().IsRegular() {
			_ = dir.Remove(sidecar)
		}
	}
}

func (s *Store) hiddenLibraryPaths(ctx context.Context, root string) (map[string]struct{}, error) {
	prefix, upper := pathPrefixRange(root)
	var paths []string
	if err := s.reader().SelectContext(ctx, &paths, `SELECT file_path FROM library_hidden_files WHERE file_path >= ? AND file_path < ?`, prefix, upper); err != nil {
		return nil, err
	}
	hidden := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		hidden[path] = struct{}{}
	}
	return hidden, nil
}
