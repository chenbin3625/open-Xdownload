package storage

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

// 媒体库服务端分页（§3.1 / R5）：旧实现把最多 10 万条记录连同全目录 WalkDir 一次性读入
// 内存，再在 HTTP 层做内存切片分页。本文件提供真正走 SQL LIMIT/OFFSET + COUNT + 过滤的
// 分页接口，供 GET /api/library/downloads?page=... 使用；旧的
// ListLibraryDownloadsWithStatus 保留给非分页数组接口，行为不变。
const (
	// DefaultLibraryPageSize 是分页请求未指定 pageSize 时的默认值。
	DefaultLibraryPageSize = 60
	// MaxLibraryPageSize 是分页请求 pageSize 的上限。
	MaxLibraryPageSize = 200
	// MaxDownloadRoots caps unreferenced roots. Roots still used by downloads are retained.
	MaxDownloadRoots = 32
)

// librarySnapshotMaxEntries controls how many deduplicated download entries are
// cached in full. Larger libraries retain only IDs for default pagination
// and use SQL for filtering and other sort orders.
// Defined as a package variable so unit tests can exercise the SQL fallback path
// without inserting 100,000+ rows.
var librarySnapshotMaxEntries = MaxLibraryDownloadsLimit

const (
	libraryKindAll    = "all"
	libraryKindImages = "images"
	libraryKindVideos = "videos"
	libraryKindGifs   = "gifs"
	// libraryUserUnknown 表示既无归档作者、也无法从 user_entities 目录推断归属的文件。
	libraryUserUnknown = "unknown"
)

// LibraryFilter 是媒体库分页的服务端过滤条件。Kind/User/Search 为空或 "all" 表示不过滤；
// User 的 "unknown" 表示既无归档作者、也无用户实体目录归属的文件。
type LibraryFilter struct {
	Kind               string
	User               string
	Search             string
	From, To           time.Time // UTC; To is exclusive.
	MinBytes, MaxBytes *int64
	Starred            *bool
	TagID              int64
	CollectionID       int64
}

// LibraryPageOptions 是分页请求参数。
type LibraryPageOptions struct {
	Page      int
	PageSize  int
	Filter    LibraryFilter
	Sort      string
	OmitUsers bool
}

type orphanDiskFile struct {
	filePath string
	bytes    int64
	modTime  time.Time
}

// LibraryUserOption 是媒体库用户筛选下拉项，与前端 {value,label} 契约一致。
type LibraryUserOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// LibraryPage 是分页响应，可直接 JSON 序列化给前端。
type LibraryPage struct {
	Items      []DownloadRecord    `json:"items"`
	Pagination Pagination          `json:"pagination"`
	Counts     map[string]int      `json:"counts"`
	Users      []LibraryUserOption `json:"users"`
	Truncated  bool                `json:"truncated"`
}

var (
	libraryImageExts = []string{".jpg", ".jpeg", ".png", ".webp", ".avif"}
	libraryVideoExts = []string{".mp4", ".mov", ".m4v", ".webm", ".ogv"}
	libraryGifExts   = []string{".gif"}
)

// libraryEntityPrefix 是一个 user_entities 目录前缀（小写、正斜杠、以 "/" 结尾）。
type libraryEntityPrefix struct {
	prefix string
	screen string
	name   string
}

type libraryCounts struct {
	all    int
	images int
	videos int
	gifs   int
}

type libraryUserAggregate struct {
	screenName  string
	displayName string
	mediaCount  int
	totalBytes  int64
	latestAt    time.Time
}

// librarySnapshot 是媒体库分页使用的进程内只读快照：孤儿文件、用户归属前缀、用户 facet
// 与全局分类计数。它随 libraryCacheGen 失效、最长 5 分钟刷新一次，因此分页请求不会每次
// 都重新扫描 downloads 全表与整个下载目录。
type librarySnapshot struct {
	gen              uint64
	at               time.Time
	maxDownloadID    int64
	entryOrder       []int            // 按原始去重顺序访问 entries，保持同一账号首次出现的展示名
	entries          []DownloadRecord // 去重并按 published_desc 排序后的下载记录（已按目录前缀补全归属），最多 librarySnapshotMaxEntries 条
	entriesTruncated bool
	publishedIDs     []int64         // 超限快照的默认排序。正数为下载 ID，负数为 -(孤儿文件下标+1)。
	topPublishedKey  *DownloadRecord // 超限快照 publishedIDs[0] 对应的排序键，用于判定新下载是否可直接增量前插
	storageByKind    map[string]KindStat
	duplicateBytes   map[string]int64 // 仅重复路径保存历史最大值，供增量快照超过上限时统计。
	sortMu           sync.Mutex
	sortedIdx        map[string][]int // 按非默认排序延迟缓存的下标序列
	orphans          []DownloadRecord // 无下载记录的磁盘媒体文件，按 CreatedAt 降序
	prefixes         []libraryEntityPrefix
	prefixIndex      map[string]int // 实体前缀 -> prefixes 下标（取 id 最小者）
	users            []LibraryUserOption
	userAggregates   map[string]*libraryUserAggregate // 全量（含超过阈值与孤儿）按小写 screen_name 聚合
	unknownEntries   int                              // 无归属的 entries（含 file_path 为空的记录）
	counts           libraryCounts
}

func (snap *librarySnapshot) sortedIndices(order string) []int {
	snap.sortMu.Lock()
	defer snap.sortMu.Unlock()
	if idx, ok := snap.sortedIdx[order]; ok {
		return idx
	}
	idx := make([]int, len(snap.entries))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(i, j int) bool {
		return libraryEntryLess(snap.entries[idx[i]], snap.entries[idx[j]], order)
	})
	if snap.sortedIdx == nil {
		snap.sortedIdx = make(map[string][]int, 3)
	}
	snap.sortedIdx[order] = idx
	return idx
}

func isLibraryFilterEmpty(filter LibraryFilter) bool {
	return filter.Kind == libraryKindAll &&
		filter.User == libraryKindAll &&
		filter.Search == "" &&
		filter.From.IsZero() &&
		filter.To.IsZero() &&
		filter.MinBytes == nil &&
		filter.MaxBytes == nil &&
		filter.Starred == nil &&
		filter.TagID <= 0 &&
		filter.CollectionID <= 0
}

// ListLibraryDownloadsPage 返回媒体库按 page/pageSize 分页、并已按 Kind/User/Search 过滤的
// 结果。支持时间、体积排序；同一 file_path 的多条下载记录只保留最新一条
// （与旧 HTTP 层实现的分组语义一致）；磁盘上无记录的文件（孤儿）并入同一排序与分页。
//
// Counts/Users 是不受过滤条件影响的全局 facet（与旧响应语义一致）。
// 超过快照上限时按 ID 加载默认页，其他排序和筛选回退到 SQL。
func (s *Store) ListLibraryDownloadsPage(ctx context.Context, opts LibraryPageOptions) (LibraryPage, error) {
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = DefaultLibraryPageSize
	}
	if pageSize > MaxLibraryPageSize {
		pageSize = MaxLibraryPageSize
	}
	page := opts.Page
	if page < 1 {
		page = 1
	}
	order := opts.Sort
	if order == "" {
		order = "published_desc"
	}
	filter := normalizeLibraryFilter(opts.Filter)
	snap, err := s.librarySnapshot(ctx)
	if err != nil {
		return LibraryPage{}, err
	}
	if snap.entriesTruncated {
		pageRes, err := s.listLibraryDownloadsPageSQL(ctx, snap, page, pageSize, filter, order, opts.OmitUsers)
		if err == nil {
			s.attachDownloadTags(ctx, pageRes.Items)
		}
		return pageRes, err
	}

	// 无筛选快路径：避免每次翻页拷贝并重排数万条结构体；published_desc 直接切片，
	// 其余排序通过快照级 sortedIdx 延迟索引实现 O(pageSize) 翻页。
	if isLibraryFilterEmpty(filter) {
		total := len(snap.entries) + len(snap.orphans)
		totalPages := max(1, (total+pageSize-1)/pageSize)
		if page > totalPages {
			page = totalPages
		}
		offset := (page - 1) * pageSize
		need := min(offset+pageSize, total)
		var merged []DownloadRecord
		if len(snap.orphans) == 0 {
			if order == "published_desc" {
				if offset < len(snap.entries) {
					end := min(offset+pageSize, len(snap.entries))
					merged = append([]DownloadRecord(nil), snap.entries[offset:end]...)
				}
			} else {
				idx := snap.sortedIndices(order)
				if offset < len(idx) {
					end := min(offset+pageSize, len(idx))
					merged = make([]DownloadRecord, end-offset)
					for k := offset; k < end; k++ {
						merged[k-offset] = snap.entries[idx[k]]
					}
				}
			}
		} else {
			orphans := snap.orphans
			if order != "published_desc" {
				orphans = append([]DownloadRecord(nil), snap.orphans...)
				sort.SliceStable(orphans, func(i, j int) bool { return libraryEntryLess(orphans[i], orphans[j], order) })
			}
			var dbSource []DownloadRecord
			if order == "published_desc" {
				dbSource = snap.entries
			} else {
				idx := snap.sortedIndices(order)
				limit := min(need, len(idx))
				dbSource = make([]DownloadRecord, limit)
				for k := 0; k < limit; k++ {
					dbSource[k] = snap.entries[idx[k]]
				}
			}
			merged = mergeLibraryEntries(dbSource, orphans, need, order)
			if offset < len(merged) {
				merged = merged[offset:]
			} else {
				merged = nil
			}
			if len(merged) > pageSize {
				merged = merged[:pageSize]
			}
		}
		pageRes := buildLibraryPageResponse(snap, merged, page, pageSize, total, totalPages, false, opts.OmitUsers)
		s.attachDownloadTags(ctx, pageRes.Items)
		return pageRes, nil
	}

	allowedIDs, useAllowed, err := s.resolveLibraryAllowedDownloadIDs(ctx, filter)
	if err != nil {
		return LibraryPage{}, err
	}
	// 快照包含全量条目时直接在内存切片上过滤、排序、分页，避免每次翻页重跑全表 SQL。
	// 默认按发布时间倒序，筛选后保持有序，无需再次排序。
	entries := filterLibraryEntries(snap.entries, filter, snap)
	if useAllowed || filter.Starred != nil {
		filtered := entries[:0]
		for _, item := range entries {
			if filter.Starred != nil && item.Starred != *filter.Starred {
				continue
			}
			if useAllowed && !allowedIDs[item.ID] {
				continue
			}
			filtered = append(filtered, item)
		}
		entries = filtered
	}
	if order != "published_desc" {
		sort.SliceStable(entries, func(i, j int) bool { return libraryEntryLess(entries[i], entries[j], order) })
	}
	var orphans []DownloadRecord
	if !useAllowed && (filter.Starred == nil || !*filter.Starred) {
		orphans = filterLibraryOrphans(snap.orphans, filter)
		if order != "published_desc" {
			sort.SliceStable(orphans, func(i, j int) bool { return libraryEntryLess(orphans[i], orphans[j], order) })
		}
	}
	dbItems, dbTotal := entries, len(entries)

	total := dbTotal + len(orphans)
	totalPages := max(1, (total+pageSize-1)/pageSize)
	if page > totalPages {
		page = totalPages
	}
	offset := (page - 1) * pageSize
	need := min(offset+pageSize, total)

	var merged []DownloadRecord
	if len(orphans) == 0 {
		if offset < len(dbItems) {
			end := min(offset+pageSize, len(dbItems))
			merged = dbItems[offset:end]
		}
	} else {
		merged = mergeLibraryEntries(dbItems, orphans, need, order)
		if offset < len(merged) {
			merged = merged[offset:]
		} else {
			merged = nil
		}
		if len(merged) > pageSize {
			merged = merged[:pageSize]
		}
	}
	pageRes := buildLibraryPageResponse(snap, merged, page, pageSize, total, totalPages, false, opts.OmitUsers)
	s.attachDownloadTags(ctx, pageRes.Items)
	return pageRes, nil
}

