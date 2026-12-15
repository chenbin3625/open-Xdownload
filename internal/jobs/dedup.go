package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

const (
	// 单次执行内最多连续扫描/哈希这么久后归还执行槽。扫描进度保存在数据库里，
	// 重新入队后会从哈希阶段继续，不会丢掉已完成的工作。
	dedupSliceBudget   = 90 * time.Second
	dedupHashBatch     = 200
	dedupWalkBatch     = 200
	dedupCleanupInput  = "clean:"
	dedupPreviewSuffix = ".preview.jpg"
)

var dedupHashBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 256*1024)
		return &buf
	},
}

func (m *Manager) processMediaDedup(ctx, saveCtx context.Context, job storage.Job) {
	if strings.HasPrefix(job.Input, dedupCleanupInput) {
		m.processDedupCleanup(ctx, saveCtx, job)
		return
	}
	m.processDedupScan(ctx, saveCtx, job)
}

func (m *Manager) processDedupScan(ctx, saveCtx context.Context, job storage.Job) {
	roots, mappings, displayRoots, err := m.dedupRoots(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	if len(roots) == 0 {
		m.fail(saveCtx, job, "", fmt.Errorf("没有可扫描的媒体目录"))
		return
	}
	scan, err := m.store.BeginDedupScan(saveCtx, job.ID, displayRoots)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	if scan.Status == storage.DedupScanCompleted {
		job.Status, job.Progress, job.Error = storage.JobCompleted, 1, ""
		job.Message = dedupScanMessage(scan)
		m.save(saveCtx, job)
		return
	}
	started := time.Now()
	if scan.Phase == storage.DedupPhaseListing {
		if err := m.listDedupFiles(ctx, saveCtx, job, roots, mappings); err != nil {
			m.dedupScanError(ctx, saveCtx, job, err)
			return
		}
		if time.Since(started) > dedupSliceBudget {
			m.save(saveCtx, job)
			m.yieldJob(saveCtx, job, "媒体枚举完成，继续计算内容哈希")
			return
		}
		scan, err = m.store.GetDedupScan(saveCtx, job.ID)
		if err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
	}
	if scan.Phase == storage.DedupPhaseHashing || scan.Phase == storage.DedupPhaseListing {
		for {
			more, err := m.hashDedupCandidates(ctx, saveCtx, job)
			if err != nil {
				m.dedupScanError(ctx, saveCtx, job, err)
				return
			}
			if !more {
				break
			}
			if time.Since(started) > dedupSliceBudget {
				m.yieldJob(saveCtx, job, "内容哈希计算中，稍后继续")
				return
			}
		}
	}
	if err := m.buildDedupGroups(ctx, saveCtx, job); err != nil {
		m.dedupScanError(ctx, saveCtx, job, err)
		return
	}
	job.Status, job.Progress, job.Error = storage.JobCompleted, 1, ""
	if scan, err := m.store.GetDedupScan(saveCtx, job.ID); err == nil {
		job.Message = dedupScanMessage(scan)
	} else {
		job.Message = "媒体库去重扫描完成"
	}
	m.save(saveCtx, job)
}

func dedupScanMessage(scan storage.DedupScan) string {
	if scan.Groups == 0 {
		return fmt.Sprintf("扫描完成：%d 个媒体文件，没有发现重复", scan.Files)
	}
	return fmt.Sprintf("扫描完成：%d 个媒体文件，发现 %d 组重复（可释放 %s）", scan.Files, scan.Groups, formatBytes(scan.ReclaimableBytes))
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

// dedupScanError 区分取消与失败：取消时把扫描行标记为 canceled，避免界面一直显示运行中。
func (m *Manager) dedupScanError(ctx, saveCtx context.Context, job storage.Job, err error) {
	if ctx.Err() != nil || isCancellation(ctx, err) {
		m.store.CancelDedupScan(saveCtx, job.ID)
		m.handleInterrupt(ctx, saveCtx, job)
		return
	}
	_ = m.store.FailDedupScan(saveCtx, job.ID, err.Error())
	m.fail(saveCtx, job, "", err)
}

// dedupRootMapping 记录一个可信根目录的"原始拼写 → 解析后路径"。下载记录按配置里的
// 原始拼写保存路径；如果目录是符号链接，扫描会走解析后的真实路径，需要把两种拼写都
// 视为同一成员，清理时才能改到所有引用。
type dedupRootMapping struct {
	Resolved string
	Spelling string
}

// dedupRoots 汇总可信下载根、当前下载目录与历史策略目标根。目录必须存在、不是根目录/
// 家目录，且解析符号链接后仍然可信。返回值分别是实际遍历的目录、路径拼写映射，以及
// 界面展示用的原始目录列表。
func (m *Manager) dedupRoots(ctx context.Context) ([]string, []dedupRootMapping, []string, error) {
	cfg, err := m.store.GetConfig(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	roots, err := m.store.DownloadRoots(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	roots = append(roots, cfg.DownloadDir)
	targets, err := m.store.AllStorageTargetRoots(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	roots = append(roots, targets...)
	type rootPair struct{ abs, resolved string }
	pairs := make([]rootPair, 0, len(roots))
	seenAbs := map[string]struct{}{}
	display := make([]string, 0, len(roots))
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			continue
		}
		resolved = filepath.Clean(resolved)
		if err := config.ValidateDownloadRoot(abs); err != nil {
			continue
		}
		if err := config.ValidateDownloadRoot(resolved); err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			continue
		}
		if _, ok := seenAbs[abs]; !ok {
			seenAbs[abs] = struct{}{}
			display = append(display, abs)
		}
		pairs = append(pairs, rootPair{abs: abs, resolved: resolved})
	}
	sort.Strings(display)
	// 去掉被其它根包含的目录，避免同一个文件被枚举两次（候选表有主键去重，但会白跑）。
	resolvedRoots := make([]string, 0, len(pairs))
	seenResolved := map[string]struct{}{}
	for _, pair := range pairs {
		if _, ok := seenResolved[pair.resolved]; ok {
			continue
		}
		seenResolved[pair.resolved] = struct{}{}
		resolvedRoots = append(resolvedRoots, pair.resolved)
	}
	sort.Strings(resolvedRoots)
	walkRoots := make([]string, 0, len(resolvedRoots))
	for _, root := range resolvedRoots {
		contained := false
		for _, parent := range walkRoots {
			if relative, err := filepath.Rel(parent, root); err == nil && filepath.IsLocal(relative) {
				contained = true
				break
			}
		}
		if !contained {
			walkRoots = append(walkRoots, root)
		}
	}
	mappings := make([]dedupRootMapping, 0, len(pairs))
	seenMapping := map[string]struct{}{}
	for _, pair := range pairs {
		if pair.abs == pair.resolved {
			continue
		}
		key := pair.resolved + "\x00" + pair.abs
		if _, ok := seenMapping[key]; ok {
			continue
		}
		seenMapping[key] = struct{}{}
		mappings = append(mappings, dedupRootMapping{Resolved: pair.resolved, Spelling: pair.abs})
	}
	return walkRoots, mappings, display, nil
}

// listDedupFiles 枚举可信根下的媒体文件。符号链接、预览图、临时文件与 0 字节文件跳过；
// 结果写入候选表，重复执行是幂等的。
func (m *Manager) listDedupFiles(ctx, saveCtx context.Context, job storage.Job, roots []string, mappings []dedupRootMapping) error {
	batch := make([]storage.DedupCandidate, 0, dedupWalkBatch)
	discovered := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := m.store.AddDedupCandidates(saveCtx, job.ID, batch); err != nil {
			return err
		}
		discovered += len(batch)
		batch = batch[:0]
		job.Status = storage.JobDownloading
		job.Progress = 0.05
		job.Message = fmt.Sprintf("正在枚举媒体文件：已发现 %d 个", discovered)
		m.save(saveCtx, job)
		return nil
	}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) || os.IsPermission(err) {
					return nil
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
				return nil
			}
			if !storage.IsLibraryMediaPath(path) {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if !info.Mode().IsRegular() || info.Size() <= 0 {
				return nil
			}
			batch = append(batch, storage.DedupCandidate{Path: filepath.Clean(path), Size: info.Size(), ModNS: info.ModTime().UnixNano()})
			if len(batch) >= dedupWalkBatch {
				return flush()
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if err := flush(); err != nil {
		return err
	}
	totalFiles, err := m.store.CountDedupCandidates(saveCtx, job.ID)
	if err != nil {
		return err
	}
	if err := m.store.TrimDedupCandidates(saveCtx, job.ID); err != nil {
		return err
	}
	// 符号链接目录：为大小冲突的候选补上配置里的原始路径拼写，让按原始拼写保存的
	// downloads.file_path 也能被统计和改写。普通目录不会产生额外候选。
	if len(mappings) > 0 {
		candidates, err := m.store.ListDedupCandidates(saveCtx, job.ID)
		if err != nil {
			return err
		}
		extras := make([]storage.DedupCandidate, 0, len(candidates))
		for _, candidate := range candidates {
			for _, mapping := range mappings {
				relative, err := filepath.Rel(mapping.Resolved, candidate.Path)
				if err != nil || relative == "." || !filepath.IsLocal(relative) {
					continue
				}
				spelled := filepath.Join(mapping.Spelling, relative)
				if filepath.Clean(spelled) == filepath.Clean(candidate.Path) {
					continue
				}
				info, err := os.Stat(spelled)
				if err != nil || !info.Mode().IsRegular() || info.Size() != candidate.Size {
					continue
				}
				extras = append(extras, storage.DedupCandidate{Path: spelled, Size: candidate.Size, ModNS: info.ModTime().UnixNano()})
			}
		}
		if err := m.store.AddDedupCandidates(saveCtx, job.ID, extras); err != nil {
			return err
		}
	}
	totalCandidates, err := m.store.CountDedupCandidates(saveCtx, job.ID)
	if err != nil {
		return err
	}
	if err := m.store.UpdateDedupScanPhase(saveCtx, job.ID, storage.DedupPhaseHashing, totalFiles, totalCandidates); err != nil {
		return err
	}
	job.Progress = 0.1
	job.Message = fmt.Sprintf("已枚举 %d 个媒体文件，正在计算内容哈希", totalFiles)
	m.save(saveCtx, job)
	return nil
}

// hashDedupCandidates 处理一批候选文件，返回是否还有未哈希的候选。
func (m *Manager) hashDedupCandidates(ctx, saveCtx context.Context, job storage.Job) (bool, error) {
	items, err := m.store.ListUnhashedDedupCandidates(saveCtx, job.ID, dedupHashBatch)
	if err != nil {
		return false, err
	}
	if len(items) == 0 {
		return false, nil
	}
	paths := make([]string, len(items))
	for i, item := range items {
		paths[i] = item.Path
	}
	cachedHashes, err := m.store.GetDedupFileHashes(saveCtx, paths)
	if err != nil {
		return false, err
	}
	hashes := make(map[string]string, len(items))
	cacheItems := make([]storage.DedupCandidate, 0, len(items))
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if cached, ok := cachedHashes[item.Path]; ok && cached.Size == item.Size && cached.ModNS == item.ModNS && cached.Hash != "" {
			hashes[item.Path] = cached.Hash
			continue
		}
		hash, err := hashDedupFile(ctx, item.Path)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			// 文件在扫描期间消失/不可读：从候选中移除，不影响其它文件。
			if err := m.store.DeleteDedupCandidate(saveCtx, job.ID, item.Path); err != nil {
				return false, err
			}
			continue
		}
		hashes[item.Path] = hash
		cacheItems = append(cacheItems, storage.DedupCandidate{Path: item.Path, Size: item.Size, ModNS: item.ModNS, Hash: hash})
	}
	if err := m.store.PutDedupFileHashes(saveCtx, cacheItems); err != nil {
		return false, err
	}
	if err := m.store.SetDedupCandidateHashes(saveCtx, job.ID, hashes); err != nil {
		return false, err
	}
	total, err := m.store.CountDedupCandidates(saveCtx, job.ID)
	if err != nil {
		return false, err
	}
	remaining, err := m.store.ListUnhashedDedupCandidates(saveCtx, job.ID, 1)
	if err != nil {
		return false, err
	}
	hashed := total - len(remaining)
	progress := 0.1
	if total > 0 {
		progress = 0.1 + 0.75*float64(hashed)/float64(total)
	}
	job.Status = storage.JobDownloading
	job.Progress = progress
	job.Message = fmt.Sprintf("正在计算内容哈希：%d/%d", hashed, total)
	m.save(saveCtx, job)
	return len(remaining) > 0, nil
}

