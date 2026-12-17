package jobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/metadata"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/minio/minio-go/v7"
)

func newAssetID() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes[:]), nil
}

// assetInput 是待写入资产的源文件。Hash/Size 已知时（下载器在写盘时已经算过、
// 或复制源文件时边拷边算）跳过 filestore.AssetHash 的整文件重读。
// tempOwned 为 true 表示该文件是本次刚写入临时目录的新文件，可零拷贝硬链接/重命名发布。
type assetInput struct {
	path      string
	hash      string
	size      int64
	tempOwned bool
}

func putAssetForInput(ctx context.Context, target config.StorageTarget, key string, source assetInput, contentType, assetID string) (string, error) {
	if source.tempOwned {
		return filestore.PutAssetFromTemp(ctx, target, key, source.path, contentType, assetID)
	}
	return filestore.PutAsset(ctx, target, key, source.path, contentType, assetID)
}

// removeWrittenAsset 在 CreateAsset 入库失败时尽力回滚刚刚新写入且尚未被数据库追踪的
// 物理文件/对象，避免在存储目标留下孤儿文件。调用方必须只在确认 key 不是既有已追踪记录
// 时才调用本函数。
func removeWrittenAsset(target config.StorageTarget, key string) {
	if strings.TrimSpace(key) == "" {
		return
	}
	if target.Type == "s3" {
		client, err := filestore.S3Client(target)
		if err != nil {
			log.Printf("rollback s3 asset %s/%s: %v", target.ID, key, err)
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.RemoveObject(cleanCtx, target.Bucket, key, minio.RemoveObjectOptions{}); err != nil && !isAssetNotExistError(err) {
			log.Printf("rollback s3 asset %s/%s: %v", target.ID, key, err)
		}
		return
	}
	root, err := os.OpenRoot(target.Root)
	if err != nil {
		log.Printf("rollback local asset %s/%s: %v", target.ID, key, err)
		return
	}
	defer root.Close()
	if err := root.Remove(filepath.FromSlash(key)); err != nil && !os.IsNotExist(err) {
		log.Printf("rollback local asset %s/%s: %v", target.ID, key, err)
	}
}

type preparedAsset struct {
	asset          storage.Asset
	needsCreate    bool
	rollbackTarget config.StorageTarget
	rollbackKey    string
}

func verifyStoredAsset(ctx context.Context, target config.StorageTarget, asset storage.Asset) (bool, error) {
	file, size, err := filestore.OpenAsset(ctx, target, asset.Key)
	if err != nil {
		if isAssetNotExistError(err) {
			return false, nil
		}
		return false, err
	}
	defer file.Close()
	if size != asset.Size {
		return false, nil
	}
	if len(asset.ContentHash) != sha256.Size*2 {
		return true, nil
	}
	h := sha256.New()
	_, err = io.Copy(h, &migrationReader{ctx: ctx, source: file})
	return hex.EncodeToString(h.Sum(nil)) == asset.ContentHash, err
}

func (m *Manager) prepareAsset(ctx, saveCtx context.Context, document config.StorageDocument, kind config.AssetKind, tweet parser.TweetData, media parser.Media, index int, source assetInput) (preparedAsset, error) {
	rule, target, err := document.Rule(kind)
	if err != nil {
		return preparedAsset{}, err
	}
	hash, size := source.hash, source.size
	if hash == "" || size <= 0 {
		if hash, size, err = filestore.AssetHash(ctx, source.path); err != nil {
			return preparedAsset{}, err
		}
	}
	ext := strings.TrimPrefix(filepath.Ext(source.path), ".")
	if ext == "jpeg" {
		ext = "jpg"
	}
	contentType := mime.TypeByExtension("." + ext)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	existing, err := m.store.FindAssetHash(saveCtx, hash, kind, target, document.Version)
	if err != nil {
		return preparedAsset{}, err
	}
	if existing != nil && existing.PolicyVersion == document.Version {
		if ok, err := verifyStoredAsset(ctx, target, *existing); err != nil {
			return preparedAsset{}, err
		} else if ok {
			return preparedAsset{asset: *existing}, nil
		}
		id, err := newAssetID()
		if err != nil {
			return preparedAsset{}, err
		}
		ct := existing.ContentType
		if ct == "" {
			ct = contentType
		}
		restoredKey, err := putAssetForInput(ctx, target, existing.Key, source, ct, id)
		if err != nil {
			return preparedAsset{}, err
		}
		if restoredKey == existing.Key {
			return preparedAsset{asset: *existing}, nil
		}
		replacement := *existing
		replacement.ID, replacement.Key = id, restoredKey
		replacement.Size, replacement.ContentType = size, ct
		return preparedAsset{
			asset:          replacement,
			needsCreate:    true,
			rollbackTarget: target,
			rollbackKey:    restoredKey,
		}, nil
	}
	desiredKey, err := filestore.TemplatePath(rule, kind, tweet, media, index, ext)
	if err != nil {
		return preparedAsset{}, err
	}
	if existing != nil && desiredKey == existing.Key {
		// 策略升级但目标与模板渲染后的 object_key 与既有同哈希资产一致：
		// 直接复用（或在物理文件丢失时恢复到）既有 key，再通过 CreateAsset 的
		// ON CONFLICT UPSERT 升级 policy_version 并保留原有 Asset.ID，避免碰撞改名。
		ct := existing.ContentType
		if ct == "" {
			ct = contentType
		}
		if ok, err := verifyStoredAsset(ctx, target, *existing); err != nil {
			return preparedAsset{}, err
		} else if ok {
			upgraded := *existing
			upgraded.PolicyVersion = document.Version
			upgraded.Size = size
			upgraded.ContentType = ct
			return preparedAsset{asset: upgraded, needsCreate: true}, nil
		}
		id, err := newAssetID()
		if err != nil {
			return preparedAsset{}, err
		}
		restoredKey, err := putAssetForInput(ctx, target, existing.Key, source, ct, id)
		if err != nil {
			return preparedAsset{}, err
		}
		candidate := *existing
		candidate.PolicyVersion = document.Version
		candidate.Size = size
		candidate.ContentType = ct
		rollbackKey := ""
		if restoredKey != existing.Key {
			candidate.ID, candidate.Key = id, restoredKey
			rollbackKey = restoredKey
		}
		return preparedAsset{
			asset:          candidate,
			needsCreate:    true,
			rollbackTarget: target,
			rollbackKey:    rollbackKey,
		}, nil
	}
	id, err := newAssetID()
	if err != nil {
		return preparedAsset{}, err
	}
	writtenKey, err := putAssetForInput(ctx, target, desiredKey, source, contentType, id)
	if err != nil {
		return preparedAsset{}, err
	}
	return preparedAsset{
		asset: storage.Asset{
			ID:            id,
			Kind:          kind,
			PolicyVersion: document.Version,
			TargetID:      target.ID,
			TargetVersion: target.Version,
			Key:           writtenKey,
			ContentHash:   hash,
			Size:          size,
			ContentType:   contentType,
		},
		needsCreate:    true,
		rollbackTarget: target,
		rollbackKey:    writtenKey,
	}, nil
}

func (m *Manager) saveAsset(ctx, saveCtx context.Context, document config.StorageDocument, kind config.AssetKind, tweet parser.TweetData, media parser.Media, index int, source assetInput) (storage.Asset, error) {
	prep, err := m.prepareAsset(ctx, saveCtx, document, kind, tweet, media, index, source)
	if err != nil {
		return storage.Asset{}, err
	}
	if !prep.needsCreate {
		return prep.asset, nil
	}
	created, err := m.store.CreateAsset(saveCtx, prep.asset)
	if err != nil {
		if prep.rollbackKey != "" {
			removeWrittenAsset(prep.rollbackTarget, prep.rollbackKey)
		}
		return storage.Asset{}, err
	}
	return created, nil
}

// reusableMedia 表示一个已经存在于磁盘（或对象存储）上的副本。新的下载记录可以直接
// 指向它，不再下载、也不再写入第二份文件。
type reusableMedia struct {
	asset *storage.Asset
	doc   *config.StorageDocument
	path  string
	size  int64
	hash  string
}

// assetAvailable 检查资产指向的字节仍然可读，并返回已解析的 StorageDocument，
// 避免调用方重复查询策略版本与二次 OpenAsset。
func (m *Manager) assetAvailable(ctx context.Context, asset storage.Asset) (config.StorageDocument, bool) {
	document, err := m.store.GetStorageVersion(ctx, asset.PolicyVersion)
	if err != nil {
		return config.StorageDocument{}, false
	}
	for _, target := range document.Targets {
		if target.ID == asset.TargetID && target.Version == asset.TargetVersion {
			ok, err := verifyStoredAsset(ctx, target, asset)
			return document, ok && err == nil
		}
	}
	return config.StorageDocument{}, false
}

// findReusableMedia 按媒体身份查找已有副本。它覆盖两类历史数据：
//   - 资产模式下已下载、但 media_assets 映射丢失的记录（download_assets 仍在）；
//   - 启用资产存储之前用本地模式下载的文件（没有资产行，只有 downloads.file_path）。
func (m *Manager) findReusableMedia(ctx, saveCtx context.Context, key string, kind config.AssetKind) (*reusableMedia, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	for offset := 0; ; offset += storage.MaxMediaCopyLookup {
		copies, err := m.store.FindDownloadsByMediaKeyPage(saveCtx, key, storage.MaxMediaCopyLookup, offset)
		if err != nil {
			return nil, err
		}
		for _, copy := range copies {
			links, err := m.store.DownloadAssets(saveCtx, copy.ID)
			if err != nil {
				return nil, err
			}
			if id := links[kind]; id != "" {
				asset, err := m.store.GetAsset(saveCtx, id)
				if err == nil {
					if doc, ok := m.assetAvailable(ctx, asset); ok {
						return &reusableMedia{asset: &asset, doc: &doc, size: asset.Size, hash: asset.ContentHash}, nil
					}
				}
			}
			path := strings.TrimSpace(copy.FilePath)
			if id := assetIDFromPath(path); id != "" {
				asset, err := m.store.GetAsset(saveCtx, id)
				if err == nil {
					if doc, ok := m.assetAvailable(ctx, asset); ok {
						return &reusableMedia{asset: &asset, doc: &doc, size: asset.Size, hash: asset.ContentHash}, nil
					}
				}
				continue
			}
			archived, size, err := archivedFileState(ctx, copy)
			if err != nil {
				return nil, err
			}
			if !archived {
				continue
			}
			return &reusableMedia{path: filepath.Clean(path), size: size, hash: copy.ContentHash}, nil
		}
		if len(copies) < storage.MaxMediaCopyLookup {
			return nil, nil
		}
	}
}

// assetIDFromPath 解析 "asset:<id>/<filename>" 形式的记录路径。
func assetIDFromPath(path string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(path), "asset:")
	if !ok {
		return ""
	}
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	return rest
}

