package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/jmoiron/sqlx"
)

// CleanupMode 是存储空间清理的四种工作模式。
type CleanupMode string

const (
	CleanupModeMedia      CleanupMode = "media"
	CleanupModeDuplicates CleanupMode = "duplicates"
	CleanupModeOrphans    CleanupMode = "orphans"
	CleanupModeCache      CleanupMode = "cache"
)

// LegacyLocalTargetID 标记未关联 assets 表的历史本地文件。
const LegacyLocalTargetID = "__legacy_local__"

const (
	cleanupSampleLimit  = 50
	cleanupAssetWorkers = 4
)

// CleanupRequest 是清理预览与执行的统一请求。
type CleanupRequest struct {
	Mode CleanupMode `json:"mode"`

	// 通用 & 媒体条件筛选（media / duplicates / orphans 复用）
	Kinds         []string `json:"kinds,omitempty"`
	Users         []string `json:"users,omitempty"`
	TargetIDs     []string `json:"targetIds,omitempty"`
	DateField     string   `json:"dateField,omitempty"`
	OlderThanDays int      `json:"olderThanDays,omitempty"`
	BeforeDate    string   `json:"beforeDate,omitempty"`
	AfterDate     string   `json:"afterDate,omitempty"`
	MinBytes      *int64   `json:"minBytes,omitempty"`
	MaxBytes      *int64   `json:"maxBytes,omitempty"`

	// 媒体清理选项
	ExcludeStarred *bool `json:"excludeStarred,omitempty"`
	DeleteTweets   bool  `json:"deleteTweets,omitempty"`

	// 重复文件清理选项
	KeepStrategy string `json:"keepStrategy,omitempty"`

	// 缓存与数据库清理选项
	CacheTargets []string `json:"cacheTargets,omitempty"`

	// 执行接口二次确认标记
	Confirm bool `json:"confirm,omitempty"`
}

// CleanupTargetStat 是单个存储目标（或历史本地目录）的占用统计。
type CleanupTargetStat struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Count int    `json:"count"`
	Bytes int64  `json:"bytes"`
}

// CleanupCacheSummary 是缓存、数据库与重复文件概况。
type CleanupCacheSummary struct {
	ThumbnailsCount          int   `json:"thumbnailsCount"`
	ThumbnailsBytes          int64 `json:"thumbnailsBytes"`
	AvatarsCount             int   `json:"avatarsCount"`
	AvatarsBytes             int64 `json:"avatarsBytes"`
	DatabaseBytes            int64 `json:"databaseBytes"`
	ReclaimableDatabaseBytes int64 `json:"reclaimableDatabaseBytes"`
}

// CleanupOptions 是清理面板初始化所需的全部统计信息。
type CleanupOptions struct {
	Targets         []CleanupTargetStat  `json:"targets"`
	Users           []LibraryUserSummary `json:"users"`
	Cache           CleanupCacheSummary  `json:"cache"`
	DuplicateGroups int                  `json:"duplicateGroups"`
	DuplicateBytes  int64                `json:"duplicateBytes"`
}

// CleanupBreakdown 按媒体类型或存储目标汇总的命中数量与字节数。
type CleanupBreakdown struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

// CleanupSampleItem 是预览样本明细。
type CleanupSampleItem struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	User       string `json:"user,omitempty"`
	TargetID   string `json:"targetId,omitempty"`
	TargetName string `json:"targetName,omitempty"`
	Bytes      int64  `json:"bytes"`
	Date       string `json:"date,omitempty"`
	Starred    bool   `json:"starred,omitempty"`
}

// CleanupPreview 是只读预览结果。
type CleanupPreview struct {
	Mode                     CleanupMode                 `json:"mode"`
	FileCount                int                         `json:"fileCount"`
	RecordCount              int                         `json:"recordCount"`
	ReclaimableBytes         int64                       `json:"reclaimableBytes"`
	ExcludedStarredCount     int                         `json:"excludedStarredCount"`
	DeletedTweetCount        int                         `json:"deletedTweetCount"`
	DedupedRecords           int                         `json:"dedupedRecords,omitempty"`
	DuplicateGroups          int                         `json:"duplicateGroups,omitempty"`
	DatabaseReclaimableBytes int64                       `json:"databaseReclaimableBytes,omitempty"`
	ByKind                   map[string]CleanupBreakdown `json:"byKind"`
	ByTarget                 map[string]CleanupBreakdown `json:"byTarget"`
	Samples                  []CleanupSampleItem         `json:"samples"`
	Truncated                bool                        `json:"truncated"`
	Warnings                 []string                    `json:"warnings"`
}

// CleanupResult 是执行清理后的结果。
type CleanupResult struct {
	Mode                 CleanupMode `json:"mode"`
	DeletedFiles         int         `json:"deletedFiles"`
	DeletedRecords       int         `json:"deletedRecords"`
	DeletedTweets        int         `json:"deletedTweets"`
	DedupedRecords       int         `json:"dedupedRecords,omitempty"`
	ReclaimedBytes       int64       `json:"reclaimedBytes"`
	SkippedFiles         int         `json:"skippedFiles"`
	ExcludedStarredCount int         `json:"excludedStarredCount"`
	DatabaseBeforeBytes  int64       `json:"databaseBeforeBytes,omitempty"`
	DatabaseAfterBytes   int64       `json:"databaseAfterBytes,omitempty"`
	Warnings             []string    `json:"warnings"`
}

type cleanupQueryer interface {
	SelectContext(ctx context.Context, dest any, query string, args ...any) error
	GetContext(ctx context.Context, dest any, query string, args ...any) error
}

// ---------------------------------------------------------------------------
// 请求校验与筛选
// ---------------------------------------------------------------------------

type cleanupFilter struct {
	req            CleanupRequest
	kinds          map[string]bool
	users          map[string]bool
	targets        map[string]bool
	dateField      string
	beforeEnd      time.Time
	afterStart     time.Time
	excludeStarred bool
	minBytes       *int64
	maxBytes       *int64
}

func normalizeCleanupList(items []string, lower bool) []string {
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		value := strings.TrimSpace(item)
		if lower {
			value = strings.ToLower(value)
		}
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func normalizeCleanupUsers(items []string) []string {
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		value := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(item), "@"))
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func normalizeCleanupRequest(req CleanupRequest) CleanupRequest {
	req.Mode = CleanupMode(strings.ToLower(strings.TrimSpace(string(req.Mode))))
	req.Kinds = normalizeCleanupList(req.Kinds, true)
	req.Users = normalizeCleanupUsers(req.Users)
	req.TargetIDs = normalizeCleanupList(req.TargetIDs, false)
	req.DateField = strings.ToLower(strings.TrimSpace(req.DateField))
	req.BeforeDate = strings.TrimSpace(req.BeforeDate)
	req.AfterDate = strings.TrimSpace(req.AfterDate)
	req.KeepStrategy = strings.ToLower(strings.TrimSpace(req.KeepStrategy))
	req.CacheTargets = normalizeCleanupList(req.CacheTargets, true)
	return req
}

func parseCleanupDate(value string) (time.Time, error) {
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, ErrValidation("日期格式无效，应为 YYYY-MM-DD")
	}
	return parsed.UTC(), nil
}

func cleanupHasMediaCondition(req CleanupRequest) bool {
	return len(req.Kinds) > 0 || len(req.Users) > 0 || len(req.TargetIDs) > 0 ||
		req.OlderThanDays > 0 || req.BeforeDate != "" || req.AfterDate != "" ||
		req.MinBytes != nil || req.MaxBytes != nil
}

func prepareCleanupRequest(raw CleanupRequest) (CleanupRequest, cleanupFilter, error) {
	req := normalizeCleanupRequest(raw)
	filter := cleanupFilter{
		req:            req,
		kinds:          map[string]bool{},
		users:          map[string]bool{},
		targets:        map[string]bool{},
		dateField:      "created_at",
		excludeStarred: true,
		minBytes:       req.MinBytes,
		maxBytes:       req.MaxBytes,
	}
	switch req.Mode {
	case CleanupModeMedia, CleanupModeDuplicates, CleanupModeOrphans, CleanupModeCache:
	default:
		return req, filter, ErrValidation("无效的清理模式")
	}
	for _, kind := range req.Kinds {
		switch kind {
		case "images", "videos", "gifs", "other":
			filter.kinds[kind] = true
		default:
			return req, filter, ErrValidation("无效的媒体类型")
		}
	}
	for _, user := range req.Users {
		filter.users[user] = true
	}
	for _, targetID := range req.TargetIDs {
		filter.targets[targetID] = true
	}
	if req.DateField != "" {
		if req.DateField != "created_at" && req.DateField != "published_at" {
			return req, filter, ErrValidation("无效的时间依据")
		}
		filter.dateField = req.DateField
	}
	if req.OlderThanDays < 0 {
		return req, filter, ErrValidation("天数不能为负数")
	}
	if req.BeforeDate != "" {
		date, err := parseCleanupDate(req.BeforeDate)
		if err != nil {
			return req, filter, err
		}
		filter.beforeEnd = date.AddDate(0, 0, 1)
	}
	if req.AfterDate != "" {
		date, err := parseCleanupDate(req.AfterDate)
		if err != nil {
			return req, filter, err
		}
		filter.afterStart = date
	}
	if req.MinBytes != nil && *req.MinBytes < 0 {
		return req, filter, ErrValidation("最小文件大小不能为负数")
	}
	if req.MaxBytes != nil && *req.MaxBytes < 0 {
		return req, filter, ErrValidation("最大文件大小不能为负数")
	}
	if req.MinBytes != nil && req.MaxBytes != nil && *req.MinBytes > *req.MaxBytes {
		return req, filter, ErrValidation("最小文件大小不能大于最大文件大小")
	}
	if req.ExcludeStarred != nil {
		filter.excludeStarred = *req.ExcludeStarred
	}
	switch req.KeepStrategy {
	case "", "oldest", "newest":
	default:
		return req, filter, ErrValidation("无效的重复文件保留策略")
	}
	if req.Mode == CleanupModeMedia && !cleanupHasMediaCondition(req) {
		return req, filter, ErrValidation("请至少设置一项清理条件")
	}
	if req.Mode == CleanupModeCache {
		if len(req.CacheTargets) == 0 {
			return req, filter, ErrValidation("请选择至少一项缓存清理项")
		}
		for _, target := range req.CacheTargets {
			switch target {
			case "thumbnails", "avatars", "vacuum":
			default:
				return req, filter, ErrValidation("无效的缓存清理项")
			}
		}
	}
	return req, filter, nil
}

// ---------------------------------------------------------------------------
// 数据加载
// ---------------------------------------------------------------------------

type cleanupUserPrefix struct {
	prefix     string
	screenName string
}

type cleanupAsset struct {
	ID            string
	Kind          config.AssetKind
	PolicyVersion int64
	TargetID      string
	TargetVersion int64
	Key           string
	ContentHash   string
	Size          int64
	Target        config.StorageTarget
	HasTarget     bool
}

