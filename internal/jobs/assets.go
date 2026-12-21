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
	cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := filestore.RemoveAsset(cleanCtx, target, key); err != nil && !isAssetNotExistError(err) {
		log.Printf("rollback asset %s/%s: %v", target.ID, key, err)
	}
}

// createAssetTempDir creates a temporary directory under the destination root when
// possible (enabling zero-copy hardlink/rename publication) and falls back to OS temp.
func createAssetTempDir(document config.StorageDocument, kind config.AssetKind, prefix string) (string, error) {
	if _, destTarget, ruleErr := document.Rule(kind); ruleErr == nil && destTarget.Type != "s3" && filepath.IsAbs(destTarget.Root) {
		if config.ValidateDownloadRoot(destTarget.Root) == nil {
			tmpBase := filepath.Join(destTarget.Root, ".xdl-tmp")
			if mkErr := os.MkdirAll(tmpBase, 0o700); mkErr == nil {
				if dir, dirErr := os.MkdirTemp(tmpBase, prefix); dirErr == nil {
					return dir, nil
				}
			}
		}
	}
	return os.MkdirTemp("", "open-xdownload-"+prefix)
}

type preparedAsset struct {
	asset          storage.Asset
	needsCreate    bool
	rollbackTarget config.StorageTarget
	rollbackKey    string
}