// findReusableAssetByHash 查找内容相同且仍可读的资产，不限制存储策略版本与目标。
// 同一张图片以不同媒体 ID 再次出现时，复用已有资产即可，不必再落盘第二份。
func (m *Manager) findReusableAssetByHash(ctx, saveCtx context.Context, hash string, kind config.AssetKind) (*storage.Asset, *config.StorageDocument, error) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return nil, nil, nil
	}
	assets, err := m.store.FindAssetsByHash(saveCtx, hash, kind)
	if err != nil {
		return nil, nil, err
	}
	for i := range assets {
		if doc, ok := m.assetAvailable(ctx, assets[i]); ok {
			return &assets[i], &doc, nil
		}
	}
	return nil, nil, nil
}

// findReusableFileByHash 查找内容相同的历史本地文件。资产存储启用前的下载记录没有
// 资产行，只能按 downloads.file_path 复用；返回空路径表示没有可用副本。
func (m *Manager) findReusableFileByHash(ctx, saveCtx context.Context, hash, source string) (string, int64, error) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return "", 0, nil
	}
	source = filepath.Clean(source)
	for offset := 0; ; offset += storage.MaxMediaCopyLookup {
		copies, err := m.store.FindDownloadsByContentHashPage(saveCtx, hash, storage.MaxMediaCopyLookup, offset)
		if err != nil {
			return "", 0, err
		}
		for _, copy := range copies {
			path := strings.TrimSpace(copy.FilePath)
			if path == "" || assetIDFromPath(path) != "" || filepath.Clean(path) == source {
				continue
			}
			archived, size, err := archivedFileState(ctx, copy)
			if err != nil {
				return "", 0, err
			}
			if !archived {
				continue
			}
			return filepath.Clean(path), size, nil
		}
		if len(copies) < storage.MaxMediaCopyLookup {
			return "", 0, nil
		}
	}
}

