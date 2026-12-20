package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

// StorageStats 汇总磁盘容量、归档媒体分布与 Top 用户占用，用于存储统计面板。
type StorageStats struct {
	DownloadDir     string               `json:"downloadDir"`
	DiskTotalBytes  uint64               `json:"diskTotalBytes"`
	DiskFreeBytes   uint64               `json:"diskFreeBytes"`
	DiskAvailable   bool                 `json:"diskAvailable"`
	TotalTweets     int                  `json:"totalTweets"`
	TotalDownloads  int                  `json:"totalDownloads"`
	TotalBytes      int64                `json:"totalBytes"`
	ByKind          map[string]KindStat  `json:"byKind"`
	TopUsers        []LibraryUserSummary `json:"topUsers"`
	DuplicateGroups int                  `json:"duplicateGroups"`
	DuplicateBytes  int64                `json:"duplicateBytes"`
	DatabaseBytes   int64                `json:"databaseBytes"`
}

type KindStat struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

// GetStorageStats 计算当前归档库与磁盘空间统计。
func (s *Store) GetStorageStats(ctx context.Context) (StorageStats, error) {
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return StorageStats{}, err
	}
	stats := StorageStats{
		DownloadDir: cfg.DownloadDir,
		ByKind: map[string]KindStat{
			"images": {},
			"videos": {},
			"gifs":   {},
			"other":  {},
		},
		TopUsers: []LibraryUserSummary{},
	}
	if cfg.DownloadDir != "" {
		if total, free, ok := diskUsageForPath(cfg.DownloadDir); ok {
			stats.DiskTotalBytes = total
			stats.DiskFreeBytes = free
			stats.DiskAvailable = true
		}
	}
	if info, err := os.Stat(filepath.Join(s.dataDir, "open-xdownload.db")); err == nil {
		stats.DatabaseBytes = info.Size()
	}
	_ = s.reader().GetContext(ctx, &stats.TotalTweets, `SELECT COUNT(*) FROM tweets`)
	snap, snapErr := s.librarySnapshot(ctx)
	if snapErr == nil && !snap.entriesTruncated {
		stats.TotalDownloads = len(snap.entries)
		for _, entry := range snap.entries {
			if entry.FilePath == "" {
				continue
			}
			stats.TotalBytes += entry.Bytes
			kind := classifyLibraryKind(entry.FilePath)
			ks := stats.ByKind[kind]
			ks.Count++
			ks.Bytes += entry.Bytes
			stats.ByKind[kind] = ks
		}
		// 如果存在 file_path 为空的记录，按旧语义排除在 TotalDownloads 之外。
		emptyPaths := 0
		for _, entry := range snap.entries {
			if entry.FilePath == "" {
				emptyPaths++
			}
		}
		stats.TotalDownloads -= emptyPaths
	} else if snapErr == nil {
		for kind, ks := range snap.storageByKind {
			stats.ByKind[kind] = ks
			stats.TotalDownloads += ks.Count
			stats.TotalBytes += ks.Bytes
		}
	} else {
		type dlMeta struct {
			FilePath string `db:"file_path"`
			Bytes    int64  `db:"bytes"`
		}
		rows := []dlMeta{}
		if err := s.reader().SelectContext(ctx, &rows, `
SELECT file_path, MAX(bytes) AS bytes FROM downloads WHERE file_path <> '' GROUP BY file_path`); err != nil {
			return stats, err
		}
		stats.TotalDownloads = len(rows)
		for _, r := range rows {
			stats.TotalBytes += r.Bytes
			kind := classifyLibraryKind(r.FilePath)
			ks := stats.ByKind[kind]
			ks.Count++
			ks.Bytes += r.Bytes
			stats.ByKind[kind] = ks
		}
	}
	// 统计可合并的重复 content_hash（对应多个不同磁盘路径）
	type dupRow struct {
		Hash  string `db:"content_hash"`
		Paths int    `db:"paths"`
		Bytes int64  `db:"bytes"`
	}
	dups := []dupRow{}
	// 先用 (content_hash, file_path) 覆盖索引筛出存在多个不同路径的 hash，再只为这些
	// hash 读取 bytes 做聚合；避免对全部下载记录回表与临时 B-tree 去重。
	if err := s.reader().SelectContext(ctx, &dups, `
SELECT content_hash, COUNT(DISTINCT file_path) AS paths, MAX(bytes) AS bytes
FROM downloads
WHERE content_hash <> '' AND file_path <> ''
  AND content_hash IN (
    SELECT content_hash FROM downloads
    WHERE content_hash <> '' AND file_path <> ''
    GROUP BY content_hash
    HAVING MIN(file_path) <> MAX(file_path)
  )
GROUP BY content_hash
HAVING COUNT(DISTINCT file_path) > 1`); err == nil {
		stats.DuplicateGroups = len(dups)
		for _, d := range dups {
			stats.DuplicateBytes += d.Bytes * int64(d.Paths-1)
		}
	}
	var users []LibraryUserSummary
	var usersErr error
	if snapErr == nil {
		users, usersErr = s.listLibraryUsersFromSnapshot(ctx, snap)
	} else {
		users, usersErr = s.ListLibraryUsers(ctx)
	}
	if usersErr == nil {
		sort.Slice(users, func(i, j int) bool {
			if users[i].TotalBytes != users[j].TotalBytes {
				return users[i].TotalBytes > users[j].TotalBytes
			}
			return users[i].MediaCount > users[j].MediaCount
		})
		if len(users) > 15 {
			users = users[:15]
		}
		stats.TopUsers = users
	}
	return stats, nil
}

