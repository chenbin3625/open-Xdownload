package storage

import (
	"context"
	"fmt"
	"maps"
	"math"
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
// cached in full. Larger libraries paginate by ID and use SQL for filtering
// and other sort orders.
// Defined as a package variable so unit tests can exercise the SQL fallback path
// without inserting 100,000+ rows.
var librarySnapshotMaxEntries = MaxLibraryDownloadsLimit

// 超出这个上限时只保留分页 ID 与聚合结果，限制增量基线占用的常驻内存。
const librarySnapshotMaxCompactEntries = 2 * MaxLibraryDownloadsLimit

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
}

// LibraryPageOptions 是分页请求参数。
type LibraryPageOptions struct {
	Page      int
	PageSize  int
	Filter    LibraryFilter
	Sort      string
	OmitUsers bool
	Initial   bool // 允许默认首页在快照就绪前先返回近期归档记录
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
	Partial    bool                `json:"partial,omitempty"` // 完整计数与磁盘孤儿文件由常规分页请求返回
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

type compactLibraryEntry struct {
	id             int64
	tweetID        string
	publishedAt    time.Time
	filePath       string
	bytes          int64
	maxBytes       int64 // 同一路径的历史最大值，用于存储统计。
	createdAt      time.Time
	userScreenName string
	userName       string
}

func (entry *compactLibraryEntry) merge(other compactLibraryEntry) bool {
	maxBytes := max(entry.maxBytes, other.maxBytes)
	replace := other.createdAt.After(entry.createdAt) || (other.createdAt.Equal(entry.createdAt) && other.id > entry.id)
	if replace {
		*entry = other
	}
	entry.maxBytes = maxBytes
	return replace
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
	publishedIDs     []int64               // 超限快照的默认排序。正数为下载 ID，负数为 -(孤儿文件下标+1)。
	compactEntries   []compactLibraryEntry // 超限后的增量基线，按路径首次出现的顺序保留去重胜者。
	compactOrder     []int                 // 按发布时间排序的 compactEntries 下标。
	storageByKind    map[string]KindStat
	duplicateBytes   map[string]int64 // 仅重复路径保存历史最大值，供增量快照超过上限时统计。
	sortMu           sync.Mutex
	sortedIdx        map[string][]int            // 按非默认排序延迟缓存的下标序列
	sortedOrphans    map[string][]DownloadRecord // 按非默认排序延迟缓存的孤儿记录
	orphans          []DownloadRecord            // 无下载记录的磁盘媒体文件，按 CreatedAt 降序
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

func (snap *librarySnapshot) sortedOrphanRecords(order string) []DownloadRecord {
	if order == "published_desc" || len(snap.orphans) <= 1 {
		return snap.orphans
	}
	snap.sortMu.Lock()
	defer snap.sortMu.Unlock()
	if cached, ok := snap.sortedOrphans[order]; ok {
		return cached
	}
	sorted := append([]DownloadRecord(nil), snap.orphans...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return libraryEntryLess(sorted[i], sorted[j], order)
	})
	if snap.sortedOrphans == nil {
		snap.sortedOrphans = make(map[string][]DownloadRecord, 3)
	}
	snap.sortedOrphans[order] = sorted
	return sorted
}

func isLibraryFilterEmpty(filter LibraryFilter) bool {
	return filter.Kind == libraryKindAll &&
		filter.User == libraryKindAll &&
		filter.Search == "" &&
		filter.From.IsZero() &&
		filter.To.IsZero() &&
		filter.MinBytes == nil &&
		filter.MaxBytes == nil &&
		filter.Starred == nil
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
	if opts.Initial && page == 1 && order == "published_desc" && isLibraryFilterEmpty(filter) {
		s.invalidateStaleLibraryDownloadsCache()
		if snap, _ := s.peekLibrarySnapshotState(s.libraryCacheGen.Load()); snap == nil && !s.hasLegacyDownloadCreatedAt(ctx) {
			return s.listInitialLibraryDownloads(ctx, pageSize)
		}
	}
	snap, err := s.librarySnapshot(ctx)
	if err != nil {
		return LibraryPage{}, err
	}
	if snap.entriesTruncated {
		return s.listLibraryDownloadsPageSQL(ctx, snap, page, pageSize, filter, order, opts.OmitUsers)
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
			orphans := snap.sortedOrphanRecords(order)
			dbStart := max(0, offset-len(orphans))
			dbLimit := pageSize + min(offset, len(orphans))
			var dbWindow []DownloadRecord
			if order == "published_desc" {
				if dbStart < len(snap.entries) {
					dbWindow = snap.entries[dbStart:min(len(snap.entries), dbStart+dbLimit)]
				}
			} else {
				idx := snap.sortedIndices(order)
				if dbStart < len(idx) {
					end := min(len(idx), dbStart+dbLimit)
					dbWindow = make([]DownloadRecord, end-dbStart)
					for k := dbStart; k < end; k++ {
						dbWindow[k-dbStart] = snap.entries[idx[k]]
					}
				}
			}
			merged = mergeLibraryWindowPage(dbWindow, dbStart, orphans, offset, pageSize, order)
		}
		pageRes := buildLibraryPageResponse(snap, merged, page, pageSize, total, totalPages, false, opts.OmitUsers)
		return pageRes, nil
	}

	// 快照包含全量条目时直接在内存切片上过滤、排序、分页，避免每次翻页重跑全表 SQL。
	// 默认按发布时间倒序，筛选后保持有序，无需再次排序。
	entries := filterLibraryEntries(snap.entries, filter, snap)
	if filter.Starred != nil {
		filtered := entries[:0]
		for _, item := range entries {
			if filter.Starred != nil && item.Starred != *filter.Starred {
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
	if filter.Starred == nil || !*filter.Starred {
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

	var merged []DownloadRecord
	if len(orphans) == 0 {
		if offset < len(dbItems) {
			end := min(offset+pageSize, len(dbItems))
			merged = dbItems[offset:end]
		}
	} else {
		dbStart := max(0, offset-len(orphans))
		dbLimit := pageSize + min(offset, len(orphans))
		var dbWindow []DownloadRecord
		if dbStart < len(dbItems) {
			dbWindow = dbItems[dbStart:min(len(dbItems), dbStart+dbLimit)]
		}
		merged = mergeLibraryWindowPage(dbWindow, dbStart, orphans, offset, pageSize, order)
	}
	pageRes := buildLibraryPageResponse(snap, merged, page, pageSize, total, totalPages, false, opts.OmitUsers)
	return pageRes, nil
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

func (s *Store) listInitialLibraryDownloads(ctx context.Context, pageSize int) (LibraryPage, error) {
	// 沿归档时间索引读取少量近期记录，先显示媒体，再由完整快照提供全库的发布时间排序。
	// 依次读出的每个非空路径只保留最新记录，去重查询使用 file_path 索引。
	const query = `WITH recent AS MATERIALIZED (
		SELECT d.id FROM downloads d INDEXED BY idx_downloads_created_at
		WHERE d.file_path = '' OR NOT EXISTS (
			SELECT 1 FROM downloads newer WHERE newer.file_path = d.file_path
				AND (newer.created_at, newer.id) > (d.created_at, d.id)
		)
		ORDER BY d.created_at DESC, d.id DESC
		LIMIT ?
	)` + libraryDownloadsSQL + ` JOIN recent r ON r.id = d.id`
	items := []DownloadRecord{}
	if err := s.reader().SelectContext(ctx, &items, query, pageSize); err != nil {
		return LibraryPage{}, err
	}
	if err := s.attributeLibraryUsers(ctx, items); err != nil {
		return LibraryPage{}, err
	}
	sort.Slice(items, func(i, j int) bool { return libraryEntryLess(items[i], items[j], "published_desc") })
	result := buildLibraryPageResponse(&librarySnapshot{}, items, 1, pageSize, 0, 0, false, true)
	result.Partial = true
	return result, nil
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
	if filter.Starred == nil || !*filter.Starred {
		orphans = filterLibraryOrphans(snap.orphans, filter)
		if order != "published_desc" {
			sort.SliceStable(orphans, func(i, j int) bool { return libraryEntryLess(orphans[i], orphans[j], order) })
		}
	}

	legacyTS := s.hasLegacyDownloadCreatedAt(ctx)
	hasPrefixes := len(snap.prefixIndex) > 0
	whereClause, args := buildLibraryEntriesWhereSQL(filter, legacyTS, hasPrefixes)
	legacyOrder := legacyTS || ((order == "published_desc" || order == "published_asc") && s.hasLegacyTweetPublishedAt(ctx))
	orderBy := libraryEntriesOrderBySQL(order, legacyOrder)
	baseCTE := libraryEntriesCTESQL(legacyTS)

	hasSubMillisBounds := legacyTS && ((!filter.From.IsZero() && filter.From.Nanosecond()%1_000_000 != 0) ||
		(!filter.To.IsZero() && filter.To.Nanosecond()%1_000_000 != 0))
	needsGoFilter := (filter.User != libraryKindAll && hasPrefixes) || (filter.Search != "" && !isASCIIString(filter.Search)) || hasSubMillisBounds
	if !needsGoFilter {
		// 计数和分页共用已筛选的排序键，下载详情只在选定分页窗口后读取。
		// 先用精确总数钳制页码，有匹配的 DB 条目时，分页窗口至少包含一条。
		query := baseCTE + `, matched AS MATERIALIZED (
	SELECT id, file_path, tweet_id, bytes, created_at, published_at
	FROM ranked WHERE rn = 1` + whereClause + `
), totals AS (
	SELECT COUNT(*) AS db_total, ? AS orphan_count, ? AS page_size, ? AS requested_page FROM matched
), bounds AS (
	SELECT db_total, orphan_count, page_size,
		(min(requested_page, max(1, (db_total + orphan_count + page_size - 1) / page_size)) - 1) * page_size AS page_offset
	FROM totals
), page_ids AS (
	SELECT id FROM matched ORDER BY ` + orderBy + `
	LIMIT (SELECT page_size + min(page_offset, orphan_count) FROM bounds)
	OFFSET (SELECT max(0, page_offset - orphan_count) FROM bounds)
)
SELECT page_items.*, bounds.db_total FROM (` + libraryDownloadsSQL + `
	JOIN page_ids p ON p.id = d.id
) AS page_items CROSS JOIN bounds ORDER BY ` + orderBy
		rows, err := s.reader().QueryxContext(ctx, query, append(args, len(orphans), pageSize, page)...)
		if err != nil {
			return LibraryPage{}, err
		}
		defer rows.Close()
		var dbItems []DownloadRecord
		var row struct {
			DownloadRecord
			DBTotal int `db:"db_total"`
		}
		for rows.Next() {
			if err := rows.StructScan(&row); err != nil {
				return LibraryPage{}, err
			}
			dbItems = append(dbItems, row.DownloadRecord)
		}
		if err := rows.Err(); err != nil {
			return LibraryPage{}, err
		}
		total := row.DBTotal + len(orphans)
		totalPages := max(1, (total+pageSize-1)/pageSize)
		page = min(page, totalPages)
		offset := (page - 1) * pageSize
		dbStart := max(0, offset-len(orphans))
		pageItems := mergeLibraryWindowPage(dbItems, dbStart, orphans, offset, pageSize, order)
		return buildLibraryPageResponse(snap, pageItems, page, pageSize, total, totalPages, false, omitUsers), nil
	}

	// 需要按 user_entities 前缀归属或非 ASCII 关键词过滤时，按目标 SQL 排序流式扫描。
	// 合并窗口之外只保留最后 pageSize 条，供页码越界时取得末页。
	reqOffset := min(page-1, math.MaxInt/pageSize) * pageSize
	dbStart := max(0, reqOffset-len(orphans))
	dbLimit := pageSize + min(reqOffset, len(orphans))
	selectQuery := baseCTE + libraryEntriesSelectColsSQL + whereClause + ` ORDER BY ` + orderBy
	rows, err := s.reader().QueryxContext(ctx, selectQuery, args...)
	if err != nil {
		return LibraryPage{}, err
	}
	defer rows.Close()

	user := ""
	if filter.User != libraryKindAll && filter.User != libraryUserUnknown {
		user = strings.ToLower(strings.TrimPrefix(filter.User, "@"))
	}
	needsUserAttribution := filter.User != libraryKindAll && len(snap.prefixIndex) > 0
	dbTotal := 0
	dbWindow := make([]DownloadRecord, 0, dbLimit)
	var tail []DownloadRecord
	if page > 1 {
		tail = make([]DownloadRecord, pageSize)
	}
	for rows.Next() {
		var item DownloadRecord
		if err := rows.Scan(
			&item.ID, &item.JobID, &item.TweetID, &item.MediaURL, &item.PreviewURL,
			&item.FilePath, &item.Bytes, &item.CreatedAt, &item.MediaKey,
			&item.ContentHash, &item.Starred, &item.UserScreenName, &item.UserName, &item.PublishedAt,
		); err != nil {
			return LibraryPage{}, err
		}
		if needsUserAttribution && item.UserScreenName == "" && item.FilePath != "" {
			if prefix, ok := snap.matchUser(item.FilePath); ok {
				item.UserScreenName = prefix.screen
				item.UserName = prefix.name
			}
		}
		if !matchesLibraryUserAndSearch(item, filter, user) {
			continue
		}
		if dbTotal >= dbStart && len(dbWindow) < dbLimit {
			dbWindow = append(dbWindow, item)
		}
		if len(tail) > 0 {
			tail[dbTotal%pageSize] = item
		}
		dbTotal++
	}
	if err := rows.Err(); err != nil {
		return LibraryPage{}, err
	}
	total := dbTotal + len(orphans)
	totalPages := max(1, (total+pageSize-1)/pageSize)
	actualPage := min(page, totalPages)
	actualOffset := (actualPage - 1) * pageSize
	wantStart := max(0, actualOffset-len(orphans))
	if dbTotal > 0 && wantStart != dbStart {
		// 末页合并窗口的起点最多在数据库末尾前 pageSize 条。
		start := wantStart % pageSize
		firstLen := min(dbTotal-wantStart, pageSize-start)
		dbWindow = append(dbWindow[:0], tail[start:start+firstLen]...)
		dbWindow = append(dbWindow, tail[:dbTotal-wantStart-firstLen]...)
		dbStart = wantStart
	}
	pageItems := mergeLibraryWindowPage(dbWindow, dbStart, orphans, actualOffset, pageSize, order)
	return buildLibraryPageResponse(snap, pageItems, actualPage, pageSize, total, totalPages, false, omitUsers), nil
}

func mergeLibraryWindowPage(dbItems []DownloadRecord, dbStart int, orphans []DownloadRecord, offset, pageSize int, order string) []DownloadRecord {
	if len(dbItems) == 0 {
		if offset >= len(orphans) {
			return nil
		}
		return append([]DownloadRecord(nil), orphans[offset:min(offset+pageSize, len(orphans))]...)
	}
	if len(orphans) == 0 {
		if len(dbItems) > pageSize {
			return dbItems[:pageSize]
		}
		return dbItems
	}
	oBefore := 0
	if offset > len(orphans) {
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

func buildLibraryEntriesWhereSQL(filter LibraryFilter, legacyTS bool, hasPrefixes bool) (string, []any) {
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
	switch filter.User {
	case libraryKindAll:
	case libraryUserUnknown:
		conds = append(conds, `user_screen_name = ''`)
	default:
		lowerUser := strings.ToLower(strings.TrimPrefix(filter.User, "@"))
		if hasPrefixes {
			conds = append(conds, `(lower(user_screen_name) = ? OR user_screen_name = '')`)
		} else {
			conds = append(conds, `lower(user_screen_name) = ?`)
		}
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
	switch {
	case filter.User == "", strings.EqualFold(filter.User, libraryKindAll):
		filter.User = libraryKindAll
	case strings.EqualFold(filter.User, libraryUserUnknown):
		filter.User = libraryUserUnknown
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
	// 拆分为空路径与非空路径两个分支：空路径无需窗口排序，非空路径按
	// file_path + (created_at DESC, id DESC) 直接利用 idx_downloads_file_path_created。
	// 同一路径先取最新记录，再应用关键词等筛选，防止命中被覆盖的旧记录。
	return `
WITH winners AS (
	SELECT id, 1 AS rn
	FROM downloads
	WHERE file_path = ''
	UNION ALL
	SELECT id, ROW_NUMBER() OVER (
		PARTITION BY file_path
		ORDER BY ` + rowOrder + `
	) AS rn
	FROM downloads
	WHERE file_path <> ''
), ranked AS (
	SELECT d.id, d.job_id, d.tweet_id, d.media_url, d.preview_url, d.file_path, d.bytes,
		d.created_at, d.media_key, d.content_hash, d.starred,
		COALESCE(t.screen_name, '') AS user_screen_name, COALESCE(t.author_name, '') AS user_name,
		CASE WHEN t.published_at IS NULL OR t.published_at = '' OR t.published_at LIKE '0001-%' THEN d.created_at ELSE t.published_at END AS published_at,
		w.rn
	FROM winners w CROSS JOIN downloads d ON d.id = w.id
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

// librarySnapshot 在代数变化后同步重建。同一代数的快照过期时先返回旧快照，
// 由并发读者共享一次后台刷新。
func (s *Store) librarySnapshot(ctx context.Context) (*librarySnapshot, error) {
	s.invalidateStaleLibraryDownloadsCache()
	needGen := s.libraryCacheGen.Load()
	for {
		if snap, expired := s.peekLibrarySnapshotState(needGen); snap != nil {
			if expired {
				_, _ = s.joinOrStartLibrarySnapshotFlight()
			}
			return snap, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		flight, err := s.joinOrStartLibrarySnapshotFlight()
		if err != nil {
			return nil, err
		}
		select {
		case <-flight.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if flight.err != nil {
			return nil, flight.err
		}
		if flight.snap != nil && flight.snap.gen >= needGen {
			return flight.snap, nil
		}
		// 共享到的构建在本次读取要求之前就已开始，可能看不到期间已提交的写入；
		// 等它结束后循环再发起一次新构建。
	}
}

func (s *Store) joinOrStartLibrarySnapshotFlight() (*librarySnapshotFlight, error) {
	s.libraryFlightMu.Lock()
	defer s.libraryFlightMu.Unlock()
	if err := s.bgCtx.Err(); err != nil {
		return nil, err
	}
	if f := s.libraryFlight; f != nil {
		return f, nil
	}
	f := &librarySnapshotFlight{startGen: s.libraryCacheGen.Load(), done: make(chan struct{})}
	s.libraryFlight = f
	s.bgWG.Add(1)
	// 构建由存储生命周期控制，单个请求取消后仍可为其他读者填充缓存。
	go func() {
		defer s.bgWG.Done()
		s.runLibrarySnapshotFlight(s.bgCtx, f)
	}()
	return f, nil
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
	if snap, expired := s.peekLibrarySnapshotState(s.libraryCacheGen.Load()); snap != nil && !expired {
		return snap, nil
	}
	s.librarySnapMu.Lock()
	gen := s.libraryCacheGen.Load()
	base := s.librarySnap
	if base != nil && (time.Since(base.at) >= libraryDownloadsCacheTTL ||
		s.libraryMinChangedID <= base.maxDownloadID || (base.entriesTruncated && len(base.compactEntries) == 0)) {
		base = nil
	}
	if s.librarySnap != nil && s.librarySnap.gen != gen {
		s.librarySnap = base
	}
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

func (s *Store) peekLibrarySnapshotState(minGen uint64) (*librarySnapshot, bool) {
	if s.libraryStale.Load() {
		return nil, false
	}
	s.librarySnapMu.RLock()
	defer s.librarySnapMu.RUnlock()
	snap := s.librarySnap
	if snap == nil || snap.gen < minGen {
		return nil, false
	}
	return snap, time.Since(snap.at) >= libraryDownloadsCacheTTL
}

const libraryDownloadsSQL = `
SELECT d.id, d.job_id, d.tweet_id, d.media_url, d.preview_url, d.file_path, d.bytes,
	d.created_at, d.media_key, d.content_hash, d.starred,
	COALESCE(t.screen_name, '') AS user_screen_name, COALESCE(t.author_name, '') AS user_name,
	CASE WHEN t.published_at IS NULL OR t.published_at = '' OR t.published_at LIKE '0001-%' THEN d.created_at ELSE t.published_at END AS published_at
FROM downloads d
LEFT JOIN tweets t ON t.id = d.tweet_id`

// 超限时只读取快照聚合需要的字段。
const libraryDownloadsCompactSQL = `
SELECT d.id, d.tweet_id, d.file_path, d.bytes, d.created_at,
	COALESCE(t.screen_name, '') AS user_screen_name, COALESCE(t.author_name, '') AS user_name,
	CASE WHEN t.published_at IS NULL OR t.published_at = '' OR t.published_at LIKE '0001-%' THEN d.created_at ELSE t.published_at END AS published_at
FROM downloads d
LEFT JOIN tweets t ON t.id = d.tweet_id`

func (s *Store) buildLibrarySnapshot(ctx context.Context, gen uint64, base *librarySnapshot) (*librarySnapshot, error) {
	return s.scanLibrarySnapshot(ctx, gen, base, base == nil && s.libraryLikelyTruncated.Load())
}

func (s *Store) scanLibrarySnapshot(ctx context.Context, gen uint64, base *librarySnapshot, likelyTruncated bool) (*librarySnapshot, error) {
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
		if strings.EqualFold(value, libraryKindAll) || strings.EqualFold(value, libraryUserUnknown) {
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
	query := libraryDownloadsSQL
	var args []any
	capacity := 1024
	appendCompact := base != nil && base.entriesTruncated
	compactOnly := appendCompact || likelyTruncated
	if compactOnly {
		query = libraryDownloadsCompactSQL
	}
	if base != nil {
		snap.at = base.at // 持续追加也不延长全量刷新期限
		snap.maxDownloadID = base.maxDownloadID
		query += " WHERE d.id > ?"
		args = append(args, base.maxDownloadID)
		capacity += len(base.entries)
	}
	query += " ORDER BY d.id" // 固定去重顺序，保证追加与全量构建的账号展示名一致。
	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	makeCompact := func(item DownloadRecord) compactLibraryEntry {
		publishedAt := item.PublishedAt
		if publishedAt.IsZero() {
			publishedAt = item.CreatedAt
		}
		return compactLibraryEntry{
			id:             item.ID,
			tweetID:        item.TweetID,
			publishedAt:    publishedAt,
			filePath:       item.FilePath,
			bytes:          item.Bytes,
			maxBytes:       item.Bytes,
			createdAt:      item.CreatedAt,
			userScreenName: item.UserScreenName,
			userName:       item.UserName,
		}
	}
	type downloadKey struct {
		path string
		id   int64 // 路径为空时，每个 ID 单独保留。
	}
	entryKey := func(path string, id int64) downloadKey {
		if path != "" {
			return downloadKey{path: path}
		}
		return downloadKey{id: id}
	}
	byKey := make(map[downloadKey]int, capacity)
	var deduped []DownloadRecord
	snap.entriesTruncated = compactOnly
	if !compactOnly {
		deduped = make([]DownloadRecord, 0, capacity)
	}
	if base != nil && !appendCompact {
		snap.duplicateBytes = maps.Clone(base.duplicateBytes)
		for _, idx := range base.entryOrder {
			item := base.entries[idx]
			byKey[entryKey(item.FilePath, item.ID)] = len(deduped)
			deduped = append(deduped, item)
		}
	}
	var compact []compactLibraryEntry
	for rows.Next() {
		var item DownloadRecord
		var err error
		if compactOnly {
			err = rows.Scan(&item.ID, &item.TweetID, &item.FilePath, &item.Bytes, &item.CreatedAt,
				&item.UserScreenName, &item.UserName, &item.PublishedAt)
		} else {
			err = rows.Scan(&item.ID, &item.JobID, &item.TweetID, &item.MediaURL, &item.PreviewURL,
				&item.FilePath, &item.Bytes, &item.CreatedAt, &item.MediaKey,
				&item.ContentHash, &item.Starred, &item.UserScreenName, &item.UserName, &item.PublishedAt)
		}
		if err != nil {
			rows.Close()
			return nil, err
		}
		snap.maxDownloadID = max(snap.maxDownloadID, item.ID)
		key := entryKey(item.FilePath, item.ID)
		idx, exists := byKey[key]
		if snap.entriesTruncated {
			entry := makeCompact(item)
			if exists {
				compact[idx].merge(entry)
			} else {
				byKey[key] = len(compact)
				compact = append(compact, entry)
			}
			continue
		}
		if exists {
			if snap.duplicateBytes == nil {
				snap.duplicateBytes = make(map[string]int64)
			}
			previous, seen := snap.duplicateBytes[item.FilePath]
			if !seen {
				previous = deduped[idx].Bytes
			}
			snap.duplicateBytes[item.FilePath] = max(previous, item.Bytes)
			if libraryEntryLess(item, deduped[idx], "date_desc") {
				deduped[idx] = item
			}
		} else if len(deduped) >= librarySnapshotMaxEntries {
			// 超限后仅保留重建去重结果、索引和聚合所需的字段。
			snap.entriesTruncated = true
			compact = make([]compactLibraryEntry, len(deduped), len(deduped)+1)
			for i, record := range deduped {
				compact[i] = makeCompact(record)
				if maxBytes, ok := snap.duplicateBytes[record.FilePath]; ok {
					compact[i].maxBytes = maxBytes
				}
			}
			deduped = nil
			snap.duplicateBytes = nil
			byKey[key] = len(compact)
			compact = append(compact, makeCompact(item))
		} else {
			byKey[key] = len(deduped)
			deduped = append(deduped, item)
		}
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}
	if likelyTruncated && len(compact) <= librarySnapshotMaxEntries {
		// 删除后降回阈值以下，重读完整列以恢复内存分页。
		return s.scanLibrarySnapshot(ctx, gen, nil, false)
	}

	var changedOrder []int
	var replaced map[int]bool
	if appendCompact {
		if len(compact) == 0 {
			compact = base.compactEntries
		} else {
			// 只为新增记录建路径索引。按原始顺序复制旧条目，原快照仍可供并发读者使用。
			merged := make([]compactLibraryEntry, len(base.compactEntries), len(base.compactEntries)+len(compact))
			copy(merged, base.compactEntries)
			matched := make([]bool, len(compact))
			replaced = make(map[int]bool)
			for i := range merged {
				entry := &merged[i]
				if idx, ok := byKey[entryKey(entry.filePath, entry.id)]; ok {
					matched[idx] = true
					if entry.merge(compact[idx]) {
						replaced[i] = true
						changedOrder = append(changedOrder, i)
					}
				}
			}
			for i, entry := range compact {
				if !matched[i] {
					changedOrder = append(changedOrder, len(merged))
					merged = append(merged, entry)
				}
			}
			compact = merged
		}
	}

	entryCount := len(deduped)
	if snap.entriesTruncated {
		entryCount = len(compact)
	}
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	var root string
	var orphanFiles []orphanDiskFile
	var orphansCached bool
	var known map[string]struct{}
	var orphanKeys map[string]struct{}
	var singleVariant map[string]string
	var pathVariants map[string][]string
	if cfg.StorageType == config.StorageLocal && strings.TrimSpace(cfg.DownloadDir) != "" {
		root, err = filepath.Abs(cfg.DownloadDir)
		if err != nil {
			return nil, err
		}
		orphanFiles, orphansCached = s.cachedOrphanDiskFiles(root)
		if !orphansCached {
			known = make(map[string]struct{}, entryCount)
			singleVariant = make(map[string]string, entryCount)
		} else if len(orphanFiles) > 0 {
			// 缓存命中时只收集可能与候选孤儿指向同一文件的路径。
			known = make(map[string]struct{}, len(orphanFiles))
			orphanKeys = make(map[string]struct{}, len(orphanFiles))
			singleVariant = make(map[string]string, len(orphanFiles))
			for _, file := range orphanFiles {
				orphanKeys[libraryMatchPath(file.filePath)] = struct{}{}
			}
		}
	}
	recordPathVariant := func(key, cleaned string) {
		first, hasFirst := singleVariant[key]
		if !hasFirst {
			singleVariant[key] = cleaned
			return
		}
		if variants, hasMulti := pathVariants[key]; hasMulti {
			pathVariants[key] = append(variants, cleaned)
			return
		}
		if pathVariants == nil {
			pathVariants = make(map[string][]string)
		}
		pathVariants[key] = []string{first, cleaned}
	}
	processMeta := func(filePath string, bytes int64, createdAt time.Time, userScreen, userName string) (string, string) {
		if known != nil && filePath != "" {
			if abs, absErr := filepath.Abs(filePath); absErr == nil {
				cleaned := filepath.Clean(abs)
				if _, exists := known[cleaned]; !exists {
					key := libraryMatchPath(cleaned)
					if !orphansCached {
						recordPathVariant(key, cleaned)
						known[cleaned] = struct{}{}
					} else if _, candidate := orphanKeys[key]; candidate {
						recordPathVariant(key, cleaned)
						known[cleaned] = struct{}{}
					}
				}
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
			snap.entryOrder[byKey[entryKey(deduped[i].FilePath, deduped[i].ID)]] = i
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
				ks.Bytes += c.maxBytes
				snap.storageByKind[kind] = ks
			}
		}
	}

	if root != "" {
		hiddenPaths, hiddenFolded, err := s.hiddenLibraryPaths(ctx, root)
		if err != nil {
			return nil, err
		}
		if !orphansCached {
			orphanFiles, err = s.scanOrphanDiskFiles(ctx, root, known, singleVariant, pathVariants, gen)
			if err != nil {
				return nil, err
			}
		}
		for _, f := range orphanFiles {
			if _, hidden := hiddenPaths[pathMatchKey(f.filePath, hiddenFolded)]; hidden {
				continue
			}
			if _, recorded := known[f.filePath]; recorded {
				continue
			}
			key := libraryMatchPath(f.filePath)
			if matchesSameRecordedFile(f.filePath, key, singleVariant, pathVariants) {
				continue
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
		var previousOrder []int
		if appendCompact {
			previousOrder = base.compactOrder
		}
		order := compactPublishedOrder(compact, previousOrder, changedOrder, replaced)
		snap.publishedIDs = make([]int64, 0, len(compact)+len(snap.orphans))
		orphan := 0
		for _, i := range order {
			entry := &compact[i]
			if orphan < len(snap.orphans) {
				item := DownloadRecord{ID: entry.id, TweetID: entry.tweetID, PublishedAt: entry.publishedAt, CreatedAt: entry.createdAt}
				for orphan < len(snap.orphans) && libraryEntryLess(snap.orphans[orphan], item, "published_desc") {
					snap.publishedIDs = append(snap.publishedIDs, -int64(orphan+1))
					orphan++
				}
			}
			snap.publishedIDs = append(snap.publishedIDs, entry.id)
		}
		for ; orphan < len(snap.orphans); orphan++ {
			snap.publishedIDs = append(snap.publishedIDs, -int64(orphan+1))
		}
		if len(compact) <= librarySnapshotMaxCompactEntries {
			if cap(compact) > librarySnapshotMaxCompactEntries {
				compact = append(make([]compactLibraryEntry, 0, len(compact)), compact...)
			}
			snap.compactEntries = compact
			snap.compactOrder = order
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

// cachedOrphanDiskFiles 缓存下载根目录的孤儿媒体文件列表（默认 30 分钟 TTL，仅在删除、
// 改目录等全量失效时清空），使后台持续下载触发的快照重建免于每次重走机械硬盘 WalkDir。
func (s *Store) cachedOrphanDiskFiles(root string) ([]orphanDiskFile, bool) {
	s.orphanCacheMu.RLock()
	defer s.orphanCacheMu.RUnlock()
	if s.orphanCacheOK && s.orphanCacheRoot == root && time.Since(s.orphanCacheAt) < orphanFilesCacheTTL {
		return s.orphanCacheFiles, true
	}
	return nil, false
}

// compactPublishedOrder 在全量构建时排序全部下标，在追加时仅排序变更并归并旧索引。
func compactPublishedOrder(entries []compactLibraryEntry, previous, changed []int, replaced map[int]bool) []int {
	less := func(i, j int) bool {
		a, b := &entries[i], &entries[j]
		if !a.publishedAt.Equal(b.publishedAt) {
			return a.publishedAt.After(b.publishedAt)
		}
		if a.tweetID != b.tweetID {
			return a.tweetID > b.tweetID
		}
		if !a.createdAt.Equal(b.createdAt) {
			return a.createdAt.After(b.createdAt)
		}
		return a.id > b.id
	}

	if previous == nil {
		order := make([]int, len(entries))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(i, j int) bool { return less(order[i], order[j]) })
		return order
	}
	if len(changed) == 0 {
		return previous
	}
	sort.Slice(changed, func(i, j int) bool { return less(changed[i], changed[j]) })
	order := make([]int, 0, len(entries))
	for _, idx := range previous {
		if replaced[idx] {
			continue
		}
		for len(changed) > 0 && less(changed[0], idx) {
			order = append(order, changed[0])
			changed = changed[1:]
		}
		order = append(order, idx)
	}
	return append(order, changed...)
}

func matchesSameRecordedFile(filePath, key string, singleVariant map[string]string, pathVariants map[string][]string) bool {
	variants, hasMulti := pathVariants[key]
	var single string
	var hasSingle bool
	if !hasMulti {
		single, hasSingle = singleVariant[key]
		if !hasSingle {
			return false
		}
	}
	info, statErr := os.Stat(filePath)
	if statErr != nil {
		return false
	}
	if hasMulti {
		for _, recorded := range variants {
			if recordedInfo, err := os.Stat(recorded); err == nil && os.SameFile(info, recordedInfo) {
				return true
			}
		}
		return false
	}
	if recordedInfo, err := os.Stat(single); err == nil && os.SameFile(info, recordedInfo) {
		return true
	}
	return false
}

func (s *Store) loadAssetKnownPaths(ctx context.Context, root string) map[string]struct{} {
	documents, err := s.loadStorageDocuments(ctx, s.reader())
	if err != nil || len(documents) == 0 {
		return nil
	}
	cleanRoot := filepath.Clean(root)
	resolvedRoot := ""
	if eval, evalErr := filepath.EvalSymlinks(cleanRoot); evalErr == nil {
		if cleanEval := filepath.Clean(eval); cleanEval != cleanRoot {
			resolvedRoot = cleanEval
		}
	}
	type targetKey struct {
		id      string
		version int64
	}
	rootsByTarget := make(map[targetKey][]string)
	seenByTarget := make(map[targetKey]map[string]struct{})
	addTargetRoot := func(tk targetKey, candidate string) {
		if seenByTarget[tk] == nil {
			seenByTarget[tk] = make(map[string]struct{}, 2)
		}
		if _, dup := seenByTarget[tk][candidate]; dup {
			return
		}
		seenByTarget[tk][candidate] = struct{}{}
		rootsByTarget[tk] = append(rootsByTarget[tk], candidate)
	}
	for _, doc := range documents {
		for _, target := range doc.Targets {
			if target.Type == "s3" || strings.TrimSpace(target.Root) == "" {
				continue
			}
			absRoot, absErr := filepath.Abs(target.Root)
			if absErr != nil {
				continue
			}
			cleanTargetRoot := filepath.Clean(absRoot)
			tk := targetKey{id: target.ID, version: target.Version}
			addTargetRoot(tk, cleanTargetRoot)
			if resolved, resolveErr := filepath.EvalSymlinks(cleanTargetRoot); resolveErr == nil {
				if cleanResolved := filepath.Clean(resolved); cleanResolved != cleanTargetRoot {
					addTargetRoot(tk, cleanResolved)
				}
			}
		}
	}
	if len(rootsByTarget) == 0 {
		return nil
	}
	type assetRow struct {
		TargetID      string `db:"target_id"`
		TargetVersion int64  `db:"target_version"`
		ObjectKey     string `db:"object_key"`
	}
	rows := []assetRow{}
	if err := s.reader().SelectContext(ctx, &rows, `SELECT target_id, target_version, object_key FROM assets WHERE object_key <> ''`); err != nil {
		return nil
	}
	if len(rows) == 0 {
		return nil
	}
	assetKnown := make(map[string]struct{}, len(rows))
	caseInsensitive := isPathCaseInsensitive(cleanRoot)
	cleanRootFold := strings.TrimRight(libraryMatchPath(cleanRoot), "/") + "/"
	resolvedRootFold := ""
	if resolvedRoot != "" {
		resolvedRootFold = strings.TrimRight(libraryMatchPath(resolvedRoot), "/") + "/"
	}
	for _, row := range rows {
		roots, ok := rootsByTarget[targetKey{id: row.TargetID, version: row.TargetVersion}]
		if !ok {
			continue
		}
		rel := filepath.FromSlash(row.ObjectKey)
		for _, targetRoot := range roots {
			candidate := filepath.Clean(filepath.Join(targetRoot, rel))
			if relToRoot, relErr := filepath.Rel(cleanRoot, candidate); relErr == nil && filepath.IsLocal(relToRoot) {
				assetKnown[candidate] = struct{}{}
			}
			if resolvedRoot != "" {
				if relToResolved, relErr := filepath.Rel(resolvedRoot, candidate); relErr == nil && filepath.IsLocal(relToResolved) {
					assetKnown[filepath.Clean(filepath.Join(cleanRoot, relToResolved))] = struct{}{}
					assetKnown[candidate] = struct{}{}
				}
			}
			if caseInsensitive {
				candidateFold := libraryMatchPath(candidate)
				if strings.HasPrefix(candidateFold, cleanRootFold) || (resolvedRootFold != "" && strings.HasPrefix(candidateFold, resolvedRootFold)) {
					assetKnown[candidate] = struct{}{}
				}
			}
		}
	}
	return assetKnown
}

func (s *Store) scanOrphanDiskFiles(ctx context.Context, root string, known map[string]struct{}, singleVariant map[string]string, pathVariants map[string][]string, gen uint64) ([]orphanDiskFile, error) {
	assetKnown := s.loadAssetKnownPaths(ctx, root)
	cleanRoot := filepath.Clean(root)
	caseInsensitive := isPathCaseInsensitive(cleanRoot)
	var assetKnownFolded map[string]struct{}
	if caseInsensitive {
		assetKnownFolded = make(map[string]struct{}, len(assetKnown))
		for p := range assetKnown {
			assetKnownFolded[libraryMatchPath(p)] = struct{}{}
		}
	}
	walkRoot := cleanRoot
	if resolved, err := filepath.EvalSymlinks(cleanRoot); err == nil {
		walkRoot = filepath.Clean(resolved)
	}
	files := []orphanDiskFile{}
	walkErr := filepath.WalkDir(walkRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			if path != walkRoot && strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !IsLibraryMediaPath(path) {
			return nil
		}
		cleaned := filepath.Clean(path)
		displayPath := cleaned
		if walkRoot != cleanRoot {
			if rel, relErr := filepath.Rel(walkRoot, cleaned); relErr == nil && filepath.IsLocal(rel) && rel != "." {
				displayPath = filepath.Clean(filepath.Join(cleanRoot, rel))
			}
		}
		if _, recorded := known[displayPath]; recorded {
			return nil
		}
		if _, recorded := known[cleaned]; recorded {
			return nil
		}
		if _, recorded := assetKnown[displayPath]; recorded {
			return nil
		}
		if _, recorded := assetKnown[cleaned]; recorded {
			return nil
		}
		if caseInsensitive {
			key := libraryMatchPath(displayPath)
			if _, recorded := assetKnownFolded[key]; recorded {
				return nil
			}
			if _, recorded := assetKnownFolded[libraryMatchPath(cleaned)]; recorded {
				return nil
			}
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		key := libraryMatchPath(displayPath)
		if singleVariant != nil || pathVariants != nil {
			variants, hasMulti := pathVariants[key]
			if hasMulti {
				for _, recorded := range variants {
					if recordedInfo, err := os.Stat(recorded); err == nil && os.SameFile(info, recordedInfo) {
						return nil
					}
				}
			} else if single, hasSingle := singleVariant[key]; hasSingle {
				if recordedInfo, err := os.Stat(single); err == nil && os.SameFile(info, recordedInfo) {
					return nil
				}
			}
		}
		files = append(files, orphanDiskFile{
			filePath: displayPath,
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
	// 拒绝全量失效前发起的扫描，普通下载写入仍可复用磁盘扫描结果。
	if gen >= s.orphanCacheMinGen {
		s.orphanCacheRoot = root
		s.orphanCacheFiles = files
		s.orphanCacheAt = time.Now()
		s.orphanCacheOK = true
	}
	s.orphanCacheMu.Unlock()
	return files, nil
}