// recordReusedPath 让新的下载记录直接指向已有的本地文件，避免下载或再存一份。
// 已有记录的文件仍在时保持原记录不变，避免重复记录打乱媒体库的展示顺序。
func (m *Manager) recordReusedPath(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, existing *storage.DownloadRecord, filePath string, size int64, contentHash, mediaURL, tweetID, preview string, photo, skipped bool) (mediaDownloadResult, error) {
	if existing != nil {
		if archived, _, err := archivedFileState(ctx, *existing); err != nil {
			return mediaDownloadResult{}, err
		} else if archived {
			if !photo {
				if localStore, storeErr := filestore.New(cfg); storeErr == nil {
					m.ensureVideoPoster(ctx, cfg, localStore, existing, preview)
				}
			}
			return mediaDownloadResult{skipped: true}, nil
		}
	}
	record, err := m.store.CreateDownload(saveCtx, storage.DownloadRecord{
		JobID:       job.ID,
		TweetID:     tweetID,
		MediaURL:    mediaURL,
		ContentHash: contentHash,
		PreviewURL:  preview,
		FilePath:    filepath.Clean(filePath),
		Bytes:       size,
	})
	if err != nil {
		return mediaDownloadResult{}, err
	}
	if !photo {
		if localStore, storeErr := filestore.New(cfg); storeErr == nil {
			m.ensureVideoPoster(ctx, cfg, localStore, &record, preview)
		}
	}
	return mediaDownloadResult{skipped: skipped}, nil
}