func classifyLibraryKind(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	for _, e := range libraryImageExts {
		if ext == e {
			return "images"
		}
	}
	for _, e := range libraryVideoExts {
		if ext == e {
			return "videos"
		}
	}
	for _, e := range libraryGifExts {
		if ext == e {
			return "gifs"
		}
	}
	return "other"
}

// videoPosterSuffix 是视频/GIF 本地海报相对媒体文件的固定后缀（见 jobs.posterSuffix）。
const videoPosterSuffix = ".preview.jpg"

func pathStillReferencedWith(ctx context.Context, q sqlxContextGetter, documents map[int64]config.StorageDocument, path string) (bool, error) {
	clean := filepath.Clean(path)
	if strings.HasPrefix(filepath.Base(clean), ".preview-") {
		return true, nil
	}
	candidates := []string{clean}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		resolved = filepath.Clean(resolved)
		if resolved != clean {
			candidates = append(candidates, resolved)
		}
	}
	if media, ok := strings.CutSuffix(clean, videoPosterSuffix); ok {
		candidates = append(candidates, media)
		if resolved, err := filepath.EvalSymlinks(media); err == nil {
			resolved = filepath.Clean(resolved)
			if resolved != media {
				candidates = append(candidates, resolved)
			}
		}
	}
	for _, candidate := range candidates {
		var n int
		if err := q.GetContext(ctx, &n, `SELECT COUNT(*) FROM downloads WHERE file_path = ?`, candidate); err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
		referenced, err := assetPathReferencedWith(ctx, q, documents, candidate, false)
		if err != nil || referenced {
			return referenced, err
		}
	}
	return false, nil
}

// assetPathReferencedWith 报告是否有资产行解析到 path。linkedOnly=true 时只算仍被
// download_assets 关联的资产。路径无法规范化时按已引用处理。
func assetPathReferencedWith(ctx context.Context, q sqlxContextGetter, documents map[int64]config.StorageDocument, path string, linkedOnly bool) (bool, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return true, nil
	}
	absPath = filepath.Clean(absPath)
	resolvedPath, resolvePathErr := filepath.EvalSymlinks(absPath)
	if resolvePathErr == nil {
		resolvedPath = filepath.Clean(resolvedPath)
	}
	query := `SELECT COUNT(*) FROM assets a WHERE a.target_id = ? AND a.target_version = ? AND a.object_key = ?`
	if linkedOnly {
		query += ` AND EXISTS (SELECT 1 FROM download_assets da WHERE da.asset_id = a.id)`
	}
	for _, document := range documents {
		for _, target := range document.Targets {
			if target.Type == "s3" || strings.TrimSpace(target.Root) == "" {
				continue
			}
			absRoot, err := filepath.Abs(target.Root)
			if err != nil {
				continue
			}
			absRoot = filepath.Clean(absRoot)
			rel, err := filepath.Rel(absRoot, absPath)
			if (err != nil || !filepath.IsLocal(rel)) && resolvePathErr == nil {
				if resolvedRoot, resolveRootErr := filepath.EvalSymlinks(absRoot); resolveRootErr == nil {
					rel, err = filepath.Rel(filepath.Clean(resolvedRoot), resolvedPath)
				}
			}
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			var n int
			if err := q.GetContext(ctx, &n, query, target.ID, target.Version, filepath.ToSlash(rel)); err != nil {
				return false, err
			}
			if n > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

// CreateOnlineBackup 使用 SQLite VACUUM INTO 生成一致的热备份快照文件（无需停服）。
func (s *Store) CreateOnlineBackup(ctx context.Context, destPath string) error {
	clean := filepath.Clean(destPath)
	_ = os.Remove(clean)
	// VACUUM INTO 不支持绑定参数；此处对单引号进行标准 SQL 转义，路径由服务端受控生成。
	escaped := strings.ReplaceAll(clean, "'", "''")
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`VACUUM INTO '%s'`, escaped))
	return err
}
