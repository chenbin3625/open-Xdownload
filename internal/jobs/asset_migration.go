package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// Copy and switch associations one record at a time. Sources and old asset IDs
// remain available; a recovered job can repeat the scan without moving them again.
func (m *Manager) processAssetMigration(ctx, saveCtx context.Context, job storage.Job) {
	document, err := m.store.FreezeJobStorage(saveCtx, job.ID)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	if !document.Enabled {
		m.fail(saveCtx, job, "", errors.New("请先启用分类存储"))
		return
	}
	roots, err := m.store.DownloadRoots(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	progress, err := m.store.GetAssetMigrationProgress(saveCtx, job.ID)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	openedRoots := make(map[string]*os.Root, len(roots))
	defer func() {
		for _, root := range openedRoots {
			_ = root.Close()
		}
	}()
	for _, rootPath := range roots {
		if root, openErr := os.OpenRoot(rootPath); openErr == nil {
			openedRoots[rootPath] = root
		}
	}
	// 进度行每处理一条都要写（崩溃后从 LastID 继续）；但 job 行更新会顺带发布一次
	// SSE，逐条发布在大批量迁移时既抢写锁又刷爆前端事件流，按 progressWriteInterval
	// 节流即可，终态仍即时写入。
	sliceStart := time.Now()
	processedInSlice := 0
	lastProgressWrite := time.Time{}
	for {
		records, err := m.store.AssetMigrationDownloads(saveCtx, progress.LastID, progress.MaxID)
		if err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
		if len(records) == 0 {
			break
		}
		for _, record := range records {
			if ctx.Err() != nil {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			if processedInSlice > 0 && time.Since(sliceStart) >= archiveSliceBudget {
				m.yieldJob(saveCtx, job, fmt.Sprintf("历史资源迁移：已处理 %d/%d，稍后继续", progress.Processed, progress.Total))
				return
			}
			if err := m.migrateDownloadAssetWithRoots(ctx, saveCtx, job, document, record, roots, openedRoots); err != nil {
				if ctx.Err() != nil {
					m.handleInterrupt(ctx, saveCtx, job)
					return
				}
				var databaseError interface{ Code() int }
				if storage.IsSQLiteBusyError(err) || errors.As(err, &databaseError) {
					m.fail(saveCtx, job, record.MediaURL, err)
					return
				}
				if isDiskFatalError(err) {
					m.fail(saveCtx, job, record.MediaURL, fmt.Errorf("磁盘写入失败，中止迁移: %w", err))
					return
				}
				progress.Failed++
				if _, saveErr := m.store.CreateFailedMedia(saveCtx, storage.FailedMedia{JobID: job.ID, MediaURL: record.MediaURL, Error: fmt.Sprintf("download %d: %v", record.ID, err)}); saveErr != nil {
					m.fail(saveCtx, job, "", saveErr)
					return
				}
			}
			processedInSlice++
			progress.Processed++
			progress.LastID = record.ID
			if err := m.store.SaveAssetMigrationProgress(saveCtx, progress); err != nil {
				m.fail(saveCtx, job, "", err)
				return
			}
			m.markProgress(job.ID)
			if now := time.Now(); now.Sub(lastProgressWrite) >= progressWriteInterval {
				lastProgressWrite = now
				job.Status = storage.JobDownloading
				job.Progress = float64(progress.Processed) / float64(max(1, progress.Total))
				job.Message = fmt.Sprintf("历史资源迁移：已处理 %d/%d，失败 %d", progress.Processed, progress.Total, progress.Failed)
				m.save(saveCtx, job)
			}
		}
	}
	job.Status, job.Progress, job.Error = storage.JobCompleted, 1, ""
	job.Message = fmt.Sprintf("历史资源迁移完成：%d 条，源文件已保留", progress.Processed)
	if progress.Failed > 0 {
		job.Status = storage.JobCompletedWithErrors
		job.Error = fmt.Sprintf("%d 条迁移失败，可重试任务", progress.Failed)
	}
	m.save(saveCtx, job)
}

// verifyMigrationStoredAsset 校验迁移目标上已有对象是否仍与资产记录一致。
// 先用 HEAD/stat 检查存在与大小（避免仅因大小不符就对 S3 发起整对象 GET），
// 大小一致时必须再校验 SHA-256，防止数据库哈希命中但实际内容已损坏/被替换。
func verifyMigrationStoredAsset(ctx context.Context, target config.StorageTarget, asset storage.Asset) (bool, error) {
	size, ok, statErr := filestore.StatAsset(ctx, target, asset.Key)
	if statErr != nil {
		if isAssetNotExistError(statErr) {
			return false, nil
		}
		return false, statErr
	}
	if !ok || size != asset.Size {
		return false, nil
	}
	return verifyStoredAsset(ctx, target, asset)
}

func (m *Manager) migrateDownloadAsset(ctx, saveCtx context.Context, job storage.Job, document config.StorageDocument, record storage.DownloadRecord, roots []string) error {
	return m.migrateDownloadAssetWithRoots(ctx, saveCtx, job, document, record, roots, nil)
}

func (m *Manager) migrateDownloadAssetWithRoots(ctx, saveCtx context.Context, job storage.Job, document config.StorageDocument, record storage.DownloadRecord, roots []string, openedRoots map[string]*os.Root) error {
	key := downloader.MediaIdentity(record.MediaURL)
	if key == "" {
		key = fmt.Sprintf("legacy-%d", record.ID)
	}
	release, err := m.lockMedia(ctx, key)
	if err != nil {
		return err
	}
	defer release()
	links, err := m.store.DownloadAssets(saveCtx, record.ID)
	if err != nil {
		return err
	}
	if len(links) == 0 && strings.TrimSpace(record.FilePath) == "" {
		return fmt.Errorf("历史记录没有资产位置或源文件路径")
	}
	ext := strings.ToLower(filepath.Ext(record.FilePath))
	kind := classifyMigrationAssetKind(record, links, ext)
	_, destTarget, hasDestTargetErr := document.Rule(kind)

	var tempDir string
	defer func() {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
	}()
	ensureTempDir := func() (string, error) {
		if tempDir != "" {
			return tempDir, nil
		}
		dir, dirErr := createAssetTempDir(document, kind, "migration-")
		if dirErr != nil {
			return "", dirErr
		}
		tempDir = dir
		return tempDir, nil
	}

	reuseExistingHash := func(hash string) (bool, error) {
		if hash == "" || hasDestTargetErr != nil {
			return false, nil
		}
		candidates, findErr := m.store.FindAssetsByHash(saveCtx, hash, kind)
		if findErr != nil {
			return false, findErr
		}
		for i := range candidates {
			existing := candidates[i]
			if existing.TargetID != destTarget.ID || existing.TargetVersion != destTarget.Version || existing.PolicyVersion != document.Version {
				continue
			}
			// 只按数据库里的历史哈希匹配不够：最旧的同哈希行可能对应被替换/损坏的
			// 对象，必须逐个校验实际大小与 SHA-256，健康的其它副本可直接复用。
			ok, verifyErr := verifyMigrationStoredAsset(ctx, destTarget, existing)
			if verifyErr != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return false, verifyErr
			}
			if !ok {
				continue
			}
			if err := m.store.LinkDownloadAsset(saveCtx, record.ID, kind, existing.ID); err != nil {
				return false, err
			}
			if err := m.store.SetMediaAsset(saveCtx, storage.MediaAsset{MediaKey: key, Kind: kind, AssetID: existing.ID, JobID: job.ID, Status: "ready"}); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, nil
	}

	source := assetInput{}
	var original storage.Asset
	if id := links[kind]; id != "" {
		original, err = m.store.GetAsset(saveCtx, id)
		if err != nil {
			return err
		}
		if original.PolicyVersion == document.Version {
			if target, found := findStorageTarget(document, original.TargetID, original.TargetVersion); found {
				ok, verifyErr := verifyMigrationStoredAsset(ctx, target, original)
				if verifyErr != nil {
					if isAssetNotExistError(verifyErr) {
						ok = false
					} else if ctx.Err() != nil {
						return ctx.Err()
					} else {
						return verifyErr
					}
				}
				if ok {
					if err := m.store.SetMediaAsset(saveCtx, storage.MediaAsset{MediaKey: key, Kind: kind, AssetID: original.ID, JobID: job.ID, Status: "ready"}); err != nil {
						return err
					}
					return nil
				}
			}
			original = storage.Asset{}
		} else {
			if reused, reuseErr := reuseExistingHash(original.ContentHash); reuseErr != nil {
				return reuseErr
			} else if reused {
				return nil
			}
			dir, dirErr := ensureTempDir()
			if dirErr != nil {
				return dirErr
			}
			source, err = m.copyAssetToTemp(ctx, original, dir)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !isAssetNotExistError(err) && !errors.Is(err, errStorageTargetNotFound) {
					return err
				}
				original = storage.Asset{}
				source = assetInput{}
				err = nil
			} else {
				source.tempOwned = true
			}
		}
	}
	if source.path == "" {
		// Only registered legacy download roots are eligible as migration sources.
		for _, rootPath := range roots {
			relative, relErr := filepath.Rel(rootPath, record.FilePath)
			if relErr != nil || !filepath.IsLocal(relative) {
				continue
			}
			root := openedRoots[rootPath]
			var closeRoot bool
			if root == nil {
				opened, openErr := os.OpenRoot(rootPath)
				if openErr != nil {
					continue
				}
				root = opened
				closeRoot = true
			}
			file, openErr := root.Open(relative)
			if closeRoot {
				_ = root.Close()
			}
			if openErr != nil {
				err = openErr
				continue
			}
			info, statErr := file.Stat()
			if statErr != nil || !info.Mode().IsRegular() {
				file.Close()
				return fmt.Errorf("历史文件不是普通文件")
			}
			// 先直接流式计算源文件哈希并检查目标版本是否已存在同内容资产，命中则零拷贝复用、完全跳过临时文件复制。
			hasher := sha256.New()
			size, hashErr := io.Copy(hasher, &migrationReader{ctx: ctx, source: file})
			if hashErr != nil {
				file.Close()
				err = hashErr
				break
			}
			hash := hex.EncodeToString(hasher.Sum(nil))
			if reused, reuseErr := reuseExistingHash(hash); reuseErr != nil {
				file.Close()
				return reuseErr
			} else if reused {
				file.Close()
				return nil
			}
			if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
				file.Close()
				return seekErr
			}
			dir, dirErr := ensureTempDir()
			if dirErr != nil {
				file.Close()
				return dirErr
			}
			tmpPath := filepath.Join(dir, "source"+ext)
			out, createErr := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if createErr != nil {
				file.Close()
				return createErr
			}
			secondHasher := sha256.New()
			copiedSize, copyErr := io.Copy(io.MultiWriter(out, secondHasher), &migrationReader{ctx: ctx, source: file})
			if copyErr == nil {
				copyErr = out.Sync()
			}
			closeErr := out.Close()
			file.Close()
			if copyErr == nil {
				copyErr = closeErr
			}
			err = copyErr
			if err == nil {
				if copiedSize != size {
					_ = os.Remove(tmpPath)
					return fmt.Errorf("迁移复制期间源文件大小发生变化: 预期 %d 字节，实际 %d 字节", size, copiedSize)
				}
				copiedHash := hex.EncodeToString(secondHasher.Sum(nil))
				if copiedHash != hash {
					_ = os.Remove(tmpPath)
					return fmt.Errorf("迁移复制期间源文件内容发生变化: 哈希不一致")
				}
				source = assetInput{path: tmpPath, hash: hash, size: size, tempOwned: true}
			} else {
				_ = os.Remove(tmpPath)
			}
			break
		}
		if err != nil {
			return err
		}
		if source.path == "" {
			return fmt.Errorf("历史文件不在可信目录内或不可读取")
		}
	}
	tweet, media, index, err := m.store.AssetContext(saveCtx, key)
	if err != nil {
		return err
	}
	loadedFromContext := tweet.ID != "" && tweet.ID == record.TweetID && len(tweet.Media) > 0
	if tweet.ID == "" {
		tweet.ID, tweet.CreatedAt = record.TweetID, record.CreatedAt
		media.ID = key
		media.Type = parser.MediaVideo
		if kind == config.AssetImage {
			media.Type = parser.MediaPhoto
		}
	}
	if strings.TrimSpace(record.TweetID) != "" && !loadedFromContext {
		if archived, loadErr := m.store.GetTweet(saveCtx, record.TweetID); loadErr == nil {
			tweet = archived.TweetData
			for i, item := range tweet.Media {
				itemURL := parser.MediaDownloadURL(item)
				if (media.ID != "" && item.ID == media.ID) || itemURL == record.MediaURL || (key != "" && downloader.MediaIdentity(itemURL) == key) {
					media = item
					index = i
					break
				}
			}
		}
	}
	if original.ID == "" || original.PolicyVersion != document.Version {
		original, err = m.saveAsset(ctx, saveCtx, document, kind, tweet, media, index, source)
		if err != nil {
			return err
		}
		if err := m.store.LinkDownloadAsset(saveCtx, record.ID, kind, original.ID); err != nil {
			return err
		}
	}
	if err := m.store.SetMediaAsset(saveCtx, storage.MediaAsset{MediaKey: key, Kind: kind, AssetID: original.ID, JobID: job.ID, Status: "ready"}); err != nil {
		return err
	}
	return nil
}

type migrationReader struct {
	ctx    context.Context
	source io.Reader
}

func (r *migrationReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(p)
}

func classifyMigrationAssetKind(record storage.DownloadRecord, links map[config.AssetKind]string, ext string) config.AssetKind {
	if links[config.AssetVideo] != "" {
		return config.AssetVideo
	}
	if links[config.AssetImage] != "" {
		return config.AssetImage
	}
	switch ext {
	case ".jpg", ".jpeg", ".png", ".webp", ".avif", ".gif":
		return config.AssetImage
	case ".mp4", ".mov", ".m4v", ".webm", ".ogv", ".mkv", ".avi", ".m3u8":
		return config.AssetVideo
	}
	if isPhotoURL(record.MediaURL) {
		return config.AssetImage
	}
	return config.AssetVideo
}