func (a *cleanupAsset) localPath() string {
	if a == nil || !a.HasTarget || (a.Target.Type != "local" && a.Target.Type != "nas") {
		return ""
	}
	if strings.TrimSpace(a.Target.Root) == "" || strings.TrimSpace(a.Key) == "" {
		return ""
	}
	abs, err := filepath.Abs(filepath.Join(a.Target.Root, filepath.FromSlash(a.Key)))
	if err != nil {
		return ""
	}
	return filepath.Clean(abs)
}

type cleanupDownload struct {
	ID              int64
	TweetID         string
	FilePath        string
	Bytes           int64
	CreatedAt       time.Time
	PublishedAt     time.Time
	DownloadStarred bool
	TweetStarred    bool
	HasTweet        bool
	ScreenName      string
	User            string
	ContentHash     string
	Assets          []*cleanupAsset
}

func (d *cleanupDownload) starred() bool {
	return d.DownloadStarred || d.TweetStarred
}

func (d *cleanupDownload) kind() string {
	path := d.FilePath
	if strings.HasPrefix(path, "asset:") || path == "" {
		if len(d.Assets) > 0 {
			path = d.Assets[0].Key
		}
	}
	return classifyLibraryKind(path)
}

func (d *cleanupDownload) effectiveDate(dateField string) time.Time {
	if dateField == "published_at" && !d.PublishedAt.IsZero() {
		return d.PublishedAt
	}
	return d.CreatedAt
}

func (d *cleanupDownload) size(assets map[string]*cleanupAsset) int64 {
	if d.Bytes > 0 {
		return d.Bytes
	}
	for _, asset := range d.Assets {
		if asset.Size > 0 {
			return asset.Size
		}
	}
	if path, ok := cleanupLocalPath(d.FilePath); ok {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return info.Size()
		}
	}
	return 0
}

func (d *cleanupDownload) targetIDs() []string {
	if len(d.Assets) == 0 {
		return []string{LegacyLocalTargetID}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(d.Assets))
	for _, asset := range d.Assets {
		id := asset.TargetID
		if id == "" {
			id = LegacyLocalTargetID
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (d *cleanupDownload) primaryTargetID() string {
	targets := d.targetIDs()
	if len(targets) == 0 {
		return LegacyLocalTargetID
	}
	return targets[0]
}

type cleanupDataset struct {
	downloads   []*cleanupDownload
	byID        map[int64]*cleanupDownload
	assets      map[string]*cleanupAsset
	documents   map[int64]config.StorageDocument
	latestDoc   config.StorageDocument
	prefixes    []cleanupUserPrefix
	targetNames map[string]string
}

func cleanupLocalPath(path string) (string, bool) {
	path = strings.TrimSpace(path)
	if path == "" || strings.HasPrefix(path, "asset:") {
		return "", false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	return filepath.Clean(abs), true
}

func loadCleanupDocuments(ctx context.Context, q sqlxContextSelector) (map[int64]config.StorageDocument, config.StorageDocument, error) {
	documents, err := loadStorageDocumentsWith(ctx, q)
	if err != nil {
		return nil, config.StorageDocument{}, err
	}
	if len(documents) == 0 {
		downloadDir := ""
		var dirs []string
		if err := q.SelectContext(ctx, &dirs, `SELECT download_dir FROM app_config LIMIT 1`); err == nil && len(dirs) > 0 {
			downloadDir = strings.TrimSpace(dirs[0])
		}
		latest := config.DefaultStorage(downloadDir)
		documents[0] = latest
		return documents, latest, nil
	}
	var latest config.StorageDocument
	var latestVersion int64 = -1
	for version, doc := range documents {
		if version > latestVersion {
			latestVersion = version
			latest = doc
		}
	}
	return documents, latest, nil
}

func resolveCleanupTarget(documents map[int64]config.StorageDocument, policyVersion int64, targetID string, targetVersion int64) (config.StorageTarget, bool) {
	if doc, ok := documents[policyVersion]; ok {
		for _, target := range doc.Targets {
			if target.ID == targetID && target.Version == targetVersion {
				return target, true
			}
		}
		for _, target := range doc.Targets {
			if target.ID == targetID {
				return target, true
			}
		}
	}
	versions := make([]int64, 0, len(documents))
	for version := range documents {
		versions = append(versions, version)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] > versions[j] })
	for _, version := range versions {
		for _, target := range documents[version].Targets {
			if target.ID == targetID && target.Version == targetVersion {
				return target, true
			}
		}
		for _, target := range documents[version].Targets {
			if target.ID == targetID {
				return target, true
			}
		}
	}
	return config.StorageTarget{}, false
}

func buildCleanupTargetNames(documents map[int64]config.StorageDocument, latest config.StorageDocument) map[string]string {
	names := map[string]string{LegacyLocalTargetID: "本地历史文件"}
	versions := make([]int64, 0, len(documents))
	for version := range documents {
		versions = append(versions, version)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] > versions[j] })
	if len(versions) > 0 {
		versions = append([]int64{999999999999}, versions...)
	}
	for idx, version := range versions {
		doc := documents[version]
		if idx == 0 {
			doc = latest
		}
		for _, target := range doc.Targets {
			if target.ID == "" {
				continue
			}
			name := strings.TrimSpace(target.Name)
			if name == "" {
				name = target.ID
			}
			if _, exists := names[target.ID]; !exists || idx == 0 {
				if idx == 0 || !exists {
					names[target.ID] = name
				}
			}
		}
	}
	return names
}

func loadCleanupUserPrefixes(ctx context.Context, q cleanupQueryer) ([]cleanupUserPrefix, error) {
	type row struct {
		ScreenName string `db:"screen_name"`
		Prefix     string `db:"prefix"`
	}
	rows := []row{}
	if err := q.SelectContext(ctx, &rows, `
SELECT COALESCE(u.screen_name, '') AS screen_name,
  REPLACE(ue.parent_dir, char(92), '/') || '/' || REPLACE(ue.name, char(92), '/') || '/' AS prefix
FROM user_entities ue JOIN users u ON u.id = ue.user_id
ORDER BY ue.id`); err != nil {
		return nil, err
	}
	prefixes := make([]cleanupUserPrefix, 0, len(rows))
	for _, r := range rows {
		screen := strings.TrimSpace(r.ScreenName)
		if screen == "" || r.Prefix == "" {
			continue
		}
		prefixes = append(prefixes, cleanupUserPrefix{
			prefix:     strings.ToLower(r.Prefix),
			screenName: screen,
		})
	}
	return prefixes, nil
}

