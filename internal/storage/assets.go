package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/jmoiron/sqlx"
)

type Asset struct {
	ID            string           `json:"id" db:"id"`
	Kind          config.AssetKind `json:"kind" db:"kind"`
	PolicyVersion int64            `json:"policyVersion" db:"policy_version"`
	TargetID      string           `json:"targetId" db:"target_id"`
	TargetVersion int64            `json:"targetVersion" db:"target_version"`
	Key           string           `json:"key" db:"object_key"`
	ContentHash   string           `json:"contentHash" db:"content_hash"`
	Size          int64            `json:"size" db:"size"`
	ContentType   string           `json:"contentType" db:"content_type"`
	CreatedAt     time.Time        `json:"createdAt" db:"created_at"`
}

type MediaAsset struct {
	MediaKey  string           `json:"mediaKey" db:"media_key"`
	Kind      config.AssetKind `json:"kind" db:"kind"`
	AssetID   string           `json:"assetId" db:"asset_id"`
	Status    string           `json:"status" db:"status"`
	Error     string           `json:"error" db:"error"`
	JobID     int64            `json:"jobId" db:"job_id"`
	UpdatedAt time.Time        `json:"updatedAt" db:"updated_at"`
}

func (s *Store) migrateAssets() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS storage_versions(version INTEGER PRIMARY KEY AUTOINCREMENT, document TEXT NOT NULL, created_at DATETIME NOT NULL);
CREATE TABLE IF NOT EXISTS job_storage(job_id INTEGER PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE, policy_version INTEGER NOT NULL REFERENCES storage_versions(version));
CREATE TABLE IF NOT EXISTS assets(
 id TEXT PRIMARY KEY,kind TEXT NOT NULL,policy_version INTEGER NOT NULL REFERENCES storage_versions(version),
 target_id TEXT NOT NULL,target_version INTEGER NOT NULL,object_key TEXT NOT NULL,content_hash TEXT NOT NULL,
 size INTEGER NOT NULL,content_type TEXT NOT NULL,created_at DATETIME NOT NULL,
 UNIQUE(target_id,target_version,object_key)
);
CREATE INDEX IF NOT EXISTS idx_assets_hash ON assets(content_hash,kind,target_id,target_version);
CREATE INDEX IF NOT EXISTS idx_assets_policy_version ON assets(policy_version);
CREATE TABLE IF NOT EXISTS media_assets(
 media_key TEXT NOT NULL,kind TEXT NOT NULL,asset_id TEXT NOT NULL DEFAULT '',status TEXT NOT NULL,error TEXT NOT NULL DEFAULT '',
 job_id INTEGER NOT NULL REFERENCES jobs(id),updated_at DATETIME NOT NULL,PRIMARY KEY(media_key,kind)
);
CREATE INDEX IF NOT EXISTS idx_media_assets_job_id ON media_assets(job_id);
CREATE INDEX IF NOT EXISTS idx_media_assets_asset_id ON media_assets(asset_id);
CREATE TABLE IF NOT EXISTS download_assets(download_id INTEGER NOT NULL REFERENCES downloads(id) ON DELETE CASCADE,kind TEXT NOT NULL,asset_id TEXT NOT NULL REFERENCES assets(id),PRIMARY KEY(download_id,kind));
CREATE INDEX IF NOT EXISTS idx_download_assets_asset_id ON download_assets(asset_id, download_id);
CREATE TABLE IF NOT EXISTS media_context(media_key TEXT PRIMARY KEY,tweet_id TEXT NOT NULL,payload TEXT NOT NULL,position INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS idx_media_context_tweet_id ON media_context(tweet_id);
CREATE TABLE IF NOT EXISTS asset_migration_progress(
 job_id INTEGER PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,last_id INTEGER NOT NULL DEFAULT 0,
 max_id INTEGER NOT NULL,total INTEGER NOT NULL,processed INTEGER NOT NULL DEFAULT 0,failed INTEGER NOT NULL DEFAULT 0
);
`)
	return err
}

func (s *Store) GetStorageDocument(ctx context.Context) (config.StorageDocument, error) {
	var row struct {
		Version  int64  `db:"version"`
		Document string `db:"document"`
	}
	err := s.reader().GetContext(ctx, &row, `SELECT version,document FROM storage_versions ORDER BY version DESC LIMIT 1`)
	if errors.Is(err, sql.ErrNoRows) {
		cfg, err := s.GetConfig(ctx)
		return config.DefaultStorage(cfg.DownloadDir), err
	}
	if err != nil {
		return config.StorageDocument{}, err
	}
	var d config.StorageDocument
	err = json.Unmarshal([]byte(row.Document), &d)
	d.Version = row.Version
	return d, err
}

func cloneAssetRule(src config.AssetRule) config.AssetRule {
	dst := src
	if src.SeparateFolder != nil {
		v := *src.SeparateFolder
		dst.SeparateFolder = &v
	}
	return dst
}

func cloneStorageDocument(src config.StorageDocument) config.StorageDocument {
	dst := src
	dst.Default = cloneAssetRule(src.Default)
	if src.Targets != nil {
		dst.Targets = append([]config.StorageTarget(nil), src.Targets...)
	}
	if src.Rules != nil {
		dst.Rules = make(map[config.AssetKind]config.AssetRule, len(src.Rules))
		for k, v := range src.Rules {
			dst.Rules[k] = cloneAssetRule(v)
		}
	}
	return dst
}

const maxStorageVerCacheEntries = 256

func (s *Store) cacheStorageVersionLocked(doc config.StorageDocument) {
	if s.storageVerCache == nil {
		s.storageVerCache = make(map[int64]config.StorageDocument, 4)
	}
	if _, exists := s.storageVerCache[doc.Version]; !exists && len(s.storageVerCache) >= maxStorageVerCacheEntries {
		var minVer int64
		first := true
		for v := range s.storageVerCache {
			if first || v < minVer {
				minVer = v
				first = false
			}
		}
		if !first {
			delete(s.storageVerCache, minVer)
		}
	}
	s.storageVerCache[doc.Version] = cloneStorageDocument(doc)
}

func (s *Store) GetStorageVersion(ctx context.Context, version int64) (config.StorageDocument, error) {
	s.storageVerMu.RLock()
	if cached, ok := s.storageVerCache[version]; ok {
		s.storageVerMu.RUnlock()
		return cloneStorageDocument(cached), nil
	}
	s.storageVerMu.RUnlock()

	var raw string
	if err := s.reader().GetContext(ctx, &raw, `SELECT document FROM storage_versions WHERE version=?`, version); err != nil {
		return config.StorageDocument{}, err
	}
	var d config.StorageDocument
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return config.StorageDocument{}, err
	}
	d.Version = version

	s.storageVerMu.Lock()
	s.cacheStorageVersionLocked(d)
	s.storageVerMu.Unlock()
	return d, nil
}

func (s *Store) SaveStorageDocument(ctx context.Context, next config.StorageDocument) (config.StorageDocument, error) {
	rootsToKeep := make([]string, 0, len(next.Targets)+1)
	for _, target := range next.Targets {
		if target.Type != "local" && target.Type != "nas" {
			continue
		}
		if strings.TrimSpace(target.Root) == "" {
			continue
		}
		if err := validateTrustedDownloadRoot(target.Root); err != nil {
			return next, ErrValidation(err.Error())
		}
		abs, absErr := filepath.Abs(target.Root)
		if absErr != nil {
			return next, ErrValidation(absErr.Error())
		}
		rootsToKeep = append(rootsToKeep, filepath.Clean(abs))
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return next, err
	}
	defer tx.Rollback()
	var raw string
	var version int64
	err = tx.QueryRowxContext(ctx, `SELECT version,document FROM storage_versions ORDER BY version DESC LIMIT 1`).Scan(&version, &raw)
	old := config.StorageDocument{}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return next, err
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &old); err != nil {
			return next, err
		}
	}
	if next.Version != version {
		return next, ErrValidation("存储配置已更新，请刷新后重试")
	}
	next, err = config.MergeStorageSecrets(next, old)
	if err != nil {
		return next, ErrValidation(err.Error())
	}
	for i := range next.Targets {
		next.Targets[i].Version = version + 1
		for _, prior := range old.Targets {
			candidate := next.Targets[i]
			candidate.Version = prior.Version
			if candidate == prior {
				next.Targets[i].Version = prior.Version
				break
			}
		}
	}
	next.Version = version + 1
	encoded, err := json.Marshal(next)
	if err != nil {
		return next, err
	}
	now := time.Now().UTC()
	if _, err = tx.ExecContext(ctx, `INSERT INTO storage_versions(version,document,created_at) VALUES(?,?,?)`, next.Version, string(encoded), now); err != nil {
		return next, err
	}
	for _, cleanRoot := range rootsToKeep {
		if _, err = tx.ExecContext(ctx, `INSERT INTO download_roots(path, last_seen_at) VALUES(?, ?) ON CONFLICT(path) DO UPDATE SET last_seen_at = excluded.last_seen_at`, cleanRoot, now); err != nil {
			return next, err
		}
	}
	if err := tx.Commit(); err != nil {
		return next, err
	}
	s.invalidateDownloadRootsCache()
	if cfg, cfgErr := s.GetConfig(ctx); cfgErr == nil && strings.TrimSpace(cfg.DownloadDir) != "" {
		rootsToKeep = append(rootsToKeep, cfg.DownloadDir)
	}
	if _, pruneErr := s.PruneDownloadRoots(ctx, rootsToKeep); pruneErr != nil {
		log.Printf("storage: prune download roots: %v", pruneErr)
	}
	return next, nil
}

// The first execution fixes the strategy. Recovery of the same job reuses it.
func (s *Store) FreezeJobStorage(ctx context.Context, jobID int64) (config.StorageDocument, error) {
	var version int64
	err := s.reader().GetContext(ctx, &version, `SELECT policy_version FROM job_storage WHERE job_id=?`, jobID)
	if err == nil {
		return s.GetStorageVersion(ctx, version)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return config.StorageDocument{}, err
	}
	d, err := s.GetStorageDocument(ctx)
	if err != nil {
		return d, err
	}
	if d.Version == 0 {
		var saveErr error
		d, saveErr = s.SaveStorageDocument(ctx, d)
		if saveErr != nil {
			d, err = s.GetStorageDocument(ctx)
			if err != nil {
				return d, fmt.Errorf("初始化存储策略失败: %w", err)
			}
			if d.Version == 0 {
				return d, fmt.Errorf("初始化存储策略失败: %w", saveErr)
			}
		}
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO job_storage VALUES(?,?) ON CONFLICT(job_id) DO NOTHING`, jobID, d.Version); err != nil {
		return d, err
	}
	if err := s.reader().GetContext(ctx, &version, `SELECT policy_version FROM job_storage WHERE job_id=?`, jobID); err != nil {
		return d, err
	}
	return s.GetStorageVersion(ctx, version)
}