func (m *Manager) downloadAssetMedia(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, document config.StorageDocument, mediaURL, tweetID string, photo bool, published time.Time, previewURLs ...string) (mediaDownloadResult, error) {
	return m.downloadMediaWithContext(ctx, saveCtx, job, cfg, mediaDownloadOptions{document: &document}, mediaURL, tweetID, "", "", photo, published, previewURLs...)
}

func (m *Manager) downloadAssetMediaWithTweet(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, document config.StorageDocument, tweetHint *parser.TweetData, existing *storage.DownloadRecord, skipRemote mediaDownloadResult, key, mediaURL, tweetID string, photo bool, published time.Time, mediaOptions downloader.Options, previewURLs ...string) (mediaDownloadResult, error) {
	kind := config.AssetVideo
	mediaType := parser.MediaVideo
	if photo {
		kind = config.AssetImage
		mediaType = parser.MediaPhoto
	}
	tweet := parser.TweetData{ID: tweetID, CreatedAt: published}
	if tweetHint != nil && (tweetHint.ID == tweetID || tweetID == "") {
		tweet = *tweetHint
	} else {
		if contextTweet, _, _, contextErr := m.store.AssetContext(saveCtx, key); contextErr != nil {
			return mediaDownloadResult{}, contextErr
		} else if contextTweet.ID != "" {
			tweet = contextTweet
		}
		if archived, err := m.store.GetTweet(saveCtx, tweetID); err == nil {
			tweet = archived.TweetData
		}
	}
	media := parser.Media{ID: key, Type: mediaType, BestURL: mediaURL}
	index := 0
	for i, item := range tweet.Media {
		itemURL := parser.MediaDownloadURL(item)
		if itemURL == mediaURL || (key != "" && downloader.MediaIdentity(itemURL) == key) {
			media = item
			index = i
			break
		}
	}
	if media.ID == "" {
		media.ID = key
	}
	// 先按媒体身份找现有副本，再按 media_assets 找资产。这样无论记录来自资产模式
	// 还是升级前的本地模式，只要字节还在，就不会重复下载或重复存储。
	reuse, err := m.findReusableMedia(ctx, saveCtx, key, kind)
	if err != nil {
		return mediaDownloadResult{}, err
	}
	if reuse == nil {
		if found, err := m.store.GetMediaAsset(saveCtx, key, kind); err != nil {
			return mediaDownloadResult{}, err
		} else if found != nil {
			if doc, ok := m.assetAvailable(ctx, *found); ok {
				reuse = &reusableMedia{asset: found, doc: &doc, size: found.Size, hash: found.ContentHash}
			}
		}
	}
	preview := ""
	if len(previewURLs) > 0 {
		preview = previewURLs[0]
	}
	// 旧本地模式文件没有资产行：直接复用文件路径登记下载记录。
	if reuse != nil && reuse.asset == nil {
		return m.recordReusedPath(ctx, saveCtx, job, cfg, existing, reuse.path, reuse.size, reuse.hash, mediaURL, tweetID, preview, photo, true)
	}

	var asset *storage.Asset
	var resolvedDoc config.StorageDocument
	hasResolvedDoc := false
	if reuse != nil {
		asset = reuse.asset
		if reuse.doc != nil {
			resolvedDoc = *reuse.doc
			hasResolvedDoc = true
		}
	}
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
		// 本地/NAS 目标优先在 target.Root/.xdl-tmp 下创建临时目录，下载后可直接零拷贝硬链接/重命名，
		// 避免先写 /tmp 再跨卷复制并二次 fsync。
		if _, destTarget, ruleErr := document.Rule(kind); ruleErr == nil && destTarget.Type != "s3" && filepath.IsAbs(destTarget.Root) {
			if config.ValidateDownloadRoot(destTarget.Root) == nil {
				tmpBase := filepath.Join(destTarget.Root, ".xdl-tmp")
				if mkErr := os.MkdirAll(tmpBase, 0o700); mkErr == nil {
					if dir, dirErr := os.MkdirTemp(tmpBase, "asset-"); dirErr == nil {
						tempDir = dir
						return tempDir, nil
					}
				}
			}
		}
		dir, dirErr := os.MkdirTemp("", "open-xdownload-asset-")
		if dirErr != nil {
			return "", dirErr
		}
		tempDir = dir
		return tempDir, nil
	}

	storageDocForVersion := func(version int64) (config.StorageDocument, error) {
		if version == document.Version {
			return document, nil
		}
		return m.store.GetStorageVersion(saveCtx, version)
	}

	source := assetInput{}
	skipped := asset != nil
	var prep preparedAsset
	if asset != nil && !hasResolvedDoc {
		prior, err := storageDocForVersion(asset.PolicyVersion)
		if err != nil {
			return mediaDownloadResult{}, err
		}
		target, found := findStorageTarget(prior, asset.TargetID, asset.TargetVersion)
		if !found {
			asset = nil
			skipped = false
		} else if ok, err := verifyStoredAsset(ctx, target, *asset); err != nil {
			return mediaDownloadResult{}, err
		} else if !ok {
			asset = nil
			skipped = false
		} else {
			resolvedDoc = prior
			hasResolvedDoc = true
		}
	}
	if asset == nil {
		if source.path == "" {
			if skipRemote.unavailable {
				return skipRemote, nil
			}
			dir, dirErr := ensureTempDir()
			if dirErr != nil {
				return mediaDownloadResult{}, dirErr
			}
			result, downloadErr := m.runWithMediaProxyFailover(cfg, func(proxyURL string) (downloader.Result, error) {
				attemptOptions := mediaOptions
				attemptOptions.ModTime = published
				attemptOptions.LargePhoto = photo
				attemptOptions.ProxyURL = proxyURL
				attemptOptions.MaxFilenameLength = 120
				return m.downloader.DownloadWithOptions(ctx, mediaURL, dir, "source", attemptOptions)
			})
			if downloadErr != nil {
				if isPermanentlyUnavailableMediaError(downloadErr) {
					previouslyFailed, checkErr := m.store.HasPermanentFailedMediaForURL(saveCtx, mediaURL)
					if checkErr != nil {
						log.Printf("check permanent failed media for %s: %v", mediaURL, checkErr)
					} else if previouslyFailed {
						if markErr := m.store.UpsertUnavailableMedia(saveCtx, storage.UnavailableMedia{
							MediaURL: mediaURL,
							TweetID:  tweetID,
							Error:    downloadErr.Error(),
						}); markErr != nil {
							return mediaDownloadResult{}, fmt.Errorf("记录永久不可用媒体失败: %v: %w", markErr, downloadErr)
						}
						_, _ = m.store.CreateFailedMedia(saveCtx, storage.FailedMedia{JobID: job.ID, MediaURL: mediaURL, Error: downloadErr.Error()})
						return mediaDownloadResult{skipped: true, unavailable: true, skipReason: downloadErr.Error()}, nil
					}
				}
				return mediaDownloadResult{}, downloadErr
			}
			// 下载器写盘时已经流过 sha256 并统计了字节数，直接复用，避免再整文件读一遍。
			source = assetInput{path: result.Path, hash: result.ContentHash, size: result.Bytes, tempOwned: true}
			if filter := effectiveFilter(cfg, job); filter != nil && filter.MinBytes > 0 && source.size > 0 && source.size < filter.MinBytes {
				_ = os.Remove(result.Path)
				return mediaDownloadResult{skipped: true}, nil
			}
		}
		// 同一内容已存在（跨存储策略版本的资产或旧本地文件）时不再落盘第二份。
		reusedAsset, reusedDoc, reuseErr := m.findReusableAssetByHash(ctx, saveCtx, source.hash, kind)
		if reuseErr != nil {
			return mediaDownloadResult{}, reuseErr
		}
		if reusedAsset != nil {
			asset = reusedAsset
			if reusedDoc != nil {
				resolvedDoc = *reusedDoc
				hasResolvedDoc = true
			}
			skipped = true
		} else if source.path != "" {
			path, size, fileErr := m.findReusableFileByHash(ctx, saveCtx, source.hash, source.path)
			if fileErr != nil {
				return mediaDownloadResult{}, fileErr
			}
			if path != "" {
				return m.recordReusedPath(ctx, saveCtx, job, cfg, existing, path, size, source.hash, mediaURL, tweetID, preview, photo, false)
			}
		}
		if asset == nil {
			var prepErr error
			prep, prepErr = m.prepareAsset(ctx, saveCtx, document, kind, tweet, media, index, source)
			if prepErr != nil {
				return mediaDownloadResult{}, prepErr
			}
			asset = &prep.asset
			resolvedDoc = document
			hasResolvedDoc = true
		}
	}
	localFilePath := ""
	isLocalTarget := false
	prior := resolvedDoc
	if !hasResolvedDoc || asset.PolicyVersion != prior.Version {
		var verErr error
		prior, verErr = storageDocForVersion(asset.PolicyVersion)
		if verErr != nil {
			if prep.rollbackKey != "" {
				removeWrittenAsset(prep.rollbackTarget, prep.rollbackKey)
			}
			return mediaDownloadResult{}, verErr
		}
	}
	if target, found := findStorageTarget(prior, asset.TargetID, asset.TargetVersion); found && target.Type != "s3" {
		localFilePath = filepath.Join(target.Root, filepath.FromSlash(asset.Key))
		isLocalTarget = true
	}
	if isLocalTarget && !published.IsZero() && !skipped {
		_ = os.Chtimes(localFilePath, published, published)
	}
	if isLocalTarget && cfg.WriteMetadataSidecar && prep.rollbackKey != "" {
		if metaErr := metadata.WriteSidecarAndEmbed(localFilePath, tweet, media); metaErr != nil {
			log.Printf("write metadata sidecar for %s: %v", localFilePath, metaErr)
		}
		switch strings.ToLower(filepath.Ext(localFilePath)) {
		case ".jpg", ".jpeg", ".png":
			asset.ContentHash, asset.Size, err = filestore.AssetHash(saveCtx, localFilePath)
			if err != nil {
				removeWrittenAsset(prep.rollbackTarget, prep.rollbackKey)
				return mediaDownloadResult{}, err
			}
		}
	}
	// 单写事务合并 CreateAsset + SetMediaAsset + CreateDownload + LinkDownloadAsset。
	recordedAsset, record, err := m.store.RecordDownloadedAsset(saveCtx, storage.RecordDownloadedAssetInput{
		Asset:       *asset,
		CreateAsset: prep.needsCreate,
		MediaKey:    key,
		Kind:        kind,
		JobID:       job.ID,
		TweetID:     tweetID,
		MediaURL:    mediaURL,
		PreviewURL:  preview,
		FilePath:    localFilePath,
		Existing:    existing,
		ReuseExisting: skipped && existing != nil && existing.Bytes == asset.Size && existing.ContentHash == asset.ContentHash &&
			(existing.FilePath == localFilePath || assetIDFromPath(existing.FilePath) == asset.ID),
	})
	if err != nil {
		if prep.rollbackKey != "" {
			removeWrittenAsset(prep.rollbackTarget, prep.rollbackKey)
		}
		return mediaDownloadResult{}, err
	}
	_ = recordedAsset
	if isLocalTarget && !photo {
		if localStore, storeErr := filestore.New(cfg); storeErr == nil {
			posterRecord := record
			posterRecord.FilePath = localFilePath
			m.ensureVideoPoster(ctx, cfg, localStore, &posterRecord, preview)
		}
	}
	return mediaDownloadResult{skipped: skipped}, nil
}