func attributeCleanupUser(prefixes []cleanupUserPrefix, path, tweetScreen string) string {
	if screen := strings.TrimSpace(tweetScreen); screen != "" {
		return screen
	}
	if path == "" {
		return "unknown"
	}
	lower := strings.ToLower(strings.ReplaceAll(path, `\`, `/`))
	for _, prefix := range prefixes {
		if strings.HasPrefix(lower, prefix.prefix) {
			return prefix.screenName
		}
	}
	return "unknown"
}

func loadCleanupDataset(ctx context.Context, q cleanupQueryer) (*cleanupDataset, error) {
	documents, latest, err := loadCleanupDocuments(ctx, q)
	if err != nil {
		return nil, err
	}
	prefixes, err := loadCleanupUserPrefixes(ctx, q)
	if err != nil {
		return nil, err
	}
	ds := &cleanupDataset{
		byID:        map[int64]*cleanupDownload{},
		assets:      map[string]*cleanupAsset{},
		documents:   documents,
		latestDoc:   latest,
		prefixes:    prefixes,
		targetNames: buildCleanupTargetNames(documents, latest),
	}
	type downloadRow struct {
		ID               int64  `db:"id"`
		TweetID          string `db:"tweet_id"`
		FilePath         string `db:"file_path"`
		Bytes            int64  `db:"bytes"`
		CreatedAt        string `db:"created_at"`
		DownloadStarred  bool   `db:"download_starred"`
		ContentHash      string `db:"content_hash"`
		TweetPublishedAt string `db:"tweet_published_at"`
		TweetScreenName  string `db:"tweet_screen_name"`
		TweetStarred     bool   `db:"tweet_starred"`
		HasTweet         bool   `db:"has_tweet"`
	}
	rows := []downloadRow{}
	if err := q.SelectContext(ctx, &rows, `
SELECT d.id AS id,
       COALESCE(d.tweet_id, '') AS tweet_id,
       COALESCE(d.file_path, '') AS file_path,
       COALESCE(d.bytes, 0) AS bytes,
       COALESCE('' || d.created_at, '') AS created_at,
       COALESCE(d.starred, 0) <> 0 AS download_starred,
       COALESCE(d.content_hash, '') AS content_hash,
       COALESCE('' || t.published_at, '') AS tweet_published_at,
       COALESCE(t.screen_name, '') AS tweet_screen_name,
       COALESCE(t.starred, 0) <> 0 AS tweet_starred,
       t.id IS NOT NULL AS has_tweet
FROM downloads d
LEFT JOIN tweets t ON t.id = d.tweet_id AND d.tweet_id <> ''
ORDER BY d.id ASC`); err != nil {
		return nil, err
	}
	for _, row := range rows {
		dl := &cleanupDownload{
			ID:              row.ID,
			TweetID:         strings.TrimSpace(row.TweetID),
			FilePath:        row.FilePath,
			Bytes:           row.Bytes,
			DownloadStarred: row.DownloadStarred,
			TweetStarred:    row.TweetStarred,
			HasTweet:        row.HasTweet,
			ScreenName:      strings.TrimSpace(row.TweetScreenName),
			ContentHash:     strings.TrimSpace(row.ContentHash),
		}
		if parsed, ok := parseStoredTimestamp(row.CreatedAt); ok {
			dl.CreatedAt = parsed
		}
		if parsed, ok := parseStoredTimestamp(row.TweetPublishedAt); ok {
			dl.PublishedAt = parsed
		}
		dl.User = attributeCleanupUser(prefixes, dl.FilePath, dl.ScreenName)
		ds.downloads = append(ds.downloads, dl)
		ds.byID[dl.ID] = dl
	}
	type assetLinkRow struct {
		DownloadID    int64  `db:"download_id"`
		ID            string `db:"id"`
		Kind          string `db:"kind"`
		PolicyVersion int64  `db:"policy_version"`
		TargetID      string `db:"target_id"`
		TargetVersion int64  `db:"target_version"`
		ObjectKey     string `db:"object_key"`
		ContentHash   string `db:"content_hash"`
		Size          int64  `db:"size"`
	}
	links := []assetLinkRow{}
	if err := q.SelectContext(ctx, &links, `
SELECT da.download_id AS download_id,
       a.id AS id,
       a.kind AS kind,
       a.policy_version AS policy_version,
       a.target_id AS target_id,
       a.target_version AS target_version,
       a.object_key AS object_key,
       a.content_hash AS content_hash,
       a.size AS size
FROM download_assets da
JOIN assets a ON a.id = da.asset_id
ORDER BY da.download_id ASC, da.kind ASC`); err != nil {
		return nil, err
	}
	for _, link := range links {
		dl := ds.byID[link.DownloadID]
		if dl == nil {
			continue
		}
		asset := ds.assets[link.ID]
		if asset == nil {
			target, hasTarget := resolveCleanupTarget(documents, link.PolicyVersion, link.TargetID, link.TargetVersion)
			asset = &cleanupAsset{
				ID:            link.ID,
				Kind:          config.AssetKind(link.Kind),
				PolicyVersion: link.PolicyVersion,
				TargetID:      link.TargetID,
				TargetVersion: link.TargetVersion,
				Key:           link.ObjectKey,
				ContentHash:   link.ContentHash,
				Size:          link.Size,
				Target:        target,
				HasTarget:     hasTarget,
			}
			ds.assets[link.ID] = asset
		}
		dl.Assets = append(dl.Assets, asset)
	}
	return ds, nil
}

func (ds *cleanupDataset) targetName(targetID string) string {
	if targetID == "" {
		return ""
	}
	if name, ok := ds.targetNames[targetID]; ok {
		return name
	}
	return targetID
}

// ---------------------------------------------------------------------------
// 资源规划辅助
// ---------------------------------------------------------------------------

type cleanupResource struct {
	Key         string
	LocalPath   string
	Assets      []*cleanupAsset
	RemoteAsset *cleanupAsset
	Bytes       int64
	Kind        string
	TargetID    string
}

func assetTargetID(asset *cleanupAsset) string {
	if asset == nil {
		return LegacyLocalTargetID
	}
	if asset.TargetID == "" {
		return LegacyLocalTargetID
	}
	return asset.TargetID
}

func assetKindCategory(asset *cleanupAsset) string {
	if asset == nil {
		return "other"
	}
	if k := classifyLibraryKind(asset.Key); k != "other" {
		return k
	}
	switch asset.Kind {
	case config.AssetImage:
		return "images"
	case config.AssetVideo:
		return "videos"
	}
	return "other"
}

func localFileSize(path string, fallback int64) int64 {
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		return info.Size()
	}
	return fallback
}

func addLocalCleanupResource(order *[]string, resources map[string]*cleanupResource, path string, bytes int64, kind, targetID string, asset *cleanupAsset) {
	key := "local:" + path
	if kind == "" {
		kind = classifyLibraryKind(path)
	}
	existing := resources[key]
	if existing == nil {
		res := &cleanupResource{
			Key:       key,
			LocalPath: path,
			Bytes:     bytes,
			Kind:      kind,
			TargetID:  targetID,
		}
		if asset != nil {
			res.Assets = append(res.Assets, asset)
		}
		resources[key] = res
		*order = append(*order, key)
		return
	}
	if bytes > existing.Bytes {
		existing.Bytes = bytes
	}
	if existing.TargetID == LegacyLocalTargetID && targetID != "" && targetID != LegacyLocalTargetID {
		existing.TargetID = targetID
	}
	if asset != nil {
		found := false
		for _, item := range existing.Assets {
			if item.ID == asset.ID {
				found = true
				break
			}
		}
		if !found {
			existing.Assets = append(existing.Assets, asset)
		}
	}
}

func addRemoteCleanupResource(order *[]string, resources map[string]*cleanupResource, asset *cleanupAsset) {
	key := "asset:" + asset.ID
	if _, exists := resources[key]; exists {
		return
	}
	kind := assetKindCategory(asset)
	bytes := asset.Size
	if bytes == 0 {
		bytes = localFileSize(asset.localPath(), 0)
	}
	resources[key] = &cleanupResource{
		Key:         key,
		RemoteAsset: asset,
		Bytes:       bytes,
		Kind:        kind,
		TargetID:    assetTargetID(asset),
	}
	*order = append(*order, key)
}

func newEmptyKindBreakdown() map[string]CleanupBreakdown {
	return map[string]CleanupBreakdown{
		"images": {},
		"videos": {},
		"gifs":   {},
		"other":  {},
	}
}

func summarizeCleanupResources(resources map[string]*cleanupResource, order []string) (byKind, byTarget map[string]CleanupBreakdown, fileCount int, reclaimable int64, samples []CleanupSampleItem, truncated bool, hasS3 bool) {
	byKind = newEmptyKindBreakdown()
	byTarget = map[string]CleanupBreakdown{}
	samples = []CleanupSampleItem{}
	fileCount = len(resources)
	for _, key := range order {
		res := resources[key]
		if res == nil {
			continue
		}
		kind := res.Kind
		if kind == "" {
			kind = "other"
		}
		ks := byKind[kind]
		ks.Count++
		ks.Bytes += res.Bytes
		byKind[kind] = ks
		ts := byTarget[res.TargetID]
		ts.Count++
		ts.Bytes += res.Bytes
		byTarget[res.TargetID] = ts
		reclaimable += res.Bytes
		path := res.LocalPath
		if path == "" && res.RemoteAsset != nil {
			path = res.RemoteAsset.Key
		}
		if res.RemoteAsset != nil && res.RemoteAsset.HasTarget && res.RemoteAsset.Target.Type == "s3" {
			hasS3 = true
		}
		if len(samples) < cleanupSampleLimit {
			samples = append(samples, CleanupSampleItem{Path: path, Kind: kind, TargetID: res.TargetID, Bytes: res.Bytes})
		} else {
			truncated = true
		}
	}
	return
}

func (ds *cleanupDataset) fillResourceSampleTargets(samples []CleanupSampleItem) []CleanupSampleItem {
	for i := range samples {
		samples[i].TargetName = ds.targetName(samples[i].TargetID)
	}
	return samples
}

func targetIDIsS3(ds *cleanupDataset, targetID string) bool {
	for _, doc := range ds.documents {
		for _, target := range doc.Targets {
			if target.ID == targetID && target.Type == "s3" {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 媒体清理规划与执行
// ---------------------------------------------------------------------------

type mediaCleanupPlan struct {
	candidates       []*cleanupDownload
	excludedStarred  int
	deleteAssetIDs   []string
	resourceOrder    []string
	resources        map[string]*cleanupResource
	samples          []CleanupSampleItem
	truncated        bool
	byKind           map[string]CleanupBreakdown
	byTarget         map[string]CleanupBreakdown
	fileCount        int
	reclaimableBytes int64
	tweetsToDelete   []string
	hasS3            bool
}

func matchMediaDownload(dl *cleanupDownload, filter cleanupFilter, ds *cleanupDataset, now time.Time) bool {
	if len(filter.kinds) > 0 && !filter.kinds[dl.kind()] {
		return false
	}
	if len(filter.users) > 0 && !filter.users[strings.ToLower(dl.User)] {
		return false
	}
	if len(filter.targets) > 0 {
		matched := false
		for _, targetID := range dl.targetIDs() {
			if filter.targets[targetID] {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(filter.kinds) > 0 || len(filter.users) > 0 || len(filter.targets) > 0 || filter.req.OlderThanDays > 0 || !filter.beforeEnd.IsZero() || !filter.afterStart.IsZero() {
		date := dl.effectiveDate(filter.dateField)
		if filter.req.OlderThanDays > 0 {
			cutoff := now.Add(-time.Duration(filter.req.OlderThanDays) * 24 * time.Hour)
			if date.IsZero() || !date.Before(cutoff) {
				return false
			}
		}
		if !filter.beforeEnd.IsZero() {
			if date.IsZero() || !date.Before(filter.beforeEnd) {
				return false
			}
		}
		if !filter.afterStart.IsZero() {
			if date.IsZero() || date.Before(filter.afterStart) {
				return false
			}
		}
	}
	size := dl.size(ds.assets)
	if filter.minBytes != nil && size < *filter.minBytes {
		return false
	}
	if filter.maxBytes != nil && size > *filter.maxBytes {
		return false
	}
	return true
}

func selectMediaCandidates(ds *cleanupDataset, filter cleanupFilter, now time.Time) ([]*cleanupDownload, int) {
	candidates := []*cleanupDownload{}
	excluded := 0
	for _, dl := range ds.downloads {
		if !matchMediaDownload(dl, filter, ds, now) {
			continue
		}
		if filter.excludeStarred && dl.starred() {
			excluded++
			continue
		}
		candidates = append(candidates, dl)
	}
	return candidates, excluded
}

func buildMediaPlan(ds *cleanupDataset, candidates []*cleanupDownload, filter cleanupFilter) *mediaCleanupPlan {
	plan := &mediaCleanupPlan{
		candidates: candidates,
		resources:  map[string]*cleanupResource{},
		samples:    []CleanupSampleItem{},
	}
	deleted := make(map[int64]bool, len(candidates))
	for _, dl := range candidates {
		deleted[dl.ID] = true
	}
	referencedPaths := map[string]bool{}
	referencedAssets := map[string]bool{}
	remainingTweetCount := map[string]int{}
	tweetStarred := map[string]bool{}
	tweetExists := map[string]bool{}
	for _, dl := range ds.downloads {
		if dl.TweetID != "" {
			tweetStarred[dl.TweetID] = dl.TweetStarred
			if dl.HasTweet {
				tweetExists[dl.TweetID] = true
			}
		}
	}
	for _, dl := range ds.downloads {
		if deleted[dl.ID] {
			continue
		}
		if path, ok := cleanupLocalPath(dl.FilePath); ok {
			referencedPaths[path] = true
		}
		for _, asset := range dl.Assets {
			referencedAssets[asset.ID] = true
			if path := asset.localPath(); path != "" {
				referencedPaths[path] = true
			}
		}
		if dl.TweetID != "" {
			remainingTweetCount[dl.TweetID]++
		}
	}
	candidateAssets := map[string]*cleanupAsset{}
	order := []string{}
	for _, dl := range candidates {
		for _, asset := range dl.Assets {
			if _, exists := candidateAssets[asset.ID]; !exists {
				candidateAssets[asset.ID] = asset
				order = append(order, asset.ID)
			}
		}
	}
	for _, assetID := range order {
		asset := candidateAssets[assetID]
		if referencedAssets[assetID] {
			continue
		}
		plan.deleteAssetIDs = append(plan.deleteAssetIDs, asset.ID)
		localPath := asset.localPath()
		if localPath != "" {
			if referencedPaths[localPath] {
				continue
			}
			addLocalCleanupResource(&plan.resourceOrder, plan.resources, localPath, localFileSize(localPath, asset.Size), assetKindCategory(asset), assetTargetID(asset), asset)
		} else {
			addRemoteCleanupResource(&plan.resourceOrder, plan.resources, asset)
		}
	}
	for _, dl := range candidates {
		path, ok := cleanupLocalPath(dl.FilePath)
		if !ok || referencedPaths[path] {
			continue
		}
		addLocalCleanupResource(&plan.resourceOrder, plan.resources, path, localFileSize(path, dl.size(ds.assets)), dl.kind(), LegacyLocalTargetID, nil)
	}
	// 需要同步删除的推文：仅当启用删除推文、推文记录存在、不再有任何未删除下载，且（排除星标时）推文未星标。
	if filter.req.DeleteTweets {
		tweetSeen := map[string]bool{}
		tweetOrder := []string{}
		for _, dl := range candidates {
			if dl.TweetID == "" || tweetSeen[dl.TweetID] {
				continue
			}
			tweetSeen[dl.TweetID] = true
			tweetOrder = append(tweetOrder, dl.TweetID)
		}
		for _, tweetID := range tweetOrder {
			if !tweetExists[tweetID] {
				continue
			}
			if remainingTweetCount[tweetID] > 0 {
				continue
			}
			if filter.excludeStarred && tweetStarred[tweetID] {
				continue
			}
			plan.tweetsToDelete = append(plan.tweetsToDelete, tweetID)
		}
	}
	// 样本：命中的下载记录，最多 50 条。
	for _, dl := range candidates {
		if len(plan.samples) >= cleanupSampleLimit {
			plan.truncated = true
			break
		}
		kind := dl.kind()
		targetID := dl.primaryTargetID()
		date := dl.effectiveDate(filter.dateField)
		sample := CleanupSampleItem{
			Path:       dl.FilePath,
			Kind:       kind,
			TargetID:   targetID,
			TargetName: ds.targetName(targetID),
			Bytes:      dl.size(ds.assets),
		}
		if dl.User != "" && dl.User != "unknown" {
			sample.User = dl.User
		}
		if !date.IsZero() {
			sample.Date = date.UTC().Format(time.RFC3339)
		}
		plan.samples = append(plan.samples, sample)
	}
	byKind, byTarget, fileCount, reclaimable, resourceSamples, truncated, hasS3 := summarizeCleanupResources(plan.resources, plan.resourceOrder)
	plan.byKind = byKind
	plan.byTarget = byTarget
	plan.fileCount = fileCount
	plan.reclaimableBytes = reclaimable
	plan.hasS3 = hasS3 || anyTargetS3(ds, plan.byTarget)
	plan.truncated = plan.truncated || truncated
	_ = resourceSamples
	return plan
}

func anyTargetS3(ds *cleanupDataset, byTarget map[string]CleanupBreakdown) bool {
	for targetID := range byTarget {
		if targetIDIsS3(ds, targetID) {
			return true
		}
	}
	return false
}

func buildMediaWarnings(plan *mediaCleanupPlan, filter cleanupFilter, deletedTweets int) []string {
	warnings := []string{}
	if plan.excludedStarred > 0 {
		warnings = append(warnings, fmt.Sprintf("已跳过 %d 条已星标媒体", plan.excludedStarred))
	}
	if plan.hasS3 {
		warnings = append(warnings, "包含 S3 对象存储内容，删除后不可恢复")
	}
	if filter.req.DeleteTweets && deletedTweets > 0 {
		warnings = append(warnings, fmt.Sprintf("将同时删除 %d 条关联推文归档", deletedTweets))
	}
	return warnings
}

// ---------------------------------------------------------------------------
// 重复文件清理规划
// ---------------------------------------------------------------------------

type duplicateUpdate struct {
	DownloadID int64
	FilePath   string
}

type duplicateLinkUpdate struct {
	DownloadID int64
	Kind       string
	AssetID    string
}

type duplicateLinkDelete struct {
	DownloadID int64
	Kind       string
}

type duplicateCopy struct {
	Identity  string
	LocalPath string
	Asset     *cleanupAsset
	Kind      string
	TargetID  string
	Bytes     int64
	Exists    bool
}

type duplicatePlan struct {
	updates         []duplicateUpdate
	linkUpdates     []duplicateLinkUpdate
	linkDeletes     []duplicateLinkDelete
	deleteAssets    []*cleanupAsset
	resourceOrder   []string
	deleteOrder     []string
	resources       map[string]*cleanupResource
	samples         []CleanupSampleItem
	truncated       bool
	byKind          map[string]CleanupBreakdown
	byTarget        map[string]CleanupBreakdown
	fileCount       int
	reclaimable     int64
	dedupedRecords  int
	duplicateGroups int
	hasS3           bool
	warnings        []string
}

func downloadDuplicateCopies(dl *cleanupDownload) []duplicateCopy {
	copies := []duplicateCopy{}
	seen := map[string]bool{}
	add := func(copy duplicateCopy) {
		if copy.Identity == "" || seen[copy.Identity] {
			return
		}
		seen[copy.Identity] = true
		copies = append(copies, copy)
	}
	for _, asset := range dl.Assets {
		localPath := asset.localPath()
		if localPath != "" {
			exists := false
			if info, err := os.Stat(localPath); err == nil && info.Mode().IsRegular() {
				exists = true
				if asset.Size == 0 {
					asset.Size = info.Size()
				}
			}
			add(duplicateCopy{
				Identity:  "local:" + localPath,
				LocalPath: localPath,
				Asset:     asset,
				Kind:      assetKindCategory(asset),
				TargetID:  assetTargetID(asset),
				Bytes:     localFileSize(localPath, maxInt64(asset.Size, dl.Bytes)),
				Exists:    exists,
			})
			continue
		}
		add(duplicateCopy{
			Identity: "asset:" + asset.ID,
			Asset:    asset,
			Kind:     assetKindCategory(asset),
			TargetID: assetTargetID(asset),
			Bytes:    maxInt64(asset.Size, dl.Bytes),
			Exists:   true,
		})
	}
	if path, ok := cleanupLocalPath(dl.FilePath); ok {
		exists := false
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			exists = true
		}
		add(duplicateCopy{
			Identity:  "local:" + path,
			LocalPath: path,
			Kind:      classifyLibraryKind(path),
			TargetID:  LegacyLocalTargetID,
			Bytes:     localFileSize(path, dl.Bytes),
			Exists:    exists,
		})
	}
	if len(copies) == 0 && strings.TrimSpace(dl.FilePath) != "" {
		kind := dl.kind()
		add(duplicateCopy{
			Identity: "raw:" + dl.FilePath,
			Kind:     kind,
			TargetID: LegacyLocalTargetID,
			Bytes:    dl.Bytes,
		})
	}
	return copies
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func betterDuplicateKeeper(candidate, current *cleanupDownload, candidateExists, currentExists bool, strategy string) bool {
	if current == nil {
		return true
	}
	if candidateExists != currentExists {
		return candidateExists
	}
	if candidate.starred() != current.starred() {
		return candidate.starred()
	}
	if strategy == "newest" {
		if !candidate.CreatedAt.Equal(current.CreatedAt) {
			return candidate.CreatedAt.After(current.CreatedAt)
		}
		return candidate.ID > current.ID
	}
	if !candidate.CreatedAt.Equal(current.CreatedAt) {
		return candidate.CreatedAt.Before(current.CreatedAt)
	}
	return candidate.ID < current.ID
}

func buildDuplicatePlan(ds *cleanupDataset, filter cleanupFilter) *duplicatePlan {
	plan := &duplicatePlan{
		resources: map[string]*cleanupResource{},
		byKind:    newEmptyKindBreakdown(),
		byTarget:  map[string]CleanupBreakdown{},
		samples:   []CleanupSampleItem{},
		warnings:  []string{},
	}
	strategy := filter.req.KeepStrategy
	if strategy == "" {
		strategy = "oldest"
	}
	groups := map[string][]*cleanupDownload{}
	groupOrder := []string{}
	for _, dl := range ds.downloads {
		if dl.ContentHash == "" {
			continue
		}
		if _, exists := groups[dl.ContentHash]; !exists {
			groupOrder = append(groupOrder, dl.ContentHash)
		}
		groups[dl.ContentHash] = append(groups[dl.ContentHash], dl)
	}
	copiesByDownload := map[int64][]duplicateCopy{}
	for _, dl := range ds.downloads {
		copiesByDownload[dl.ID] = downloadDuplicateCopies(dl)
	}
	// 逐组规划。
	redirectedPath := map[int64]string{}
	linkMap := map[int64]map[string]string{}
	for _, dl := range ds.downloads {
		m := map[string]string{}
		for _, asset := range dl.Assets {
			m[string(asset.Kind)] = asset.ID
		}
		linkMap[dl.ID] = m
	}
	keeperByGroup := map[string]*cleanupDownload{}
	groupQualifies := map[string]bool{}
	for _, hash := range groupOrder {
		members := groups[hash]
		if len(members) < 2 {
			continue
		}
		identitySet := map[string]duplicateCopy{}
		for _, dl := range members {
			for _, copy := range copiesByDownload[dl.ID] {
				identitySet[copy.Identity] = copy
			}
		}
		if len(identitySet) <= 1 {
			continue
		}
		// 过滤条件：类型 / 最小大小（组级别）。
		qualifies := true
		if len(filter.kinds) > 0 {
			matched := false
			for _, copy := range identitySet {
				if filter.kinds[copy.Kind] {
					matched = true
					break
				}
			}
			qualifies = qualifies && matched
		}
		if filter.minBytes != nil {
			matched := false
			for _, copy := range identitySet {
				if copy.Bytes >= *filter.minBytes {
					matched = true
					break
				}
			}
			qualifies = qualifies && matched
		}
		groupQualifies[hash] = qualifies
		if !qualifies {
			continue
		}
		var keeper *cleanupDownload
		keeperExists := false
		for _, dl := range members {
			exists := false
			for _, copy := range copiesByDownload[dl.ID] {
				if copy.Exists {
					exists = true
					break
				}
			}
			if betterDuplicateKeeper(dl, keeper, exists, keeperExists, strategy) {
				keeper = dl
				keeperExists = exists
			}
		}
		if keeper == nil {
			continue
		}
		keeperByGroup[hash] = keeper
		keptID := ""
		keptCopies := copiesByDownload[keeper.ID]
		// 保留副本优先本地/可访问副本，其次第一个。
		if len(keptCopies) > 0 {
			keptID = keptCopies[0].Identity
			for _, copy := range keptCopies {
				if copy.Exists {
					keptID = copy.Identity
					break
				}
			}
		}
		keptAssetsByKind := map[string]string{}
		for _, asset := range keeper.Assets {
			keptAssetsByKind[string(asset.Kind)] = asset.ID
		}
		for _, dl := range members {
			if dl.ID == keeper.ID {
				continue
			}
			changed := false
			if keeper.FilePath != "" && dl.FilePath != keeper.FilePath {
				if _, exists := redirectedPath[dl.ID]; !exists {
					plan.updates = append(plan.updates, duplicateUpdate{DownloadID: dl.ID, FilePath: keeper.FilePath})
				}
				redirectedPath[dl.ID] = keeper.FilePath
				changed = true
			}
			// 重定向资产关联（补齐保留记录上存在但当前记录缺失的 kind）。
			links := linkMap[dl.ID]
			if links == nil {
				links = map[string]string{}
				linkMap[dl.ID] = links
			}
			kindSet := make(map[string]struct{}, len(links)+len(keptAssetsByKind))
			for kind := range links {
				kindSet[kind] = struct{}{}
			}
			for kind := range keptAssetsByKind {
				kindSet[kind] = struct{}{}
			}
			kinds := make([]string, 0, len(kindSet))
			for kind := range kindSet {
				kinds = append(kinds, kind)
			}
			sort.Strings(kinds)
			for _, kind := range kinds {
				if keptAssetID, ok := keptAssetsByKind[kind]; ok && keptAssetID != "" {
					if links[kind] != keptAssetID {
						plan.linkUpdates = append(plan.linkUpdates, duplicateLinkUpdate{DownloadID: dl.ID, Kind: kind, AssetID: keptAssetID})
						links[kind] = keptAssetID
						changed = true
					}
				} else {
					plan.linkDeletes = append(plan.linkDeletes, duplicateLinkDelete{DownloadID: dl.ID, Kind: kind})
					delete(links, kind)
					changed = true
				}
			}
			if changed {
				plan.dedupedRecords++
			}
		}
		// 候选可删除物理副本：除保留副本之外的组内副本（过滤条件作用于整组）。
		for _, dl := range members {
			for _, copy := range copiesByDownload[dl.ID] {
				if copy.Identity == keptID {
					continue
				}
				kind := copy.Kind
				if kind == "" {
					kind = "other"
				}
				if copy.LocalPath != "" {
					addLocalCleanupResource(&plan.resourceOrder, plan.resources, copy.LocalPath, copy.Bytes, kind, copy.TargetID, copy.Asset)
				} else if copy.Asset != nil {
					addRemoteCleanupResource(&plan.resourceOrder, plan.resources, copy.Asset)
				}
			}
		}
		plan.duplicateGroups++
	}
	// 模拟重定向后的引用状态，剔除仍被其他记录引用的物理副本。
	referencedPaths := map[string]bool{}
	referencedAssets := map[string]bool{}
	for _, dl := range ds.downloads {
		filePath := dl.FilePath
		if updated, ok := redirectedPath[dl.ID]; ok {
			filePath = updated
		}
		if path, ok := cleanupLocalPath(filePath); ok {
			referencedPaths[path] = true
		}
		links := linkMap[dl.ID]
		// 保留记录自己的链接不因模拟删除而丢失；重定向或新补齐的链接已在上面写入 linkMap。
		for _, assetID := range links {
			if assetID == "" {
				continue
			}
			if kept, ok := ds.assets[assetID]; ok {
				referencedAssets[assetID] = true
				if path := kept.localPath(); path != "" {
					referencedPaths[path] = true
				}
			} else {
				referencedAssets[assetID] = true
			}
		}
	}
	// 注意：被删除的资产（非保留副本）若仍被保留记录或第三方记录链接，则不能删除物理对象。
	filteredOrder := make([]string, 0, len(plan.resourceOrder))
	for _, key := range plan.resourceOrder {
		res := plan.resources[key]
		if res == nil {
			continue
		}
		if res.LocalPath != "" {
			if referencedPaths[res.LocalPath] {
				continue
			}
		}
		if res.RemoteAsset != nil && referencedAssets[res.RemoteAsset.ID] {
			continue
		}
		// 若资源关联的是仍被引用的资产，跳过物理删除（但 DB 引用仍按规划更新/删除）。
		if len(res.Assets) > 0 {
			stillReferenced := false
			for _, asset := range res.Assets {
				if referencedAssets[asset.ID] {
					stillReferenced = true
					break
				}
			}
			if stillReferenced {
				continue
			}
		}
		filteredOrder = append(filteredOrder, key)
		if len(plan.samples) < cleanupSampleLimit {
			kind := res.Kind
			if kind == "" {
				kind = "other"
			}
			path := res.LocalPath
			if path == "" && res.RemoteAsset != nil {
				path = res.RemoteAsset.Key
			}
			plan.samples = append(plan.samples, CleanupSampleItem{
				Path:       path,
				Kind:       kind,
				TargetID:   res.TargetID,
				TargetName: ds.targetName(res.TargetID),
				Bytes:      res.Bytes,
			})
		} else {
			plan.truncated = true
		}
	}
	// 汇总统计。
	for _, key := range filteredOrder {
		res := plan.resources[key]
		if res == nil {
			continue
		}
		kind := res.Kind
		if kind == "" {
			kind = "other"
		}
		ks := plan.byKind[kind]
		ks.Count++
		ks.Bytes += res.Bytes
		plan.byKind[kind] = ks
		ts := plan.byTarget[res.TargetID]
		ts.Count++
		ts.Bytes += res.Bytes
		plan.byTarget[res.TargetID] = ts
		plan.reclaimable += res.Bytes
		if res.RemoteAsset != nil && res.RemoteAsset.HasTarget && res.RemoteAsset.Target.Type == "s3" {
			plan.hasS3 = true
		}
	}
	plan.deleteOrder = filteredOrder
	plan.fileCount = len(filteredOrder)
	// 计算需要从 assets 表删除的资产：重定向后不再被任何记录引用。
	for _, dl := range ds.downloads {
		for _, asset := range dl.Assets {
			if referencedAssets[asset.ID] {
				continue
			}
			// 仅删除组内非保留副本曾引用的资产。
			if _, ok := ds.assets[asset.ID]; !ok {
				continue
			}
			found := false
			for _, existing := range plan.deleteAssets {
				if existing.ID == asset.ID {
					found = true
					break
				}
			}
			if !found {
				plan.deleteAssets = append(plan.deleteAssets, asset)
			}
		}
	}
	// 仅保留原本属于重复组的资产（避免误删与重复无关的孤立资产）。
	groupAssetIDs := map[string]bool{}
	for _, hash := range groupOrder {
		keeper := keeperByGroup[hash]
		if keeper == nil || !groupQualifies[hash] {
			continue
		}
		for _, dl := range groups[hash] {
			for _, asset := range dl.Assets {
				if keeper != nil {
					isKeeperAsset := false
					for _, ka := range keeper.Assets {
						if ka.ID == asset.ID {
							isKeeperAsset = true
							break
						}
					}
					if !isKeeperAsset {
						groupAssetIDs[asset.ID] = true
					}
				}
			}
		}
	}
	finalDelete := plan.deleteAssets[:0]
	for _, asset := range plan.deleteAssets {
		if groupAssetIDs[asset.ID] && !referencedAssets[asset.ID] {
			finalDelete = append(finalDelete, asset)
		}
	}
	plan.deleteAssets = finalDelete
	if plan.hasS3 {
		plan.warnings = append(plan.warnings, "包含 S3 对象存储内容，删除后不可恢复")
	}
	return plan
}

// ---------------------------------------------------------------------------
// 孤儿文件扫描
// ---------------------------------------------------------------------------

type orphanCandidate struct {
	Path     string
	Root     string
	Bytes    int64
	ModTime  time.Time
	Kind     string
	TargetID string
}

func cleanupOrphanRoots(ctx context.Context, s *Store, latest config.StorageDocument, cfg config.AppConfig) ([]string, map[string]string) {
	rootTarget := map[string]string{}
	candidates := []string{}
	if strings.TrimSpace(cfg.DownloadDir) != "" {
		candidates = append(candidates, cfg.DownloadDir)
	}
	if roots, err := s.DownloadRoots(ctx); err == nil {
		candidates = append(candidates, roots...)
	}
	for _, target := range latest.Targets {
		if target.Type != "local" && target.Type != "nas" {
			continue
		}
		if strings.TrimSpace(target.Root) != "" {
			candidates = append(candidates, target.Root)
		}
	}
	seen := map[string]bool{}
	roots := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		clean := filepath.Clean(abs)
		if seen[clean] {
			continue
		}
		if err := validateTrustedDownloadRoot(clean); err != nil {
			continue
		}
		seen[clean] = true
		roots = append(roots, clean)
	}
	// 目标根映射（长前缀优先）：用于展示与 byTarget。
	for _, target := range latest.Targets {
		if target.Type != "local" && target.Type != "nas" {
			continue
		}
		abs, err := filepath.Abs(strings.TrimSpace(target.Root))
		if err != nil {
			continue
		}
		clean := filepath.Clean(abs)
		if rootTarget[clean] == "" {
			rootTarget[clean] = target.ID
		}
	}
	// 排序：更长的根优先，命中更具体的存储目标。
	sort.SliceStable(roots, func(i, j int) bool { return len(roots[i]) > len(roots[j]) })
	return roots, rootTarget
}

func targetForOrphanPath(rootTarget map[string]string, root, path string) string {
	// 优先使用精确 root 的目标映射。
	if targetID := rootTarget[root]; targetID != "" {
		return targetID
	}
	bestRoot := ""
	bestTarget := ""
	for candidateRoot, targetID := range rootTarget {
		rel, err := filepath.Rel(candidateRoot, path)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		if len(candidateRoot) > len(bestRoot) {
			bestRoot = candidateRoot
			bestTarget = targetID
		}
	}
	if bestTarget != "" {
		return bestTarget
	}
	return LegacyLocalTargetID
}

func orphanTempName(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, ".") {
		return true
	}
	if strings.HasPrefix(lower, "tmp-") || strings.HasPrefix(lower, ".preview-") {
		return true
	}
	return strings.HasSuffix(lower, ".tmp") || strings.HasSuffix(lower, ".part") || strings.HasSuffix(lower, ".download")
}

func loadCleanupKnownPaths(ctx context.Context, q cleanupQueryer, documents map[int64]config.StorageDocument) (map[string]bool, error) {
	known := map[string]bool{}
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		if abs, err := filepath.Abs(path); err == nil {
			clean := filepath.Clean(abs)
			known[clean] = true
			known[strings.ToLower(clean)] = true
			if resolved, err := filepath.EvalSymlinks(clean); err == nil {
				resolved = filepath.Clean(resolved)
				known[resolved] = true
				known[strings.ToLower(resolved)] = true
			}
		}
	}
	paths := []string{}
	if err := q.SelectContext(ctx, &paths, `SELECT DISTINCT file_path FROM downloads WHERE file_path <> ''`); err != nil {
		return nil, err
	}
	for _, path := range paths {
		add(path)
	}
	type assetRow struct {
		TargetID      string `db:"target_id"`
		TargetVersion int64  `db:"target_version"`
		PolicyVersion int64  `db:"policy_version"`
		ObjectKey     string `db:"object_key"`
	}
	assets := []assetRow{}
	if err := q.SelectContext(ctx, &assets, `SELECT target_id, target_version, policy_version, object_key FROM assets`); err != nil {
		return nil, err
	}
	for _, asset := range assets {
		target, ok := resolveCleanupTarget(documents, asset.PolicyVersion, asset.TargetID, asset.TargetVersion)
		if !ok || (target.Type != "local" && target.Type != "nas") || strings.TrimSpace(target.Root) == "" {
			continue
		}
		add(filepath.Join(target.Root, filepath.FromSlash(asset.ObjectKey)))
	}
	return known, nil
}

func scanOrphanCandidates(ctx context.Context, roots []string, rootTarget map[string]string, known map[string]bool, filter cleanupFilter, now time.Time) ([]orphanCandidate, error) {
	byKey := map[string]orphanCandidate{}
	order := []string{}
	for _, root := range roots {
		walkErr := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if walkErr != nil {
				return nil
			}
			if entry.IsDir() {
				if path != root && strings.HasPrefix(entry.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if entry.Type() != 0 && !entry.Type().IsRegular() {
				return nil
			}
			name := entry.Name()
			if orphanTempName(name) {
				return nil
			}
			if !IsLibraryMediaPath(path) {
				return nil
			}
			cleaned := filepath.Clean(path)
			if known[cleaned] || known[strings.ToLower(cleaned)] {
				return nil
			}
			if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
				resolved = filepath.Clean(resolved)
				if known[resolved] || known[strings.ToLower(resolved)] {
					return nil
				}
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			if len(filter.kinds) > 0 {
				kind := classifyLibraryKind(cleaned)
				if !filter.kinds[kind] {
					return nil
				}
			}
			modTime := info.ModTime().UTC()
			if filter.req.OlderThanDays > 0 {
				cutoff := now.Add(-time.Duration(filter.req.OlderThanDays) * 24 * time.Hour)
				if !modTime.Before(cutoff) {
					return nil
				}
			}
			if filter.minBytes != nil && info.Size() < *filter.minBytes {
				return nil
			}
			if filter.maxBytes != nil && info.Size() > *filter.maxBytes {
				return nil
			}
			key := cleaned
			if known[key] {
				return nil
			}
			if _, exists := byKey[key]; exists {
				return nil
			}
			byKey[key] = orphanCandidate{
				Path:     cleaned,
				Root:     root,
				Bytes:    info.Size(),
				ModTime:  modTime,
				Kind:     classifyLibraryKind(cleaned),
				TargetID: targetForOrphanPath(rootTarget, root, cleaned),
			}
			order = append(order, key)
			return nil
		})
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_ = walkErr
	}
	out := make([]orphanCandidate, 0, len(order))
	for _, key := range order {
		out = append(out, byKey[key])
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 缓存与数据库
// ---------------------------------------------------------------------------

func summarizeCleanupDir(dir string) (int, int64, []string) {
	files := []string{}
	var count int
	var bytes int64
	if strings.TrimSpace(dir) == "" {
		return 0, 0, files
	}
	_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		count++
		bytes += info.Size()
		files = append(files, path)
		return nil
	})
	sort.Strings(files)
	return count, bytes, files
}

func cleanCleanupDir(dir string) (int, int64, []string, error) {
	count, _, files := summarizeCleanupDir(dir)
	if count == 0 {
		return 0, 0, files, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, files, nil
		}
		return 0, 0, files, err
	}
	defer root.Close()
	var deleted int
	var removedBytes int64
	warnings := []string{}
	for _, file := range files {
		rel, err := filepath.Rel(dir, file)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		info, err := root.Lstat(rel)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := root.Remove(rel); err != nil {
			warnings = append(warnings, fmt.Sprintf("删除缓存文件失败: %s", file))
			continue
		}
		deleted++
		removedBytes += info.Size()
	}
	return deleted, removedBytes, warnings, nil
}

func (s *Store) databaseFilePath(ctx context.Context) string {
	type row struct {
		Seq  int    `db:"seq"`
		Name string `db:"name"`
		File string `db:"file"`
	}
	rows := []row{}
	if err := s.reader().SelectContext(ctx, &rows, `PRAGMA database_list`); err == nil {
		for _, r := range rows {
			if r.Name == "main" && strings.TrimSpace(r.File) != "" {
				return r.File
			}
		}
	}
	return filepath.Join(s.dataDir, "open-xdownload.db")
}

func databaseBytesAt(dbPath string) int64 {
	var total int64
	if info, err := os.Stat(dbPath); err == nil {
		total += info.Size()
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil {
		total += info.Size()
	}
	return total
}

func (s *Store) cleanupDatabaseMetrics(ctx context.Context) (dbBytes, reclaimable int64) {
	dbPath := s.databaseFilePath(ctx)
	dbBytes = databaseBytesAt(dbPath)
	_, err := os.Stat(dbPath + "-wal")
	walBytes := int64(0)
	if err == nil {
		if info, statErr := os.Stat(dbPath + "-wal"); statErr == nil {
			walBytes = info.Size()
		}
	}
	var pageSize, freePages int64
	if err := s.reader().GetContext(ctx, &pageSize, `PRAGMA page_size`); err == nil && pageSize > 0 {
		if err := s.reader().GetContext(ctx, &freePages, `PRAGMA freelist_count`); err == nil && freePages > 0 {
			reclaimable += freePages * pageSize
		}
	}
	reclaimable += walBytes
	return dbBytes, reclaimable
}

// ---------------------------------------------------------------------------
// 公共 API：选项 / 预览 / 执行
// ---------------------------------------------------------------------------

// GetCleanupOptions 返回存储空间清理面板所需的统计信息。
func (s *Store) GetCleanupOptions(ctx context.Context) (CleanupOptions, error) {
	options := CleanupOptions{
		Targets: []CleanupTargetStat{},
		Users:   []LibraryUserSummary{},
	}
	documents, latest, err := loadCleanupDocuments(ctx, s.reader())
	if err != nil {
		return options, err
	}
	names := buildCleanupTargetNames(documents, latest)
	type targetStatRow struct {
		TargetID string `db:"target_id"`
		Count    int    `db:"count"`
		Bytes    int64  `db:"bytes"`
	}
	type targetCountRow struct {
		TargetID string `db:"target_id"`
		Count    int    `db:"count"`
	}
	counts := []targetCountRow{}
	if err := s.reader().SelectContext(ctx, &counts, `
SELECT a.target_id AS target_id, COUNT(DISTINCT da.download_id) AS count
FROM download_assets da
JOIN assets a ON a.id = da.asset_id
GROUP BY a.target_id`); err != nil {
		return options, err
	}
	type targetBytesRow struct {
		TargetID string `db:"target_id"`
		Bytes    int64  `db:"bytes"`
	}
	bytesRows := []targetBytesRow{}
	if err := s.reader().SelectContext(ctx, &bytesRows, `
SELECT target_id, COALESCE(SUM(asset_bytes), 0) AS bytes
FROM (
  SELECT a.target_id AS target_id,
         a.id AS asset_id,
         CASE WHEN a.size > 0 THEN a.size ELSE COALESCE(MAX(d.bytes), 0) END AS asset_bytes
  FROM assets a
  JOIN download_assets da ON da.asset_id = a.id
  JOIN downloads d ON d.id = da.download_id
  GROUP BY a.target_id, a.id
)
GROUP BY target_id`); err != nil {
		return options, err
	}
	statByTarget := map[string]targetStatRow{}
	for _, row := range counts {
		stat := statByTarget[row.TargetID]
		stat.TargetID = row.TargetID
		stat.Count = row.Count
		statByTarget[row.TargetID] = stat
	}
	for _, row := range bytesRows {
		stat := statByTarget[row.TargetID]
		stat.TargetID = row.TargetID
		stat.Bytes = row.Bytes
		statByTarget[row.TargetID] = stat
	}
	type targetType struct {
		id, name, typ string
	}
	targets := []targetType{}
	seen := map[string]bool{}
	for _, target := range latest.Targets {
		if target.ID == "" || seen[target.ID] {
			continue
		}
		seen[target.ID] = true
		name := strings.TrimSpace(target.Name)
		if name == "" {
			name = names[target.ID]
		}
		if name == "" {
			name = target.ID
		}
		targets = append(targets, targetType{id: target.ID, name: name, typ: target.Type})
	}
	extraIDs := []string{}
	for targetID := range statByTarget {
		if targetID == "" || seen[targetID] {
			continue
		}
		seen[targetID] = true
		extraIDs = append(extraIDs, targetID)
	}
	sort.Strings(extraIDs)
	for _, id := range extraIDs {
		typ := "unknown"
		if target, ok := resolveCleanupTarget(documents, 0, id, 0); ok {
			typ = target.Type
		} else {
			for _, doc := range documents {
				for _, target := range doc.Targets {
					if target.ID == id {
						typ = target.Type
					}
				}
			}
		}
		name := names[id]
		if name == "" {
			name = id
		}
		targets = append(targets, targetType{id: id, name: name, typ: typ})
	}
	for _, target := range targets {
		row := statByTarget[target.id]
		options.Targets = append(options.Targets, CleanupTargetStat{
			ID:    target.id,
			Name:  target.name,
			Type:  target.typ,
			Count: row.Count,
			Bytes: row.Bytes,
		})
	}
	var legacyCount int
	var legacyBytes int64
	if err := s.reader().QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(d.bytes), 0)
FROM downloads d
WHERE NOT EXISTS (SELECT 1 FROM download_assets da WHERE da.download_id = d.id)`).Scan(&legacyCount, &legacyBytes); err == nil && legacyCount > 0 {
		options.Targets = append(options.Targets, CleanupTargetStat{
			ID:    LegacyLocalTargetID,
			Name:  names[LegacyLocalTargetID],
			Type:  "local",
			Count: legacyCount,
			Bytes: legacyBytes,
		})
	}
	users, err := s.ListLibraryUsers(ctx)
	if err == nil {
		sort.Slice(users, func(i, j int) bool {
			if users[i].TotalBytes != users[j].TotalBytes {
				return users[i].TotalBytes > users[j].TotalBytes
			}
			if users[i].MediaCount != users[j].MediaCount {
				return users[i].MediaCount > users[j].MediaCount
			}
			return users[i].ScreenName < users[j].ScreenName
		})
		options.Users = users
	}
	thumbCount, thumbBytes, _ := summarizeCleanupDir(s.ThumbnailDir())
	avatarCount, avatarBytes, _ := summarizeCleanupDir(s.AvatarDir())
	dbBytes, reclaimable := s.cleanupDatabaseMetrics(ctx)
	options.Cache = CleanupCacheSummary{
		ThumbnailsCount:          thumbCount,
		ThumbnailsBytes:          thumbBytes,
		AvatarsCount:             avatarCount,
		AvatarsBytes:             avatarBytes,
		DatabaseBytes:            dbBytes,
		ReclaimableDatabaseBytes: reclaimable,
	}
	type dupRow struct {
		Hash  string `db:"content_hash"`
		Paths int    `db:"paths"`
		Bytes int64  `db:"bytes"`
	}
	dups := []dupRow{}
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
		options.DuplicateGroups = len(dups)
		for _, d := range dups {
			options.DuplicateBytes += d.Bytes * int64(d.Paths-1)
		}
	}
	return options, nil
}