func createAssetTx(ctx context.Context, getter sqlxContextGetter, a Asset) (Asset, error) {
	a.CreatedAt = time.Now().UTC()
	var created Asset
	err := getter.GetContext(ctx, &created, `INSERT INTO assets(id,kind,policy_version,target_id,target_version,object_key,content_hash,size,content_type,created_at)
VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(target_id,target_version,object_key) DO UPDATE SET
	kind=excluded.kind,
	policy_version=excluded.policy_version,
	content_hash=excluded.content_hash,
	size=excluded.size,
	content_type=excluded.content_type
WHERE assets.kind <> excluded.kind
   OR assets.policy_version <> excluded.policy_version
   OR assets.content_hash <> excluded.content_hash
   OR assets.size <> excluded.size
   OR assets.content_type <> excluded.content_type
RETURNING *`,
		a.ID, a.Kind, a.PolicyVersion, a.TargetID, a.TargetVersion, a.Key, a.ContentHash, a.Size, a.ContentType, formatSortableTime(a.CreatedAt))
	if errors.Is(err, sql.ErrNoRows) {
		err = getter.GetContext(ctx, &created, `SELECT * FROM assets WHERE target_id=? AND target_version=? AND object_key=?`,
			a.TargetID, a.TargetVersion, a.Key)
	}
	return created, err
}

