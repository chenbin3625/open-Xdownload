package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

// DeleteLibraryItems 删除媒体库卡片。同一文件路径可能对应多条下载记录，未登记文件则由路径标识。
func (s *Store) DeleteLibraryItems(ctx context.Context, ids []int64, orphanPaths []string, deleteFiles bool) (DeleteResult, error) {
	var result DeleteResult
	if len(ids) == 0 && len(orphanPaths) == 0 {
		return result, nil
	}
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
		type dlRef struct {
			ID   int64  `db:"id"`
			Path string `db:"file_path"`
		}
		seenDownloadIDs := make(map[int64]struct{}, len(ids))
		filePathSet := make(map[string]struct{})
		recordRef := func(d dlRef) {
			if _, seen := seenDownloadIDs[d.ID]; seen {
				return
			}
			seenDownloadIDs[d.ID] = struct{}{}
			downloadIDs = append(downloadIDs, d.ID)
			if !deleteFiles && IsLibraryMediaPath(d.Path) {
				if path, err := filepath.Abs(d.Path); err == nil {
					localPaths[path] = struct{}{}
				}
			}
		}
		for start := 0; start < len(ids); start += deleteChunkSize {
			chunk := ids[start:min(start+deleteChunkSize, len(ids))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			var selected []dlRef
			if err := tx.SelectContext(ctx, &selected, `SELECT id, file_path FROM downloads WHERE id IN (`+sqlPlaceholders(len(args))+`)`, args...); err != nil {
				return result, err
			}
			for _, download := range selected {
				recordRef(download)
				if download.Path != "" {
					filePathSet[download.Path] = struct{}{}
				}
			}
		}
		if len(filePathSet) > 0 {
			filePaths := make([]string, 0, len(filePathSet))
			for path := range filePathSet {
				filePaths = append(filePaths, path)
			}
			for start := 0; start < len(filePaths); start += deleteChunkSize {
				chunk := filePaths[start:min(start+deleteChunkSize, len(filePaths))]
				args := make([]any, len(chunk))
				for i, path := range chunk {
					args[i] = path
				}
				var siblings []dlRef
				if err := tx.SelectContext(ctx, &siblings, `SELECT id, file_path FROM downloads WHERE file_path IN (`+sqlPlaceholders(len(args))+`) AND file_path <> ''`, args...); err != nil {
					return result, err
				}
				for _, download := range siblings {
					recordRef(download)
				}
			}
		}
	}
	result, safeToRemove, err := deleteDownloadsTx(ctx, tx, downloadIDs, deleteFiles)
	if err != nil {
		return result, err
	}
	if !deleteFiles && len(localPaths) > 0 {
		hiddenList := make([]string, 0, len(localPaths))
		for path := range localPaths {
			hiddenList = append(hiddenList, path)
		}
		for start := 0; start < len(hiddenList); start += deleteChunkSize {
			chunk := hiddenList[start:min(start+deleteChunkSize, len(hiddenList))]
			var sb strings.Builder
			sb.WriteString(`INSERT OR IGNORE INTO library_hidden_files(file_path) VALUES `)
			args := make([]any, len(chunk))
			for i, path := range chunk {
				if i > 0 {
					sb.WriteByte(',')
				}
				sb.WriteString("(?)")
				args[i] = path
			}
			if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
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
	remaining := len(paths)
	for path := range paths {
		if ctx.Err() != nil {
			result.SkippedFiles += remaining
			break
		}
		remaining--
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
		for _, sidecar := range []string{rel + ".json", rel + videoPosterSuffix} {
			if info, err := dir.Lstat(sidecar); err == nil && info.Mode().IsRegular() {
				_ = dir.Remove(sidecar)
			}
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