// PreviewStorageCleanup 只读计算清理影响。
func (s *Store) PreviewStorageCleanup(ctx context.Context, raw CleanupRequest) (CleanupPreview, error) {
	req, filter, err := prepareCleanupRequest(raw)
	if err != nil {
		return CleanupPreview{}, err
	}
	preview := CleanupPreview{
		Mode:     req.Mode,
		ByKind:   map[string]CleanupBreakdown{},
		ByTarget: map[string]CleanupBreakdown{},
		Samples:  []CleanupSampleItem{},
		Warnings: []string{},
	}
	switch req.Mode {
	case CleanupModeMedia:
		return s.previewMediaCleanup(ctx, req, filter)
	case CleanupModeDuplicates:
		return s.previewDuplicateCleanup(ctx, req, filter)
	case CleanupModeOrphans:
		return s.previewOrphanCleanup(ctx, req, filter)
	case CleanupModeCache:
		return s.previewCacheCleanup(ctx, req, filter), nil
	}
	return preview, nil
}

func (s *Store) previewMediaCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupPreview, error) {
	ds, err := loadCleanupDataset(ctx, s.reader())
	if err != nil {
		return CleanupPreview{}, err
	}
	now := time.Now().UTC()
	candidates, excluded := selectMediaCandidates(ds, filter, now)
	plan := buildMediaPlan(ds, candidates, filter)
	plan.excludedStarred = excluded
	preview := CleanupPreview{
		Mode:                 CleanupModeMedia,
		FileCount:            plan.fileCount,
		RecordCount:          len(candidates),
		ReclaimableBytes:     plan.reclaimableBytes,
		ExcludedStarredCount: excluded,
		DeletedTweetCount:    len(plan.tweetsToDelete),
		ByKind:               plan.byKind,
		ByTarget:             plan.byTarget,
		Samples:              plan.samples,
		Truncated:            plan.truncated,
		Warnings:             buildMediaWarnings(plan, filter, len(plan.tweetsToDelete)),
	}
	preview.Samples = ds.fillResourceSampleTargets(preview.Samples)
	return preview, nil
}