func (m *Manager) copyAssetToTemp(ctx context.Context, asset storage.Asset, dir string) (assetInput, error) {
	document, err := m.store.GetStorageVersion(ctx, asset.PolicyVersion)
	if err != nil {
		return assetInput{}, err
	}
	target, found := findStorageTarget(document, asset.TargetID, asset.TargetVersion)
	if !found {
		return assetInput{}, fmt.Errorf("%w: %s (v%d)", errStorageTargetNotFound, asset.TargetID, asset.TargetVersion)
	}
	source, _, err := filestore.OpenAsset(ctx, target, asset.Key)
	if err != nil {
		return assetInput{}, err
	}
	defer source.Close()
	filename := filepath.Join(dir, "source"+path.Ext(asset.Key))
	file, err := os.OpenFile(filename, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return assetInput{}, err
	}
	// 复制时顺便算哈希：随后 saveAsset 不必再把整个文件读一遍。
	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hasher), &migrationReader{ctx: ctx, source: source})
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(filename)
		return assetInput{}, err
	}
	return assetInput{path: filename, hash: hex.EncodeToString(hasher.Sum(nil)), size: size}, nil
}

func findStorageTarget(doc config.StorageDocument, targetID string, targetVersion int64) (config.StorageTarget, bool) {
	for _, t := range doc.Targets {
		if t.ID == targetID && t.Version == targetVersion {
			return t, true
		}
	}
	return config.StorageTarget{}, false
}

var errStorageTargetNotFound = errors.New("存储目标不存在")

func isAssetNotExistError(err error) bool {
	if err == nil {
		return false
	}
	if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	response := minio.ToErrorResponse(err)
	return response.StatusCode == http.StatusNotFound || response.Code == "NoSuchKey" || response.Code == "NotFound"
}