func (s *Store) attachDownloadTags(ctx context.Context, items []DownloadRecord) {
	if len(items) == 0 {
		return
	}
	ids := make([]int64, 0, len(items))
	for _, item := range items {
		if item.ID > 0 {
			ids = append(ids, item.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	tagsByID, err := s.ListTagsForDownloads(ctx, ids)
	if err != nil {
		return
	}
	for i := range items {
		if tags := tagsByID[items[i].ID]; len(tags) > 0 {
			items[i].Tags = tags
		}
	}
}

func (s *Store) resolveLibraryAllowedDownloadIDs(ctx context.Context, filter LibraryFilter) (map[int64]bool, bool, error) {
	if filter.TagID <= 0 && filter.CollectionID <= 0 {
		return nil, false, nil
	}
	var allowed map[int64]bool
	if filter.TagID > 0 {
		var ids []int64
		if err := s.reader().SelectContext(ctx, &ids, `SELECT download_id FROM download_tags WHERE tag_id = ?`, filter.TagID); err != nil {
			return nil, false, err
		}
		allowed = make(map[int64]bool, len(ids))
		for _, id := range ids {
			allowed[id] = true
		}
	}
	if filter.CollectionID > 0 {
		var rawIDs []string
		if err := s.reader().SelectContext(ctx, &rawIDs, `SELECT item_id FROM collection_items WHERE collection_id = ? AND item_type = 'download'`, filter.CollectionID); err != nil {
			return nil, false, err
		}
		colSet := make(map[int64]bool, len(rawIDs))
		for _, raw := range rawIDs {
			if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
				colSet[id] = true
			}
		}
		if allowed == nil {
			allowed = colSet
		} else {
			for id := range allowed {
				if !colSet[id] {
					delete(allowed, id)
				}
			}
		}
	}
	return allowed, true, nil
}

func buildLibraryPageResponse(snap *librarySnapshot, items []DownloadRecord, page, pageSize, total, totalPages int, truncated bool, omitUsers bool) LibraryPage {
	if items == nil {
		items = []DownloadRecord{}
	}
	for index := range items {
		if items[index].PreviewURL == "" {
			items[index].PreviewURL = deriveVideoPreviewURL(items[index].MediaURL)
		}
		if items[index].UserScreenName == "" && items[index].FilePath != "" {
			if prefix, ok := snap.matchUser(items[index].FilePath); ok {
				items[index].UserScreenName = prefix.screen
				items[index].UserName = prefix.name
			}
		}
	}
	users := []LibraryUserOption{}
	if !omitUsers && len(snap.users) > 0 {
		users = append([]LibraryUserOption(nil), snap.users...)
	}
	return LibraryPage{
		Items: items,
		Pagination: Pagination{
			Page:       page,
			PageSize:   pageSize,
			Total:      total,
			TotalPages: totalPages,
		},
		Counts: map[string]int{
			libraryKindAll:    snap.counts.all,
			libraryKindImages: snap.counts.images,
			libraryKindVideos: snap.counts.videos,
			libraryKindGifs:   snap.counts.gifs,
		},
		Users:     users,
		Truncated: truncated,
	}
}

func (s *Store) listLibraryDownloadsPageSQL(ctx context.Context, snap *librarySnapshot, page, pageSize int, filter LibraryFilter, order string, omitUsers bool) (LibraryPage, error) {
	if order == "published_desc" && isLibraryFilterEmpty(filter) && len(snap.publishedIDs) > 0 {
		total := len(snap.publishedIDs)
		totalPages := (total + pageSize - 1) / pageSize
		page = min(page, totalPages)
		offset := (page - 1) * pageSize
		ids := snap.publishedIDs[offset:min(offset+pageSize, total)]
		items := make([]DownloadRecord, len(ids))
		args := make([]any, 0, len(ids))
		positions := make(map[int64]int, len(ids))
		for i, id := range ids {
			if id < 0 {
				items[i] = snap.orphans[-id-1]
				continue
			}
			positions[id] = i
			args = append(args, id)
		}
		var rows []DownloadRecord
		if len(args) != 0 {
			if err := s.reader().SelectContext(ctx, &rows, libraryDownloadsSQL+` WHERE d.id IN (`+sqlPlaceholders(len(args))+`)`, args...); err != nil {
				return LibraryPage{}, err
			}
		}
		// 构建快照后若有记录被并发删除，走下方实时查询重新计算总数和页码。
		if len(rows) == len(args) {
			for _, row := range rows {
				items[positions[row.ID]] = row
			}
			return buildLibraryPageResponse(snap, items, page, pageSize, total, totalPages, false, omitUsers), nil
		}
	}
	if _, ok := libraryKindExts(filter.Kind); !ok {
		return buildLibraryPageResponse(snap, nil, 1, pageSize, 0, 1, false, omitUsers), nil
	}
	var orphans []DownloadRecord
	if filter.TagID <= 0 && filter.CollectionID <= 0 && (filter.Starred == nil || !*filter.Starred) {
		orphans = filterLibraryOrphans(snap.orphans, filter)
		if order != "published_desc" {
			sort.SliceStable(orphans, func(i, j int) bool { return libraryEntryLess(orphans[i], orphans[j], order) })
		}
	}

	legacyTS := s.hasLegacyDownloadCreatedAt(ctx)
	whereClause, args := buildLibraryEntriesWhereSQL(filter, legacyTS)
	legacyOrder := legacyTS || ((order == "published_desc" || order == "published_asc") && s.hasLegacyTweetPublishedAt(ctx))
	orderBy := libraryEntriesOrderBySQL(order, legacyOrder)
	baseCTE := libraryEntriesCTESQL(legacyTS)

	hasSubMillisBounds := legacyTS && ((!filter.From.IsZero() && filter.From.Nanosecond()%1_000_000 != 0) ||
		(!filter.To.IsZero() && filter.To.Nanosecond()%1_000_000 != 0))
	needsGoFilter := filter.User != libraryKindAll || (filter.Search != "" && !isASCIIString(filter.Search)) || hasSubMillisBounds
	if !needsGoFilter {
		var dbTotal int
		countQuery := baseCTE + ` SELECT COUNT(*) FROM ranked WHERE rn = 1` + whereClause
		if err := s.reader().GetContext(ctx, &dbTotal, countQuery, args...); err != nil {
			return LibraryPage{}, err
		}
		total := dbTotal + len(orphans)
		totalPages := max(1, (total+pageSize-1)/pageSize)
		if page > totalPages {
			page = totalPages
		}
		offset := (page - 1) * pageSize
		if dbTotal == 0 {
			var pageItems []DownloadRecord
			if offset < len(orphans) {
				end := min(offset+pageSize, len(orphans))
				pageItems = append([]DownloadRecord(nil), orphans[offset:end]...)
			}
			return buildLibraryPageResponse(snap, pageItems, page, pageSize, total, totalPages, false, omitUsers), nil
		}
		if len(orphans) == 0 {
			dbItems := []DownloadRecord{}
			selectQuery := baseCTE + libraryEntriesSelectColsSQL + whereClause + ` ORDER BY ` + orderBy + ` LIMIT ? OFFSET ?`
			selectArgs := append(append([]any{}, args...), pageSize, offset)
			if err := s.reader().SelectContext(ctx, &dbItems, selectQuery, selectArgs...); err != nil {
				return LibraryPage{}, err
			}
			return buildLibraryPageResponse(snap, dbItems, page, pageSize, total, totalPages, false, omitUsers), nil
		}
		dbStart, dbLimit := librarySQLMergeWindow(offset, pageSize, dbTotal, len(orphans))
		dbItems := []DownloadRecord{}
		selectQuery := baseCTE + libraryEntriesSelectColsSQL + whereClause + ` ORDER BY ` + orderBy + ` LIMIT ? OFFSET ?`
		selectArgs := append(append([]any{}, args...), dbLimit, dbStart)
		if err := s.reader().SelectContext(ctx, &dbItems, selectQuery, selectArgs...); err != nil {
			return LibraryPage{}, err
		}
		pageItems := mergeLibraryWindowPage(dbItems, dbStart, orphans, offset, pageSize, order)
		return buildLibraryPageResponse(snap, pageItems, page, pageSize, total, totalPages, false, omitUsers), nil
	}

	// 需要按 user_entities 前缀归属或非 ASCII 关键词过滤时，按目标 SQL 排序流式扫描，
	// 仅在内存中保留当前页合并窗口（O(pageSize + len(orphans)) 内存），零截断。
	streamPage := func(reqOffset int, forcedStart int) (int, []DownloadRecord, int, error) {
		dbStart := max(0, reqOffset-len(orphans))
		if forcedStart >= 0 {
			dbStart = forcedStart
		}
		dbLimit := pageSize + len(orphans)
		if reqOffset <= len(orphans) {
			dbStart = 0
			dbLimit = reqOffset + pageSize
		}
		selectQuery := baseCTE + libraryEntriesSelectColsSQL + whereClause + ` ORDER BY ` + orderBy
		rows, err := s.reader().QueryxContext(ctx, selectQuery, args...)
		if err != nil {
			return 0, nil, 0, err
		}
		defer rows.Close()

		user := ""
		if filter.User != libraryKindAll && filter.User != libraryUserUnknown {
			user = strings.ToLower(strings.TrimPrefix(filter.User, "@"))
		}
		dbTotal := 0
		window := make([]DownloadRecord, 0, min(dbLimit, pageSize+len(orphans)))
		for rows.Next() {
			var item DownloadRecord
			if err := rows.Scan(
				&item.ID, &item.JobID, &item.TweetID, &item.MediaURL, &item.PreviewURL,
				&item.FilePath, &item.Bytes, &item.CreatedAt, &item.MediaKey,
				&item.ContentHash, &item.Starred, &item.UserScreenName, &item.UserName, &item.PublishedAt,
			); err != nil {
				return 0, nil, 0, err
			}
			if item.UserScreenName == "" && item.FilePath != "" {
				if prefix, ok := snap.matchUser(item.FilePath); ok {
					item.UserScreenName = prefix.screen
					item.UserName = prefix.name
				}
			}
			if !matchesLibraryUserAndSearch(item, filter, user) {
				continue
			}
			if dbTotal >= dbStart && len(window) < dbLimit {
				window = append(window, item)
			}
			dbTotal++
		}
		if err := rows.Err(); err != nil {
			return 0, nil, 0, err
		}
		return dbTotal, window, dbStart, nil
	}

	reqOffset := (page - 1) * pageSize
	dbTotal, dbWindow, dbStart, err := streamPage(reqOffset, -1)
	if err != nil {
		return LibraryPage{}, err
	}
	total := dbTotal + len(orphans)
	totalPages := max(1, (total+pageSize-1)/pageSize)
	actualPage := min(page, totalPages)
	actualOffset := (actualPage - 1) * pageSize
	if dbTotal == 0 {
		var pageItems []DownloadRecord
		if actualOffset < len(orphans) {
			end := min(actualOffset+pageSize, len(orphans))
			pageItems = append([]DownloadRecord(nil), orphans[actualOffset:end]...)
		}
		return buildLibraryPageResponse(snap, pageItems, actualPage, pageSize, total, totalPages, false, omitUsers), nil
	}
	wantStart, _ := librarySQLMergeWindow(actualOffset, pageSize, dbTotal, len(orphans))
	if actualPage != page || wantStart != dbStart {
		dbTotal, dbWindow, dbStart, err = streamPage(actualOffset, wantStart)
		if err != nil {
			return LibraryPage{}, err
		}
	}
	pageItems := mergeLibraryWindowPage(dbWindow, dbStart, orphans, actualOffset, pageSize, order)
	return buildLibraryPageResponse(snap, pageItems, actualPage, pageSize, total, totalPages, false, omitUsers), nil
}

func librarySQLMergeWindow(offset, pageSize, dbTotal, orphanCount int) (dbStart, dbLimit int) {
	if offset <= orphanCount {
		return 0, min(dbTotal, offset+pageSize)
	}
	dbStart = min(offset-orphanCount, dbTotal-1)
	return dbStart, min(dbTotal-dbStart, orphanCount+pageSize)
}

func mergeLibraryWindowPage(dbItems []DownloadRecord, dbStart int, orphans []DownloadRecord, offset, pageSize int, order string) []DownloadRecord {
	if len(orphans) == 0 {
		if len(dbItems) > pageSize {
			return dbItems[:pageSize]
		}
		return dbItems
	}
	oBefore := 0
	if offset > len(orphans) && len(dbItems) > 0 {
		oBefore = sort.Search(len(orphans), func(j int) bool {
			return !libraryEntryLess(orphans[j], dbItems[0], order)
		})
	}
	skipped := dbStart + oBefore
	skipInWindow := offset - skipped
	if skipInWindow < 0 {
		skipInWindow = 0
	}
	need := skipInWindow + pageSize
	merged := mergeLibraryEntries(dbItems, orphans[oBefore:], need, order)
	if skipInWindow < len(merged) {
		merged = merged[skipInWindow:]
	} else {
		merged = nil
	}
	if len(merged) > pageSize {
		merged = merged[:pageSize]
	}
	return merged
}

func matchesLibraryUserAndSearch(item DownloadRecord, filter LibraryFilter, lowerUser string) bool {
	if (!filter.From.IsZero() && item.CreatedAt.Before(filter.From)) || (!filter.To.IsZero() && !item.CreatedAt.Before(filter.To)) {
		return false
	}
	if filter.Search != "" &&
		!strings.Contains(strings.ToLower(item.FilePath), filter.Search) &&
		!strings.Contains(strings.ToLower(item.MediaURL), filter.Search) &&
		!strings.Contains(strings.ToLower(item.TweetID), filter.Search) {
		return false
	}
	switch filter.User {
	case libraryKindAll:
		return true
	case libraryUserUnknown:
		return item.UserScreenName == ""
	default:
		return strings.EqualFold(item.UserScreenName, lowerUser)
	}
}

func buildLibraryEntriesWhereSQL(filter LibraryFilter, legacyTS bool) (string, []any) {
	conds := []string{}
	args := []any{}
	if exts, ok := libraryKindExts(filter.Kind); ok && len(exts) > 0 {
		extConds := make([]string, len(exts))
		for i, ext := range exts {
			extConds[i] = `lower(file_path) LIKE ?`
			args = append(args, "%"+ext)
		}
		conds = append(conds, "("+strings.Join(extConds, " OR ")+")")
	}
	if filter.Search != "" && isASCIIString(filter.Search) {
		conds = append(conds, `(instr(lower(file_path), ?) > 0 OR instr(lower(media_url), ?) > 0 OR instr(lower(tweet_id), ?) > 0)`)
		args = append(args, filter.Search, filter.Search, filter.Search)
	}
	if filter.Starred != nil {
		if *filter.Starred {
			conds = append(conds, `starred = 1`)
		} else {
			conds = append(conds, `starred = 0`)
		}
	}
	if filter.TagID > 0 {
		conds = append(conds, `EXISTS(SELECT 1 FROM download_tags dt WHERE dt.download_id = ranked.id AND dt.tag_id = ?)`)
		args = append(args, filter.TagID)
	}
	if filter.CollectionID > 0 {
		conds = append(conds, `EXISTS(SELECT 1 FROM collection_items ci WHERE ci.collection_id = ? AND ci.item_type = 'download' AND ci.item_id = CAST(ranked.id AS TEXT))`)
		args = append(args, filter.CollectionID)
	}
	switch filter.User {
	case libraryKindAll:
	case libraryUserUnknown:
		conds = append(conds, `user_screen_name = ''`)
	default:
		lowerUser := strings.ToLower(strings.TrimPrefix(filter.User, "@"))
		conds = append(conds, `(lower(user_screen_name) = ? OR user_screen_name = '')`)
		args = append(args, lowerUser)
	}
	if legacyTS {
		normCreated := `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), created_at)`
		if !filter.From.IsZero() {
			conds = append(conds, normCreated+` >= ?`)
			args = append(args, filter.From.UTC().Format("2006-01-02T15:04:05.000Z"))
		}
		if !filter.To.IsZero() {
			toBound := filter.To.UTC()
			if toBound.Nanosecond()%1_000_000 != 0 {
				// Round up by 1ms for the SQL pre-filter; streamPage applies exact Go comparison.
				toBound = toBound.Truncate(time.Millisecond).Add(time.Millisecond)
			}
			conds = append(conds, normCreated+` < ?`)
			args = append(args, toBound.Format("2006-01-02T15:04:05.000Z"))
		}
	} else {
		if !filter.From.IsZero() {
			conds = append(conds, `created_at >= ?`)
			args = append(args, formatSortableTime(filter.From))
		}
		if !filter.To.IsZero() {
			conds = append(conds, `created_at < ?`)
			args = append(args, formatSortableTime(filter.To))
		}
	}
	if filter.MinBytes != nil {
		conds = append(conds, `bytes >= ?`)
		args = append(args, *filter.MinBytes)
	}
	if filter.MaxBytes != nil {
		conds = append(conds, `bytes <= ?`)
		args = append(args, *filter.MaxBytes)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " AND " + strings.Join(conds, " AND "), args
}

func libraryEntriesOrderBySQL(order string, legacyTS bool) string {
	if !legacyTS {
		switch order {
		case "published_asc":
			return `published_at ASC, tweet_id ASC, created_at ASC, id DESC, file_path ASC`
		case "published_desc":
			return `published_at DESC, tweet_id DESC, created_at DESC, id DESC, file_path ASC`
		case "date_asc":
			return `created_at ASC, id DESC, file_path ASC`
		case "size_asc":
			return `bytes ASC, created_at DESC, id DESC, file_path ASC`
		case "size_desc":
			return `bytes DESC, created_at DESC, id DESC, file_path ASC`
		default:
			return `created_at DESC, id DESC, file_path ASC`
		}
	}
	const normCreated = `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), created_at)`
	const normPublished = `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', published_at), published_at)`
	switch order {
	case "published_asc":
		return normPublished + ` ASC, published_at ASC, tweet_id ASC, ` + normCreated + ` ASC, created_at ASC, id DESC, file_path ASC`
	case "published_desc":
		return normPublished + ` DESC, published_at DESC, tweet_id DESC, ` + normCreated + ` DESC, created_at DESC, id DESC, file_path ASC`
	case "date_asc":
		return normCreated + ` ASC, created_at ASC, id DESC, file_path ASC`
	case "size_asc":
		return `bytes ASC, ` + normCreated + ` DESC, created_at DESC, id DESC, file_path ASC`
	case "size_desc":
		return `bytes DESC, ` + normCreated + ` DESC, created_at DESC, id DESC, file_path ASC`
	default:
		return normCreated + ` DESC, created_at DESC, id DESC, file_path ASC`
	}
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func normalizeLibraryFilter(filter LibraryFilter) LibraryFilter {
	filter.Kind = strings.ToLower(strings.TrimSpace(filter.Kind))
	if filter.Kind == "" {
		filter.Kind = libraryKindAll
	}
	filter.User = strings.TrimSpace(filter.User)
	if filter.User == "" {
		filter.User = libraryKindAll
	}
	filter.Search = strings.ToLower(strings.TrimSpace(filter.Search))
	return filter
}

func libraryKindExts(kind string) ([]string, bool) {
	switch kind {
	case libraryKindAll:
		return nil, true
	case libraryKindImages:
		return libraryImageExts, true
	case libraryKindVideos:
		return libraryVideoExts, true
	case libraryKindGifs:
		return libraryGifExts, true
	default:
		return nil, false
	}
}

// libraryKindMatches 报告路径是否属于 kind 分类；未知 kind 返回 false（与旧 HTTP 层
// "category != kind 全部过滤掉" 的语义一致）。
func libraryKindMatches(path, kind string) bool {
	exts, ok := libraryKindExts(kind)
	if !ok {
		return false
	}
	if exts == nil {
		return true
	}
	ext := strings.ToLower(filepath.Ext(path))
	for _, candidate := range exts {
		if ext == candidate {
			return true
		}
	}
	return false
}

func libraryCategory(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch {
	case containsString(libraryImageExts, ext):
		return libraryKindImages
	case containsString(libraryVideoExts, ext):
		return libraryKindVideos
	case containsString(libraryGifExts, ext):
		return libraryKindGifs
	default:
		return "other"
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

const libraryEntriesSelectColsSQL = `
SELECT id, job_id, tweet_id, media_url, preview_url, file_path, bytes, created_at, media_key, content_hash, starred,
	user_screen_name, user_name, published_at
FROM ranked
WHERE rn = 1`

func libraryEntriesCTESQL(legacyTS bool) string {
	rowOrder := `created_at DESC, id DESC`
	if legacyTS {
		rowOrder = `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), created_at) DESC, created_at DESC, id DESC`
	}
	// 只对下载 ID 排名，避免把 URL、哈希和推文信息复制到窗口排序中。
	// 同一路径先取最新记录，再应用关键词等筛选，防止命中被覆盖的旧记录。
	return `
WITH winners AS (
	SELECT id, ROW_NUMBER() OVER (
		PARTITION BY CASE WHEN file_path = '' THEN 'record:' || id ELSE file_path END
		ORDER BY ` + rowOrder + `
	) AS rn
	FROM downloads
), ranked AS (
	SELECT d.id, d.job_id, d.tweet_id, d.media_url, d.preview_url, d.file_path, d.bytes,
		d.created_at, d.media_key, d.content_hash, d.starred,
		COALESCE(t.screen_name, '') AS user_screen_name, COALESCE(t.author_name, '') AS user_name,
		CASE WHEN t.published_at IS NULL OR t.published_at = '' OR t.published_at LIKE '0001-%' THEN d.created_at ELSE t.published_at END AS published_at,
		w.rn
	FROM winners w JOIN downloads d ON d.id = w.id
	LEFT JOIN tweets t ON t.id = d.tweet_id
)`
}

// matchUser 按"目录前缀逐级上溯、取 id 最小的实体"判定路径归属（与
// attributeLibraryUsers 语义一致）。
func (snap *librarySnapshot) matchUser(path string) (libraryEntityPrefix, bool) {
	if path == "" {
		return libraryEntityPrefix{}, false
	}
	lower := libraryMatchPath(path)
	best := -1
	for slash := strings.LastIndexByte(lower, '/'); slash >= 0; slash = strings.LastIndexByte(lower[:slash], '/') {
		if index, ok := snap.prefixIndex[lower[:slash+1]]; ok && (best < 0 || index < best) {
			best = index
		}
	}
	if best < 0 {
		return libraryEntityPrefix{}, false
	}
	return snap.prefixes[best], true
}

// filterLibraryEntries 在快照的去重条目上应用与旧 SQL 等价的筛选（分类、关键词、
// 作者、时间与体积）。归属已在快照构建时按目录前缀补全，因此 user=unknown 与具体
// 用户名都可以直接比较，不再需要在 Go 侧分块重跑全表查询。
func filterLibraryEntries(entries []DownloadRecord, filter LibraryFilter, snap *librarySnapshot) []DownloadRecord {
	if _, ok := libraryKindExts(filter.Kind); !ok {
		return nil
	}
	items := make([]DownloadRecord, 0, min(len(entries), 256))
	user := ""
	if filter.User != libraryKindAll && filter.User != libraryUserUnknown {
		user = strings.ToLower(strings.TrimPrefix(filter.User, "@"))
	}
	for _, item := range entries {
		if !libraryKindMatches(item.FilePath, filter.Kind) {
			continue
		}
		if filter.Search != "" &&
			!strings.Contains(strings.ToLower(item.FilePath), filter.Search) &&
			!strings.Contains(strings.ToLower(item.MediaURL), filter.Search) &&
			!strings.Contains(strings.ToLower(item.TweetID), filter.Search) {
			continue
		}
		switch filter.User {
		case libraryKindAll:
		case libraryUserUnknown:
			if item.UserScreenName != "" {
				continue
			}
		default:
			if !strings.EqualFold(item.UserScreenName, user) {
				continue
			}
		}
		if (!filter.From.IsZero() && item.CreatedAt.Before(filter.From)) || (!filter.To.IsZero() && !item.CreatedAt.Before(filter.To)) {
			continue
		}
		if (filter.MinBytes != nil && item.Bytes < *filter.MinBytes) || (filter.MaxBytes != nil && item.Bytes > *filter.MaxBytes) {
			continue
		}
		items = append(items, item)
	}
	return items
}

func filterLibraryOrphans(orphans []DownloadRecord, filter LibraryFilter) []DownloadRecord {
	items := make([]DownloadRecord, 0, len(orphans))
	user := ""
	if filter.User != libraryKindAll && filter.User != libraryUserUnknown {
		user = strings.TrimPrefix(filter.User, "@")
	}
	for _, item := range orphans {
		if (!filter.From.IsZero() && item.CreatedAt.Before(filter.From)) || (!filter.To.IsZero() && !item.CreatedAt.Before(filter.To)) {
			continue
		}
		if (filter.MinBytes != nil && item.Bytes < *filter.MinBytes) || (filter.MaxBytes != nil && item.Bytes > *filter.MaxBytes) {
			continue
		}
		if filter.User == libraryUserUnknown && item.UserScreenName != "" {
			continue
		}
		if user != "" && !strings.EqualFold(item.UserScreenName, user) {
			continue
		}
		if !libraryKindMatches(item.FilePath, filter.Kind) {
			continue
		}
		if filter.Search != "" && !strings.Contains(strings.ToLower(strings.ReplaceAll(item.FilePath, `\`, "/")), filter.Search) {
			continue
		}
		items = append(items, item)
	}
	return items
}

// mergeLibraryEntries 合并两个使用相同排序规则的列表；时间相同时 DB 记录优先
// （旧实现是 stable sort，先加入的 DB 记录在前）。合并时按条目键去重：快照里的孤儿列表
// 与当前 DB 结果之间存在一瞬的时间差（文件刚记录/刚写入），同一文件可能两边各出现一次；
// 去重时优先保留 DB 记录（ID != 0，信息更全）。
func mergeLibraryEntries(dbItems, orphans []DownloadRecord, need int, order string) []DownloadRecord {
	if need <= 0 {
		return nil
	}
	capHint := min(need, len(dbItems)+len(orphans))
	merged := make([]DownloadRecord, 0, capHint)
	positions := make(map[string]int, capHint)
	add := func(item DownloadRecord) {
		key := item.FilePath
		if key == "" {
			key = "record:" + strconv.FormatInt(item.ID, 10)
		}
		if index, exists := positions[key]; exists {
			if item.ID != 0 && merged[index].ID == 0 {
				merged[index] = item
			}
			return
		}
		positions[key] = len(merged)
		merged = append(merged, item)
	}
	i, j := 0, 0
	for len(merged) < need && (i < len(dbItems) || j < len(orphans)) {
		takeDB := false
		switch {
		case j >= len(orphans):
			takeDB = true
		case i < len(dbItems):
			takeDB = !libraryEntryLess(orphans[j], dbItems[i], order)
		}
		if takeDB {
			add(dbItems[i])
			i++
		} else {
			add(orphans[j])
			j++
		}
	}
	return merged
}

func libraryEntryLess(a, b DownloadRecord, order string) bool {
	if (order == "size_asc" || order == "size_desc") && a.Bytes != b.Bytes {
		if order == "size_asc" {
			return a.Bytes < b.Bytes
		}
		return a.Bytes > b.Bytes
	}
	if order == "published_asc" || order == "published_desc" {
		at, bt := a.PublishedAt, b.PublishedAt
		if at.IsZero() {
			at = a.CreatedAt
		}
		if bt.IsZero() {
			bt = b.CreatedAt
		}
		if !at.Equal(bt) {
			if order == "published_asc" {
				return at.Before(bt)
			}
			return at.After(bt)
		}
		if a.TweetID != b.TweetID {
			if order == "published_asc" {
				return a.TweetID < b.TweetID
			}
			return a.TweetID > b.TweetID
		}
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		if order == "date_asc" || order == "published_asc" {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.CreatedAt.After(b.CreatedAt)
	}
	if a.ID != b.ID {
		return a.ID > b.ID
	}
	return a.FilePath < b.FilePath
}

// libraryMatchPath 把路径规范成"小写、正斜杠"的形式用于前缀/大小写不敏感比较。
// 只对 ASCII 做小写（SQLite 内置 lower() 同样只处理 ASCII），保证 Go 侧前缀与 SQL 侧
// 过滤条件一致；非 ASCII 目录名按原样比较。
func libraryMatchPath(path string) string {
	path = strings.ReplaceAll(path, `\`, "/")
	var builder strings.Builder
	builder.Grow(len(path))
	for i := 0; i < len(path); i++ {
		b := path[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		builder.WriteByte(b)
	}
	return builder.String()
}

func libraryEntityPrefixPath(parentDir, name string) string {
	parent := strings.TrimRight(libraryMatchPath(parentDir), "/")
	namePart := strings.Trim(libraryMatchPath(name), "/")
	if namePart == "" {
		return ""
	}
	if parent == "" {
		return namePart + "/"
	}
	return parent + "/" + namePart + "/"
}

// librarySnapshotFlight 是一次正在进行的快照构建。多个并发请求共享同一次全表扫描/
// 目录遍历；构建在独立于请求的 goroutine 中运行，客户端超时/断开不会中止它，下一次
// 请求（或重试）可以直接复用构建结果，而不是从零重新扫描。
type librarySnapshotFlight struct {
	// startGen 是发起构建时观察到的缓存代数；请求方观察到的最小代数 <= startGen 时
	// 才能共享该构建结果，保证读到自己到达前已提交的写入。
	startGen uint64
	done     chan struct{}
	snap     *librarySnapshot
	err      error
}

// librarySnapshot 返回当前快照；失效（代数变化）时同步重建，仅 TTL 到期（数据库未变）
// 时立即返回当前快照并在后台异步刷新孤儿文件与快照，避免浏览器关闭一段时间后再打开媒体归档
// 同步阻塞在全表扫描与目录遍历上。同一时刻只运行一次重建，并发调用方共享同一份结果。
func (s *Store) librarySnapshot(ctx context.Context) (*librarySnapshot, error) {
	s.invalidateStaleLibraryDownloadsCache()
	needGen := s.libraryCacheGen.Load()
	for {
		if snap, ttlExpired := s.peekLibrarySnapshotState(needGen); snap != nil {
			if ttlExpired {
				s.triggerBackgroundLibraryRefresh()
			}
			return snap, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		flight := s.joinOrStartLibrarySnapshotFlight(ctx, needGen)
		select {
		case <-flight.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if flight.err != nil {
			return nil, flight.err
		}
		if flight.startGen >= needGen {
			return flight.snap, nil
		}
		// 共享到的构建在本次读取要求之前就已开始，可能看不到期间已提交的写入；
		// 等它结束后循环再发起一次新构建。
	}
}

func (s *Store) triggerBackgroundLibraryRefresh() {
	s.libraryFlightMu.Lock()
	if s.libraryFlight != nil {
		s.libraryFlightMu.Unlock()
		return
	}
	bgCtx := s.bgCtx
	if bgCtx == nil {
		bgCtx = context.Background()
	}
	if bgCtx.Err() != nil {
		s.libraryFlightMu.Unlock()
		return
	}
	f := &librarySnapshotFlight{startGen: s.libraryCacheGen.Load(), done: make(chan struct{})}
	s.libraryFlight = f
	s.bgWG.Add(1)
	s.libraryFlightMu.Unlock()
	go func() {
		defer s.bgWG.Done()
		s.runLibrarySnapshotFlight(bgCtx, f)
	}()
}

func (s *Store) joinOrStartLibrarySnapshotFlight(ctx context.Context, needGen uint64) *librarySnapshotFlight {
	s.libraryFlightMu.Lock()
	if f := s.libraryFlight; f != nil {
		// 进行中的构建若早于本次读取（startGen < needGen），仍先等它结束，
		// 由调用方循环判断是否发起新构建；不并行启动第二个全量扫描。
		s.libraryFlightMu.Unlock()
		return f
	}
	f := &librarySnapshotFlight{startGen: s.libraryCacheGen.Load(), done: make(chan struct{})}
	s.libraryFlight = f
	s.libraryFlightMu.Unlock()
	// 构建不绑定单个请求的取消/超时：客户端断开后扫描继续，结果仍会被缓存。
	go s.runLibrarySnapshotFlight(context.WithoutCancel(ctx), f)
	return f
}

func (s *Store) runLibrarySnapshotFlight(ctx context.Context, f *librarySnapshotFlight) {
	s.libraryBuildMu.Lock()
	defer func() {
		s.libraryBuildMu.Unlock()
		s.libraryFlightMu.Lock()
		if s.libraryFlight == f {
			s.libraryFlight = nil
		}
		s.libraryFlightMu.Unlock()
		close(f.done)
	}()
	defer func() {
		if r := recover(); r != nil {
			f.err = fmt.Errorf("library snapshot build panic: %v", r)
		}
	}()
	f.snap, f.err = s.rebuildLibrarySnapshot(ctx)
}

func (s *Store) rebuildLibrarySnapshot(ctx context.Context) (*librarySnapshot, error) {
	if hook := s.libraryBuildHook; hook != nil {
		hook()
	}
	s.invalidateStaleLibraryDownloadsCache()
	if snap := s.peekLibrarySnapshot(s.libraryCacheGen.Load()); snap != nil {
		return snap, nil
	}
	s.librarySnapMu.Lock()
	base := s.librarySnap
	if base != nil && (time.Since(base.at) >= libraryDownloadsCacheTTL || s.libraryMinChangedID <= base.maxDownloadID) {
		base = nil
	}
	gen := s.libraryCacheGen.Load()
	s.librarySnap = base
	s.libraryMinChangedID = 0
	s.librarySnapMu.Unlock()
	snap, err := s.buildLibrarySnapshot(ctx, gen, base)
	if err != nil {
		return nil, err
	}
	s.libraryLikelyTruncated.Store(snap.entriesTruncated)
	s.librarySnapMu.Lock()
	// 构建期间追加的下载使 gen 过期，快照仅用作下次增量读取的起点。
	// 若写入与刚扫描的范围重叠，保留更早的 base，下次重读整个增量。
	if !s.libraryStale.Load() && (s.libraryCacheGen.Load() == gen || s.libraryMinChangedID > snap.maxDownloadID) {
		s.librarySnap = snap
	}
	s.librarySnapMu.Unlock()
	return snap, nil
}

func (s *Store) peekLibrarySnapshotState(gen uint64) (*librarySnapshot, bool) {
	if s.libraryStale.Load() {
		return nil, false
	}
	s.librarySnapMu.RLock()
	defer s.librarySnapMu.RUnlock()
	snap := s.librarySnap
	if snap == nil || snap.gen != gen {
		return nil, false
	}
	return snap, time.Since(snap.at) >= libraryDownloadsCacheTTL
}

func (s *Store) peekLibrarySnapshot(gen uint64) *librarySnapshot {
	snap, ttlExpired := s.peekLibrarySnapshotState(gen)
	if snap == nil || ttlExpired {
		return nil
	}
	return snap
}

const libraryDownloadsSQL = `
SELECT d.id, d.job_id, d.tweet_id, d.media_url, d.preview_url, d.file_path, d.bytes,
	d.created_at, d.media_key, d.content_hash, d.starred,
	COALESCE(t.screen_name, '') AS user_screen_name, COALESCE(t.author_name, '') AS user_name,
	CASE WHEN t.published_at IS NULL OR t.published_at = '' OR t.published_at LIKE '0001-%' THEN d.created_at ELSE t.published_at END AS published_at
FROM downloads d
LEFT JOIN tweets t ON t.id = d.tweet_id`

// libraryDownloadsCompactSQL 供超限大库（> librarySnapshotMaxEntries）全量/增量扫描使用：
// 跳过 media_url / preview_url / media_key / content_hash 等大字符串列，显著降低 I/O 与堆分配。
const libraryDownloadsCompactSQL = `
SELECT d.id, d.tweet_id, d.file_path, d.bytes, d.created_at,
	COALESCE(t.screen_name, '') AS user_screen_name, COALESCE(t.author_name, '') AS user_name,
	CASE WHEN t.published_at IS NULL OR t.published_at = '' OR t.published_at LIKE '0001-%' THEN d.created_at ELSE t.published_at END AS published_at
FROM downloads d
LEFT JOIN tweets t ON t.id = d.tweet_id`

type compactSnapEntry struct {
	id             int64
	tweetID        string
	publishedAt    time.Time
	filePath       string
	bytes          int64
	createdAt      time.Time
	userScreenName string
	userName       string
}

func compactSnapBetter(a, b compactSnapEntry) bool {
	if !a.createdAt.Equal(b.createdAt) {
		return a.createdAt.After(b.createdAt)
	}
	if a.id != b.id {
		return a.id > b.id
	}
	return a.filePath < b.filePath
}

func compactEntryToSortRecord(c compactSnapEntry) DownloadRecord {
	return DownloadRecord{
		ID:          c.id,
		TweetID:     c.tweetID,
		PublishedAt: c.publishedAt,
		CreatedAt:   c.createdAt,
		FilePath:    c.filePath,
	}
}

func cleanAbsPath(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), true
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	return filepath.Clean(abs), true
}

// tryIncrementalTruncatedSnapshot 尝试对超限大库快照执行 O(Δ) 增量追加，避免每次新下载几张媒体就
// 重新全表扫描数十万行 downloads。仅当新增记录无历史路径冲突、不覆盖孤儿文件且均排在当前最新记录
// 之前时采用增量合并；其余情况返回 ok=false，由调用方安全回退到轻量 SQL 全量重建。
func (s *Store) tryIncrementalTruncatedSnapshot(ctx context.Context, gen uint64, base *librarySnapshot) (*librarySnapshot, bool, error) {
	const maxIncrementalRows = 5000
	rows, err := s.reader().QueryContext(ctx, libraryDownloadsCompactSQL+` WHERE d.id > ?`, base.maxDownloadID)
	if err != nil {
		return nil, false, err
	}
	maxID := base.maxDownloadID
	byKey := make(map[string]int, 64)
	added := make([]compactSnapEntry, 0, 64)
	maxBytesByPath := map[string]int64{}
	tooMany := false
	for rows.Next() {
		var c compactSnapEntry
		if err := rows.Scan(
			&c.id, &c.tweetID, &c.filePath, &c.bytes, &c.createdAt,
			&c.userScreenName, &c.userName, &c.publishedAt,
		); err != nil {
			rows.Close()
			return nil, false, err
		}
		if c.id > maxID {
			maxID = c.id
		}
		key := c.filePath
		if key == "" {
			key = "record:" + strconv.FormatInt(c.id, 10)
		}
		if idx, exists := byKey[key]; exists {
			if c.filePath != "" {
				prev := maxBytesByPath[key]
				if prev == 0 {
					prev = added[idx].bytes
				}
				maxBytesByPath[key] = max(prev, c.bytes)
			}
			if compactSnapBetter(c, added[idx]) {
				added[idx] = c
			}
			continue
		}
		if len(added) >= maxIncrementalRows {
			tooMany = true
			break
		}
		byKey[key] = len(added)
		added = append(added, c)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return nil, false, rowsErr
	}
	if tooMany {
		return nil, false, nil
	}
	if len(added) == 0 {
		clone := *base
		clone.gen = gen
		clone.maxDownloadID = maxID
		return &clone, true, nil
	}

	// 检查排序边界与孤儿/历史路径冲突。
	orphanPaths := make(map[string]struct{}, len(base.orphans))
	for _, o := range base.orphans {
		if cleaned, ok := cleanAbsPath(o.FilePath); ok {
			orphanPaths[libraryMatchPath(cleaned)] = struct{}{}
		}
	}
	uniquePaths := make([]string, 0, len(added))
	for i := range added {
		c := &added[i]
		if base.topPublishedKey != nil && !libraryEntryLess(compactEntryToSortRecord(*c), *base.topPublishedKey, "published_desc") {
			return nil, false, nil
		}
		if c.filePath != "" {
			if len(orphanPaths) > 0 {
				if cleaned, ok := cleanAbsPath(c.filePath); ok {
					if _, hit := orphanPaths[libraryMatchPath(cleaned)]; hit {
						return nil, false, nil
					}
				}
			}
			uniquePaths = append(uniquePaths, c.filePath)
		}
	}
	// 利用 idx_downloads_file_path 分块检查新增路径是否已存在于历史记录中。
	const pathChunkSize = 500
	for start := 0; start < len(uniquePaths); start += pathChunkSize {
		chunk := uniquePaths[start:min(start+pathChunkSize, len(uniquePaths))]
		args := make([]any, 1+len(chunk))
		args[0] = base.maxDownloadID
		for i, p := range chunk {
			args[i+1] = p
		}
		var exists bool
		if err := s.reader().GetContext(ctx, &exists,
			`SELECT EXISTS(SELECT 1 FROM downloads WHERE id <= ? AND file_path IN (`+sqlPlaceholders(len(chunk))+`))`,
			args...); err != nil {
			return nil, false, err
		}
		if exists {
			return nil, false, nil
		}
	}

	sort.Slice(added, func(i, j int) bool {
		a, b := &added[i], &added[j]
		if !a.publishedAt.Equal(b.publishedAt) {
			return a.publishedAt.After(b.publishedAt)
		}
		if a.tweetID != b.tweetID {
			return a.tweetID > b.tweetID
		}
		return compactSnapBetter(*a, *b)
	})

	snap := &librarySnapshot{
		gen:              gen,
		at:               base.at,
		maxDownloadID:    maxID,
		entriesTruncated: true,
		prefixes:         base.prefixes,
		prefixIndex:      base.prefixIndex,
		orphans:          base.orphans,
		unknownEntries:   base.unknownEntries,
		counts:           base.counts,
		storageByKind:    maps.Clone(base.storageByKind),
		userAggregates:   make(map[string]*libraryUserAggregate, len(base.userAggregates)+len(added)),
	}
	if snap.storageByKind == nil {
		snap.storageByKind = make(map[string]KindStat, 4)
	}
	for k, agg := range base.userAggregates {
		copied := *agg
		snap.userAggregates[k] = &copied
	}
	userByScreen := make(map[string]LibraryUserOption, len(base.users)+len(added))
	for _, u := range base.users {
		userByScreen[strings.ToLower(u.Value)] = u
	}
	usersDirty := false
	addUser := func(screen, name string) {
		if screen == "" {
			return
		}
		value := screen
		if value == libraryKindAll || value == libraryUserUnknown {
			value = "@" + value
		}
		key := strings.ToLower(value)
		if _, exists := userByScreen[key]; exists {
			return
		}
		label := name
		if label == "" {
			label = screen
		}
		userByScreen[key] = LibraryUserOption{Value: value, Label: label + " (@" + screen + ")"}
		usersDirty = true
	}

	newIDs := make([]int64, len(added))
	for i := range added {
		c := &added[i]
		newIDs[i] = c.id
		snap.counts.all++
		switch libraryCategory(c.filePath) {
		case libraryKindImages:
			snap.counts.images++
		case libraryKindVideos:
			snap.counts.videos++
		case libraryKindGifs:
			snap.counts.gifs++
		}
		userScreen, userName := c.userScreenName, c.userName
		if userScreen != "" {
			addUser(userScreen, userName)
		} else if prefix, ok := snap.matchUser(c.filePath); ok {
			userScreen = prefix.screen
			userName = prefix.name
			addUser(prefix.screen, prefix.name)
		} else {
			if snap.unknownEntries == 0 {
				usersDirty = true
			}
			snap.unknownEntries++
		}
		if userScreen != "" {
			key := strings.ToLower(userScreen)
			agg := snap.userAggregates[key]
			if agg == nil {
				agg = &libraryUserAggregate{screenName: userScreen}
				snap.userAggregates[key] = agg
			}
			agg.mediaCount++
			agg.totalBytes += c.bytes
			if c.createdAt.After(agg.latestAt) {
				agg.latestAt = c.createdAt
			}
			if agg.displayName == "" {
				agg.displayName = userName
			}
		}
		if c.filePath != "" {
			kind := classifyLibraryKind(c.filePath)
			ks := snap.storageByKind[kind]
			ks.Count++
			size := c.bytes
			if maxB, ok := maxBytesByPath[c.filePath]; ok && maxB > size {
				size = maxB
			}
			ks.Bytes += size
			snap.storageByKind[kind] = ks
		}
	}

	snap.publishedIDs = make([]int64, 0, len(newIDs)+len(base.publishedIDs))
	snap.publishedIDs = append(snap.publishedIDs, newIDs...)
	snap.publishedIDs = append(snap.publishedIDs, base.publishedIDs...)
	topRec := compactEntryToSortRecord(added[0])
	snap.topPublishedKey = &topRec

	if !usersDirty {
		snap.users = base.users
	} else {
		if snap.unknownEntries > 0 {
			userByScreen[libraryUserUnknown] = LibraryUserOption{Value: libraryUserUnknown, Label: "未识别用户"}
		}
		snap.users = make([]LibraryUserOption, 0, len(userByScreen))
		for _, u := range userByScreen {
			snap.users = append(snap.users, u)
		}
		sort.Slice(snap.users, func(i, j int) bool { return snap.users[i].Label < snap.users[j].Label })
	}
	return snap, true, nil
}

func (s *Store) buildLibrarySnapshot(ctx context.Context, gen uint64, base *librarySnapshot) (*librarySnapshot, error) {
	if base != nil && base.entriesTruncated {
		if incSnap, ok, err := s.tryIncrementalTruncatedSnapshot(ctx, gen, base); err != nil {
			return nil, err
		} else if ok {
			return incSnap, nil
		}
		base = nil
	}
	snap := &librarySnapshot{
		gen:            gen,
		at:             time.Now(),
		prefixIndex:    map[string]int{},
		userAggregates: map[string]*libraryUserAggregate{},
	}
	type entityRow struct {
		ScreenName string `db:"screen_name"`
		UserName   string `db:"user_name"`
		ParentDir  string `db:"parent_dir"`
		EntityName string `db:"entity_name"`
	}
	entities := []entityRow{}
	if err := s.reader().SelectContext(ctx, &entities, `
SELECT COALESCE(u.screen_name, '') AS screen_name, COALESCE(u.name, '') AS user_name,
	ue.parent_dir AS parent_dir, ue.name AS entity_name
FROM user_entities ue JOIN users u ON u.id = ue.user_id
ORDER BY ue.id`); err != nil {
		return nil, err
	}
	userByScreen := make(map[string]LibraryUserOption, len(entities))
	addUser := func(screen, name string) {
		if screen == "" {
			return
		}
		value := screen
		if value == libraryKindAll || value == libraryUserUnknown {
			value = "@" + value
		}
		key := strings.ToLower(value)
		if _, exists := userByScreen[key]; exists {
			return
		}
		label := name
		if label == "" {
			label = screen
		}
		userByScreen[key] = LibraryUserOption{Value: value, Label: label + " (@" + screen + ")"}
	}
	addUserAggregate := func(item DownloadRecord) {
		if item.UserScreenName == "" {
			return
		}
		key := strings.ToLower(item.UserScreenName)
		agg := snap.userAggregates[key]
		if agg == nil {
			agg = &libraryUserAggregate{screenName: item.UserScreenName}
			snap.userAggregates[key] = agg
		}
		agg.mediaCount++
		agg.totalBytes += item.Bytes
		if item.CreatedAt.After(agg.latestAt) {
			agg.latestAt = item.CreatedAt
		}
		if agg.displayName == "" {
			agg.displayName = item.UserName
		}
	}
	for _, entity := range entities {
		prefix := libraryEntityPrefix{
			prefix: libraryEntityPrefixPath(entity.ParentDir, entity.EntityName),
			screen: entity.ScreenName,
			name:   entity.UserName,
		}
		if prefix.prefix == "" || prefix.screen == "" {
			continue
		}
		if _, exists := snap.prefixIndex[prefix.prefix]; !exists {
			snap.prefixIndex[prefix.prefix] = len(snap.prefixes)
			snap.prefixes = append(snap.prefixes, prefix)
		}
		addUser(entity.ScreenName, entity.UserName)
	}

	// 单次顺序扫描 downloads LEFT JOIN tweets，读取归属与发布时间，
	// 在 Go 侧完成按 file_path 去重与排序，免去 SQLite 两次 TEMP B-TREE 与逐行 strftime。
	// 若已知库体量超限（entriesTruncated），直接走轻量 8 列 SQL，省去读取大字符串列与转换。
	var deduped []DownloadRecord
	var compact []compactSnapEntry
	var byKey map[string]int
	entryKey := func(item *DownloadRecord) string {
		if item.FilePath == "" {
			return "record:" + strconv.FormatInt(item.ID, 10)
		}
		return item.FilePath
	}

	usedCompactFastPath := false
	if base == nil && s.libraryLikelyTruncated.Load() {
		rows, err := s.reader().QueryContext(ctx, libraryDownloadsCompactSQL)
		if err != nil {
			return nil, err
		}
		byKey = make(map[string]int, librarySnapshotMaxEntries+1024)
		compact = make([]compactSnapEntry, 0, librarySnapshotMaxEntries+1024)
		for rows.Next() {
			var cItem compactSnapEntry
			if err := rows.Scan(
				&cItem.id, &cItem.tweetID, &cItem.filePath, &cItem.bytes, &cItem.createdAt,
				&cItem.userScreenName, &cItem.userName, &cItem.publishedAt,
			); err != nil {
				rows.Close()
				return nil, err
			}
			snap.maxDownloadID = max(snap.maxDownloadID, cItem.id)
			key := cItem.filePath
			if key == "" {
				key = "record:" + strconv.FormatInt(cItem.id, 10)
			}
			if idx, exists := byKey[key]; exists {
				if cItem.filePath != "" {
					if snap.duplicateBytes == nil {
						snap.duplicateBytes = make(map[string]int64)
					}
					previous, seen := snap.duplicateBytes[key]
					if !seen {
						previous = compact[idx].bytes
					}
					snap.duplicateBytes[key] = max(previous, cItem.bytes)
				}
				if compactSnapBetter(cItem, compact[idx]) {
					compact[idx] = cItem
				}
			} else {
				byKey[key] = len(compact)
				compact = append(compact, cItem)
			}
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
		if len(compact) > librarySnapshotMaxEntries {
			snap.entriesTruncated = true
			usedCompactFastPath = true
		} else {
			// 大量删除后去重条目数跌回阈值以内，回退到标准全量扫描以构建完整 entries 缓存。
			s.libraryLikelyTruncated.Store(false)
			snap.maxDownloadID = 0
			snap.duplicateBytes = nil
			compact = nil
			byKey = nil
		}
	}

	if !usedCompactFastPath {
		query := libraryDownloadsSQL
		var args []any
		capacity := 1024
		if base != nil {
			snap.at = base.at // 持续追加也不延长全量刷新期限
			snap.maxDownloadID = base.maxDownloadID
			query += " WHERE d.id > ?"
			args = append(args, base.maxDownloadID)
			capacity += len(base.entries)
		}
		rows, err := s.reader().QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		byKey = make(map[string]int, capacity)
		deduped = make([]DownloadRecord, 0, capacity)
		if base != nil {
			snap.duplicateBytes = maps.Clone(base.duplicateBytes)
			for _, idx := range base.entryOrder {
				byKey[entryKey(&base.entries[idx])] = len(deduped)
				deduped = append(deduped, base.entries[idx])
			}
		}
		for rows.Next() {
			var item DownloadRecord
			if err := rows.Scan(
				&item.ID, &item.JobID, &item.TweetID, &item.MediaURL, &item.PreviewURL,
				&item.FilePath, &item.Bytes, &item.CreatedAt, &item.MediaKey,
				&item.ContentHash, &item.Starred, &item.UserScreenName, &item.UserName, &item.PublishedAt,
			); err != nil {
				rows.Close()
				return nil, err
			}
			snap.maxDownloadID = max(snap.maxDownloadID, item.ID)
			key := entryKey(&item)
			idx, exists := byKey[key]
			if exists && item.FilePath != "" {
				if snap.duplicateBytes == nil {
					snap.duplicateBytes = make(map[string]int64)
				}
				previous, seen := snap.duplicateBytes[key]
				if !seen {
					if snap.entriesTruncated {
						previous = compact[idx].bytes
					} else {
						previous = deduped[idx].Bytes
					}
				}
				snap.duplicateBytes[key] = max(previous, item.Bytes)
			}
			if !snap.entriesTruncated {
				if exists {
					if libraryEntryLess(item, deduped[idx], "date_desc") {
						deduped[idx] = item
					}
				} else if len(deduped) >= librarySnapshotMaxEntries {
					// 超过快照缓存阈值后立即停止向 deduped 追加完整记录并转为紧凑摘要，
					// 避免在超大媒体库中把数十万条完整 DownloadRecord（含 URL/哈希等）全部堆入内存。
					snap.entriesTruncated = true
					compact = make([]compactSnapEntry, len(deduped), len(deduped)+1)
					for i := range deduped {
						compact[i] = compactSnapEntry{
							id:             deduped[i].ID,
							tweetID:        deduped[i].TweetID,
							publishedAt:    deduped[i].PublishedAt,
							filePath:       deduped[i].FilePath,
							bytes:          deduped[i].Bytes,
							createdAt:      deduped[i].CreatedAt,
							userScreenName: deduped[i].UserScreenName,
							userName:       deduped[i].UserName,
						}
					}
					deduped = nil
					byKey[key] = len(compact)
					compact = append(compact, compactSnapEntry{
						id:             item.ID,
						tweetID:        item.TweetID,
						publishedAt:    item.PublishedAt,
						filePath:       item.FilePath,
						bytes:          item.Bytes,
						createdAt:      item.CreatedAt,
						userScreenName: item.UserScreenName,
						userName:       item.UserName,
					})
				} else {
					byKey[key] = len(deduped)
					deduped = append(deduped, item)
				}
			} else {
				cItem := compactSnapEntry{
					id:             item.ID,
					tweetID:        item.TweetID,
					publishedAt:    item.PublishedAt,
					filePath:       item.FilePath,
					bytes:          item.Bytes,
					createdAt:      item.CreatedAt,
					userScreenName: item.UserScreenName,
					userName:       item.UserName,
				}
				if exists {
					if compactSnapBetter(cItem, compact[idx]) {
						compact[idx] = cItem
					}
				} else {
					byKey[key] = len(compact)
					compact = append(compact, cItem)
				}
			}
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
	}

	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	needOrphanCheck := false
	var downloadRoot string
	if cfg.StorageType == config.StorageLocal && strings.TrimSpace(cfg.DownloadDir) != "" {
		root, absErr := filepath.Abs(cfg.DownloadDir)
		if absErr != nil {
			return nil, absErr
		}
		downloadRoot = root
		if cachedOrphans, ok := s.peekOrphanDiskFiles(root); !ok || len(cachedOrphans) > 0 {
			needOrphanCheck = true
		}
	}

	entryCount := len(deduped)
	if snap.entriesTruncated {
		entryCount = len(compact)
	}
	var known map[string]struct{}
	if needOrphanCheck {
		known = make(map[string]struct{}, entryCount)
	}
	processMeta := func(filePath string, bytes int64, createdAt time.Time, userScreen, userName string) (string, string) {
		if needOrphanCheck {
			if cleaned, ok := cleanAbsPath(filePath); ok {
				known[cleaned] = struct{}{}
			}
		}
		snap.counts.all++
		switch libraryCategory(filePath) {
		case libraryKindImages:
			snap.counts.images++
		case libraryKindVideos:
			snap.counts.videos++
		case libraryKindGifs:
			snap.counts.gifs++
		}
		if userScreen != "" {
			addUser(userScreen, userName)
		} else if prefix, ok := snap.matchUser(filePath); ok {
			userScreen = prefix.screen
			userName = prefix.name
			addUser(prefix.screen, prefix.name)
		} else {
			snap.unknownEntries++
		}
		addUserAggregate(DownloadRecord{
			Bytes:          bytes,
			CreatedAt:      createdAt,
			UserScreenName: userScreen,
			UserName:       userName,
		})
		return userScreen, userName
	}
	if !snap.entriesTruncated {
		for i := range deduped {
			item := &deduped[i]
			item.UserScreenName, item.UserName = processMeta(item.FilePath, item.Bytes, item.CreatedAt, item.UserScreenName, item.UserName)
		}
		sort.Slice(deduped, func(i, j int) bool { return libraryEntryLess(deduped[i], deduped[j], "published_desc") })
		snap.entries = deduped
		snap.entryOrder = make([]int, len(deduped))
		for i := range deduped {
			snap.entryOrder[byKey[entryKey(&deduped[i])]] = i
		}
	} else {
		snap.storageByKind = make(map[string]KindStat, 4)
		for i := range compact {
			c := &compact[i]
			processMeta(c.filePath, c.bytes, c.createdAt, c.userScreenName, c.userName)
			if c.filePath != "" {
				kind := classifyLibraryKind(c.filePath)
				ks := snap.storageByKind[kind]
				ks.Count++
				size, duplicate := snap.duplicateBytes[c.filePath]
				if !duplicate {
					size = c.bytes
				}
				ks.Bytes += size
				snap.storageByKind[kind] = ks
			}
		}
		snap.duplicateBytes = nil
	}

	if needOrphanCheck {
		var pathVariants map[string][]string
		getPathVariants := func() map[string][]string {
			if pathVariants != nil {
				return pathVariants
			}
			pathVariants = make(map[string][]string, len(known))
			for cleaned := range known {
				key := libraryMatchPath(cleaned)
				pathVariants[key] = append(pathVariants[key], cleaned)
			}
			return pathVariants
		}
		orphanFiles, err := s.cachedOrphanDiskFiles(ctx, downloadRoot, known, getPathVariants)
		if err != nil {
			return nil, err
		}
		for _, f := range orphanFiles {
			if _, recorded := known[f.filePath]; recorded {
				continue
			}
			if variants := getPathVariants()[libraryMatchPath(f.filePath)]; len(variants) > 0 {
				if info, statErr := os.Stat(f.filePath); statErr == nil {
					same := false
					for _, recorded := range variants {
						if recordedInfo, err := os.Stat(recorded); err == nil && os.SameFile(info, recordedInfo) {
							same = true
							break
						}
					}
					if same {
						continue
					}
				}
			}
			item := DownloadRecord{
				FilePath:  f.filePath,
				Bytes:     f.bytes,
				CreatedAt: f.modTime,
			}
			if prefix, ok := snap.matchUser(f.filePath); ok {
				item.UserScreenName = prefix.screen
				item.UserName = prefix.name
			} else {
				snap.unknownEntries++
			}
			addUserAggregate(item)
			snap.orphans = append(snap.orphans, item)
			snap.counts.all++
			switch libraryCategory(f.filePath) {
			case libraryKindImages:
				snap.counts.images++
			case libraryKindVideos:
				snap.counts.videos++
			case libraryKindGifs:
				snap.counts.gifs++
			}
		}
	}
	sort.SliceStable(snap.orphans, func(i, j int) bool {
		return libraryEntryLess(snap.orphans[i], snap.orphans[j], "published_desc")
	})
	if snap.entriesTruncated {
		// 仅在快照构建时排序并合并孤儿文件，不长期保留路径和排序字段。
		sort.Slice(compact, func(i, j int) bool {
			a, b := &compact[i], &compact[j]
			if !a.publishedAt.Equal(b.publishedAt) {
				return a.publishedAt.After(b.publishedAt)
			}
			if a.tweetID != b.tweetID {
				return a.tweetID > b.tweetID
			}
			return compactSnapBetter(*a, *b)
		})
		snap.publishedIDs = make([]int64, 0, len(compact)+len(snap.orphans))
		orphan := 0
		for i := range compact {
			item := compactEntryToSortRecord(compact[i])
			for orphan < len(snap.orphans) && libraryEntryLess(snap.orphans[orphan], item, "published_desc") {
				if snap.topPublishedKey == nil {
					top := snap.orphans[orphan]
					snap.topPublishedKey = &top
				}
				snap.publishedIDs = append(snap.publishedIDs, -int64(orphan+1))
				orphan++
			}
			if snap.topPublishedKey == nil {
				top := item
				snap.topPublishedKey = &top
			}
			snap.publishedIDs = append(snap.publishedIDs, compact[i].id)
		}
		for ; orphan < len(snap.orphans); orphan++ {
			if snap.topPublishedKey == nil {
				top := snap.orphans[orphan]
				snap.topPublishedKey = &top
			}
			snap.publishedIDs = append(snap.publishedIDs, -int64(orphan+1))
		}
	}
	if snap.unknownEntries > 0 {
		userByScreen[libraryUserUnknown] = LibraryUserOption{Value: libraryUserUnknown, Label: "未识别用户"}
	}
	snap.users = make([]LibraryUserOption, 0, len(userByScreen))
	for _, user := range userByScreen {
		snap.users = append(snap.users, user)
	}
	sort.Slice(snap.users, func(i, j int) bool { return snap.users[i].Label < snap.users[j].Label })
	return snap, nil
}

func (s *Store) peekOrphanDiskFiles(root string) ([]orphanDiskFile, bool) {
	s.orphanCacheMu.RLock()
	defer s.orphanCacheMu.RUnlock()
	if s.orphanCacheOK && s.orphanCacheRoot == root && time.Since(s.orphanCacheAt) < orphanFilesCacheTTL {
		return s.orphanCacheFiles, true
	}
	return nil, false
}

// cachedOrphanDiskFiles 缓存下载根目录的孤儿媒体文件列表（默认 30 分钟 TTL，仅在删除、
// 改目录等全量失效时清空），使后台持续下载触发的快照重建免于每次重走机械硬盘 WalkDir。
func (s *Store) cachedOrphanDiskFiles(ctx context.Context, root string, known map[string]struct{}, getPathVariants func() map[string][]string) ([]orphanDiskFile, error) {
	if cached, ok := s.peekOrphanDiskFiles(root); ok {
		return cached, nil
	}

	files := []orphanDiskFile{}
	walkErr := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		if !IsLibraryMediaPath(path) {
			return nil
		}
		cleaned := filepath.Clean(path)
		if _, recorded := known[cleaned]; recorded {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil
		}
		for _, recorded := range getPathVariants()[libraryMatchPath(cleaned)] {
			if recordedInfo, err := os.Stat(recorded); err == nil && os.SameFile(info, recordedInfo) {
				return nil
			}
		}
		files = append(files, orphanDiskFile{
			filePath: cleaned,
			bytes:    info.Size(),
			modTime:  info.ModTime().UTC(),
		})
		return nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	_ = walkErr // 根目录不存在/不可读沿用旧行为：忽略，返回已收集结果。

	s.orphanCacheMu.Lock()
	s.orphanCacheRoot = root
	s.orphanCacheFiles = files
	s.orphanCacheAt = time.Now()
	s.orphanCacheOK = true
	s.orphanCacheMu.Unlock()
	return files, nil
}