func (s *Store) previewDuplicateCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupPreview, error) {
	ds, err := loadCleanupDataset(ctx, s.reader())
	if err != nil {
		return CleanupPreview{}, err
	}
	plan := buildDuplicatePlan(ds, filter)
	return CleanupPreview{
		Mode:             CleanupModeDuplicates,
		FileCount:        plan.fileCount,
		RecordCount:      plan.dedupedRecords,
		ReclaimableBytes: plan.reclaimable,
		DedupedRecords:   plan.dedupedRecords,
		DuplicateGroups:  plan.duplicateGroups,
		ByKind:           plan.byKind,
		ByTarget:         plan.byTarget,
		Samples:          plan.samples,
		Truncated:        plan.truncated,
		Warnings:         plan.warnings,
	}, nil
}

func (s *Store) previewOrphanCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupPreview, error) {
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return CleanupPreview{}, err
	}
	documents, latest, err := loadCleanupDocuments(ctx, s.reader())
	if err != nil {
		return CleanupPreview{}, err
	}
	roots, rootTarget := cleanupOrphanRoots(ctx, s, latest, cfg)
	known, err := loadCleanupKnownPaths(ctx, s.reader(), documents)
	if err != nil {
		return CleanupPreview{}, err
	}
	candidates, err := scanOrphanCandidates(ctx, roots, rootTarget, known, filter, time.Now().UTC())
	if err != nil {
		return CleanupPreview{}, err
	}
	return buildOrphanPreview(req, candidates, rootTarget, latest, documents), nil
}

