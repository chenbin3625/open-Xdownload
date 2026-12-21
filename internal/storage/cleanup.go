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
	QueryxContext(ctx context.Context, query string, args ...any) (*sqlx.Rows, error)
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
	if !filter.afterStart.IsZero() && !filter.beforeEnd.IsZero() && !filter.afterStart.Before(filter.beforeEnd) {
		return req, filter, ErrValidation("开始日期不能晚于结束日期")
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
	if req.Mode == CleanupModeDuplicates {
		if req.ExcludeStarred != nil || req.OlderThanDays > 0 || req.BeforeDate != "" || req.AfterDate != "" ||
			len(req.TargetIDs) > 0 || len(req.Users) > 0 || req.MaxBytes != nil || req.DeleteTweets {
			return req, filter, ErrValidation("重复文件清理仅支持媒体类型、最小文件大小和保留策略筛选")
		}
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

type cleanupPrefixIndex struct {
	prefixes []cleanupUserPrefix
	index    map[string]int
}

type cleanupTargetVersionKey struct {
	policyVersion int64
	targetID      string
	targetVersion int64
}

type cleanupTargetIDKey struct {
	policyVersion int64
	targetID      string
}

type cleanupTargetOnlyVersionKey struct {
	targetID      string
	targetVersion int64
}

type cleanupTargetIndex struct {
	byPolicyAndVersion map[cleanupTargetVersionKey]config.StorageTarget
	byPolicyAndID      map[cleanupTargetIDKey]config.StorageTarget
	byVersion          map[cleanupTargetOnlyVersionKey]config.StorageTarget
	byID               map[string]config.StorageTarget
}

func newCleanupTargetIndex(documents map[int64]config.StorageDocument) *cleanupTargetIndex {
	idx := &cleanupTargetIndex{
		byPolicyAndVersion: map[cleanupTargetVersionKey]config.StorageTarget{},
		byPolicyAndID:      map[cleanupTargetIDKey]config.StorageTarget{},
		byVersion:          map[cleanupTargetOnlyVersionKey]config.StorageTarget{},
		byID:               map[string]config.StorageTarget{},
	}
	versions := make([]int64, 0, len(documents))
	for version := range documents {
		versions = append(versions, version)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] > versions[j] })
	for _, version := range versions {
		doc := documents[version]
		for _, target := range doc.Targets {
			if target.ID == "" {
				continue
			}
			pvKey := cleanupTargetVersionKey{policyVersion: version, targetID: target.ID, targetVersion: target.Version}
			if _, ok := idx.byPolicyAndVersion[pvKey]; !ok {
				idx.byPolicyAndVersion[pvKey] = target
			}
			piKey := cleanupTargetIDKey{policyVersion: version, targetID: target.ID}
			if _, ok := idx.byPolicyAndID[piKey]; !ok {
				idx.byPolicyAndID[piKey] = target
			}
			tvKey := cleanupTargetOnlyVersionKey{targetID: target.ID, targetVersion: target.Version}
			if _, ok := idx.byVersion[tvKey]; !ok {
				idx.byVersion[tvKey] = target
			}
			if _, ok := idx.byID[target.ID]; !ok {
				idx.byID[target.ID] = target
			}
		}
	}
	return idx
}

func (idx *cleanupTargetIndex) resolve(policyVersion int64, targetID string, targetVersion int64) (config.StorageTarget, bool) {
	if idx == nil || targetID == "" {
		return config.StorageTarget{}, false
	}
	if t, ok := idx.byPolicyAndVersion[cleanupTargetVersionKey{policyVersion: policyVersion, targetID: targetID, targetVersion: targetVersion}]; ok {
		return t, true
	}
	if t, ok := idx.byPolicyAndID[cleanupTargetIDKey{policyVersion: policyVersion, targetID: targetID}]; ok {
		return t, true
	}
	if t, ok := idx.byVersion[cleanupTargetOnlyVersionKey{targetID: targetID, targetVersion: targetVersion}]; ok {
		return t, true
	}
	if t, ok := idx.byID[targetID]; ok {
		return t, true
	}
	return config.StorageTarget{}, false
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
	absRoot, err := filepath.Abs(a.Target.Root)
	if err != nil {
		return ""
	}
	absRoot = filepath.Clean(absRoot)
	absJoined, err := filepath.Abs(filepath.Join(absRoot, filepath.FromSlash(a.Key)))
	if err != nil {
		return ""
	}
	absJoined = filepath.Clean(absJoined)
	rel, err := filepath.Rel(absRoot, absJoined)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return ""
	}
	return absJoined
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

func (d *cleanupDownload) size() int64 {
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
	prefixes    *cleanupPrefixIndex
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

func buildCleanupTargetNames(documents map[int64]config.StorageDocument, latest config.StorageDocument) map[string]string {
	names := map[string]string{LegacyLocalTargetID: "本地历史文件"}
	apply := func(doc config.StorageDocument, overwrite bool) {
		for _, target := range doc.Targets {
			if target.ID == "" {
				continue
			}
			name := strings.TrimSpace(target.Name)
			if name == "" {
				name = target.ID
			}
			if overwrite {
				names[target.ID] = name
			} else if _, exists := names[target.ID]; !exists {
				names[target.ID] = name
			}
		}
	}
	apply(latest, true)
	versions := make([]int64, 0, len(documents))
	for version := range documents {
		versions = append(versions, version)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] > versions[j] })
	for _, version := range versions {
		apply(documents[version], false)
	}
	return names
}

func loadCleanupUserPrefixes(ctx context.Context, q cleanupQueryer) (*cleanupPrefixIndex, error) {
	type row struct {
		ScreenName string `db:"screen_name"`
		ParentDir  string `db:"parent_dir"`
		Name       string `db:"name"`
	}
	rows := []row{}
	if err := q.SelectContext(ctx, &rows, `
SELECT COALESCE(u.screen_name, '') AS screen_name,
       COALESCE(ue.parent_dir, '') AS parent_dir,
       COALESCE(ue.name, '') AS name
FROM user_entities ue JOIN users u ON u.id = ue.user_id
ORDER BY ue.id`); err != nil {
		return nil, err
	}
	idx := &cleanupPrefixIndex{
		prefixes: make([]cleanupUserPrefix, 0, len(rows)),
		index:    make(map[string]int, len(rows)),
	}
	for _, r := range rows {
		screen := strings.TrimSpace(r.ScreenName)
		prefix := libraryEntityPrefixPath(r.ParentDir, r.Name)
		if screen == "" || prefix == "" {
			continue
		}
		if _, exists := idx.index[prefix]; !exists {
			idx.index[prefix] = len(idx.prefixes)
		}
		idx.prefixes = append(idx.prefixes, cleanupUserPrefix{
			prefix:     prefix,
			screenName: screen,
		})
	}
	return idx, nil
}

func attributeCleanupUser(prefixes *cleanupPrefixIndex, path, tweetScreen string) string {
	if screen := strings.TrimSpace(tweetScreen); screen != "" {
		return screen
	}
	if path == "" || prefixes == nil || len(prefixes.index) == 0 {
		return "unknown"
	}
	lower := libraryMatchPath(path)
	best := -1
	for slash := strings.LastIndexByte(lower, '/'); slash >= 0; slash = strings.LastIndexByte(lower[:slash], '/') {
		if index, ok := prefixes.index[lower[:slash+1]]; ok && (best < 0 || index < best) {
			best = index
		}
	}
	if best < 0 {
		return "unknown"
	}
	return prefixes.prefixes[best].screenName
}