func (s *Store) CreateAsset(ctx context.Context, a Asset) (Asset, error) {
	return createAssetTx(ctx, s.db, a)
}

func setMediaAssetTx(ctx context.Context, exec sqlx.ExtContext, m MediaAsset) error {
	m.UpdatedAt = time.Now().UTC()
	_, err := sqlx.NamedExecContext(ctx, exec, `INSERT INTO media_assets(media_key,kind,asset_id,status,error,job_id,updated_at) VALUES(:media_key,:kind,:asset_id,:status,:error,:job_id,:updated_at)
ON CONFLICT(media_key,kind) DO UPDATE SET asset_id=excluded.asset_id,status=excluded.status,error=excluded.error,job_id=excluded.job_id,updated_at=excluded.updated_at
WHERE media_assets.asset_id <> excluded.asset_id
   OR media_assets.status <> excluded.status
   OR media_assets.error <> excluded.error
   OR media_assets.job_id <> excluded.job_id`, m)
	return err
}

// RecordDownloadedAssetInput 汇总单条媒体资产落盘后的全部元数据写入，
// 在单个写事务内完成 CreateAsset + SetMediaAsset + CreateDownload + LinkDownloadAsset。
type RecordDownloadedAssetInput struct {
	Asset         Asset
	CreateAsset   bool
	MediaKey      string
	Kind          config.AssetKind
	JobID         int64
	TweetID       string
	MediaURL      string
	PreviewURL    string
	FilePath      string // 非空时使用该路径（本地/NAS）；为空时按最终 Asset.ID 组装 "asset:<id>/<base>"
	Existing      *DownloadRecord
	ReuseExisting bool
}