func buildOrphanPreview(req CleanupRequest, candidates []orphanCandidate, rootTarget map[string]string, latest config.StorageDocument, documents map[int64]config.StorageDocument) CleanupPreview {
	preview := CleanupPreview{
		Mode:     CleanupModeOrphans,
		ByKind:   newEmptyKindBreakdown(),
		ByTarget: map[string]CleanupBreakdown{},
		Samples:  []CleanupSampleItem{},
		Warnings: []string{},
	}
	names := buildCleanupTargetNames(documents, latest)
	preview.FileCount = len(candidates)
	for _, candidate := range candidates {
		preview.ReclaimableBytes += candidate.Bytes
		ks := preview.ByKind[candidate.Kind]
		ks.Count++
		ks.Bytes += candidate.Bytes
		preview.ByKind[candidate.Kind] = ks
		ts := preview.ByTarget[candidate.TargetID]
		ts.Count++
		ts.Bytes += candidate.Bytes
		preview.ByTarget[candidate.TargetID] = ts
		if len(preview.Samples) < cleanupSampleLimit {
			preview.Samples = append(preview.Samples, CleanupSampleItem{
				Path:       candidate.Path,
				Kind:       candidate.Kind,
				TargetID:   candidate.TargetID,
				TargetName: names[candidate.TargetID],
				Bytes:      candidate.Bytes,
				Date:       candidate.ModTime.UTC().Format(time.RFC3339),
			})
		} else {
			preview.Truncated = true
		}
	}
	return preview
}