// storedAssetExists performs a lightweight existence and size check for hot-path
// skips without hashing full asset bytes. Hash-match reuse and migration must
// continue using verifyStoredAsset.
func storedAssetExists(ctx context.Context, target config.StorageTarget, asset storage.Asset) (bool, error) {
	size, ok, err := filestore.StatAsset(ctx, target, asset.Key)
	if err != nil || !ok {
		return false, err
	}
	return size == asset.Size, nil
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

func (m *Manager) findValidMatchingAsset(ctx, saveCtx context.Context, hash string, kind config.AssetKind, target config.StorageTarget, policyVersion int64) (*storage.Asset, error) {
	candidates, err := m.store.FindAssetsByHash(saveCtx, hash, kind)
	if err != nil {
		return nil, err
	}
	for i := range candidates {
		c := candidates[i]
		if c.TargetID != target.ID || c.TargetVersion != target.Version || c.PolicyVersion != policyVersion {
			continue
		}
		ok, verifyErr := verifyStoredAsset(ctx, target, c)
		if verifyErr != nil {
			return nil, verifyErr
		}
		if ok {
			return &candidates[i], nil
		}
	}
	return nil, nil
}

func (m *Manager) prepareAsset(ctx, saveCtx context.Context, document config.StorageDocument, kind config.AssetKind, tweet parser.TweetData, media parser.Media, index int, source assetInput) (preparedAsset, error) {
	return m.prepareAssetWithHashHint(ctx, saveCtx, document, kind, tweet, media, index, source, false)
}

func (m *Manager) prepareAssetWithHashHint(ctx, saveCtx context.Context, document config.StorageDocument, kind config.AssetKind, tweet parser.TweetData, media parser.Media, index int, source assetInput, skipHashLookup bool) (preparedAsset, error) {
	rule, target, err := document.Rule(kind)
	if err != nil {
		return preparedAsset{}, err
	}
	// 哈希计算/校验用于内容去重，取消后仍应完成去重判断（saveCtx 保持可写）；
	// 真正发布新永久文件前由调用方检查 ctx.Err() 中止。
	hashCtx := saveCtx
	if hashCtx == nil {
		hashCtx = ctx
	}
	hash, size := source.hash, source.size
	if hash == "" || size <= 0 {
		if hash, size, err = filestore.AssetHash(hashCtx, source.path); err != nil {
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
	var existing *storage.Asset
	if !skipHashLookup {
		existing, err = m.store.FindAssetHash(saveCtx, hash, kind, target, document.Version)
		if err != nil {
			return preparedAsset{}, err
		}
	}
	if existing != nil && existing.PolicyVersion == document.Version {
		if ok, err := verifyStoredAsset(hashCtx, target, *existing); err != nil {
			return preparedAsset{}, err
		} else if ok {
			return preparedAsset{asset: *existing}, nil
		}
		// Oldest matching row is corrupted/missing; check all other candidates before writing a new copy
		// so retries converge on a previously restored healthy copy instead of creating _1/_2/_3 loops.
		if healthy, err := m.findValidMatchingAsset(hashCtx, saveCtx, hash, kind, target, document.Version); err != nil {
			return preparedAsset{}, err
		} else if healthy != nil {
			return preparedAsset{asset: *healthy}, nil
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
		if ok, err := verifyStoredAsset(hashCtx, target, *existing); err != nil {
			return preparedAsset{}, err
		} else if ok {
			upgraded := *existing
			upgraded.PolicyVersion = document.Version
			upgraded.Size = size
			upgraded.ContentType = ct
			return preparedAsset{asset: upgraded, needsCreate: true}, nil
		}
		if healthy, err := m.findValidMatchingAsset(hashCtx, saveCtx, hash, kind, target, document.Version); err != nil {
			return preparedAsset{}, err
		} else if healthy != nil {
			return preparedAsset{asset: *healthy}, nil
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

// assetAvailable 检查资产指向的字节仍然可读且哈希匹配，并返回已解析的 StorageDocument，
// 避免调用方重复查询策略版本与二次 OpenAsset。用于内容哈希复用与完整性校验。
func (m *Manager) assetAvailable(ctx context.Context, asset storage.Asset) (config.StorageDocument, bool) {
	document, err := m.store.GetStorageVersion(ctx, asset.PolicyVersion)
	if err != nil {
		return config.StorageDocument{}, false
	}
	target, found := findStorageTarget(document, asset.TargetID, asset.TargetVersion)
	if !found {
		return config.StorageDocument{}, false
	}
	ok, err := verifyStoredAsset(ctx, target, asset)
	return document, ok && err == nil
}

// assetExists performs a lightweight existence and size check for hot-path skips
// without re-hashing the asset bytes.
func (m *Manager) assetExists(ctx context.Context, asset storage.Asset) (config.StorageDocument, bool) {
	document, err := m.store.GetStorageVersion(ctx, asset.PolicyVersion)
	if err != nil {
		return config.StorageDocument{}, false
	}
	target, found := findStorageTarget(document, asset.TargetID, asset.TargetVersion)
	if !found {
		return config.StorageDocument{}, false
	}
	ok, err := storedAssetExists(ctx, target, asset)
	return document, ok && err == nil
}

// findReusableMedia 按媒体身份查找已有副本。它覆盖两类历史数据：
//   - 资产模式下已下载、但 media_assets 映射丢失的记录（download_assets 仍在）；
//   - 启用资产存储之前用本地模式下载的文件（没有资产行，只有 downloads.file_path）。
func (m *Manager) findReusableMedia(ctx, saveCtx context.Context, key string, kind config.AssetKind) (*reusableMedia, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	checkedAssets := make(map[string]bool)
	checkedPaths := make(map[string]bool)
	for offset := 0; ; offset += storage.MaxMediaCopyLookup {
		copies, err := m.store.FindDownloadsByMediaKeyPage(saveCtx, key, storage.MaxMediaCopyLookup, offset)
		if err != nil {
			return nil, err
		}
		if len(copies) == 0 {
			return nil, nil
		}
		copyIDs := make([]int64, len(copies))
		for i, copy := range copies {
			copyIDs[i] = copy.ID
		}
		linksByCopy, err := m.store.DownloadAssetsBatch(saveCtx, copyIDs)
		if err != nil {
			return nil, err
		}
		for _, copy := range copies {
			if id := linksByCopy[copy.ID][kind]; id != "" && !checkedAssets[id] {
				checkedAssets[id] = true
				asset, err := m.store.GetAsset(saveCtx, id)
				if err == nil && asset.Kind == kind {
					if doc, ok := m.assetExists(ctx, asset); ok {
						return &reusableMedia{asset: &asset, doc: &doc, size: asset.Size, hash: asset.ContentHash}, nil
					}
				}
			}
			p := strings.TrimSpace(copy.FilePath)
			if id := assetIDFromPath(p); id != "" {
				if !checkedAssets[id] {
					checkedAssets[id] = true
					asset, err := m.store.GetAsset(saveCtx, id)
					if err == nil && asset.Kind == kind {
						if doc, ok := m.assetExists(ctx, asset); ok {
							return &reusableMedia{asset: &asset, doc: &doc, size: asset.Size, hash: asset.ContentHash}, nil
						}
					}
				}
				continue
			}
			if p == "" {
				continue
			}
			cleanPath := filepath.Clean(p)
			if checkedPaths[cleanPath] {
				continue
			}
			checkedPaths[cleanPath] = true
			archived, size, err := archivedFileExists(copy)
			if err != nil {
				return nil, err
			}
			if !archived {
				continue
			}
			return &reusableMedia{path: cleanPath, size: size, hash: copy.ContentHash}, nil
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
	asset, doc, _, err := m.findReusableAssetByHashWithCount(ctx, saveCtx, hash, kind)
	return asset, doc, err
}

func (m *Manager) findReusableAssetByHashWithCount(ctx, saveCtx context.Context, hash string, kind config.AssetKind) (*storage.Asset, *config.StorageDocument, bool, error) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return nil, nil, false, nil
	}
	assets, err := m.store.FindAssetsByHash(saveCtx, hash, kind)
	if err != nil {
		return nil, nil, false, err
	}
	verifyCtx := saveCtx
	if verifyCtx == nil {
		verifyCtx = ctx
	}
	for i := range assets {
		if doc, ok := m.assetAvailable(verifyCtx, assets[i]); ok {
			return &assets[i], &doc, true, nil
		}
	}
	return nil, nil, len(assets) > 0, nil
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
			verifyCtx := saveCtx
			if verifyCtx == nil {
				verifyCtx = ctx
			}
			archived, size, err := archivedFileMatchesHash(verifyCtx, copy)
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
		if archived, _, err := archivedFileExists(*existing); err != nil {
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

func (m *Manager) downloadAssetMediaWithTweet(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, document config.StorageDocument, tweetHint *parser.TweetData, existing *storage.DownloadRecord, skipRemote mediaDownloadResult, skipForbiddenRefresh bool, key, mediaURL, tweetID string, photo bool, published time.Time, previewURLs ...string) (mediaDownloadResult, error) {
	kind := config.AssetVideo
	mediaType := parser.MediaVideo
	if photo {
		kind = config.AssetImage
		mediaType = parser.MediaPhoto
	}
	// 先做 O(1) media_assets 查找，未命中再扫描历史 downloads 副本，避免热路径 N+1 查询。
	var reuse *reusableMedia
	if found, err := m.store.GetMediaAsset(saveCtx, key, kind); err != nil {
		return mediaDownloadResult{}, err
	} else if found != nil {
		if doc, ok := m.assetExists(ctx, *found); ok {
			reuse = &reusableMedia{asset: found, doc: &doc, size: found.Size, hash: found.ContentHash}
		}
	}
	if reuse == nil {
		var err error
		reuse, err = m.findReusableMedia(ctx, saveCtx, key, kind)
		if err != nil {
			return mediaDownloadResult{}, err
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
	if reuse != nil {
		asset = reuse.asset
		if reuse.doc != nil {
			resolvedDoc = *reuse.doc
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
		dir, dirErr := createAssetTempDir(document, kind, "asset-")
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

	resolveTweet := func() (parser.TweetData, parser.Media, int, error) {
		tweet := parser.TweetData{ID: tweetID, CreatedAt: published}
		if tweetHint != nil && (tweetHint.ID == tweetID || tweetID == "") {
			tweet = *tweetHint
		} else {
			if tweetID != "" {
				if archived, err := m.store.GetTweet(saveCtx, tweetID); err == nil {
					tweet = archived.TweetData
				}
			}
			if tweet.ID == "" {
				if contextTweet, _, _, contextErr := m.store.AssetContext(saveCtx, key); contextErr != nil {
					return parser.TweetData{}, parser.Media{}, 0, contextErr
				} else if contextTweet.ID != "" {
					tweet = contextTweet
				}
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
		return tweet, media, index, nil
	}

	source := assetInput{}
	skipped := asset != nil
	var prep preparedAsset
	var tweet parser.TweetData
	var media parser.Media
	var index int
	var releaseContent func()
	releaseContentLock := func() {
		if releaseContent != nil {
			releaseContent()
			releaseContent = nil
		}
	}
	defer releaseContentLock()

	if asset == nil {
		if skipRemote.unavailable {
			return skipRemote, nil
		}
		var resolveErr error
		tweet, media, index, resolveErr = resolveTweet()
		if resolveErr != nil {
			return mediaDownloadResult{}, resolveErr
		}
		dir, dirErr := ensureTempDir()
		if dirErr != nil {
			return mediaDownloadResult{}, dirErr
		}
		options := downloader.Options{ModTime: published, LargePhoto: photo, MaxFilenameLength: 120}
		result, downloadErr := m.downloadMediaFromCDNWithOptions(ctx, cfg, mediaURL, tweetID, &tweet, options, skipForbiddenRefresh, func(requestURL string, options downloader.Options) (downloader.Result, error) {
			return m.downloader.DownloadWithOptions(ctx, requestURL, dir, "source", options)
		})
		if downloadErr != nil {
			if unavail, handled, unavailErr := m.recordPermanentUnavailableIfConfirmed(saveCtx, job.ID, mediaURL, tweetID, downloadErr); handled {
				return unavail, unavailErr
			}
			return mediaDownloadResult{}, downloadErr
		}
		// 下载器写盘时已经流过 sha256 并统计了字节数，直接复用，避免再整文件读一遍。
		source = assetInput{path: result.Path, hash: result.ContentHash, size: result.Bytes, tempOwned: true}
		if filter := effectiveFilter(cfg, job); filter != nil && filter.MinBytes > 0 && source.size > 0 && source.size < filter.MinBytes {
			_ = os.Remove(result.Path)
			return mediaDownloadResult{skipped: true, filtered: true}, nil
		}
		// 内容去重与 RecordDownloadedAsset 之间按哈希串行化，防止不同 URL 写入重复副本。
		if source.hash != "" {
			var lockErr error
			releaseContent, lockErr = m.lockMedia(saveCtx, "sha256:"+source.hash)
			if lockErr != nil {
				return mediaDownloadResult{}, lockErr
			}
		}
		// 同一内容已存在（跨存储策略版本的资产或旧本地文件）时不再落盘第二份。
		reusedAsset, reusedDoc, foundAny, reuseErr := m.findReusableAssetByHashWithCount(ctx, saveCtx, source.hash, kind)
		if reuseErr != nil {
			return mediaDownloadResult{}, reuseErr
		}
		if reusedAsset != nil {
			asset = reusedAsset
			if reusedDoc != nil {
				resolvedDoc = *reusedDoc
			}
			skipped = true
		} else if source.path != "" {
			path, size, fileErr := m.findReusableFileByHash(ctx, saveCtx, source.hash, source.path)
			if fileErr != nil {
				return mediaDownloadResult{}, fileErr
			}
			if path != "" {
				releaseContentLock()
				return m.recordReusedPath(ctx, saveCtx, job, cfg, existing, path, size, source.hash, mediaURL, tweetID, preview, photo, true)
			}
		}
		if asset == nil {
			// 取消后只因等待去重锁才走到这里：如果找到可复用副本上面已返回，
			// 不应继续为已取消任务发布新的永久文件/对象。
			if ctx.Err() != nil {
				return mediaDownloadResult{}, ctx.Err()
			}
			var prepErr error
			prep, prepErr = m.prepareAssetWithHashHint(ctx, saveCtx, document, kind, tweet, media, index, source, !foundAny)
			if prepErr != nil {
				return mediaDownloadResult{}, prepErr
			}
			asset = &prep.asset
			resolvedDoc = document
		}
	}
	localFilePath := ""
	isLocalTarget := false
	prior := resolvedDoc
	if asset.PolicyVersion != prior.Version {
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
	sidecarWritten := false
	rollbackNewAsset := func() {
		if prep.rollbackKey != "" {
			if sidecarWritten && localFilePath != "" {
				_ = os.Remove(localFilePath + ".json")
			}
			removeWrittenAsset(prep.rollbackTarget, prep.rollbackKey)
		}
	}
	if isLocalTarget && cfg.WriteMetadataSidecar && prep.rollbackKey != "" {
		updatedHash, updatedSize, modified, metaErr := metadata.WriteSidecarAndEmbedWithHash(localFilePath, tweet, media)
		if metaErr != nil {
			log.Printf("write metadata sidecar for %s: %v", localFilePath, metaErr)
			_ = os.Remove(localFilePath + ".json")
		} else {
			sidecarWritten = true
			if modified {
				asset.ContentHash = updatedHash
				asset.Size = updatedSize
			}
		}
	}
	// 单写事务合并 CreateAsset + SetMediaAsset + CreateDownload + LinkDownloadAsset。
	_, record, err := m.store.RecordDownloadedAsset(saveCtx, storage.RecordDownloadedAssetInput{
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
		rollbackNewAsset()
		return mediaDownloadResult{}, err
	}
	// Release content-hash lock before poster HTTP fetch.
	releaseContentLock()
	if !photo {
		if isLocalTarget {
			if localStore, storeErr := filestore.New(cfg); storeErr == nil {
				posterRecord := record
				posterRecord.FilePath = localFilePath
				m.ensureVideoPoster(ctx, cfg, localStore, &posterRecord, preview)
			}
		} else {
			posterURL := strings.TrimSpace(preview)
			if posterURL == "" || isVideoLikePath(posterURL) {
				if record.PreviewURL != "" && !isVideoLikePath(record.PreviewURL) {
					posterURL = record.PreviewURL
				} else {
					posterURL = storage.VideoPreviewURL(record.MediaURL)
				}
			}
			m.updateVideoPreviewURL(saveCtx, &record, posterURL)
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
	if err == nil {
		err = file.Sync()
	}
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