// RecordDownloadedAsset 在单个 SQLite 写事务内原子记录资产、媒体资产映射、下载记录与关联，
// 将每条媒体的 4 次独立写事务合并为 1 次。
func (s *Store) RecordDownloadedAsset(ctx context.Context, in RecordDownloadedAssetInput) (Asset, DownloadRecord, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Asset{}, DownloadRecord{}, err
	}
	defer tx.Rollback()

	asset := in.Asset
	if in.CreateAsset {
		created, err := createAssetTx(ctx, tx, in.Asset)
		if err != nil {
			return Asset{}, DownloadRecord{}, err
		}
		asset = created
	}
	if err := setMediaAssetTx(ctx, tx, MediaAsset{
		MediaKey: in.MediaKey,
		Kind:     in.Kind,
		AssetID:  asset.ID,
		Status:   "ready",
		JobID:    in.JobID,
	}); err != nil {
		return Asset{}, DownloadRecord{}, err
	}

	var record DownloadRecord
	mutatedDownload := false
	if in.ReuseExisting && in.Existing != nil {
		record = *in.Existing
		links, err := downloadAssetsTx(ctx, tx, record.ID)
		if err != nil {
			return Asset{}, DownloadRecord{}, err
		}
		if links[in.Kind] != asset.ID {
			if err := linkDownloadAssetTx(ctx, tx, record.ID, in.Kind, asset.ID); err != nil {
				return Asset{}, DownloadRecord{}, err
			}
		}
	} else {
		filePath := in.FilePath
		if filePath == "" {
			filePath = "asset:" + asset.ID + "/" + path.Base(asset.Key)
		}
		created, err := createDownloadTx(ctx, tx, DownloadRecord{
			JobID:       in.JobID,
			TweetID:     in.TweetID,
			MediaURL:    in.MediaURL,
			PreviewURL:  in.PreviewURL,
			FilePath:    filePath,
			Bytes:       asset.Size,
			ContentHash: asset.ContentHash,
		})
		if err != nil {
			return Asset{}, DownloadRecord{}, err
		}
		record = created
		mutatedDownload = true
		if err := linkDownloadAssetTx(ctx, tx, record.ID, in.Kind, asset.ID); err != nil {
			return Asset{}, DownloadRecord{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Asset{}, DownloadRecord{}, err
	}
	if mutatedDownload {
		s.noteLibraryDownloadWrite(record.ID)
	}
	return asset, record, nil
}
func (s *Store) GetAsset(ctx context.Context, id string) (Asset, error) {
	var a Asset
	err := s.reader().GetContext(ctx, &a, `SELECT * FROM assets WHERE id=?`, id)
	return a, err
}
func (s *Store) FindAssetHash(ctx context.Context, hash string, kind config.AssetKind, target config.StorageTarget, policyVersion int64) (*Asset, error) {
	var a Asset
	err := s.reader().GetContext(ctx, &a, `SELECT * FROM assets WHERE content_hash=? AND kind=? AND target_id=? AND target_version=?
ORDER BY (policy_version = ?) DESC, COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), created_at) ASC, created_at ASC, id ASC LIMIT 1`,
		hash, kind, target.ID, target.Version, policyVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// FindAssetsByHash 查找同一内容哈希的资产，不限制存储策略版本与目标。
// 下载路径用它避免"同一个媒体在不同策略版本下各存一份"。
func (s *Store) FindAssetsByHash(ctx context.Context, hash string, kind config.AssetKind) ([]Asset, error) {
	items := []Asset{}
	err := s.reader().SelectContext(ctx, &items, `SELECT * FROM assets WHERE content_hash=? AND kind=?
ORDER BY COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), created_at) ASC, created_at ASC, id ASC LIMIT 32`, hash, kind)
	return items, err
}
func (s *Store) GetMediaAsset(ctx context.Context, key string, kind config.AssetKind) (*Asset, error) {
	var a Asset
	err := s.reader().GetContext(ctx, &a, `SELECT a.* FROM assets a JOIN media_assets m ON m.asset_id=a.id WHERE m.media_key=? AND m.kind=? AND m.status='ready'`, key, kind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}
func (s *Store) SetMediaAsset(ctx context.Context, m MediaAsset) error {
	return setMediaAssetTx(ctx, s.db, m)
}
func (s *Store) LinkDownloadAsset(ctx context.Context, downloadID int64, kind config.AssetKind, assetID string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO download_assets VALUES(?,?,?) ON CONFLICT(download_id,kind) DO UPDATE SET asset_id=excluded.asset_id`, downloadID, kind, assetID)
	return err
}
func (s *Store) DownloadAssets(ctx context.Context, id int64) (map[config.AssetKind]string, error) {
	rows, err := s.reader().QueryxContext(ctx, `SELECT kind,asset_id FROM download_assets WHERE download_id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[config.AssetKind]string{}
	for rows.Next() {
		var kind config.AssetKind
		var value string
		if err := rows.Scan(&kind, &value); err != nil {
			return nil, err
		}
		result[kind] = value
	}
	return result, rows.Err()
}

// DownloadAssetsBatch 一次性加载多个下载记录的资产映射。列表接口一页可能包含上百条
// 记录，逐条查询 download_assets 会产生 N+1 查询；这里按 500 个 id 分块，避开
// SQLite 的单语句参数上限。
func (s *Store) DownloadAssetsBatch(ctx context.Context, ids []int64) (map[int64]map[config.AssetKind]string, error) {
	result := make(map[int64]map[config.AssetKind]string, len(ids))
	const chunkSize = 500
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		chunk := ids[start:end]
		placeholders := sqlPlaceholders(len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.reader().QueryxContext(ctx, `SELECT download_id,kind,asset_id FROM download_assets WHERE download_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var downloadID int64
			var kind config.AssetKind
			var assetID string
			if err := rows.Scan(&downloadID, &kind, &assetID); err != nil {
				rows.Close()
				return nil, err
			}
			if result[downloadID] == nil {
				result[downloadID] = map[config.AssetKind]string{}
			}
			result[downloadID][kind] = assetID
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}
func (s *Store) RememberMediaContext(ctx context.Context, tweet parser.TweetData) error {
	if len(tweet.Media) == 0 {
		return nil
	}
	data, err := json.Marshal(tweet)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, media := range tweet.Media {
		key := downloader.MediaIdentity(parser.MediaDownloadURL(media))
		if key == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO media_context VALUES(?,?,?,?) ON CONFLICT(media_key) DO UPDATE SET tweet_id=excluded.tweet_id,payload=excluded.payload,position=excluded.position`, key, tweet.ID, string(data), i); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) AssetContext(ctx context.Context, key string) (parser.TweetData, parser.Media, int, error) {
	var raw string
	var index int
	err := s.reader().QueryRowxContext(ctx, `SELECT payload,position FROM media_context WHERE media_key=?`, key).Scan(&raw, &index)
	if errors.Is(err, sql.ErrNoRows) {
		return parser.TweetData{CreatedAt: time.Now().UTC()}, parser.Media{ID: key}, 0, nil
	}
	if err != nil {
		return parser.TweetData{}, parser.Media{}, 0, err
	}
	var tweet parser.TweetData
	if err := json.Unmarshal([]byte(raw), &tweet); err != nil {
		return tweet, parser.Media{}, 0, err
	}
	if index < 0 || index >= len(tweet.Media) {
		return tweet, parser.Media{}, 0, fmt.Errorf("媒体上下文序号无效")
	}
	return tweet, tweet.Media[index], index, nil
}

type AssetMigrationProgress struct {
	JobID     int64 `db:"job_id"`
	LastID    int64 `db:"last_id"`
	MaxID     int64 `db:"max_id"`
	Total     int   `db:"total"`
	Processed int   `db:"processed"`
	Failed    int   `db:"failed"`
}

func (s *Store) GetAssetMigrationProgress(ctx context.Context, jobID int64) (AssetMigrationProgress, error) {
	var progress AssetMigrationProgress
	err := s.reader().GetContext(ctx, &progress, `SELECT * FROM asset_migration_progress WHERE job_id=?`, jobID)
	if err == nil {
		return progress, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AssetMigrationProgress{}, err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO asset_migration_progress(job_id,max_id,total) SELECT ?,COALESCE(MAX(id),0),COUNT(*) FROM downloads WHERE 1 ON CONFLICT(job_id) DO NOTHING`, jobID); err != nil {
		return AssetMigrationProgress{}, err
	}
	err = s.reader().GetContext(ctx, &progress, `SELECT * FROM asset_migration_progress WHERE job_id=?`, jobID)
	return progress, err
}

func (s *Store) SaveAssetMigrationProgress(ctx context.Context, progress AssetMigrationProgress) error {
	_, err := s.db.NamedExecContext(ctx, `UPDATE asset_migration_progress SET last_id=:last_id,processed=:processed,failed=:failed WHERE job_id=:job_id`, progress)
	return err
}

func (s *Store) AssetMigrationDownloads(ctx context.Context, after, maxID int64) ([]DownloadRecord, error) {
	items := []DownloadRecord{}
	err := s.reader().SelectContext(ctx, &items, `SELECT * FROM downloads WHERE id>? AND id<=? ORDER BY id LIMIT 100`, after, maxID)
	return items, err
}