func (s *Store) previewCacheCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) CleanupPreview {
	preview := CleanupPreview{
		Mode:     CleanupModeCache,
		ByKind:   map[string]CleanupBreakdown{},
		ByTarget: map[string]CleanupBreakdown{},
		Samples:  []CleanupSampleItem{},
		Warnings: []string{},
	}
	selected := map[string]bool{}
	for _, target := range req.CacheTargets {
		selected[target] = true
	}
	if selected["thumbnails"] {
		count, bytes, files := summarizeCleanupDir(s.ThumbnailDir())
		preview.FileCount += count
		preview.RecordCount += count
		preview.ReclaimableBytes += bytes
		preview.ByKind["thumbnails"] = CleanupBreakdown{Count: count, Bytes: bytes}
		for _, file := range files {
			if len(preview.Samples) < cleanupSampleLimit {
				preview.Samples = append(preview.Samples, CleanupSampleItem{Path: file, Kind: "thumbnails", Bytes: fileSizeQuiet(file)})
			} else {
				preview.Truncated = true
			}
		}
	}
	if selected["avatars"] {
		count, bytes, files := summarizeCleanupDir(s.AvatarDir())
		preview.FileCount += count
		preview.RecordCount += count
		preview.ReclaimableBytes += bytes
		preview.ByKind["avatars"] = CleanupBreakdown{Count: count, Bytes: bytes}
		for _, file := range files {
			if len(preview.Samples) < cleanupSampleLimit {
				preview.Samples = append(preview.Samples, CleanupSampleItem{Path: file, Kind: "avatars", Bytes: fileSizeQuiet(file)})
			} else {
				preview.Truncated = true
			}
		}
	}
	if selected["vacuum"] {
		_, reclaimable := s.cleanupDatabaseMetrics(ctx)
		preview.DatabaseReclaimableBytes = reclaimable
		preview.ReclaimableBytes += reclaimable
		preview.ByKind["vacuum"] = CleanupBreakdown{Count: 1, Bytes: reclaimable}
	}
	_ = filter
	return preview
}

func fileSizeQuiet(path string) int64 {
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		return info.Size()
	}
	return 0
}

// ExecuteStorageCleanup 执行清理：数据库事务提交后再删除物理文件/对象。
func (s *Store) ExecuteStorageCleanup(ctx context.Context, raw CleanupRequest) (CleanupResult, error) {
	req, filter, err := prepareCleanupRequest(raw)
	if err != nil {
		return CleanupResult{}, err
	}
	result := CleanupResult{
		Mode:     req.Mode,
		Warnings: []string{},
	}
	switch req.Mode {
	case CleanupModeMedia:
		return s.executeMediaCleanup(ctx, req, filter)
	case CleanupModeDuplicates:
		return s.executeDuplicateCleanup(ctx, req, filter)
	case CleanupModeOrphans:
		return s.executeOrphanCleanup(ctx, req, filter)
	case CleanupModeCache:
		return s.executeCacheCleanup(ctx, req, filter)
	}
	return result, nil
}

type cleanupDeleteCounts struct {
	deletedFiles   int
	skippedFiles   int
	reclaimedBytes int64
	warnings       []string
	mu             sync.Mutex
}

func (c *cleanupDeleteCounts) addDeleted(bytes int64) {
	c.mu.Lock()
	c.deletedFiles++
	c.reclaimedBytes += bytes
	c.mu.Unlock()
}

func (c *cleanupDeleteCounts) addSkipped() {
	c.mu.Lock()
	c.skippedFiles++
	c.mu.Unlock()
}

func (c *cleanupDeleteCounts) addWarning(msg string) {
	c.mu.Lock()
	c.warnings = append(c.warnings, msg)
	c.mu.Unlock()
}

type cleanupDeleteResult struct {
	deletedFiles   int
	skippedFiles   int
	reclaimedBytes int64
	warnings       []string
}

func (s *Store) deleteCleanupResources(ctx context.Context, resources map[string]*cleanupResource, order []string) cleanupDeleteResult {
	counts := cleanupDeleteCounts{}
	roots, _ := s.DownloadRoots(ctx)
	assetTasks := []*cleanupResource{}
	legacyPaths := []string{}
	for _, key := range order {
		res := resources[key]
		if res == nil {
			continue
		}
		if len(res.Assets) > 0 || res.RemoteAsset != nil {
			assetTasks = append(assetTasks, res)
		} else if res.LocalPath != "" {
			legacyPaths = append(legacyPaths, res.LocalPath)
		}
	}
	// 多目标资产（Local / NAS / S3）有界并发删除。
	if len(assetTasks) > 0 {
		jobs := make(chan *cleanupResource)
		var wg sync.WaitGroup
		workers := min(cleanupAssetWorkers, len(assetTasks))
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for res := range jobs {
					s.deleteCleanupAssetResource(ctx, res, roots, &counts)
				}
			}()
		}
		for _, res := range assetTasks {
			jobs <- res
		}
		close(jobs)
		wg.Wait()
	}
	// 历史本地文件（无 assets 记录）。
	for _, path := range legacyPaths {
		size := localFileSize(path, 0)
		if removeFileWithinRoots(path, roots) {
			_ = removeFileWithinRoots(path+".json", roots)
			_ = removeFileWithinRoots(path+videoPosterSuffix, roots)
			counts.addDeleted(size)
		} else {
			counts.addSkipped()
		}
	}
	counts.mu.Lock()
	defer counts.mu.Unlock()
	return cleanupDeleteResult{
		deletedFiles:   counts.deletedFiles,
		skippedFiles:   counts.skippedFiles,
		reclaimedBytes: counts.reclaimedBytes,
		warnings:       append([]string(nil), counts.warnings...),
	}
}

func (s *Store) deleteCleanupAssetResource(ctx context.Context, res *cleanupResource, roots []string, counts *cleanupDeleteCounts) {
	var asset *cleanupAsset
	if res.RemoteAsset != nil {
		asset = res.RemoteAsset
	} else if len(res.Assets) > 0 {
		asset = res.Assets[0]
	}
	if asset == nil {
		return
	}
	var size int64
	if res.LocalPath != "" {
		size = localFileSize(res.LocalPath, res.Bytes)
	} else {
		size = asset.Size
		if size == 0 {
			size = res.Bytes
		}
	}
	if err := filestore.RemoveAsset(ctx, asset.Target, asset.Key); err != nil {
		counts.addSkipped()
		counts.addWarning(fmt.Sprintf("删除资产失败 %s: %v", asset.Key, err))
		return
	}
	if res.LocalPath != "" && asset.HasTarget && (asset.Target.Type == "local" || asset.Target.Type == "nas") && strings.TrimSpace(asset.Target.Root) != "" {
		assetRoots := append([]string{asset.Target.Root}, roots...)
		_ = removeFileWithinRoots(res.LocalPath+".json", assetRoots)
		_ = removeFileWithinRoots(res.LocalPath+videoPosterSuffix, assetRoots)
	}
	counts.addDeleted(size)
}

