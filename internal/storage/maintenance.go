package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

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

// MaintenanceScanResult 汇报库维护扫描结果：断链记录、磁盘孤儿文件与内容重复组。
type MaintenanceScanResult struct {
	BrokenRecords   []BrokenDownloadItem `json:"brokenRecords"`
	OrphanFiles     []OrphanFileItem     `json:"orphanFiles"`
	DuplicateGroups []DuplicateHashGroup `json:"duplicateGroups"`
	BrokenCount     int                  `json:"brokenCount"`
	OrphanCount     int                  `json:"orphanCount"`
	DuplicateCount  int                  `json:"duplicateCount"`
	ReclaimableSize int64                `json:"reclaimableBytes"`
}

type BrokenDownloadItem struct {
	ID       int64  `json:"id"`
	TweetID  string `json:"tweetId"`
	FilePath string `json:"filePath"`
	Bytes    int64  `json:"bytes"`
}

type OrphanFileItem struct {
	FilePath string    `json:"filePath"`
	Bytes    int64     `json:"bytes"`
	ModTime  time.Time `json:"modTime"`
}

type DuplicateHashGroup struct {
	ContentHash string   `json:"contentHash"`
	FilePaths   []string `json:"filePaths"`
	Bytes       int64    `json:"bytes"`
}