func loadCleanupDataset(ctx context.Context, q cleanupQueryer) (*cleanupDataset, error) {
	documents, latest, err := loadCleanupDocuments(ctx, q)
	if err != nil {
		return nil, err
	}
	targetIdx := newCleanupTargetIndex(documents)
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
	// 流式扫描，避免先把全部原表行复制进中间切片再转换；仍然按下载记录构建
	// 清理计划所需的索引，但显著降低大库清理时的峰值内存。
	downloadRows, err := q.QueryxContext(ctx, `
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
ORDER BY d.id ASC`)
	if err != nil {
		return nil, err
	}
	for downloadRows.Next() {
		if err := ctx.Err(); err != nil {
			downloadRows.Close()
			return nil, err
		}
		var row downloadRow
		if err := downloadRows.StructScan(&row); err != nil {
			downloadRows.Close()
			return nil, err
		}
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
	if err := downloadRows.Err(); err != nil {
		downloadRows.Close()
		return nil, err
	}
	downloadRows.Close()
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
	linkRows, err := q.QueryxContext(ctx, `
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
ORDER BY da.download_id ASC, da.kind ASC`)
	if err != nil {
		return nil, err
	}
	for linkRows.Next() {
		if err := ctx.Err(); err != nil {
			linkRows.Close()
			return nil, err
		}
		var link assetLinkRow
		if err := linkRows.StructScan(&link); err != nil {
			linkRows.Close()
			return nil, err
		}
		dl := ds.byID[link.DownloadID]
		if dl == nil {
			continue
		}
		asset := ds.assets[link.ID]
		if asset == nil {
			target, hasTarget := targetIdx.resolve(link.PolicyVersion, link.TargetID, link.TargetVersion)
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
	if err := linkRows.Err(); err != nil {
		linkRows.Close()
		return nil, err
	}
	linkRows.Close()
	// 关联表加载完毕，后续规划阶段不再使用 ID 索引，释放映射内存。
	ds.byID = nil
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

func summarizeCleanupResources(resources map[string]*cleanupResource, order []string) (byKind, byTarget map[string]CleanupBreakdown, fileCount int, reclaimable int64, truncated bool, hasS3 bool) {
	byKind = newEmptyKindBreakdown()
	byTarget = map[string]CleanupBreakdown{}
	fileCount = len(resources)
	for i, key := range order {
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
		if res.RemoteAsset != nil && res.RemoteAsset.HasTarget && res.RemoteAsset.Target.Type == "s3" {
			hasS3 = true
		}
		if i >= cleanupSampleLimit {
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

func matchMediaDownload(dl *cleanupDownload, filter cleanupFilter, now time.Time) bool {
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
	size := dl.size()
	if filter.minBytes != nil && size < *filter.minBytes {
		return false
	}
	if filter.maxBytes != nil && size > *filter.maxBytes {
		return false
	}
	return true
}

func selectMediaCandidates(ctx context.Context, ds *cleanupDataset, filter cleanupFilter, now time.Time) ([]*cleanupDownload, int, error) {
	candidates := []*cleanupDownload{}
	excluded := 0
	for _, dl := range ds.downloads {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if !matchMediaDownload(dl, filter, now) {
			continue
		}
		if filter.excludeStarred && dl.starred() {
			excluded++
			continue
		}
		candidates = append(candidates, dl)
	}
	return candidates, excluded, nil
}

func buildMediaPlan(ctx context.Context, ds *cleanupDataset, candidates []*cleanupDownload, filter cleanupFilter) (*mediaCleanupPlan, error) {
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path, ok := cleanupLocalPath(dl.FilePath)
		if !ok || referencedPaths[path] {
			continue
		}
		addLocalCleanupResource(&plan.resourceOrder, plan.resources, path, localFileSize(path, dl.size()), dl.kind(), LegacyLocalTargetID, nil)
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
			Bytes:      dl.size(),
			Starred:    dl.starred(),
		}
		if dl.User != "" && dl.User != "unknown" {
			sample.User = dl.User
		}
		if !date.IsZero() {
			sample.Date = date.UTC().Format(time.RFC3339)
		}
		plan.samples = append(plan.samples, sample)
	}
	byKind, byTarget, fileCount, reclaimable, truncated, hasS3 := summarizeCleanupResources(plan.resources, plan.resourceOrder)
	plan.byKind = byKind
	plan.byTarget = byTarget
	plan.fileCount = fileCount
	plan.reclaimableBytes = reclaimable
	plan.hasS3 = hasS3 || anyTargetS3(ds, plan.byTarget)
	plan.truncated = plan.truncated || truncated
	return plan, nil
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
	KeeperID   int64
	GroupHash  string
	FilePath   string
}

type duplicateLinkUpdate struct {
	DownloadID int64
	Kind       string
	AssetID    string
	GroupHash  string
}

type duplicateLinkDelete struct {
	DownloadID int64
	Kind       string
	GroupHash  string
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

type duplicateGroupCheck struct {
	Hash         string
	KeeperID     int64
	KeeperPath   string
	MemberIDs    []int64
	ResourceKeys []string
}

type duplicatePlan struct {
	updates         []duplicateUpdate
	linkUpdates     []duplicateLinkUpdate
	linkDeletes     []duplicateLinkDelete
	deleteAssets    []*cleanupAsset
	assetGroupHash  map[string]string
	resourceGroups  map[string][]string
	groupChecks     map[string]duplicateGroupCheck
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
			bytes := max(asset.Size, dl.Bytes)
			if info, err := os.Stat(localPath); err == nil && info.Mode().IsRegular() {
				exists = true
				bytes = info.Size()
				if asset.Size == 0 {
					asset.Size = bytes
				}
			}
			add(duplicateCopy{
				Identity:  "local:" + localPath,
				LocalPath: localPath,
				Asset:     asset,
				Kind:      assetKindCategory(asset),
				TargetID:  assetTargetID(asset),
				Bytes:     bytes,
				Exists:    exists,
			})
			continue
		}
		add(duplicateCopy{
			Identity: "asset:" + asset.ID,
			Asset:    asset,
			Kind:     assetKindCategory(asset),
			TargetID: assetTargetID(asset),
			Bytes:    max(asset.Size, dl.Bytes),
			Exists:   true,
		})
	}
	if path, ok := cleanupLocalPath(dl.FilePath); ok {
		exists := false
		bytes := dl.Bytes
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			exists = true
			bytes = info.Size()
		}
		add(duplicateCopy{
			Identity:  "local:" + path,
			LocalPath: path,
			Kind:      classifyLibraryKind(path),
			TargetID:  LegacyLocalTargetID,
			Bytes:     bytes,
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

func buildDuplicatePlan(ctx context.Context, ds *cleanupDataset, filter cleanupFilter) (*duplicatePlan, error) {
	plan := &duplicatePlan{
		resources:      map[string]*cleanupResource{},
		assetGroupHash: map[string]string{},
		resourceGroups: map[string][]string{},
		groupChecks:    map[string]duplicateGroupCheck{},
		byKind:         newEmptyKindBreakdown(),
		byTarget:       map[string]CleanupBreakdown{},
		samples:        []CleanupSampleItem{},
		warnings:       []string{},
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
	// 逐组规划：仅对成员数 >= 2 的组执行磁盘 stat。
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
	groupKeptAssets := map[string]map[string]bool{}
	for _, hash := range groupOrder {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		members := groups[hash]
		if len(members) < 2 {
			continue
		}
		identitySet := map[string]duplicateCopy{}
		for _, dl := range members {
			copies := downloadDuplicateCopies(dl)
			copiesByDownload[dl.ID] = copies
			for _, copy := range copies {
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
		keptCopyIDs := map[string]bool{}
		keptAssetIDs := map[string]bool{}
		keptAssetsByKind := map[string]string{}
		// 保留 keeper 每种 asset.Kind 的一份物理副本；无资产记录时保留一个本地/可访问副本。
		if len(keeper.Assets) == 0 {
			keptCopies := copiesByDownload[keeper.ID]
			if len(keptCopies) > 0 {
				keptID := keptCopies[0].Identity
				for _, copy := range keptCopies {
					if copy.Exists {
						keptID = copy.Identity
						break
					}
				}
				keptCopyIDs[keptID] = true
			}
		} else {
			keeperCopyByKind := map[string]duplicateCopy{}
			for _, copy := range copiesByDownload[keeper.ID] {
				if copy.Asset == nil {
					continue
				}
				k := string(copy.Asset.Kind)
				if existing, ok := keeperCopyByKind[k]; !ok || (!existing.Exists && copy.Exists) {
					keeperCopyByKind[k] = copy
				}
			}
			for _, asset := range keeper.Assets {
				keptAssetsByKind[string(asset.Kind)] = asset.ID
				keptAssetIDs[asset.ID] = true
			}
			for _, copy := range keeperCopyByKind {
				keptCopyIDs[copy.Identity] = true
			}
		}
		// 若组内其他成员持有 keeper 缺少的辅助资产类型（仅限 thumbnail / video_cover / poster），
		// 由 keeper 接收保留而非解绑删除；主资产（image / video）不跨传统本地 keeper 接收，避免分裂。
		adoptedByKind := map[string]duplicateCopy{}
		for _, dl := range members {
			if dl.ID == keeper.ID {
				continue
			}
			for _, copy := range copiesByDownload[dl.ID] {
				if copy.Asset == nil || !isAuxiliaryAssetKind(copy.Asset.Kind) {
					continue
				}
				k := string(copy.Asset.Kind)
				if keptAssetsByKind[k] != "" {
					continue
				}
				if existing, ok := adoptedByKind[k]; !ok || (!existing.Exists && copy.Exists) {
					adoptedByKind[k] = copy
				}
			}
		}
		if len(adoptedByKind) > 0 {
			adoptedKinds := make([]string, 0, len(adoptedByKind))
			for k := range adoptedByKind {
				adoptedKinds = append(adoptedKinds, k)
			}
			sort.Strings(adoptedKinds)
			if linkMap[keeper.ID] == nil {
				linkMap[keeper.ID] = map[string]string{}
			}
			for _, k := range adoptedKinds {
				copy := adoptedByKind[k]
				keptAssetsByKind[k] = copy.Asset.ID
				keptAssetIDs[copy.Asset.ID] = true
				keptCopyIDs[copy.Identity] = true
				linkMap[keeper.ID][k] = copy.Asset.ID
				plan.linkUpdates = append(plan.linkUpdates, duplicateLinkUpdate{
					DownloadID: keeper.ID,
					Kind:       k,
					AssetID:    copy.Asset.ID,
					GroupHash:  hash,
				})
			}
		}
		groupKeptAssets[hash] = keptAssetIDs
		memberIDs := make([]int64, 0, len(members))
		for _, dl := range members {
			memberIDs = append(memberIDs, dl.ID)
			if dl.ID == keeper.ID {
				continue
			}
			changed := false
			if keeper.FilePath != "" && dl.FilePath != keeper.FilePath {
				if _, exists := redirectedPath[dl.ID]; !exists {
					plan.updates = append(plan.updates, duplicateUpdate{
						DownloadID: dl.ID,
						KeeperID:   keeper.ID,
						GroupHash:  hash,
						FilePath:   keeper.FilePath,
					})
				}
				redirectedPath[dl.ID] = keeper.FilePath
				changed = true
			}
			// 按 asset.Kind 重定向资产关联（此时 keptAssetsByKind 已涵盖 keeper 原有和接收的辅助 kind）。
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
				if keptAssetID := keptAssetsByKind[kind]; keptAssetID != "" {
					if links[kind] != keptAssetID {
						plan.linkUpdates = append(plan.linkUpdates, duplicateLinkUpdate{
							DownloadID: dl.ID,
							Kind:       kind,
							AssetID:    keptAssetID,
							GroupHash:  hash,
						})
						links[kind] = keptAssetID
						changed = true
					}
				} else if links[kind] != "" {
					plan.linkDeletes = append(plan.linkDeletes, duplicateLinkDelete{
						DownloadID: dl.ID,
						Kind:       kind,
						GroupHash:  hash,
					})
					delete(links, kind)
					changed = true
				}
			}
			if changed {
				plan.dedupedRecords++
			}
		}
		check := duplicateGroupCheck{
			Hash:       hash,
			KeeperID:   keeper.ID,
			KeeperPath: keeper.FilePath,
			MemberIDs:  memberIDs,
		}
		// 候选可删除物理副本：除保留副本及接收的辅助资产之外的组内副本。
		for _, dl := range members {
			for _, copy := range copiesByDownload[dl.ID] {
				if keptCopyIDs[copy.Identity] {
					continue
				}
				if copy.Asset != nil && keptAssetIDs[copy.Asset.ID] {
					continue
				}
				kind := copy.Kind
				if kind == "" {
					kind = "other"
				}
				var resKey string
				if copy.LocalPath != "" {
					resKey = "local:" + copy.LocalPath
					reclaimBytes := copy.Bytes
					if !copy.Exists {
						reclaimBytes = 0
					}
					addLocalCleanupResource(&plan.resourceOrder, plan.resources, copy.LocalPath, reclaimBytes, kind, copy.TargetID, copy.Asset)
				} else if copy.Asset != nil {
					resKey = "asset:" + copy.Asset.ID
					addRemoteCleanupResource(&plan.resourceOrder, plan.resources, copy.Asset)
				}
				if resKey != "" {
					plan.resourceGroups[resKey] = append(plan.resourceGroups[resKey], hash)
					check.ResourceKeys = append(check.ResourceKeys, resKey)
				}
			}
		}
		plan.groupChecks[hash] = check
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
	// 仅在至少有一个资源通过引用过滤后才计入 duplicateGroups。
	filteredOrder := make([]string, 0, len(plan.resourceOrder))
	survivingGroups := map[string]bool{}
	for _, key := range plan.resourceOrder {
		res := plan.resources[key]
		if res == nil {
			continue
		}
		if res.LocalPath != "" && referencedPaths[res.LocalPath] {
			continue
		}
		if res.RemoteAsset != nil && referencedAssets[res.RemoteAsset.ID] {
			continue
		}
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
		for _, hash := range plan.resourceGroups[key] {
			survivingGroups[hash] = true
		}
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
	plan.duplicateGroups = len(survivingGroups)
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
	// 仅删除原本属于重复组且不再被 keeper（含接收的辅助资产）或任何其他记录引用的资产（O(A) map 去重）。
	deleteAssetMap := map[string]*cleanupAsset{}
	for _, hash := range groupOrder {
		keeper := keeperByGroup[hash]
		if keeper == nil || !groupQualifies[hash] {
			continue
		}
		keptAssets := groupKeptAssets[hash]
		for _, dl := range groups[hash] {
			for _, asset := range dl.Assets {
				if keptAssets[asset.ID] || referencedAssets[asset.ID] {
					continue
				}
				if _, ok := ds.assets[asset.ID]; !ok {
					continue
				}
				if _, exists := deleteAssetMap[asset.ID]; !exists {
					deleteAssetMap[asset.ID] = asset
					plan.deleteAssets = append(plan.deleteAssets, asset)
					plan.assetGroupHash[asset.ID] = hash
				}
			}
		}
	}
	if plan.hasS3 {
		plan.warnings = append(plan.warnings, "包含 S3 对象存储内容，删除后不可恢复")
	}
	return plan, nil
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
		trimmed := strings.TrimSpace(target.Root)
		if trimmed == "" {
			continue
		}
		abs, err := filepath.Abs(trimmed)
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

func targetForOrphanPath(rootTarget map[string]string, path string) string {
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

type cleanupRootAlias struct {
	prefix string
	target string
}

func buildCleanupRootAliases(roots []string, documents map[int64]config.StorageDocument) []cleanupRootAlias {
	seen := map[string]bool{}
	var aliases []cleanupRootAlias
	addRoot := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return
		}
		clean := filepath.Clean(abs)
		if seen[clean] {
			return
		}
		seen[clean] = true
		resolved, err := filepath.EvalSymlinks(clean)
		if err != nil {
			return
		}
		resolved = filepath.Clean(resolved)
		if resolved != clean {
			aliases = append(aliases,
				cleanupRootAlias{prefix: clean, target: resolved},
				cleanupRootAlias{prefix: resolved, target: clean},
			)
		}
	}
	for _, root := range roots {
		addRoot(root)
	}
	for _, doc := range documents {
		for _, target := range doc.Targets {
			if target.Type == "local" || target.Type == "nas" {
				addRoot(target.Root)
			}
		}
	}
	sort.SliceStable(aliases, func(i, j int) bool { return len(aliases[i].prefix) > len(aliases[j].prefix) })
	return aliases
}

type cleanupKnownPaths struct {
	exact map[string]bool
	lower map[string][]string
}

func (k *cleanupKnownPaths) add(clean string) {
	if k.exact[clean] {
		return
	}
	k.exact[clean] = true
	low := strings.ToLower(clean)
	k.lower[low] = append(k.lower[low], clean)
}

func (k *cleanupKnownPaths) contains(clean string) bool {
	if k.exact[clean] {
		return true
	}
	candidates := k.lower[strings.ToLower(clean)]
	if len(candidates) == 0 {
		return false
	}
	info, err := os.Stat(clean)
	if err != nil {
		return false
	}
	for _, cand := range candidates {
		if candInfo, candErr := os.Stat(cand); candErr == nil && os.SameFile(info, candInfo) {
			return true
		}
	}
	return false
}

func loadCleanupKnownPaths(ctx context.Context, q cleanupQueryer, documents map[int64]config.StorageDocument, roots []string) (*cleanupKnownPaths, error) {
	known := &cleanupKnownPaths{
		exact: map[string]bool{},
		lower: map[string][]string{},
	}
	aliases := buildCleanupRootAliases(roots, documents)
	targetIdx := newCleanupTargetIndex(documents)
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" || strings.HasPrefix(path, "asset:") {
			return
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return
		}
		clean := filepath.Clean(abs)
		known.add(clean)
		for _, alias := range aliases {
			rel, err := filepath.Rel(alias.prefix, clean)
			if err == nil && filepath.IsLocal(rel) && rel != "." {
				known.add(filepath.Join(alias.target, rel))
			}
		}
	}
	pathRows, err := q.QueryxContext(ctx, `SELECT DISTINCT file_path FROM downloads WHERE file_path <> '' AND substr(file_path, 1, 6) <> 'asset:'`)
	if err != nil {
		return nil, err
	}
	for pathRows.Next() {
		if err := ctx.Err(); err != nil {
			pathRows.Close()
			return nil, err
		}
		var path string
		if err := pathRows.Scan(&path); err != nil {
			pathRows.Close()
			return nil, err
		}
		add(path)
	}
	if err := pathRows.Err(); err != nil {
		pathRows.Close()
		return nil, err
	}
	pathRows.Close()
	type assetRow struct {
		TargetID      string `db:"target_id"`
		TargetVersion int64  `db:"target_version"`
		PolicyVersion int64  `db:"policy_version"`
		ObjectKey     string `db:"object_key"`
	}
	assetRows, err := q.QueryxContext(ctx, `SELECT target_id, target_version, policy_version, object_key FROM assets`)
	if err != nil {
		return nil, err
	}
	for assetRows.Next() {
		if err := ctx.Err(); err != nil {
			assetRows.Close()
			return nil, err
		}
		var asset assetRow
		if err := assetRows.StructScan(&asset); err != nil {
			assetRows.Close()
			return nil, err
		}
		target, ok := targetIdx.resolve(asset.PolicyVersion, asset.TargetID, asset.TargetVersion)
		if !ok || (target.Type != "local" && target.Type != "nas") || strings.TrimSpace(target.Root) == "" {
			continue
		}
		add(filepath.Join(target.Root, filepath.FromSlash(asset.ObjectKey)))
	}
	if err := assetRows.Err(); err != nil {
		assetRows.Close()
		return nil, err
	}
	assetRows.Close()
	return known, nil
}

func isAuxiliaryAssetKind(kind config.AssetKind) bool {
	switch kind {
	case config.AssetThumbnail, config.AssetVideoCover, config.AssetKind("poster"):
		return true
	default:
		return false
	}
}

func pruneNestedWalkRoots(roots []string) []string {
	type resolvedRoot struct {
		raw      string
		resolved string
	}
	entries := make([]resolvedRoot, 0, len(roots))
	for _, root := range roots {
		clean := filepath.Clean(root)
		resolved := clean
		if eval, err := filepath.EvalSymlinks(clean); err == nil {
			resolved = filepath.Clean(eval)
		}
		entries = append(entries, resolvedRoot{raw: clean, resolved: resolved})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if len(entries[i].resolved) != len(entries[j].resolved) {
			return len(entries[i].resolved) < len(entries[j].resolved)
		}
		return len(entries[i].raw) < len(entries[j].raw)
	})
	kept := make([]resolvedRoot, 0, len(entries))
	walkRoots := make([]string, 0, len(entries))
	for _, cand := range entries {
		nested := false
		for _, parent := range kept {
			if rel, err := filepath.Rel(parent.raw, cand.raw); err == nil && filepath.IsLocal(rel) {
				nested = true
				break
			}
			if rel, err := filepath.Rel(parent.resolved, cand.resolved); err == nil && filepath.IsLocal(rel) {
				nested = true
				break
			}
		}
		if nested {
			continue
		}
		kept = append(kept, cand)
		walkRoots = append(walkRoots, cand.raw)
	}
	return walkRoots
}

func scanOrphanCandidates(ctx context.Context, roots []string, rootTarget map[string]string, known *cleanupKnownPaths, prefixes *cleanupPrefixIndex, filter cleanupFilter, now time.Time) ([]orphanCandidate, error) {
	byKey := map[string]orphanCandidate{}
	order := []string{}
	walkRoots := pruneNestedWalkRoots(roots)
	for _, root := range walkRoots {
		resolvedRoot := root
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			resolvedRoot = filepath.Clean(resolved)
		}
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
			if known.contains(cleaned) {
				return nil
			}
			if resolvedRoot != root {
				if rel, err := filepath.Rel(root, cleaned); err == nil && filepath.IsLocal(rel) && rel != "." {
					if known.contains(filepath.Join(resolvedRoot, rel)) {
						return nil
					}
				}
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			kind := classifyLibraryKind(cleaned)
			if len(filter.kinds) > 0 && !filter.kinds[kind] {
				return nil
			}
			targetID := targetForOrphanPath(rootTarget, cleaned)
			if len(filter.targets) > 0 && !filter.targets[targetID] {
				return nil
			}
			if len(filter.users) > 0 {
				user := attributeCleanupUser(prefixes, cleaned, "")
				if !filter.users[strings.ToLower(user)] {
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
			if !filter.beforeEnd.IsZero() && !modTime.Before(filter.beforeEnd) {
				return nil
			}
			if !filter.afterStart.IsZero() && modTime.Before(filter.afterStart) {
				return nil
			}
			if filter.minBytes != nil && info.Size() < *filter.minBytes {
				return nil
			}
			if filter.maxBytes != nil && info.Size() > *filter.maxBytes {
				return nil
			}
			if _, exists := byKey[cleaned]; exists {
				return nil
			}
			byKey[cleaned] = orphanCandidate{
				Path:     cleaned,
				Root:     root,
				Bytes:    info.Size(),
				ModTime:  modTime,
				Kind:     kind,
				TargetID: targetID,
			}
			order = append(order, cleaned)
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

type cleanupDirFile struct {
	path string
	size int64
}

func summarizeCleanupDir(ctx context.Context, dir string, sortFiles bool) (int, int64, []cleanupDirFile, error) {
	files := []cleanupDirFile{}
	var count int
	var bytes int64
	if err := ctx.Err(); err != nil {
		return 0, 0, nil, err
	}
	if strings.TrimSpace(dir) == "" {
		return 0, 0, files, nil
	}
	walkErr := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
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
		size := info.Size()
		count++
		bytes += size
		files = append(files, cleanupDirFile{path: path, size: size})
		return nil
	})
	if err := ctx.Err(); err != nil {
		return 0, 0, nil, err
	}
	if walkErr != nil && !errors.Is(walkErr, os.ErrNotExist) {
		return 0, 0, nil, walkErr
	}
	if sortFiles {
		sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	}
	return count, bytes, files, nil
}

func cleanCleanupDir(ctx context.Context, dir string) (int, int64, []string, error) {
	count, _, files, err := summarizeCleanupDir(ctx, dir, false)
	if err != nil {
		return 0, 0, nil, err
	}
	if count == 0 {
		return 0, 0, nil, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil, nil
		}
		return 0, 0, nil, err
	}
	defer root.Close()
	var deleted int
	var removedBytes int64
	warnings := []string{}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return deleted, removedBytes, warnings, err
		}
		rel, err := filepath.Rel(dir, file.path)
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
			warnings = append(warnings, fmt.Sprintf("删除缓存文件失败: %s", file.path))
			continue
		}
		deleted++
		removedBytes += info.Size()
	}
	return deleted, removedBytes, warnings, nil
}

func (s *Store) databaseFilePath(ctx context.Context) string {
	if strings.TrimSpace(s.dbPath) != "" {
		return s.dbPath
	}
	type row struct {
		Seq  int    `db:"seq"`
		Name string `db:"name"`
		File string `db:"file"`
	}
	rows := []row{}
	if err := s.reader().SelectContext(ctx, &rows, `PRAGMA database_list`); err == nil {
		for _, r := range rows {
			if r.Name == "main" {
				return strings.TrimSpace(r.File)
			}
		}
	}
	return ""
}

func databaseBytesAt(dbPath string) int64 {
	if strings.TrimSpace(dbPath) == "" {
		return 0
	}
	var total int64
	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if info, err := os.Stat(path); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (s *Store) cleanupDatabaseMetrics(ctx context.Context) (dbBytes, reclaimable int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	dbPath := s.databaseFilePath(ctx)
	dbBytes = databaseBytesAt(dbPath)
	var walBytes int64
	if dbPath != "" {
		if info, statErr := os.Stat(dbPath + "-wal"); statErr == nil {
			walBytes = info.Size()
		}
	}
	var pageSize, freePages int64
	if err := s.reader().GetContext(ctx, &pageSize, `PRAGMA page_size`); err != nil {
		return 0, 0, err
	}
	if pageSize > 0 {
		if err := s.reader().GetContext(ctx, &freePages, `PRAGMA freelist_count`); err != nil {
			return 0, 0, err
		}
		if freePages > 0 {
			reclaimable += freePages * pageSize
		}
	}
	reclaimable += walBytes
	return dbBytes, reclaimable, nil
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
	targetIdx := newCleanupTargetIndex(documents)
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
		if target, ok := targetIdx.resolve(0, id, 0); ok {
			typ = target.Type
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
WHERE NOT EXISTS (SELECT 1 FROM download_assets da WHERE da.download_id = d.id)`).Scan(&legacyCount, &legacyBytes); err != nil {
		return options, err
	}
	if legacyCount > 0 {
		options.Targets = append(options.Targets, CleanupTargetStat{
			ID:    LegacyLocalTargetID,
			Name:  names[LegacyLocalTargetID],
			Type:  "local",
			Count: legacyCount,
			Bytes: legacyBytes,
		})
	}
	users, err := s.ListLibraryUsers(ctx)
	if err != nil {
		return options, err
	}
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
	thumbCount, thumbBytes, _, err := summarizeCleanupDir(ctx, s.ThumbnailDir(), false)
	if err != nil {
		return options, err
	}
	avatarCount, avatarBytes, _, err := summarizeCleanupDir(ctx, s.AvatarDir(), false)
	if err != nil {
		return options, err
	}
	dbBytes, reclaimable, err := s.cleanupDatabaseMetrics(ctx)
	if err != nil {
		return options, err
	}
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
HAVING COUNT(DISTINCT file_path) > 1`); err != nil {
		return options, err
	}
	options.DuplicateGroups = len(dups)
	for _, d := range dups {
		options.DuplicateBytes += d.Bytes * int64(d.Paths-1)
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
		return s.previewCacheCleanup(ctx, req, filter)
	}
	return preview, nil
}

func (s *Store) previewMediaCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupPreview, error) {
	ds, err := loadCleanupDataset(ctx, s.reader())
	if err != nil {
		return CleanupPreview{}, err
	}
	now := time.Now().UTC()
	candidates, excluded, err := selectMediaCandidates(ctx, ds, filter, now)
	if err != nil {
		return CleanupPreview{}, err
	}
	plan, err := buildMediaPlan(ctx, ds, candidates, filter)
	if err != nil {
		return CleanupPreview{}, err
	}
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
	plan, err := buildDuplicatePlan(ctx, ds, filter)
	if err != nil {
		return CleanupPreview{}, err
	}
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
	known, err := loadCleanupKnownPaths(ctx, s.reader(), documents, roots)
	if err != nil {
		return CleanupPreview{}, err
	}
	var prefixes *cleanupPrefixIndex
	if len(filter.users) > 0 {
		prefixes, err = loadCleanupUserPrefixes(ctx, s.reader())
		if err != nil {
			return CleanupPreview{}, err
		}
	}
	candidates, err := scanOrphanCandidates(ctx, roots, rootTarget, known, prefixes, filter, time.Now().UTC())
	if err != nil {
		return CleanupPreview{}, err
	}
	return buildOrphanPreview(candidates, latest, documents), nil
}

func buildOrphanPreview(candidates []orphanCandidate, latest config.StorageDocument, documents map[int64]config.StorageDocument) CleanupPreview {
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

func (s *Store) previewCacheCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupPreview, error) {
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
	appendSamples := func(kind string, files []cleanupDirFile) {
		for _, file := range files {
			if len(preview.Samples) >= cleanupSampleLimit {
				preview.Truncated = true
				break
			}
			preview.Samples = append(preview.Samples, CleanupSampleItem{Path: file.path, Kind: kind, Bytes: file.size})
		}
	}
	if selected["thumbnails"] {
		count, bytes, files, err := summarizeCleanupDir(ctx, s.ThumbnailDir(), true)
		if err != nil {
			return CleanupPreview{}, err
		}
		preview.FileCount += count
		preview.RecordCount += count
		preview.ReclaimableBytes += bytes
		preview.ByKind["thumbnails"] = CleanupBreakdown{Count: count, Bytes: bytes}
		appendSamples("thumbnails", files)
	}
	if selected["avatars"] {
		count, bytes, files, err := summarizeCleanupDir(ctx, s.AvatarDir(), true)
		if err != nil {
			return CleanupPreview{}, err
		}
		preview.FileCount += count
		preview.RecordCount += count
		preview.ReclaimableBytes += bytes
		preview.ByKind["avatars"] = CleanupBreakdown{Count: count, Bytes: bytes}
		appendSamples("avatars", files)
	}
	if selected["vacuum"] {
		_, reclaimable, err := s.cleanupDatabaseMetrics(ctx)
		if err != nil {
			return CleanupPreview{}, err
		}
		preview.DatabaseReclaimableBytes = reclaimable
		preview.ReclaimableBytes += reclaimable
		preview.ByKind["vacuum"] = CleanupBreakdown{Count: 1, Bytes: reclaimable}
	}
	_ = filter
	return preview, nil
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
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()

	counts := cleanupDeleteCounts{}
	documents, latest, docErr := loadCleanupDocuments(delCtx, s.reader())
	if docErr != nil {
		counts.addWarning(fmt.Sprintf("加载存储策略失败，已跳过物理文件删除: %v", docErr))
		counts.skippedFiles += len(order)
		return cleanupDeleteResult{skippedFiles: counts.skippedFiles, warnings: counts.warnings}
	}

	rootSet := map[string]bool{}
	roots := []string{}
	addRoot := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return
		}
		clean := filepath.Clean(abs)
		if rootSet[clean] {
			return
		}
		rootSet[clean] = true
		roots = append(roots, clean)
	}
	if cfg, cfgErr := s.GetConfig(delCtx); cfgErr == nil {
		addRoot(cfg.DownloadDir)
	}
	if dbRoots, err := s.DownloadRoots(delCtx); err != nil {
		counts.addWarning(fmt.Sprintf("读取下载根目录失败: %v", err))
	} else {
		for _, r := range dbRoots {
			addRoot(r)
		}
	}
	for _, target := range latest.Targets {
		if target.Type == "local" || target.Type == "nas" {
			addRoot(target.Root)
		}
	}
	sort.SliceStable(roots, func(i, j int) bool { return len(roots[i]) > len(roots[j]) })
	aliases := collectReferenceRootAliases(delCtx, s.reader(), documents, roots)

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
	aborted := false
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
					s.deleteCleanupAssetResource(delCtx, documents, aliases, res, roots, &counts)
				}
			}()
		}
		for i, res := range assetTasks {
			if delCtx.Err() != nil {
				aborted = true
				for range assetTasks[i:] {
					counts.addSkipped()
				}
				break
			}
			jobs <- res
		}
		close(jobs)
		wg.Wait()
	}
	// 历史本地文件（无 assets 记录）：删除前再次核实无人引用。
	for i, path := range legacyPaths {
		if delCtx.Err() != nil {
			aborted = true
			for range legacyPaths[i:] {
				counts.addSkipped()
			}
			break
		}
		referenced, refErr := pathStillReferencedWithAliases(delCtx, s.reader(), documents, aliases, path)
		if refErr != nil || referenced {
			if delCtx.Err() != nil {
				aborted = true
			}
			counts.addSkipped()
			continue
		}
		size := localFileSize(path, 0)
		if removeFileWithinRoots(path, roots) {
			for _, sidecar := range []string{path + ".json", path + videoPosterSuffix} {
				if sideRef, sideErr := pathStillReferencedWithAliases(delCtx, s.reader(), documents, aliases, sidecar); sideErr == nil && !sideRef {
					_ = removeFileWithinRoots(sidecar, roots)
				}
			}
			counts.addDeleted(size)
		} else {
			counts.addSkipped()
		}
	}
	if aborted || delCtx.Err() != nil {
		counts.addWarning(fmt.Sprintf("物理文件清理因超时或取消而提前中止: %v", delCtx.Err()))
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

func (s *Store) deleteCleanupAssetResource(ctx context.Context, documents map[int64]config.StorageDocument, aliases []cleanupRootAlias, res *cleanupResource, roots []string, counts *cleanupDeleteCounts) {
	if ctx.Err() != nil {
		counts.addSkipped()
		return
	}
	var asset *cleanupAsset
	if res.RemoteAsset != nil {
		asset = res.RemoteAsset
	} else if len(res.Assets) > 0 {
		asset = res.Assets[0]
	}
	if asset == nil {
		return
	}
	// 提交后再核实数据库无引用，防止提交与删除之间的并发写入复活资产或路径。
	checkAssets := res.Assets
	if res.RemoteAsset != nil {
		checkAssets = append([]*cleanupAsset{res.RemoteAsset}, checkAssets...)
	}
	for _, item := range checkAssets {
		var refCount int
		if err := s.reader().GetContext(ctx, &refCount, `SELECT COUNT(*) FROM assets WHERE id = ?`, item.ID); err != nil || refCount > 0 {
			counts.addSkipped()
			return
		}
		if err := s.reader().GetContext(ctx, &refCount, `SELECT COUNT(*) FROM download_assets WHERE asset_id = ?`, item.ID); err != nil || refCount > 0 {
			counts.addSkipped()
			return
		}
	}
	if res.LocalPath != "" {
		if referenced, refErr := pathStillReferencedWithAliases(ctx, s.reader(), documents, aliases, res.LocalPath); refErr != nil || referenced {
			counts.addSkipped()
			return
		}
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
		assetRoots := make([]string, 0, len(roots)+1)
		if absAssetRoot, absErr := filepath.Abs(asset.Target.Root); absErr == nil {
			assetRoots = append(assetRoots, filepath.Clean(absAssetRoot))
		}
		assetRoots = append(assetRoots, roots...)
		sort.SliceStable(assetRoots, func(i, j int) bool { return len(assetRoots[i]) > len(assetRoots[j]) })
		for _, sidecar := range []string{res.LocalPath + ".json", res.LocalPath + videoPosterSuffix} {
			if sideRef, sideErr := pathStillReferencedWithAliases(ctx, s.reader(), documents, aliases, sidecar); sideErr == nil && !sideRef {
				_ = removeFileWithinRoots(sidecar, assetRoots)
			}
		}
	}
	counts.addDeleted(size)
}

func (s *Store) executeMediaCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupResult, error) {
	result := CleanupResult{Mode: req.Mode, Warnings: []string{}}
	// 先在只读连接上加载数据与规划（含磁盘 stat），避免长时间持有 SQLite 写锁。
	ds, err := loadCleanupDataset(ctx, s.reader())
	if err != nil {
		return result, err
	}
	now := time.Now().UTC()
	candidates, excluded, err := selectMediaCandidates(ctx, ds, filter, now)
	if err != nil {
		return result, err
	}
	result.ExcludedStarredCount = excluded
	if len(candidates) == 0 {
		if excluded > 0 {
			result.Warnings = append(result.Warnings, fmt.Sprintf("已跳过 %d 条已星标媒体", excluded))
		}
		return result, nil
	}
	plan, err := buildMediaPlan(ctx, ds, candidates, filter)
	if err != nil {
		return result, err
	}
	plan.excludedStarred = excluded

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	// 短写事务内重新核实候选下载记录（过滤已删除或期间被星标的记录）。
	candidateIDs := make([]int64, 0, len(candidates))
	for _, dl := range candidates {
		candidateIDs = append(candidateIDs, dl.ID)
	}
	stillValid := make(map[int64]bool, len(candidateIDs))
	for start := 0; start < len(candidateIDs); start += deleteChunkSize {
		chunk := candidateIDs[start:min(start+deleteChunkSize, len(candidateIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		var rows []struct {
			ID              int64 `db:"id"`
			DownloadStarred bool  `db:"download_starred"`
			TweetStarred    bool  `db:"tweet_starred"`
		}
		query := `
SELECT d.id,
       COALESCE(d.starred, 0) <> 0 AS download_starred,
       COALESCE(t.starred, 0) <> 0 AS tweet_starred
FROM downloads d
LEFT JOIN tweets t ON t.id = d.tweet_id AND d.tweet_id <> ''
WHERE d.id IN (` + sqlPlaceholders(len(chunk)) + `)`
		if err := tx.SelectContext(ctx, &rows, query, args...); err != nil {
			return result, err
		}
		for _, row := range rows {
			if filter.excludeStarred && (row.DownloadStarred || row.TweetStarred) {
				result.ExcludedStarredCount++
				continue
			}
			stillValid[row.ID] = true
		}
	}
	deleteIDs := make([]int64, 0, len(stillValid))
	for _, id := range candidateIDs {
		if stillValid[id] {
			deleteIDs = append(deleteIDs, id)
		}
	}
	if len(deleteIDs) == 0 {
		plan.excludedStarred = result.ExcludedStarredCount
		if result.ExcludedStarredCount > 0 {
			result.Warnings = append(result.Warnings, fmt.Sprintf("已跳过 %d 条已星标媒体", result.ExcludedStarredCount))
		}
		return result, nil
	}
	deletedRecords, err := deleteCleanupDownloadsTx(ctx, tx, deleteIDs)
	if err != nil {
		return result, err
	}
	result.DeletedRecords = deletedRecords
	if req.DeleteTweets && len(plan.tweetsToDelete) > 0 {
		var tweetsToDelete []string
		for start := 0; start < len(plan.tweetsToDelete); start += deleteChunkSize {
			chunk := plan.tweetsToDelete[start:min(start+deleteChunkSize, len(plan.tweetsToDelete))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			ph := sqlPlaceholders(len(chunk))
			var rows []struct {
				ID          string `db:"id"`
				Starred     bool   `db:"starred"`
				RemainingDL int    `db:"remaining_dl"`
			}
			query := `
SELECT t.id,
       COALESCE(t.starred, 0) <> 0 AS starred,
       (SELECT COUNT(*) FROM downloads d WHERE d.tweet_id = t.id) AS remaining_dl
FROM tweets t
WHERE t.id IN (` + ph + `)`
			if err := tx.SelectContext(ctx, &rows, query, args...); err != nil {
				return result, err
			}
			for _, row := range rows {
				if row.RemainingDL > 0 || (filter.excludeStarred && row.Starred) {
					continue
				}
				tweetsToDelete = append(tweetsToDelete, row.ID)
			}
		}
		if len(tweetsToDelete) > 0 {
			deleted, err := deleteTweetsTx(ctx, tx, tweetsToDelete)
			if err != nil {
				return result, err
			}
			result.DeletedTweets = deleted
		}
	}
	// 删除脱钩后不再被任何 download_assets 引用的 assets / media_assets 行。
	stillLinkedAssets := map[string]bool{}
	if len(plan.deleteAssetIDs) > 0 {
		for start := 0; start < len(plan.deleteAssetIDs); start += deleteChunkSize {
			chunk := plan.deleteAssetIDs[start:min(start+deleteChunkSize, len(plan.deleteAssetIDs))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			var linked []string
			if err := tx.SelectContext(ctx, &linked, `SELECT DISTINCT asset_id FROM download_assets WHERE asset_id IN (`+sqlPlaceholders(len(chunk))+`)`, args...); err != nil {
				return result, err
			}
			for _, id := range linked {
				stillLinkedAssets[id] = true
			}
		}
		unreferenced := make([]string, 0, len(plan.deleteAssetIDs))
		for _, id := range plan.deleteAssetIDs {
			if !stillLinkedAssets[id] {
				unreferenced = append(unreferenced, id)
			}
		}
		for start := 0; start < len(unreferenced); start += deleteChunkSize {
			chunk := unreferenced[start:min(start+deleteChunkSize, len(unreferenced))]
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
	// 仅删除关联资产已真正从 DB 清除的资源（deleteCleanupResources 内部也会再次校验引用）。
	deleteOrder := make([]string, 0, len(plan.resourceOrder))
	for _, key := range plan.resourceOrder {
		res := plan.resources[key]
		if res == nil {
			continue
		}
		skip := false
		if res.RemoteAsset != nil && stillLinkedAssets[res.RemoteAsset.ID] {
			skip = true
		}
		for _, asset := range res.Assets {
			if stillLinkedAssets[asset.ID] {
				skip = true
				break
			}
		}
		if !skip {
			deleteOrder = append(deleteOrder, key)
		}
	}
	counts := s.deleteCleanupResources(ctx, plan.resources, deleteOrder)
	result.DeletedFiles = counts.deletedFiles
	result.SkippedFiles = counts.skippedFiles
	result.ReclaimedBytes = counts.reclaimedBytes
	plan.excludedStarred = result.ExcludedStarredCount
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
	// 先在只读连接上加载数据与规划（含磁盘 stat），避免长时间持有 SQLite 写锁。
	ds, err := loadCleanupDataset(ctx, s.reader())
	if err != nil {
		return result, err
	}
	plan, err := buildDuplicatePlan(ctx, ds, filter)
	if err != nil {
		return result, err
	}
	if len(plan.updates) == 0 && len(plan.linkUpdates) == 0 && len(plan.linkDeletes) == 0 && len(plan.deleteAssets) == 0 && len(plan.deleteOrder) == 0 {
		result.Warnings = append(result.Warnings, plan.warnings...)
		return result, nil
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	// 短写事务内重新核实受影响的下载记录与资产，避免并发修改造成错指或误删。
	affectedDownloadIDs := []int64{}
	seenDL := map[int64]bool{}
	for _, check := range plan.groupChecks {
		for _, id := range check.MemberIDs {
			if !seenDL[id] {
				seenDL[id] = true
				affectedDownloadIDs = append(affectedDownloadIDs, id)
			}
		}
	}
	type currentDLState struct {
		ID          int64  `db:"id"`
		FilePath    string `db:"file_path"`
		ContentHash string `db:"content_hash"`
	}
	dlState := make(map[int64]currentDLState, len(affectedDownloadIDs))
	for start := 0; start < len(affectedDownloadIDs); start += deleteChunkSize {
		chunk := affectedDownloadIDs[start:min(start+deleteChunkSize, len(affectedDownloadIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		var rows []currentDLState
		if err := tx.SelectContext(ctx, &rows, `SELECT id, COALESCE(file_path, '') AS file_path, COALESCE(content_hash, '') AS content_hash FROM downloads WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, args...); err != nil {
			return result, err
		}
		for _, row := range rows {
			dlState[row.ID] = row
		}
	}
	targetAssetSet := map[string]bool{}
	targetAssetIDs := []string{}
	for _, update := range plan.linkUpdates {
		if !targetAssetSet[update.AssetID] {
			targetAssetSet[update.AssetID] = true
			targetAssetIDs = append(targetAssetIDs, update.AssetID)
		}
	}
	existingAssets := make(map[string]bool, len(targetAssetIDs))
	for start := 0; start < len(targetAssetIDs); start += deleteChunkSize {
		chunk := targetAssetIDs[start:min(start+deleteChunkSize, len(targetAssetIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		var rows []string
		if err := tx.SelectContext(ctx, &rows, `SELECT id FROM assets WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, args...); err != nil {
			return result, err
		}
		for _, id := range rows {
			existingAssets[id] = true
		}
	}
	skipGroups := map[string]bool{}
	for hash, check := range plan.groupChecks {
		keeper, ok := dlState[check.KeeperID]
		if !ok || keeper.ContentHash != hash || keeper.FilePath != check.KeeperPath {
			skipGroups[hash] = true
			continue
		}
		for _, id := range check.MemberIDs {
			member, ok := dlState[id]
			if !ok || member.ContentHash != hash {
				skipGroups[hash] = true
				break
			}
		}
	}
	for _, update := range plan.linkUpdates {
		if !existingAssets[update.AssetID] {
			skipGroups[update.GroupHash] = true
		}
	}

	dedupedIDs := map[int64]bool{}
	if len(plan.updates) > 0 {
		updateStmt, err := tx.PrepareContext(ctx, `UPDATE downloads SET file_path = ? WHERE id = ?`)
		if err != nil {
			return result, err
		}
		for _, update := range plan.updates {
			if skipGroups[update.GroupHash] {
				continue
			}
			if _, err := updateStmt.ExecContext(ctx, update.FilePath, update.DownloadID); err != nil {
				_ = updateStmt.Close()
				return result, err
			}
			dedupedIDs[update.DownloadID] = true
		}
		if err := updateStmt.Close(); err != nil {
			return result, err
		}
	}
	if len(plan.linkUpdates) > 0 {
		linkStmt, err := tx.PrepareContext(ctx, `INSERT INTO download_assets(download_id, kind, asset_id) VALUES(?, ?, ?) ON CONFLICT(download_id, kind) DO UPDATE SET asset_id = excluded.asset_id`)
		if err != nil {
			return result, err
		}
		for _, update := range plan.linkUpdates {
			if skipGroups[update.GroupHash] {
				continue
			}
			if _, err := linkStmt.ExecContext(ctx, update.DownloadID, update.Kind, update.AssetID); err != nil {
				_ = linkStmt.Close()
				return result, err
			}
			if check, ok := plan.groupChecks[update.GroupHash]; ok && update.DownloadID != check.KeeperID {
				dedupedIDs[update.DownloadID] = true
			}
		}
		if err := linkStmt.Close(); err != nil {
			return result, err
		}
	}
	if len(plan.linkDeletes) > 0 {
		delStmt, err := tx.PrepareContext(ctx, `DELETE FROM download_assets WHERE download_id = ? AND kind = ?`)
		if err != nil {
			return result, err
		}
		for _, del := range plan.linkDeletes {
			if skipGroups[del.GroupHash] {
				continue
			}
			if _, err := delStmt.ExecContext(ctx, del.DownloadID, del.Kind); err != nil {
				_ = delStmt.Close()
				return result, err
			}
			if check, ok := plan.groupChecks[del.GroupHash]; ok && del.DownloadID != check.KeeperID {
				dedupedIDs[del.DownloadID] = true
			}
		}
		if err := delStmt.Close(); err != nil {
			return result, err
		}
	}
	stillLinkedAssets := map[string]bool{}
	if len(plan.deleteAssets) > 0 {
		ids := make([]string, 0, len(plan.deleteAssets))
		for _, asset := range plan.deleteAssets {
			if skipGroups[plan.assetGroupHash[asset.ID]] {
				stillLinkedAssets[asset.ID] = true
				continue
			}
			ids = append(ids, asset.ID)
		}
		for start := 0; start < len(ids); start += deleteChunkSize {
			chunk := ids[start:min(start+deleteChunkSize, len(ids))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			var linked []string
			if err := tx.SelectContext(ctx, &linked, `SELECT DISTINCT asset_id FROM download_assets WHERE asset_id IN (`+sqlPlaceholders(len(chunk))+`)`, args...); err != nil {
				return result, err
			}
			for _, id := range linked {
				stillLinkedAssets[id] = true
			}
		}
		deleteIDs := make([]string, 0, len(ids))
		for _, id := range ids {
			if !stillLinkedAssets[id] {
				deleteIDs = append(deleteIDs, id)
			}
		}
		for start := 0; start < len(deleteIDs); start += deleteChunkSize {
			chunk := deleteIDs[start:min(start+deleteChunkSize, len(deleteIDs))]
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
	deleteOrder := make([]string, 0, len(plan.deleteOrder))
	for _, key := range plan.deleteOrder {
		skip := false
		for _, hash := range plan.resourceGroups[key] {
			if skipGroups[hash] {
				skip = true
				break
			}
		}
		if res := plan.resources[key]; res != nil {
			if res.RemoteAsset != nil && stillLinkedAssets[res.RemoteAsset.ID] {
				skip = true
			}
			for _, asset := range res.Assets {
				if stillLinkedAssets[asset.ID] {
					skip = true
					break
				}
			}
		}
		if !skip {
			deleteOrder = append(deleteOrder, key)
		}
	}
	result.DedupedRecords = len(dedupedIDs)
	counts := s.deleteCleanupResources(ctx, plan.resources, deleteOrder)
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
	defer func() {
		if result.DeletedFiles > 0 {
			s.invalidateLibraryDownloadsCache()
		}
	}()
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
	known, err := loadCleanupKnownPaths(ctx, s.reader(), readDocs, roots)
	if err != nil {
		return result, err
	}
	var prefixes *cleanupPrefixIndex
	if len(filter.users) > 0 {
		prefixes, err = loadCleanupUserPrefixes(ctx, s.reader())
		if err != nil {
			return result, err
		}
	}
	candidates, err := scanOrphanCandidates(ctx, roots, rootTarget, known, prefixes, filter, time.Now().UTC())
	if err != nil {
		return result, err
	}
	if len(candidates) == 0 {
		return result, nil
	}

	// 在写事务外预先打开并解析目标根目录，以及预过滤符号链接/非法路径。
	rootHandles := map[string]*openCleanupRoot{}
	defer func() {
		for _, handle := range rootHandles {
			if handle != nil && handle.dir != nil {
				_ = handle.dir.Close()
			}
		}
	}()
	type readyOrphanCandidate struct {
		candidate orphanCandidate
		handle    *openCleanupRoot
		rel       string
	}
	ready := make([]readyOrphanCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return result, err
		}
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
			handle = &openCleanupRoot{dir: dir, resolvedRoot: filepath.Clean(resolvedRoot)}
			rootHandles[candidate.Root] = handle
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
		info, statErr := handle.dir.Lstat(rel)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		resolved, resolveErr := filepath.EvalSymlinks(candidate.Path)
		if statErr != nil || !info.Mode().IsRegular() || resolveErr != nil || filepath.Clean(resolved) != filepath.Join(handle.resolvedRoot, rel) {
			result.SkippedFiles++
			continue
		}
		ready = append(ready, readyOrphanCandidate{candidate: candidate, handle: handle, rel: rel})
	}

	// 按小批次开写事务核验引用并删除，防止扫描与删除之间并发新写入误删，同时不长时间独占 SQLite 写锁。
	for start := 0; start < len(ready); start += orphanDeleteBatchSize {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		batch := ready[start:min(start+orphanDeleteBatchSize, len(ready))]
		tx, err := s.db.BeginTxx(ctx, nil)
		if err != nil {
			return result, err
		}
		documents, _, docErr := loadCleanupDocuments(ctx, tx)
		if docErr != nil {
			_ = tx.Rollback()
			return result, docErr
		}
		aliases := collectReferenceRootAliases(ctx, tx, documents, roots)
		for _, item := range batch {
			if err := ctx.Err(); err != nil {
				_ = tx.Rollback()
				return result, err
			}
			info, statErr := item.handle.dir.Lstat(item.rel)
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			if statErr != nil || !info.Mode().IsRegular() {
				result.SkippedFiles++
				continue
			}
			referenced, refErr := pathStillReferencedWithAliases(ctx, tx, documents, aliases, item.candidate.Path)
			if refErr != nil {
				if errors.Is(refErr, context.Canceled) || errors.Is(refErr, context.DeadlineExceeded) {
					_ = tx.Rollback()
					return result, refErr
				}
				result.SkippedFiles++
				continue
			}
			if referenced {
				result.SkippedFiles++
				continue
			}
			if err := item.handle.dir.Remove(item.rel); err != nil {
				result.SkippedFiles++
				continue
			}
			result.DeletedFiles++
			result.ReclaimedBytes += info.Size()
			for _, sidecar := range []string{item.rel + ".json", item.rel + videoPosterSuffix} {
				sidePath := filepath.Join(item.candidate.Root, sidecar)
				if sideRef, sideRefErr := pathStillReferencedWithAliases(ctx, tx, documents, aliases, sidePath); sideRefErr != nil || sideRef {
					continue
				}
				if sideInfo, sideErr := item.handle.dir.Lstat(sidecar); sideErr == nil && sideInfo.Mode().IsRegular() {
					_ = item.handle.dir.Remove(sidecar)
				}
			}
		}
		if err := tx.Commit(); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (s *Store) executeCacheCleanup(ctx context.Context, req CleanupRequest, filter cleanupFilter) (CleanupResult, error) {
	result := CleanupResult{Mode: req.Mode, Warnings: []string{}}
	selected := map[string]bool{}
	for _, target := range req.CacheTargets {
		selected[target] = true
	}
	if selected["thumbnails"] {
		deleted, bytes, warnings, err := cleanCleanupDir(ctx, s.ThumbnailDir())
		result.DeletedFiles += deleted
		result.ReclaimedBytes += bytes
		result.Warnings = append(result.Warnings, warnings...)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return result, err
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf("清理缩略图缓存失败: %v", err))
		}
	}
	if selected["avatars"] {
		deleted, bytes, warnings, err := cleanCleanupDir(ctx, s.AvatarDir())
		result.DeletedFiles += deleted
		result.ReclaimedBytes += bytes
		result.Warnings = append(result.Warnings, warnings...)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return result, err
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf("清理头像缓存失败: %v", err))
		} else if len(warnings) == 0 {
			if res, err := s.db.ExecContext(ctx, `DELETE FROM avatar_cache`); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return result, err
				}
				result.Warnings = append(result.Warnings, fmt.Sprintf("清空头像缓存记录失败: %v", err))
			} else if n, err := res.RowsAffected(); err == nil {
				result.DeletedRecords += int(n)
			}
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
	return result, nil
}