func (s *Store) executeMediaCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupResult, error) {
	result := CleanupResult{Mode: req.Mode, Warnings: []string{}}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	ds, err := loadCleanupDataset(ctx, tx)
	if err != nil {
		return result, err
	}
	now := time.Now().UTC()
	candidates, excluded := selectMediaCandidates(ds, filter, now)
	plan := buildMediaPlan(ds, candidates, filter)
	plan.excludedStarred = excluded
	result.ExcludedStarredCount = excluded
	if len(candidates) == 0 {
		return result, nil
	}
	ids := make([]int64, 0, len(candidates))
	for _, dl := range candidates {
		ids = append(ids, dl.ID)
	}
	deletedRecords, err := deleteCleanupDownloadsTx(ctx, tx, ids)
	if err != nil {
		return result, err
	}
	result.DeletedRecords = deletedRecords
	if req.DeleteTweets && len(plan.tweetsToDelete) > 0 {
		deleted, err := deleteTweetsTx(ctx, tx, plan.tweetsToDelete)
		if err != nil {
			return result, err
		}
		result.DeletedTweets = deleted
	}
	// 删除脱钩后不再被任何 download_assets 引用的 assets / media_assets 行。
	if len(plan.deleteAssetIDs) > 0 {
		for start := 0; start < len(plan.deleteAssetIDs); start += deleteChunkSize {
			chunk := plan.deleteAssetIDs[start:min(start+deleteChunkSize, len(plan.deleteAssetIDs))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			ph := sqlPlaceholders(len(chunk))
			if _, err := tx.ExecContext(ctx, `DELETE FROM media_assets WHERE asset_id IN (`+ph+`)`, args...); err != nil {
				return result, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM assets WHERE id IN (`+ph+`)`, args...); err != nil {
				return result, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	counts := s.deleteCleanupResources(ctx, plan.resources, plan.resourceOrder)
	result.DeletedFiles = counts.deletedFiles
	result.SkippedFiles = counts.skippedFiles
	result.ReclaimedBytes = counts.reclaimedBytes
	plan.hasS3 = plan.hasS3 || anyTargetS3(ds, plan.byTarget)
	warnings := buildMediaWarnings(plan, filter, result.DeletedTweets)
	result.Warnings = append(result.Warnings, warnings...)
	result.Warnings = append(result.Warnings, counts.warnings...)
	s.invalidateLibraryDownloadsCache()
	s.invalidateTweetAuthorsCache()
	s.invalidateTweetSummaryCache()
	return result, nil
}

func deleteCleanupDownloadsTx(ctx context.Context, tx *sqlx.Tx, ids []int64) (int, error) {
	deleted := 0
	for start := 0; start < len(ids); start += deleteChunkSize {
		chunk := ids[start:min(start+deleteChunkSize, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		ph := sqlPlaceholders(len(chunk))
		if _, err := tx.ExecContext(ctx, `DELETE FROM download_assets WHERE download_id IN (`+ph+`)`, args...); err != nil {
			return deleted, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM downloads WHERE id IN (`+ph+`)`, args...)
		if err != nil {
			return deleted, err
		}
		if n, err := res.RowsAffected(); err == nil {
			deleted += int(n)
		}
	}
	return deleted, nil
}

func (s *Store) executeDuplicateCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupResult, error) {
	result := CleanupResult{Mode: req.Mode, Warnings: []string{}}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	ds, err := loadCleanupDataset(ctx, tx)
	if err != nil {
		return result, err
	}
	plan := buildDuplicatePlan(ds, filter)
	for _, update := range plan.updates {
		if _, err := tx.ExecContext(ctx, `UPDATE downloads SET file_path = ? WHERE id = ?`, update.FilePath, update.DownloadID); err != nil {
			return result, err
		}
	}
	for _, update := range plan.linkUpdates {
		if _, err := tx.ExecContext(ctx, `INSERT INTO download_assets(download_id, kind, asset_id) VALUES(?, ?, ?) ON CONFLICT(download_id, kind) DO UPDATE SET asset_id = excluded.asset_id`, update.DownloadID, update.Kind, update.AssetID); err != nil {
			return result, err
		}
	}
	for _, del := range plan.linkDeletes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM download_assets WHERE download_id = ? AND kind = ?`, del.DownloadID, del.Kind); err != nil {
			return result, err
		}
	}
	if len(plan.deleteAssets) > 0 {
		ids := make([]string, 0, len(plan.deleteAssets))
		for _, asset := range plan.deleteAssets {
			ids = append(ids, asset.ID)
		}
		for start := 0; start < len(ids); start += deleteChunkSize {
			chunk := ids[start:min(start+deleteChunkSize, len(ids))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			ph := sqlPlaceholders(len(chunk))
			if _, err := tx.ExecContext(ctx, `DELETE FROM media_assets WHERE asset_id IN (`+ph+`)`, args...); err != nil {
				return result, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM assets WHERE id IN (`+ph+`)`, args...); err != nil {
				return result, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	result.DedupedRecords = plan.dedupedRecords
	counts := s.deleteCleanupResources(ctx, plan.resources, plan.deleteOrder)
	result.DeletedFiles = counts.deletedFiles
	result.SkippedFiles = counts.skippedFiles
	result.ReclaimedBytes = counts.reclaimedBytes
	result.Warnings = append(result.Warnings, plan.warnings...)
	result.Warnings = append(result.Warnings, counts.warnings...)
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

type openCleanupRoot struct {
	dir          *os.Root
	resolvedRoot string
}

func (s *Store) executeOrphanCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupResult, error) {
	result := CleanupResult{Mode: req.Mode, Warnings: []string{}}
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return result, err
	}
	// 先在只读连接上遍历磁盘扫描候选孤儿文件，避免 WalkDir 期间长期占用 SQLite 写锁。
	readDocs, latest, err := loadCleanupDocuments(ctx, s.reader())
	if err != nil {
		return result, err
	}
	roots, rootTarget := cleanupOrphanRoots(ctx, s, latest, cfg)
	known, err := loadCleanupKnownPaths(ctx, s.reader(), readDocs)
	if err != nil {
		return result, err
	}
	candidates, err := scanOrphanCandidates(ctx, roots, rootTarget, known, filter, time.Now().UTC())
	if err != nil {
		return result, err
	}
	if len(candidates) == 0 {
		return result, nil
	}
	// 删除前开启写事务并重新加载存储策略文档，防 TOCTOU：扫描和删除之间新写入的下载绝不误删。
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	documents, _, err := loadCleanupDocuments(ctx, tx)
	if err != nil {
		return result, err
	}
	rootHandles := map[string]*openCleanupRoot{}
	defer func() {
		for _, handle := range rootHandles {
			if handle != nil && handle.dir != nil {
				_ = handle.dir.Close()
			}
		}
	}()
	for _, candidate := range candidates {
		handle, ok := rootHandles[candidate.Root]
		if !ok {
			dir, openErr := os.OpenRoot(candidate.Root)
			if openErr != nil {
				rootHandles[candidate.Root] = nil
				result.SkippedFiles++
				continue
			}
			resolvedRoot, resolveErr := filepath.EvalSymlinks(candidate.Root)
			if resolveErr != nil {
				_ = dir.Close()
				rootHandles[candidate.Root] = nil
				result.SkippedFiles++
				continue
			}
			handle = &openCleanupRoot{dir: dir, resolvedRoot: resolvedRoot}
			rootHandles[candidate.Root] = handle
			ok = true
		}
		if handle == nil || handle.dir == nil {
			result.SkippedFiles++
			continue
		}
		rel, relErr := filepath.Rel(candidate.Root, candidate.Path)
		if relErr != nil || !filepath.IsLocal(rel) || rel == "." {
			result.SkippedFiles++
			continue
		}
		info, err := handle.dir.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		resolved, resolveErr := filepath.EvalSymlinks(candidate.Path)
		if err != nil || !info.Mode().IsRegular() || resolveErr != nil || resolved != filepath.Join(handle.resolvedRoot, rel) {
			result.SkippedFiles++
			continue
		}
		referenced, refErr := pathStillReferencedWith(ctx, tx, documents, candidate.Path)
		if refErr != nil || referenced {
			result.SkippedFiles++
			continue
		}
		if err := handle.dir.Remove(rel); err != nil {
			result.SkippedFiles++
			continue
		}
		result.DeletedFiles++
		result.ReclaimedBytes += info.Size()
		for _, sidecar := range []string{rel + ".json", rel + videoPosterSuffix} {
			if sideInfo, sideErr := handle.dir.Lstat(sidecar); sideErr == nil && sideInfo.Mode().IsRegular() {
				_ = handle.dir.Remove(sidecar)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

func (s *Store) executeCacheCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupResult, error) {
	result := CleanupResult{Mode: req.Mode, Warnings: []string{}}
	selected := map[string]bool{}
	for _, target := range req.CacheTargets {
		selected[target] = true
	}
	if selected["thumbnails"] {
		deleted, bytes, warnings, err := cleanCleanupDir(s.ThumbnailDir())
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("清理缩略图缓存失败: %v", err))
		}
		result.DeletedFiles += deleted
		result.ReclaimedBytes += bytes
		result.Warnings = append(result.Warnings, warnings...)
	}
	if selected["avatars"] {
		deleted, bytes, warnings, err := cleanCleanupDir(s.AvatarDir())
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("清理头像缓存失败: %v", err))
		}
		result.DeletedFiles += deleted
		result.ReclaimedBytes += bytes
		result.Warnings = append(result.Warnings, warnings...)
		if res, err := s.db.ExecContext(ctx, `DELETE FROM avatar_cache`); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("清空头像缓存记录失败: %v", err))
		} else if n, err := res.RowsAffected(); err == nil {
			result.DeletedRecords += int(n)
		}
	}
	if selected["vacuum"] {
		dbPath := s.databaseFilePath(ctx)
		before := databaseBytesAt(dbPath)
		if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
			return result, fmt.Errorf("VACUUM 失败: %w", err)
		}
		var busy, logPages, checkpointed int
		if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &checkpointed); err != nil {
			result.Warnings = append(result.Warnings, "检查点压缩 WAL 失败: "+err.Error())
		} else if busy != 0 {
			result.Warnings = append(result.Warnings, "WAL 检查点被活跃读连接阻塞，部分 WAL 空间将在空闲后释放")
		}
		after := databaseBytesAt(dbPath)
		result.DatabaseBeforeBytes = before
		result.DatabaseAfterBytes = after
		if before > after {
			result.ReclaimedBytes += before - after
		}
	}
	_ = filter
	s.invalidateLibraryDownloadsCache()
	return result, nil
}