type MaintenanceCleanupResult struct {
	Action           string `json:"action"`
	Affected         int    `json:"affected"`
	ReclaimedBytes   int64  `json:"reclaimedBytes"`
	Skipped          int    `json:"skipped"`
	CreatedBackupJob int64  `json:"createdJobId,omitempty"`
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

// ScanMaintenance 扫描断链记录、磁盘孤儿文件和相同 content_hash 的多路径重复文件。
func (s *Store) ScanMaintenance(ctx context.Context) (MaintenanceScanResult, error) {
	return s.scanMaintenance(ctx, true)
}

func (s *Store) scanMaintenance(ctx context.Context, scanOrphans bool) (MaintenanceScanResult, error) {
	res := MaintenanceScanResult{
		BrokenRecords:   []BrokenDownloadItem{},
		OrphanFiles:     []OrphanFileItem{},
		DuplicateGroups: []DuplicateHashGroup{},
	}
	type dlRow struct {
		ID          int64  `db:"id"`
		TweetID     string `db:"tweet_id"`
		FilePath    string `db:"file_path"`
		Bytes       int64  `db:"bytes"`
		ContentHash string `db:"content_hash"`
	}
	rows := []dlRow{}
	if err := s.reader().SelectContext(ctx, &rows, `SELECT id, tweet_id, file_path, bytes, content_hash FROM downloads ORDER BY id DESC`); err != nil {
		return res, err
	}
	trackedPaths := make(map[string]bool, len(rows))
	// 同一磁盘路径可能被多条 downloads 记录共享，缓存 os.Stat 结果避免重复系统调用。
	// 1 = 存在，2 = 不存在，3 = 其他错误
	statCache := make(map[string]uint8, len(rows))
	statPath := func(clean string) uint8 {
		state, seen := statCache[clean]
		if !seen {
			if _, err := os.Stat(clean); err != nil {
				if os.IsNotExist(err) {
					state = 2
				} else {
					state = 3
				}
			} else {
				state = 1
			}
			statCache[clean] = state
		}
		return state
	}
	// 资产存储与历史迁移只写 download_assets，不改 downloads.file_path；引用判断必须
	// 同时覆盖资产行解析出的本地路径，否则迁移后的新文件会被当成孤儿删掉。
	localAssets, unresolvedAssets, err := resolveAssetsWith(ctx, s.reader(), `SELECT * FROM assets`)
	if err != nil {
		return res, err
	}
	assetPaths := make(map[string]string, len(localAssets))
	for _, asset := range localAssets {
		clean := filepath.Clean(asset.Path)
		assetPaths[asset.ID] = clean
		trackedPaths[clean] = true
	}
	type linkRow struct {
		DownloadID int64  `db:"download_id"`
		AssetID    string `db:"asset_id"`
	}
	linkRows := []linkRow{}
	if err := s.reader().SelectContext(ctx, &linkRows, `SELECT download_id, asset_id FROM download_assets`); err != nil {
		return res, err
	}
	downloadLinks := make(map[int64][]string, len(linkRows))
	for _, link := range linkRows {
		downloadLinks[link.DownloadID] = append(downloadLinks[link.DownloadID], link.AssetID)
	}
	// linkedAssetReadable 报告记录是否还能通过关联资产读到媒体；远端或无法解析的资产
	// 无法在本地校验，按可读处理，避免误判断链后清掉记录。
	linkedAssetReadable := func(id int64) bool {
		for _, assetID := range downloadLinks[id] {
			if _, remote := unresolvedAssets[assetID]; remote {
				return true
			}
			if path, ok := assetPaths[assetID]; ok && statPath(path) != 2 {
				return true
			}
		}
		return false
	}
	hashPaths := map[string]map[string]int64{}
	for _, r := range rows {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, ctxErr
		}
		if r.FilePath == "" || strings.HasPrefix(strings.TrimSpace(r.FilePath), "asset:") {
			continue
		}
		clean := filepath.Clean(r.FilePath)
		trackedPaths[clean] = true
		state := statPath(clean)
		if state != 1 {
			if state == 2 && !linkedAssetReadable(r.ID) {
				res.BrokenCount++
				if len(res.BrokenRecords) < 500 {
					res.BrokenRecords = append(res.BrokenRecords, BrokenDownloadItem{
						ID:       r.ID,
						TweetID:  r.TweetID,
						FilePath: clean,
						Bytes:    r.Bytes,
					})
				}
			}
			continue
		}
		if r.ContentHash != "" {
			if hashPaths[r.ContentHash] == nil {
				hashPaths[r.ContentHash] = map[string]int64{}
			}
			hashPaths[r.ContentHash][clean] = r.Bytes
		}
	}
	for hash, pathsMap := range hashPaths {
		if len(pathsMap) <= 1 {
			continue
		}
		paths := make([]string, 0, len(pathsMap))
		var bytes int64
		for p, b := range pathsMap {
			paths = append(paths, p)
			if b > bytes {
				bytes = b
			}
		}
		sort.Strings(paths)
		res.DuplicateCount++
		res.ReclaimableSize += bytes * int64(len(paths)-1)
		if len(res.DuplicateGroups) < 200 {
			res.DuplicateGroups = append(res.DuplicateGroups, DuplicateHashGroup{
				ContentHash: hash,
				FilePaths:   paths,
				Bytes:       bytes,
			})
		}
	}
	if !scanOrphans {
		return res, nil
	}
	// 扫描下载目录中的孤儿媒体文件
	cfg, err := s.GetConfig(ctx)
	if err == nil && strings.TrimSpace(cfg.DownloadDir) != "" {
		root := filepath.Clean(cfg.DownloadDir)
		walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if classifyLibraryKind(p) == "other" {
				return nil
			}
			clean := filepath.Clean(p)
			if trackedPaths[clean] || isTrackedSidecar(clean, trackedPaths) {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			res.OrphanCount++
			if len(res.OrphanFiles) < 500 {
				res.OrphanFiles = append(res.OrphanFiles, OrphanFileItem{
					FilePath: clean,
					Bytes:    info.Size(),
					ModTime:  info.ModTime().UTC(),
				})
			}
			return nil
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, ctxErr
		}
		_ = walkErr
	}
	return res, nil
}

