package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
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
	result, safeToRemove, remoteAssets, err := deleteDownloadsTx(ctx, tx, downloadIDs, deleteFiles)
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
	s.removeDeletedRemoteAssets(ctx, remoteAssets, &result)
	if deleteFiles && len(localPaths) > 0 {
		s.removeLibraryOrphanFiles(ctx, root, localPaths, &result)
	}
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

const orphanDeleteBatchSize = 25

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
	resolvedRoot = filepath.Clean(resolvedRoot)

	pathList := make([]string, 0, len(paths))
	for p := range paths {
		pathList = append(pathList, p)
	}
	sort.Strings(pathList)

	// 在事务外预校验相对路径与软链接目标，避免把耗时的目录解析和批量磁盘删除塞进同一个写事务。
	type readyOrphan struct {
		path string
		rel  string
	}
	ready := make([]readyOrphan, 0, len(pathList))
	for i, path := range pathList {
		if ctx.Err() != nil {
			result.SkippedFiles += len(pathList) - i
			return
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil || !filepath.IsLocal(rel) || rel == "." {
			result.SkippedFiles++
			continue
		}
		info, statErr := dir.Lstat(rel)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		resolved, resolveErr := filepath.EvalSymlinks(path)
		if statErr != nil || !info.Mode().IsRegular() || resolveErr != nil || filepath.Clean(resolved) != filepath.Join(resolvedRoot, rel) {
			result.SkippedFiles++
			continue
		}
		ready = append(ready, readyOrphan{path: path, rel: rel})
	}

	// 小批次持写锁核验引用并删除，既防止并发新下载竞态误删，又不阻塞 SQLite 写入者。
	for start := 0; start < len(ready); start += orphanDeleteBatchSize {
		if ctx.Err() != nil {
			result.SkippedFiles += len(ready) - start
			break
		}
		batch := ready[start:min(start+orphanDeleteBatchSize, len(ready))]
		tx, err := s.db.BeginTxx(ctx, nil)
		if err != nil {
			result.SkippedFiles += len(batch)
			continue
		}
		documents, docErr := loadStorageDocumentsWith(ctx, tx)
		if docErr != nil {
			_ = tx.Rollback()
			result.SkippedFiles += len(batch)
			continue
		}
		aliases := collectReferenceRootAliases(ctx, tx, documents, []string{root})
		for j, item := range batch {
			if ctx.Err() != nil {
				result.SkippedFiles += len(batch) - j
				break
			}
			info, statErr := dir.Lstat(item.rel)
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			if statErr != nil || !info.Mode().IsRegular() {
				result.SkippedFiles++
				continue
			}
			referenced, refErr := pathStillReferencedWithAliases(ctx, tx, documents, aliases, item.path)
			if refErr != nil || referenced || dir.Remove(item.rel) != nil {
				result.SkippedFiles++
				continue
			}
			result.DeletedFiles++
			for _, sidecar := range []string{item.rel + ".json", item.rel + videoPosterSuffix} {
				sidePath := filepath.Join(root, sidecar)
				if sideRef, sideErr := pathStillReferencedWithAliases(ctx, tx, documents, aliases, sidePath); sideErr != nil || sideRef {
					continue
				}
				if sideInfo, sideErr := dir.Lstat(sidecar); sideErr == nil && sideInfo.Mode().IsRegular() {
					_ = dir.Remove(sidecar)
				}
			}
		}
		_ = tx.Rollback()
	}
}

func (s *Store) hiddenLibraryPaths(ctx context.Context, root string) (map[string]struct{}, bool, error) {
	caseInsensitive := isPathCaseInsensitive(root)
	prefix, upper := pathPrefixRangeFor(root, caseInsensitive)
	query := `SELECT file_path FROM library_hidden_files WHERE ` + pathPrefixMatchSQL("file_path", caseInsensitive)
	var paths []string
	if err := s.reader().SelectContext(ctx, &paths, query, prefix, upper); err != nil {
		return nil, caseInsensitive, err
	}
	hidden := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		hidden[pathMatchKey(path, caseInsensitive)] = struct{}{}
	}
	return hidden, caseInsensitive, nil
}