func hashDedupFile(ctx context.Context, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	bufPtr := dedupHashBufPool.Get().(*[]byte)
	buffer := *bufPtr
	defer dedupHashBufPool.Put(bufPtr)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := file.Read(buffer)
		if n > 0 {
			hasher.Write(buffer[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// buildDedupGroups 按"大小 + 内容哈希"分组，合并硬链接别名，并统计每个成员被多少条
// 下载记录/资产引用。只有至少两个独立 inode 的组才会进入清理列表。
func (m *Manager) buildDedupGroups(ctx, saveCtx context.Context, job storage.Job) error {
	job.Status = storage.JobDownloading
	job.Progress = 0.88
	job.Message = "正在整理重复分组"
	m.save(saveCtx, job)

	hashGroups, err := m.store.ListDedupHashGroups(saveCtx, job.ID)
	if err != nil {
		return err
	}
	assetPaths, err := m.localAssetPathMap(saveCtx)
	if err != nil {
		return err
	}
	drafts := make([]storage.DedupGroupDraft, 0, len(hashGroups))
	duplicateFiles := 0
	reclaimable := int64(0)
	for _, hashGroup := range hashGroups {
		if err := ctx.Err(); err != nil {
			return err
		}
		candidates, err := m.store.DedupCandidatesByHash(saveCtx, job.ID, hashGroup.Hash)
		if err != nil {
			return err
		}
		members := collapseDedupAliases(candidates)
		if len(members) < 2 {
			continue
		}
		allPaths := make([]string, 0, len(members)*2)
		for _, member := range members {
			allPaths = append(allPaths, member.paths...)
		}
		refs := map[string][]storage.DedupDownloadRef{}
		rows, err := m.store.DedupDownloadRefs(saveCtx, allPaths)
		if err != nil {
			return err
		}
		for _, row := range rows {
			refs[row.FilePath] = append(refs[row.FilePath], row)
		}
		files := make([]storage.DedupFile, 0, len(members))
		for _, member := range members {
			aliases, err := json.Marshal(member.aliases)
			if err != nil {
				return err
			}
			spellings, err := json.Marshal(member.spellings)
			if err != nil {
				return err
			}
			file := storage.DedupFile{Path: member.path, Aliases: string(aliases), Spellings: string(spellings), Size: hashGroup.Size, ModNS: member.modNS}
			for _, path := range member.paths {
				file.DownloadRefs += len(refs[path])
				file.AssetRefs += len(assetPaths[path])
			}
			for _, path := range member.paths {
				if len(refs[path]) == 0 {
					continue
				}
				sample := refs[path][0]
				file.SampleDownloadID, file.SampleTweetID, file.SampleUsername = sample.ID, sample.TweetID, sample.Username
				break
			}
			files = append(files, file)
		}
		kind := dedupKindForPath(members[0].path)
		drafts = append(drafts, storage.DedupGroupDraft{Hash: hashGroup.Hash, Size: hashGroup.Size, Kind: kind, Files: files})
		duplicateFiles += len(files)
		reclaimable += hashGroup.Size * int64(len(files)-1)
	}
	files, err := m.store.CountDedupCandidates(saveCtx, job.ID)
	if err != nil {
		return err
	}
	// CountDedupCandidates 是裁剪后的大小冲突候选数；界面上的"已扫描"取根目录里发现的
	// 媒体文件总数，从扫描行读取更准确。
	scan, err := m.store.GetDedupScan(saveCtx, job.ID)
	if err != nil {
		return err
	}
	summary := storage.DedupScan{Files: scan.Files, Candidates: files, Groups: len(drafts), DuplicateFiles: duplicateFiles, ReclaimableBytes: reclaimable}
	if err := m.store.UpdateDedupScanPhase(saveCtx, job.ID, storage.DedupPhaseGrouping, scan.Files, files); err != nil {
		return err
	}
	if err := m.store.ReplaceDedupResults(saveCtx, job.ID, drafts, summary); err != nil {
		return err
	}
	_ = m.store.PruneDedupFileHashes(context.Background(), 200000)
	_ = m.store.PruneDedupScans(context.Background(), 10)
	return nil
}

type dedupMember struct {
	path        string
	paths       []string
	aliases     []string
	spellings   []string
	modNS       int64
	info        os.FileInfo
	resolved    string
	resolvedSet bool
}

// collapseDedupAliases 用 os.SameFile 识别硬链接：同一个 inode 的多个目录项属于同一个
// 成员，删除时一并处理，释放空间只按一份计算。os.SameFile 在 Windows 也可用。
func collapseDedupAliases(candidates []storage.DedupCandidate) []dedupMember {
	members := make([]dedupMember, 0, len(candidates))
	for _, candidate := range candidates {
		info, err := os.Stat(candidate.Path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		merged := false
		for i := range members {
			if os.SameFile(members[i].info, info) {
				members[i].paths = append(members[i].paths, candidate.Path)
				candidateResolved, _ := filepath.EvalSymlinks(candidate.Path)
				if !members[i].resolvedSet {
					members[i].resolved, _ = filepath.EvalSymlinks(members[i].path)
					members[i].resolvedSet = true
				}
				if candidateResolved != "" && members[i].resolved != "" && filepath.Clean(candidateResolved) == filepath.Clean(members[i].resolved) {
					// 同一目录项的另一种写法（符号链接目录），不能单独删除。
					members[i].spellings = append(members[i].spellings, candidate.Path)
				} else {
					members[i].aliases = append(members[i].aliases, candidate.Path)
				}
				if candidate.ModNS < members[i].modNS {
					members[i].modNS = candidate.ModNS
				}
				merged = true
				break
			}
		}
		if merged {
			continue
		}
		members = append(members, dedupMember{path: candidate.Path, paths: []string{candidate.Path}, modNS: candidate.ModNS, info: info})
	}
	sort.SliceStable(members, func(i, j int) bool {
		if len(members[i].paths) != len(members[j].paths) {
			return len(members[i].paths) > len(members[j].paths)
		}
		return members[i].path < members[j].path
	})
	return members
}

func dedupKindForPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".mov", ".m4v", ".webm", ".ogv":
		return "video"
	case ".gif":
		return "gif"
	default:
		return "image"
	}
}

func (m *Manager) localAssetPathMap(ctx context.Context) (map[string][]storage.LocalAsset, error) {
	assets, err := m.store.LocalAssets(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[string][]storage.LocalAsset, len(assets))
	for _, asset := range assets {
		path := filepath.Clean(asset.Path)
		result[path] = append(result[path], asset)
	}
	return result, nil
}

func (m *Manager) processDedupCleanup(ctx, saveCtx context.Context, job storage.Job) {
	scanID, err := strconv.ParseInt(strings.TrimPrefix(job.Input, dedupCleanupInput), 10, 64)
	if err != nil || scanID <= 0 {
		m.fail(saveCtx, job, "", fmt.Errorf("清理任务缺少有效的扫描编号"))
		return
	}
	scan, err := m.store.GetDedupScan(saveCtx, scanID)
	if err != nil {
		m.fail(saveCtx, job, "", fmt.Errorf("读取扫描结果失败：%w", err))
		return
	}
	groups, err := m.store.PlannedDedupGroups(saveCtx, scanID, job.ID)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	if len(groups) == 0 {
		job.Status, job.Progress, job.Error = storage.JobCompleted, 1, ""
		job.Message = "没有待清理的重复分组"
		m.save(saveCtx, job)
		return
	}
	assetMap, err := m.localAssetPathMap(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	started := time.Now()
	lastProgressWrite := time.Time{}
	freed, failed, cleaned := int64(0), 0, 0
	flushDeferred := func() {
		if cleaned > 0 {
			_ = m.store.RefreshDedupScanSummary(saveCtx, scanID)
			m.store.InvalidateLibraryDownloadsCache()
		}
	}
	for index, group := range groups {
		if err := ctx.Err(); err != nil {
			flushDeferred()
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		if time.Since(started) > dedupSliceBudget {
			flushDeferred()
			m.save(saveCtx, job)
			m.yieldJob(saveCtx, job, fmt.Sprintf("已清理 %d/%d 组，稍后继续", index, len(groups)))
			return
		}
		groupFreed, err := m.cleanupDedupGroup(ctx, saveCtx, scan, group, assetMap)
		if err != nil {
			if ctx.Err() != nil {
				flushDeferred()
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			failed++
			_ = m.store.MarkDedupGroupFailed(saveCtx, group.ID, job.ID, err.Error())
			continue
		}
		cleaned++
		freed += groupFreed
		job.Status = storage.JobDownloading
		job.Progress = float64(index+1) / float64(len(groups))
		job.Message = fmt.Sprintf("正在清理重复媒体：%d/%d 组，已释放 %s", index+1, len(groups), formatBytes(freed))
		if now := time.Now(); now.Sub(lastProgressWrite) >= progressWriteInterval {
			lastProgressWrite = now
			m.save(saveCtx, job)
		}
	}
	_ = m.store.RefreshDedupScanSummary(saveCtx, scanID)
	if cleaned > 0 {
		m.store.InvalidateLibraryDownloadsCache()
	}
	job.Progress = 1
	if failed > 0 {
		job.Status = storage.JobCompletedWithErrors
		job.Error = fmt.Sprintf("%d 组清理失败，可重试任务", failed)
		job.Message = fmt.Sprintf("清理完成：%d 组，释放 %s，%d 组失败", cleaned, formatBytes(freed), failed)
	} else {
		job.Status = storage.JobCompleted
		job.Error = ""
		job.Message = fmt.Sprintf("清理完成：%d 组，释放 %s", cleaned, formatBytes(freed))
	}
	m.save(saveCtx, job)
}

// cleanupDedupGroup 校验保留副本与待删除副本的内容，然后改写引用并删除文件。
// 任何校验不通过的文件都不会被删除；至少保证保留副本可读且哈希一致。
func (m *Manager) cleanupDedupGroup(ctx, saveCtx context.Context, scan storage.DedupScan, group storage.DedupGroup, assetMap map[string][]storage.LocalAsset) (int64, error) {
	if len(group.Files) < 2 {
		return 0, fmt.Errorf("重复分组不完整")
	}
	keeper := findDedupFile(group.Files, group.KeepPath)
	if keeper == nil {
		keeper = findDedupFile(group.Files, storage.ChooseDedupKeeper(group.Files, "referenced", ""))
	}
	if keeper == nil {
		return 0, fmt.Errorf("没有可用的保留文件")
	}
	keeperPath, err := verifiedDedupPath(ctx, keeper, group.Size, group.Hash)
	if err != nil {
		return 0, fmt.Errorf("保留文件校验失败：%w", err)
	}
	// 代表路径、硬链接、目录别名在扫描后都可能独立变化。后续只处理逐个核验过的路径。
	var keepAliases, deletedPaths, allVictimPaths, removePaths []string
	freed := int64(0)
	for _, file := range group.Files {
		isKeeper := file.ID == keeper.ID
		if file.Status == storage.DedupFileSkipped {
			continue
		}
		verified, changed := false, false
		entries := file.DeletePaths()
		entryCount := len(entries)
		for i, path := range append(entries, file.SpellingPaths()...) {
			if filepath.Clean(path) == filepath.Clean(keeperPath) {
				continue
			}
			err := verifyDedupFile(ctx, path, group.Size, group.Hash)
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				changed = true
				continue
			}
			if isKeeper {
				keepAliases = append(keepAliases, path)
			} else {
				allVictimPaths = append(allVictimPaths, path)
			}
			// 缺失路径仅修复引用。目录拼写与主路径是同一目录项，不能再次删除。
			if err == nil && i < entryCount {
				removePaths = append(removePaths, path)
				verified = true
			}
		}
		if isKeeper {
			continue
		}
		if changed {
			if err := m.store.MarkDedupFileStatus(saveCtx, group.ID, group.CleanupJobID, file.Path, storage.DedupFileSkipped); err != nil {
				return 0, err
			}
		} else {
			deletedPaths = append(deletedPaths, file.Path)
		}
		if verified {
			freed += group.Size
		}
	}
	if len(allVictimPaths) == 0 {
		return 0, fmt.Errorf("没有可安全删除的副本")
	}
	if assetMap == nil {
		var err error
		assetMap, err = m.localAssetPathMap(saveCtx)
		if err != nil {
			return 0, err
		}
	}
	keepAssetID := ""
	if assets := assetMap[filepath.Clean(keeperPath)]; len(assets) > 0 {
		keepAssetID = assets[0].ID
	}
	victimAssets := map[string]struct{}{}
	victimAssetPaths := map[string]struct{}{}
	for _, path := range append(allVictimPaths, keepAliases...) {
		clean := filepath.Clean(path)
		for _, asset := range assetMap[clean] {
			if asset.ID != keepAssetID {
				victimAssets[asset.ID] = struct{}{}
				victimAssetPaths[clean] = struct{}{}
			}
		}
	}
	assetIDs := make([]string, 0, len(victimAssets))
	for id := range victimAssets {
		assetIDs = append(assetIDs, id)
	}
	sort.Strings(assetIDs)
	if err := verifyDedupFile(ctx, keeperPath, group.Size, group.Hash); err != nil {
		return 0, fmt.Errorf("保留文件校验失败：%w", err)
	}
	note := ""
	if err := m.store.ApplyDedupCleanup(saveCtx, storage.DedupCleanup{
		GroupID:          group.ID,
		CleanupJobID:     group.CleanupJobID,
		ScanJobID:        scan.JobID,
		KeepPath:         keeperPath,
		KeepMemberPath:   keeper.Path,
		KeepAssetID:      keepAssetID,
		VictimAssetIDs:   assetIDs,
		AllVictimPaths:   allVictimPaths,
		KeepAliasPaths:   keepAliases,
		DeletedPaths:     deletedPaths,
		Size:             group.Size,
		Hash:             group.Hash,
		FreedBytes:       freed,
		DeferPostActions: true,
	}); err != nil {
		return 0, err
	}
	// 增量更新进程内 assetMap，避免后续分组再次全表加载 assets。
	for clean := range victimAssetPaths {
		remaining := assetMap[clean][:0]
		for _, asset := range assetMap[clean] {
			if _, deleted := victimAssets[asset.ID]; !deleted {
				remaining = append(remaining, asset)
			}
		}
		if len(remaining) == 0 {
			delete(assetMap, clean)
		} else {
			assetMap[clean] = remaining
		}
	}
	// 数据库已提交：从这里开始只删除文件。失败只会留下无引用的孤儿文件，下次扫描可见。
	var removeErrors []string
	for _, path := range removePaths {
		if err := verifyDedupFile(ctx, path, group.Size, group.Hash); err != nil {
			removeErrors = append(removeErrors, fmt.Sprintf("%s: %v", filepath.Base(path), err))
			continue
		}
		if err := os.Remove(path); err != nil {
			removeErrors = append(removeErrors, fmt.Sprintf("%s: %v", filepath.Base(path), err))
			continue
		}
		_ = os.Remove(path + dedupPreviewSuffix)
	}
	if len(removeErrors) > 0 {
		note = "部分文件删除失败：" + strings.Join(removeErrors, "; ")
		_ = m.store.MarkDedupGroupNote(saveCtx, group.ID, note)
	}
	return freed, nil
}

func findDedupFile(files []storage.DedupFile, path string) *storage.DedupFile {
	path = filepath.Clean(path)
	for i := range files {
		for _, candidate := range files[i].AllPaths() {
			if filepath.Clean(candidate) == path {
				return &files[i]
			}
		}
	}
	return nil
}

func verifyDedupFile(ctx context.Context, path string, size int64, hash string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("不是普通文件")
	}
	if info.Size() != size {
		return fmt.Errorf("文件大小已变化")
	}
	actual, err := hashDedupFile(ctx, path)
	if err != nil {
		return err
	}
	if actual != hash {
		return fmt.Errorf("文件内容已变化")
	}
	return nil
}

// verifiedDedupPath 返回成员中第一个内容校验通过的路径。硬链接成员的代表路径可能
// 在扫描后被单独删除，此时仍可通过别名保留同一 inode。
func verifiedDedupPath(ctx context.Context, file *storage.DedupFile, size int64, hash string) (string, error) {
	var lastErr error
	for _, path := range file.AllPaths() {
		if err := verifyDedupFile(ctx, path, size, hash); err == nil {
			return path, nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = os.ErrNotExist
	}
	return "", lastErr
}