// RunMaintenanceCleanup 执行指定维护清理动作：
// - prune_broken: 清理本地文件已不存在的断链 downloads 记录
// - delete_orphans: 删除未被数据库追踪的磁盘孤儿媒体文件
// - import_orphans: 将磁盘孤儿媒体文件登记进 downloads 表并计算 content_hash
// - dedup_hardlink: 对相同 content_hash 的不同磁盘副本执行原子硬链接替换以节省磁盘空间
func (s *Store) RunMaintenanceCleanup(ctx context.Context, action string) (MaintenanceCleanupResult, error) {
	res := MaintenanceCleanupResult{Action: action}
	var scanOrphans bool
	switch action {
	case "prune_broken", "dedup_hardlink":
		scanOrphans = false
	case "delete_orphans", "import_orphans":
		scanOrphans = true
	default:
		return res, ErrValidation("不支持的维护操作: " + action)
	}
	scan, err := s.scanMaintenance(ctx, scanOrphans)
	if err != nil {
		return res, err
	}
	switch action {
	case "prune_broken":
		ids := make([]int64, 0, len(scan.BrokenRecords))
		for _, item := range scan.BrokenRecords {
			ids = append(ids, item.ID)
		}
		delRes, err := s.DeleteDownloads(ctx, ids, false)
		if err != nil {
			return res, err
		}
		res.Affected = delRes.DeletedRecords
		return res, nil
	case "delete_orphans":
		roots, _ := s.DownloadRoots(ctx)
		documents, err := loadStorageDocumentsWith(ctx, s.db)
		if err != nil {
			return res, err
		}
		for _, orphan := range scan.OrphanFiles {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return res, ctxErr
			}
			referenced, err := s.pathStillReferenced(ctx, documents, orphan.FilePath)
			if err != nil {
				return res, err
			}
			if referenced {
				res.Skipped++
				continue
			}
			if removeFileWithinRoots(orphan.FilePath, roots) {
				res.Affected++
				res.ReclaimedBytes += orphan.Bytes
			} else {
				res.Skipped++
			}
		}
		s.invalidateLibraryDownloadsCache()
		return res, nil
	case "import_orphans":
		if len(scan.OrphanFiles) == 0 {
			return res, nil
		}
		// 先算完哈希再建任务：任务行与下载记录在同一事务内写入，并在提交前直接置为终态。
		// 若先以 pending 建任务，调度器可能在哈希期间领取它，把 "orphan-import" 当媒体
		// URL 执行并标记失败。
		hashes := make([]string, len(scan.OrphanFiles))
		for i, orphan := range scan.OrphanFiles {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return res, ctxErr
			}
			hashes[i], _ = fileSHA256(orphan.FilePath)
		}
		tx, err := s.db.BeginTxx(ctx, nil)
		if err != nil {
			return res, err
		}
		defer tx.Rollback()
		jobs, err := s.insertJobs(ctx, tx, []JobDraft{{
			Kind:   JobKindMediaURL,
			Input:  "orphan-import",
			Title:  "孤儿媒体入库",
			Source: JobSourceMaintenance,
		}}, "正在登记本地孤儿文件", time.Now().UTC(), false)
		if err != nil {
			return res, err
		}
		if len(jobs) != 1 {
			return res, fmt.Errorf("job creation returned no row")
		}
		job := jobs[0]
		for i, orphan := range scan.OrphanFiles {
			_, err := createDownloadTx(ctx, tx, DownloadRecord{
				JobID:       job.ID,
				MediaURL:    "file://" + filepath.ToSlash(orphan.FilePath),
				FilePath:    orphan.FilePath,
				Bytes:       orphan.Bytes,
				ContentHash: hashes[i],
			})
			if err == nil {
				res.Affected++
			} else {
				res.Skipped++
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = ?, progress = 1, message = ?, updated_at = ? WHERE id = ?`,
			JobCompleted, fmt.Sprintf("已登记 %d 个本地孤儿文件", res.Affected), time.Now().UTC(), job.ID); err != nil {
			return res, err
		}
		if err := tx.Commit(); err != nil {
			return res, err
		}
		res.CreatedBackupJob = job.ID
		s.invalidateLibraryDownloadsCache()
		return res, nil
	case "dedup_hardlink":
		roots, _ := s.DownloadRoots(ctx)
		for _, group := range scan.DuplicateGroups {
			if len(group.FilePaths) < 2 {
				continue
			}
			canonical := group.FilePaths[0]
			canonicalInfo, err := os.Lstat(canonical)
			if err != nil || !canonicalInfo.Mode().IsRegular() || !pathWithinAnyRoot(canonical, roots) {
				res.Skipped += len(group.FilePaths) - 1
				continue
			}
			for _, dup := range group.FilePaths[1:] {
				dupInfo, err := os.Lstat(dup)
				if err != nil || !dupInfo.Mode().IsRegular() || dupInfo.Size() != canonicalInfo.Size() {
					res.Skipped++
					continue
				}
				if os.SameFile(canonicalInfo, dupInfo) {
					continue
				}
				if !pathWithinAnyRoot(dup, roots) {
					res.Skipped++
					continue
				}
				tmp := dup + ".hl.tmp"
				if err := os.Link(canonical, tmp); err != nil {
					res.Skipped++
					continue
				}
				// 校验实际将要替换的两份内容，历史哈希只用于筛选候选。
				sourceHash, sourceErr := fileSHA256(tmp)
				dupHash, dupErr := fileSHA256(dup)
				current, statErr := os.Lstat(dup)
				if sourceErr != nil || dupErr != nil || sourceHash != dupHash || statErr != nil || !os.SameFile(current, dupInfo) || ctx.Err() != nil {
					_ = os.Remove(tmp)
					res.Skipped++
					continue
				}
				if err := os.Rename(tmp, dup); err != nil {
					_ = os.Remove(tmp)
					res.Skipped++
					continue
				}
				res.Affected++
				res.ReclaimedBytes += dupInfo.Size()
			}
		}
		return res, nil
	default:
		return res, ErrValidation("不支持的维护操作: " + action)
	}
}

// videoPosterSuffix 是视频/GIF 本地海报相对媒体文件的固定后缀（见 jobs.posterSuffix）。
const videoPosterSuffix = ".preview.jpg"

// isTrackedSidecar 报告 path 是否是已追踪媒体的伴随文件：视频海报 <media>.preview.jpg，
// 或海报写入过程中的 .preview-*.jpg 临时文件（随后会被原子重命名，删除会让写入失败）。
func isTrackedSidecar(path string, tracked map[string]bool) bool {
	if strings.HasPrefix(filepath.Base(path), ".preview-") {
		return true
	}
	if media, ok := strings.CutSuffix(path, videoPosterSuffix); ok && media != path {
		return tracked[media]
	}
	return false
}

// pathStillReferenced 在删除前按当前数据库状态重新判断文件是否被引用：downloads.file_path
// 直接引用，或某个本地资产解析到该路径；视频海报看其媒体文件是否仍被引用。
// 扫描与删除之间可能有新下载或迁移写入，删除只能依据这一刻的引用关系。
func (s *Store) pathStillReferenced(ctx context.Context, documents map[int64]config.StorageDocument, path string) (bool, error) {
	return pathStillReferencedWith(ctx, s.db, documents, path)
}

func pathStillReferencedWith(ctx context.Context, q sqlxContextGetter, documents map[int64]config.StorageDocument, path string) (bool, error) {
	clean := filepath.Clean(path)
	if strings.HasPrefix(filepath.Base(clean), ".preview-") {
		return true, nil
	}
	candidates := []string{clean}
	if media, ok := strings.CutSuffix(clean, videoPosterSuffix); ok {
		candidates = append(candidates, media)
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
			rel, err := filepath.Rel(filepath.Clean(absRoot), absPath)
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

func pathWithinAnyRoot(target string, roots []string) bool {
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
		rel, err := filepath.Rel(filepath.Clean(absRoot), absTarget)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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
