package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

// UserFacingError wraps an error with a safe, user-visible message and an HTTP
// status code. writeError checks for this type and returns Message to the
// client while logging the full Cause server-side.
type UserFacingError struct {
	Status  int
	Message string
	Cause   error
}

func (e *UserFacingError) Error() string { return e.Message }
func (e *UserFacingError) Unwrap() error { return e.Cause }

// ErrNotFound returns a 404 UserFacingError.
func ErrNotFound(msg string, cause error) *UserFacingError {
	return &UserFacingError{Status: http.StatusNotFound, Message: msg, Cause: cause}
}

// ErrValidation returns a 400 UserFacingError.
func ErrValidation(msg string) *UserFacingError {
	return &UserFacingError{Status: http.StatusBadRequest, Message: msg}
}

type Store struct {
	// db 是单连接写池（MaxOpenConns=1），由 database/sql 串行排队进程内全部写事务，
	// 消除多连接争抢 SQLite 唯一写锁导致的 SQLITE_BUSY(5)。
	// readDB 是独立只读池（MaxOpenConns=8，query_only=1），承担 WAL 模式下的并发读查询。
	db     *sqlx.DB
	readDB *sqlx.DB

	// dataDir 是 SQLite 数据库文件所在目录；dbPath 是数据库文件绝对路径（内存库为空）；
	// fallbackDownloadDir 是旧库 download_dir 不可用（文件系统根/家目录）时的安全降级目录（<dataDir>/downloads）。
	dataDir             string
	dbPath              string
	fallbackDownloadDir string
	unsafeDirMu         sync.Mutex
	lastUnsafeDir       string

	configMu        sync.RWMutex
	configGen       atomic.Uint64
	cachedStored    *config.AppConfig
	cachedStoredAt  time.Time
	lastValidEnvDir string

	downloadRootsMu    sync.RWMutex
	downloadRootsCache []string
	downloadRootsOK    bool
	downloadRootsGen   atomic.Uint64

	// libraryCache avoids repeating the relatively expensive user-path joins and
	// download-directory walk whenever the gallery is revisited or refreshed.
	libraryCacheMu      sync.RWMutex
	libraryBuildMu      sync.Mutex
	libraryUsersBuildMu sync.Mutex
	libraryFlightMu     sync.Mutex
	libraryFlight       *librarySnapshotFlight
	// libraryBuildHook 仅供同包测试注入构建阻塞点，生产代码保持 nil。
	libraryBuildHook      func()
	libraryCacheAt        time.Time
	libraryCache          []DownloadRecord
	libraryCacheOK        bool
	libraryCacheLimit     int
	libraryCacheTruncated bool
	libraryCacheGenBuilt  uint64
	libraryUsersCache     []LibraryUserSummary
	libraryUsersCacheAt   time.Time
	libraryUsersCacheOK   bool
	libraryUsersCacheGen  uint64
	// libraryCacheGen 每次失效递增；回填缓存前校验代数未变，避免查询期间新写入触发
	// 的失效被随后到期的旧数据覆盖（脏缓存最长持续一个 TTL）。
	libraryCacheGen atomic.Uint64
	// librarySnap 是分页接口使用的快照（孤儿/归属/facet/计数），与 libraryCacheGen
	// 同步失效，见 library_page.go。
	librarySnapMu sync.RWMutex
	librarySnap   *librarySnapshot
	// 自上次构建以来写入的最小下载 ID。0 表示没有写入，-1 表示必须全量重建。
	libraryMinChangedID int64
	// libraryStale 表示缓存已被写入标记为过期，但真正的失效推迟到下一次读取时执行。
	// 归档期间每条下载记录都落一次，若在写路径上直接清缓存（持锁 + 丢大切片引用），
	// 会在没有读者的情况下产生大量无意义的 GC 压力。
	libraryStale atomic.Bool
	// libraryLikelyTruncated 记住最近一次快照是否已超过 librarySnapshotMaxEntries，
	// 供下一次全量重建直接走轻量 8 列 SQL，省去读取大字符串列与转换开销。
	libraryLikelyTruncated atomic.Bool

	// storageVerCache 缓存按版本号只追加不变的 storage_versions 文档，避免每张媒体/
	// 预览请求重复查库和 JSON 反序列化。
	storageVerMu    sync.RWMutex
	storageVerCache map[int64]config.StorageDocument

	// tweetAuthorsCache 缓存 /api/archive/authors 的归档作者列表，避免每次进入推文页
	// 都重复查库。
	tweetAuthorsMu       sync.RWMutex
	tweetAuthorsBuildMu  sync.Mutex
	tweetAuthorsCache    []TweetAuthor
	tweetAuthorsIndex    map[string]TweetAuthor
	tweetAuthorsOK       bool
	tweetAuthorsGen      atomic.Uint64
	tweetAuthorsGenBuilt uint64
	tweetAuthorsMaxRowID int64

	// tweetSummaryCache 缓存无筛选推文总数与按月分布（/api/archive/tweets 首页 COUNT 与
	// /api/archive/tweets/months），避免每次打开推文归档都全索引扫描数十万条推文。
	tweetSummaryMu       sync.RWMutex
	tweetSummaryBuildMu  sync.Mutex
	tweetSummaryTotal    int
	tweetSummaryMonths   []TweetMonth
	tweetSummaryOK       bool
	tweetSummaryLegacy   bool
	tweetSummaryGen      atomic.Uint64
	tweetSummaryGenBuilt uint64
	tweetSummaryMaxRowID int64

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	// orphanCache 把下载目录的孤儿磁盘扫描与数据库写入解耦：仅在全量失效（删除、
	// 配置变更、维护清理）或超过 orphanFilesCacheTTL 时重扫磁盘，避免后台持续下载或
	// 重新打开浏览器时反复同步遍历数百 GB 的下载目录。
	orphanCacheMu     sync.RWMutex
	orphanCacheMinGen uint64
	orphanCacheRoot   string
	orphanCacheFiles  []orphanDiskFile
	orphanCacheAt     time.Time
	orphanCacheOK     bool
}

const libraryDownloadsCacheTTL = 5 * time.Minute
const orphanFilesCacheTTL = 30 * time.Minute
const storedConfigCacheTTL = time.Second

// MaxLibraryDownloadsLimit 是媒体归档库单次返回的记录上限。前端在客户端做全部
// 筛选/计数/搜索，因此总是请求全量；该上限只为超大规模归档约束响应与缓存体积。
const MaxLibraryDownloadsLimit = 100000

// sortableTimestampLayout is a fixed-width UTC RFC3339Nano timestamp layout.
// Unlike Go's time.RFC3339Nano (which omits trailing fractional zeros so 'Z' > '.'),
// every value formatted with this layout has identical width and sorts identically
// under SQLite BINARY collation and chronological order.
const sortableTimestampLayout = "2006-01-02T15:04:05.000000000Z"

func formatSortableTime(t time.Time) string {
	return t.UTC().Format(sortableTimestampLayout)
}

const legacyDownloadCreatedAtPredicate = `created_at <> '' AND (length(created_at) <> 30 OR substr(created_at, 11, 1) <> 'T' OR substr(created_at, 30, 1) <> 'Z')`

func isSortableTimestamp(raw string) bool {
	return len(raw) == len(sortableTimestampLayout) && raw[10] == 'T' && raw[len(raw)-1] == 'Z'
}

func parseStoredTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if idx := strings.Index(s, " m="); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}

// normalizeSortableTimestamps 把历史库中混杂的时间戳格式（RFC3339、Go time.Time.String()
// 等）统一改写为定宽 UTC sortableTimestampLayout，使列表排序、日期范围筛选与作者去重
// 可以直接命中 B-tree 索引，无需再对每行调用 strftime() 导致全表扫描。
func (s *Store) normalizeSortableTimestamps(exec migrationExecutor) error {
	type downloadTSRow struct {
		ID        int64  `db:"id"`
		CreatedAt string `db:"created_at"`
	}
	var lastDownloadID int64
	for {
		var rows []downloadTSRow
		if err := exec.Select(&rows, `
SELECT id, '' || created_at AS created_at
FROM downloads
WHERE id > ? AND `+legacyDownloadCreatedAtPredicate+`
ORDER BY id LIMIT 500`, lastDownloadID); err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if parsed, ok := parseStoredTimestamp(row.CreatedAt); ok {
				norm := formatSortableTime(parsed)
				if norm != row.CreatedAt {
					if _, err := exec.Exec(`UPDATE downloads SET created_at = ? WHERE id = ?`, norm, row.ID); err != nil {
						return err
					}
				}
			}
		}
		lastDownloadID = rows[len(rows)-1].ID
	}

	type tweetTSRow struct {
		RowID       int64  `db:"rowid"`
		PublishedAt string `db:"published_at"`
		UpdatedAt   string `db:"updated_at"`
	}
	var lastTweetRowID int64
	for {
		var rows []tweetTSRow
		if err := exec.Select(&rows, `
SELECT rowid, '' || published_at AS published_at, '' || updated_at AS updated_at
FROM tweets
WHERE rowid > ?
  AND (
    (published_at <> '' AND (length(published_at) <> 30 OR substr(published_at, 11, 1) <> 'T' OR substr(published_at, 30, 1) <> 'Z'))
    OR (updated_at <> '' AND (length(updated_at) <> 30 OR substr(updated_at, 11, 1) <> 'T' OR substr(updated_at, 30, 1) <> 'Z'))
  )
ORDER BY rowid LIMIT 500`, lastTweetRowID); err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			nextPub := row.PublishedAt
			nextUpd := row.UpdatedAt
			changed := false
			if nextPub != "" && !isSortableTimestamp(nextPub) {
				if parsed, ok := parseStoredTimestamp(nextPub); ok {
					norm := formatSortableTime(parsed)
					if norm != nextPub {
						nextPub = norm
						changed = true
					}
				}
			}
			if nextUpd != "" && !isSortableTimestamp(nextUpd) {
				if parsed, ok := parseStoredTimestamp(nextUpd); ok {
					norm := formatSortableTime(parsed)
					if norm != nextUpd {
						nextUpd = norm
						changed = true
					}
				}
			}
			if changed {
				if _, err := exec.Exec(`UPDATE tweets SET published_at = ?, updated_at = ? WHERE rowid = ?`, nextPub, nextUpd, row.RowID); err != nil {
					return err
				}
			}
		}
		lastTweetRowID = rows[len(rows)-1].RowID
	}
	return nil
}

// normalizeTweetsArchivedAt 把历史库中非定宽格式的 tweets.archived_at 统一改写为
// sortableTimestampLayout，使重放边界比较能走纯文本比较而不受空格/时区混杂影响。
func (s *Store) normalizeTweetsArchivedAt(exec migrationExecutor) error {
	type archivedTSRow struct {
		RowID      int64  `db:"rowid"`
		ArchivedAt string `db:"archived_at"`
	}
	var lastRowID int64
	for {
		var rows []archivedTSRow
		if err := exec.Select(&rows, `
SELECT rowid, '' || archived_at AS archived_at
FROM tweets
WHERE rowid > ?
  AND archived_at <> ''
  AND (length(archived_at) <> 30 OR substr(archived_at, 11, 1) <> 'T' OR substr(archived_at, 30, 1) <> 'Z')
ORDER BY rowid LIMIT 500`, lastRowID); err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if isSortableTimestamp(row.ArchivedAt) {
				continue
			}
			if parsed, ok := parseStoredTimestamp(row.ArchivedAt); ok {
				norm := formatSortableTime(parsed)
				if norm != row.ArchivedAt {
					if _, err := exec.Exec(`UPDATE tweets SET archived_at = ? WHERE rowid = ?`, norm, row.RowID); err != nil {
						return err
					}
				}
			}
		}
		lastRowID = rows[len(rows)-1].RowID
	}
	return nil
}

// hasLegacyDownloadCreatedAt 利用部分索引在微秒级判断 downloads 是否存在非定宽时间戳。
// 返回 false 时查询可直接按 created_at 走索引排序；返回 true 时自动回退到 strftime 归一化。
func (s *Store) hasLegacyDownloadCreatedAt(ctx context.Context) bool {
	var exists bool
	err := s.reader().GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM downloads INDEXED BY idx_downloads_legacy_created_at WHERE `+legacyDownloadCreatedAtPredicate+`)`)
	return err != nil || exists
}

// _txlock=immediate 让所有事务以 BEGIN IMMEDIATE 开始：事务里"先读后写"若用默认的
// BEGIN DEFERRED，事务先以读者身份启动，写第一条语句时才尝试升级为写者，而
// busy_timeout 对锁升级不生效，并发写者会立刻返回 SQLITE_BUSY(5)/SQLITE_BUSY_SNAPSHOT(517)
// 而不是等待。开头就取写锁后，冲突走 busy_timeout 排队。
// _texttotime 让 modernc 把 DATE/DATETIME/TIMESTAMP 文本列交给 time.Time
// 扫描器解析；否则新版驱动会返回原始字符串，SELECT * 到模型时直接报 Scan 错误。
// analysis_limit(400) 限制 PRAGMA optimize 触发 ANALYZE 时的单索引扫描行数，
// 防止大库归档期间全表分析长时间霸占 SQLite 写锁。
const sqliteOpenOptions = "?_txlock=immediate&_texttotime=1&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-32000)&_pragma=mmap_size(536870912)&_pragma=analysis_limit(400)"

// sqliteReadOpenOptions 供独立只读连接池使用：启用 _query_only=1 在引擎层禁止任何写入。
const sqliteReadOpenOptions = "?_texttotime=1&_pragma=busy_timeout(10000)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-16000)&_pragma=mmap_size(536870912)&_query_only=1"

// IsSQLiteBusyError 判断错误是否为 SQLite 锁冲突（SQLITE_BUSY=5 / SQLITE_LOCKED=6，含扩展错误码）。
func IsSQLiteBusyError(err error) bool {
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code() & 0xff {
	case 5, 6:
		return true
	default:
		return false
	}
}

func (s *Store) reader() *sqlx.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

// schemaVersion 是当前二进制认识的库结构版本，迁移完成后写入 PRAGMA user_version。
// 向前迁移是可加、幂等的，但没有版本闸门时，回滚镜像会让旧二进制打开新库并正常启动，
// 直到某个 SELECT * 撞上未知列才失败（ListDownloads/ListJobs 报
// "missing destination name ..."），任务列表和媒体库直接不可用且看不出原因。
// 新增列 / 新表这类结构变更时递增该值，并在 migration_test.go 的
// schemaColumnsForVersion 登记新版本的列集合（测试会拦截遗漏）。
//
// v2：downloads.content_hash（v0.8.3 引入时漏了递增，回滚到 v0.8.2 及更早的镜像会
// 通过闸门后在 SELECT * 上失败）。
// v3：failed_tweets.retry_count / next_retry_at（指数退避重试）。
// v4：download_roots 表（历史可信下载根，修复改目录后历史媒体 404）。
// v5：archive_schedules.claim_version（计划领取整数乐观锁）、download_roots.last_seen_at
// （可信根上限/最近使用清理）；同时 DROP 只写不读的 user_previous_names 及其触发器。
// v6: app_account stores the single local login and its persistent session key.
// v7: tweets/archive asset pipeline tables (already present in v7).
// v8: jobs.enqueued_at/source/available_at（排队公平性与限流冷却让出执行槽）、
// job_checkpoints 表（长任务分段执行的检查点）。
// v9: jobs.deferred_seconds（限流累计推迟上限）、user_entities.last_full_scan_at
// （定时任务每 7 天的全量扫描基线）、media_sync 表（媒体时间线逐页游标）。
// v10: x_accounts / x_account_locks / x_account_stats（twscrape 风格账号池）。
// v11: jobs.batch_size（定时全文归档每轮最多用户数）。
// v12: users.avatar_url（归档库按用户浏览时显示头像）。
// v13: app_sessions adds absolute expiry, idle expiry and per-session logout.
// v14: job_checkpoint_tasks separates per-job task snapshot from per-user progress.
// v15: FTS5 tweets_fts, tweet metrics/star/conversation/alt_texts, downloads.starred,
// archive filter rules, cron schedules, personal API tokens, webhooks, tags/collections, avatar cache.
// v16: 媒体库去重（扫描/分组/哈希缓存表）。
// v17: 数据库锁冲突独立退避计时、归档目标封禁记录与任务目标账户状态。
// v18: 重复分组绑定实际清理任务，避免按扫描编号跨任务清理。
// v19: archive_user_runs / archive_user_firsts（用户与关注归档的逐用户首次/增量采集记录）。
// v20: tweets.is_root（区分任务直接抓取的推文与转推原文/引用/回复父推文等关联推文）。
// v21: 代理列表 proxies 表（用途/默认/流量上限/周期用量）与 x_accounts.proxy_id 绑定。
// v22: 定时归档计划执行记录（archive_schedule_runs / archive_schedule_run_jobs）
// 与独立保留的累计统计（archive_schedule_stats）。
// v23: 非活动任务的关键词检索索引（jobs_fts）。
// v24: jobs.history_cleared 将任务历史与下载及归档引用的生命周期分开。
// v25: X 账号每日请求预算及 HTTP 429 计数。
// v26: library_hidden_files（从媒体库移除并保留在磁盘上的媒体路径）。
// v27: dashboard_counters.with_errors（部分失败任务计数与真正失败分开）。
// v28: archive_user_runs.phase/tweet_stage/media_stage（目标推文/媒体子任务执行细节）。
const schemaVersion = 28

// ErrSchemaTooNew 表示库由更新版本写入，当前二进制不认识。
var ErrSchemaTooNew = errors.New("数据库结构版本高于当前程序")

const (
	MinArchiveScheduleIntervalMinutes = 5
	MaxArchiveScheduleIntervalMinutes = 60 * 24 * 30
	MaxArchiveScheduleItems           = 200
	MaxArchiveBatchSize               = 1000
)

var ErrArchiveScheduleAlreadyClaimed = errors.New("定时归档计划已被其他运行领取")

func Open(path string) (*Store, error) {
	dsn, err := sqliteDSN(path)
	if err != nil {
		return nil, err
	}
	db, err := sqlx.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite 即使在 WAL 模式下也只允许单写者。写池固定为 1 条长驻连接，由 database/sql
	// 以 FIFO 队列串行调度进程内所有写操作，彻底消除同进程多连接竞争写锁导致的 SQLITE_BUSY(5)；
	// 并发读交给独立的 readDB 只读池（8 连接，query_only=1）。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	isMemory := isMemorySQLitePath(path)
	if !isMemory {
		if err := ensureWALMode(db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	dbPath := ""
	if !isMemory {
		dbPath = absPath
	}
	store := &Store{
		db:                  db,
		dataDir:             filepath.Dir(absPath),
		dbPath:              dbPath,
		fallbackDownloadDir: filepath.Join(filepath.Dir(absPath), "downloads"),
	}
	if err := store.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := store.EnsureConfig(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	// 旧库的 download_dir 可能是文件系统根 / 家目录（安全上不可用），也可能是空的。
	// 这里不返回致命错误（否则升级即不可用、用户没有 UI 可改）而是降级到
	// <dataDir>/downloads 并大声 warning；同时绝不把 `/`/家目录登记为可信下载根。
	if err := store.repairDownloadDir(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := store.seedDownloadRoots(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if isMemorySQLitePath(path) {
		store.readDB = db
	} else {
		readDSN, err := sqliteReadDSN(path)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		readDB, err := sqlx.Open("sqlite", readDSN)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		// WAL 允许并发读者与单写者并行，8 条只读连接避免前端并发拉取缩略图/列表时排队；
		// 保留 4 条较长空闲期的热连接，避免浏览器关闭几分钟后再打开时 SQLite 页缓存全冷。
		readDB.SetMaxOpenConns(8)
		readDB.SetMaxIdleConns(4)
		readDB.SetConnMaxIdleTime(30 * time.Minute)
		if err := readDB.Ping(); err != nil {
			_ = readDB.Close()
			_ = db.Close()
			return nil, err
		}
		store.readDB = readDB
	}
	// 启动时补齐新建索引的查询计划统计（仅分析缺少统计的表，受 analysis_limit 约束）。
	_, _ = db.Exec(`PRAGMA optimize`)
	store.bgCtx, store.bgCancel = context.WithCancel(context.Background())
	return store, nil
}

// repairDownloadDir 把库中不可信的 download_dir 修复为 <dataDir>/downloads。
// 只修复"库内已存值"：env 覆盖值不可信时不会写库（env 是部署方的决定），改由
// GetConfig 的运行时守卫降级到库内有效值。返回的错误只可能是数据库错误。
func (s *Store) repairDownloadDir(ctx context.Context) error {
	stored := config.AppConfig{}
	if err := s.db.GetContext(ctx, &stored, storedConfigQuery); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	stored = stored.Normalized()
	rootErr := validateTrustedDownloadRoot(stored.DownloadDir)
	if rootErr == nil {
		return nil
	}
	fallback := s.fallbackDownloadDir
	if strings.TrimSpace(fallback) == "" || validateTrustedDownloadRoot(fallback) != nil {
		s.warnUnsafeDownloadDir(stored.DownloadDir, rootErr)
		return nil
	}
	log.Printf("[storage][WARNING] 库内下载目录不可用作媒体库沙箱：%q（%v）；已自动降级为 %q 并写回数据库。请通过设置页或 OPEN_XDOWNLOAD_DOWNLOAD_DIR 重新指定。",
		stored.DownloadDir, rootErr, fallback)
	if _, err := s.db.ExecContext(ctx, `UPDATE app_config SET download_dir = ?, updated_at = ? WHERE id = 1`, fallback, time.Now().UTC()); err != nil {
		return err
	}
	s.configMu.Lock()
	s.configGen.Add(1)
	s.cachedStored = nil
	s.cachedStoredAt = time.Time{}
	s.configMu.Unlock()
	s.invalidateLibraryDownloadsCache()
	return nil
}

// warnUnsafeDownloadDir 对同一个不可信目录只打印一次 warning，避免高频配置读刷屏。
func (s *Store) warnUnsafeDownloadDir(dir string, cause error) {
	s.unsafeDirMu.Lock()
	defer s.unsafeDirMu.Unlock()
	if s.lastUnsafeDir == dir {
		return
	}
	s.lastUnsafeDir = dir
	log.Printf("[storage][WARNING] 下载目录不可用作媒体库沙箱：%q（%v）；本次运行将使用安全兜底目录。请修正配置。", dir, cause)
}

func (s *Store) Optimize(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `PRAGMA optimize`)
	return err
}

func (s *Store) Close() error {
	s.libraryFlightMu.Lock()
	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.libraryFlightMu.Unlock()
	s.bgWG.Wait()
	var readCloseErr error
	if s.readDB != nil && s.readDB != s.db {
		readCloseErr = s.readDB.Close()
	}
	// PRAGMA optimize 让 SQLite 按需要 ANALYZE 关键索引（受 analysis_limit 约束）；它必须在
	// 关闭前执行。失败只记录日志，不影响 Close 的结果。
	if _, err := s.db.ExecContext(context.Background(), `PRAGMA optimize`); err != nil {
		log.Printf("storage: PRAGMA optimize: %v", err)
	}
	return errors.Join(readCloseErr, s.db.Close())
}

// ensureWALMode 在启动时把库切到 WAL。journal_mode 是持久化的库属性，只需设置一次，
// 因此不放在每条连接的 DSN pragma 里：切换 journal_mode 需要短暂的排他锁，而 SQLite
// 在这一步不会走 busy handler（busy_timeout 无效），多个进程同时启动时建立连接阶段
// 就会直接返回 SQLITE_BUSY，导致 main.go 在 Open 上 fatal。这里改为启动时设置一次并
// 短暂重试：只要有任一方切换成功，其余方读到 wal 即视为成功。
func ensureWALMode(db *sqlx.DB) error {
	const attempts = 20
	var lastErr error
	for i := 0; i < attempts; i++ {
		var mode string
		if err := db.Get(&mode, `PRAGMA journal_mode`); err != nil {
			if IsSQLiteBusyError(err) {
				lastErr = err
				time.Sleep(25 * time.Millisecond)
				continue
			}
			return err
		}
		if strings.EqualFold(mode, "wal") {
			return nil
		}
		if err := db.Get(&mode, `PRAGMA journal_mode = WAL`); err != nil {
			lastErr = err
		} else if strings.EqualFold(mode, "wal") {
			return nil
		} else {
			lastErr = fmt.Errorf("journal_mode 切换后仍为 %q", mode)
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("无法把数据库切换到 WAL 模式: %w", lastErr)
}

func (s *Store) migrate() error {
	currentVersion, err := s.checkSchemaVersion()
	if err != nil {
		return err
	}
	schema := `
		CREATE TABLE IF NOT EXISTS app_account (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			username TEXT NOT NULL,
			password_hash BLOB NOT NULL,
			session_key BLOB NOT NULL
		);
		CREATE TABLE IF NOT EXISTS app_sessions (
			token_hash BLOB PRIMARY KEY,
			created_at INTEGER NOT NULL,
			last_seen_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		);

		-- max_concurrency 字段保留只为兼容旧库/API：串行执行（=1）是产品决策，
		-- config.Normalized() 与 jobs.availableSlots() 都会强制为 1。不要根据该列
		-- 是否存在推断"可以放开并发"；若要改并发需要产品层面重新评估调度与限速。
		CREATE TABLE IF NOT EXISTS app_config (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			download_dir TEXT NOT NULL,
			max_concurrency INTEGER NOT NULL,
			proxy_url TEXT NOT NULL DEFAULT '',
			auth_token TEXT NOT NULL DEFAULT '',
				csrf_token TEXT NOT NULL DEFAULT '',
				additional_cookies TEXT NOT NULL DEFAULT '',
				auto_retry_failed BOOLEAN NOT NULL DEFAULT 1,
				auto_follow_protected BOOLEAN NOT NULL DEFAULT 0,
				include_nested_tweet_media BOOLEAN NOT NULL DEFAULT 0,
				incremental_archive BOOLEAN NOT NULL DEFAULT 0,
				file_naming_mode TEXT NOT NULL DEFAULT 'tweet_text',
				max_filename_length INTEGER NOT NULL DEFAULT 120,
				storage_type TEXT NOT NULL DEFAULT 'local',
				updated_at DATETIME NOT NULL
		);

CREATE TABLE IF NOT EXISTS jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL,
	status TEXT NOT NULL,
	input TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	progress REAL NOT NULL DEFAULT 0,
	message TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL,
	enqueued_at DATETIME NOT NULL,
	enqueue_ns INTEGER NOT NULL DEFAULT 0,
	available_at DATETIME,
	available_ns INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'manual',
	deferred_seconds INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_jobs_created_at_id ON jobs (created_at DESC, id DESC);

-- 查询失败时可能只有用户名或数字 ID；标记独立于任务历史和登录账号池。
CREATE TABLE IF NOT EXISTS suspended_targets (
	user_id TEXT NOT NULL,
	screen_name TEXT NOT NULL COLLATE NOCASE,
	PRIMARY KEY(user_id, screen_name),
	CHECK (user_id <> '' OR screen_name <> '')
);
CREATE INDEX IF NOT EXISTS idx_suspended_targets_name ON suspended_targets(screen_name);

-- job_checkpoints 保存长任务的分段进度（用户边界等）。payload 为 JSON，随任务删除。
CREATE TABLE IF NOT EXISTS job_checkpoints (
	job_id INTEGER PRIMARY KEY,
	payload TEXT NOT NULL,
	updated_at DATETIME NOT NULL,
	FOREIGN KEY(job_id) REFERENCES jobs(id) ON DELETE CASCADE
);
-- job_checkpoint_tasks 单独保存检查点里的任务快照（列表/关注的用户任务表）。
-- 任务表在一个切片生命周期内不变，而进度（next/stats）每个用户都要写一次；
-- 放在同一行会让每次进度写入都重写整张任务表（O(用户数²) 写放大）。
CREATE TABLE IF NOT EXISTS job_checkpoint_tasks (
	job_id INTEGER PRIMARY KEY,
	payload TEXT NOT NULL,
	updated_at DATETIME NOT NULL,
	FOREIGN KEY(job_id) REFERENCES jobs(id) ON DELETE CASCADE
);

-- media_sync 保存每个用户的媒体时间线逐页游标。限流/分段让出后从下一页继续，
-- 已下载的媒体由 downloads 去重跳过；整轮完成后再写 user_entities.last_seen_tweet_id。
CREATE TABLE IF NOT EXISTS media_sync (
	user_id TEXT PRIMARY KEY,
	cursor TEXT NOT NULL DEFAULT '',
	stop_id TEXT NOT NULL DEFAULT '',
	last_seen_tweet_id TEXT NOT NULL DEFAULT '',
	count INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	updated_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS archive_schedules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	enabled BOOLEAN NOT NULL DEFAULT 1,
	interval_minutes INTEGER NOT NULL,
	items_json TEXT NOT NULL,
	last_run_at DATETIME,
	next_run_at DATETIME NOT NULL,
	last_job_ids TEXT NOT NULL DEFAULT '[]',
	claim_version INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_archive_schedules_enabled_next_run_at ON archive_schedules (enabled, next_run_at);

CREATE TABLE IF NOT EXISTS downloads (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id INTEGER NOT NULL,
	tweet_id TEXT NOT NULL DEFAULT '',
	media_url TEXT NOT NULL,
	preview_url TEXT NOT NULL DEFAULT '',
	file_path TEXT NOT NULL,
	bytes INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL,
	FOREIGN KEY(job_id) REFERENCES jobs(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS download_roots (
	path TEXT PRIMARY KEY,
	last_seen_at DATETIME
);

CREATE INDEX IF NOT EXISTS idx_downloads_created_at
	ON downloads (created_at DESC, id DESC);

	CREATE TABLE IF NOT EXISTS failed_media (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id INTEGER NOT NULL,
		media_url TEXT NOT NULL,
		error TEXT NOT NULL,
		created_at DATETIME NOT NULL,
		FOREIGN KEY(job_id) REFERENCES jobs(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS unavailable_media (
		media_url TEXT PRIMARY KEY,
		tweet_id TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL
	);

	CREATE TABLE IF NOT EXISTS users (
		id TEXT PRIMARY KEY,
		screen_name TEXT NOT NULL,
		name TEXT NOT NULL,
		protected BOOLEAN NOT NULL DEFAULT 0,
		friends_count INTEGER NOT NULL DEFAULT 0,
		media_count INTEGER NOT NULL DEFAULT 0,
		updated_at DATETIME NOT NULL
	);

	CREATE TABLE IF NOT EXISTS twitter_lists (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		owner_user_id TEXT NOT NULL DEFAULT '',
		updated_at DATETIME NOT NULL
	);

	CREATE TABLE IF NOT EXISTS user_entities (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT NOT NULL,
		name TEXT NOT NULL,
		parent_dir TEXT NOT NULL COLLATE NOCASE,
		latest_release_time DATETIME,
		media_count INTEGER,
		last_seen_tweet_id TEXT NOT NULL DEFAULT '',
		last_full_scan_at DATETIME,
		updated_at DATETIME NOT NULL,
		UNIQUE(user_id, parent_dir),
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS list_entities (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		list_id TEXT NOT NULL,
		name TEXT NOT NULL,
		parent_dir TEXT NOT NULL COLLATE NOCASE,
		updated_at DATETIME NOT NULL,
		UNIQUE(list_id, parent_dir)
	);

	CREATE TABLE IF NOT EXISTS user_links (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT NOT NULL,
		name TEXT NOT NULL,
		list_entity_id INTEGER NOT NULL,
		updated_at DATETIME NOT NULL,
		UNIQUE(user_id, list_entity_id),
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE,
		FOREIGN KEY(list_entity_id) REFERENCES list_entities(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS failed_tweets (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id INTEGER NOT NULL,
		entity_id INTEGER NOT NULL,
		tweet_id TEXT NOT NULL,
		payload TEXT NOT NULL,
		error TEXT NOT NULL,
		retry_count INTEGER NOT NULL DEFAULT 0,
		next_retry_at DATETIME,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		UNIQUE(entity_id, tweet_id),
		FOREIGN KEY(job_id) REFERENCES jobs(id) ON DELETE CASCADE,
		FOREIGN KEY(entity_id) REFERENCES user_entities(id) ON DELETE CASCADE
	);

CREATE TABLE IF NOT EXISTS schema_migrations (
	name TEXT PRIMARY KEY,
	applied_at DATETIME NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	if err := s.migrateDedup(); err != nil {
		return err
	}
	if currentVersion < schemaVersion {
		if err := s.addMissingColumns(); err != nil {
			return err
		}
	}
	var appliedNames []string
	if err := s.db.Select(&appliedNames, `SELECT name FROM schema_migrations`); err != nil {
		return err
	}
	applied := make(map[string]bool, len(appliedNames))
	for _, name := range appliedNames {
		applied[name] = true
	}
	// 一次性数据迁移：首次成功执行后记录到 schema_migrations，后续启动直接跳过，
	// 避免每次冷启动都对 downloads 全表扫描/分组。新写入的 media_url 已在入口规范化，
	// 不会再产生需要清理的重复，故这些迁移确为一次性。
	if err := s.runMigrationOnceWithSet(applied, "normalize_downloads_media_url", s.normalizeDownloadsMediaURL); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "deduplicate_downloads", s.deduplicateDownloads); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "deduplicate_downloads_media_url_only", s.deduplicateDownloadsMediaURLOnly); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "backfill_download_preview_urls", s.backfillDownloadPreviewURLs); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "rederive_download_preview_urls", s.rederiveDownloadPreviewURLs); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "backfill_downloads_media_key", s.backfillDownloadsMediaKey); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "rekey_downloads_media_formats", s.rekeyDownloadsMediaFormats); err != nil {
		return err
	}
	// 视频身份改为只按媒体 ID 识别后，历史记录的 media_key 需按新规则重算一次，
	// 否则旧库里已下载的视频遇到同一视频的其他变体 URL 时查不到副本而重复下载。
	if err := s.runMigrationOnceWithSet(applied, "rekey_downloads_video_media_id", s.rekeyDownloadsMediaFormats); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "drop_smb_webdav_config_columns", s.dropSMBWebDAVConfigColumns); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "drop_unique_users_screen_name", s.dropUniqueUsersScreenName); err != nil {
		return err
	}
	// user_previous_names 只被触发器写入、全仓库没有任何读取方（死表），删除以停止
	// 无意义写入；触发器必须先于表删除。
	if err := s.runMigrationOnceWithSet(applied, "drop_user_previous_names", s.dropUserPreviousNames); err != nil {
		return err
	}
	// 历史迁移都是"只增量"的，但 v5 给 archive_schedules/download_roots 加了列、并删除了
	// 旧表；列已由 addMissingColumns 补齐，表删除由上面的迁移承担。
	if err := s.ensureDashboardCounters(); err != nil {
		return err
	}
	if err := s.addMissingIndexes(); err != nil {
		return err
	}
	if err := s.migrateArchive(); err != nil {
		return err
	}
	if err := s.migrateAssets(); err != nil {
		return err
	}
	// 归档用户的实体目录改为跟随媒体存储规则（默认 <root>/image/<handle>、
	// <root>/video/<handle>），旧库里的 <root>/users 行需要改写到新目录并保留游标。
	// 必须在 migrateAssets() 之后执行，确保 pre-v7 升级时 storage_versions 表已存在。
	if err := s.runMigrationOnceWithSet(applied, "user_entities_kind_dirs", s.migrateUserEntitiesToKindDirs); err != nil {
		return err
	}
	// 历史版本 normalizeParentDir 未放行 s3: 前缀，曾把 S3 虚拟目录写成
	// <cwd>/s3:<targetID>/...；升级后统一清洗回 s3:<targetID>/... 并合并重复实体。
	if err := s.runMigrationOnceWithSet(applied, "normalize_legacy_s3_parent_dirs", s.normalizeLegacyS3ParentDirs); err != nil {
		return err
	}
	if err := s.migrateXAccounts(); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "x_account_daily_limits", migrateXAccountDailyLimits); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "normalize_x_account_last_used", s.normalizeXAccountLastUsed); err != nil {
		return err
	}
	// 旧 app_config Cookie 列一次性导入账号池；旧列保留到下一个版本再删。
	if err := s.runMigrationOnceWithSet(applied, "migrate_cookies_to_x_accounts", s.migrateCookiesToXAccounts); err != nil {
		return err
	}
	// v19：代理列表与账号代理绑定；随后把旧全局代理 / 账号手填代理导入代理列表。
	if err := s.migrateProxies(); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "migrate_proxies_from_legacy", s.migrateProxiesFromLegacy); err != nil {
		return err
	}
	if err := s.migrateAPITokens(); err != nil {
		return err
	}
	if err := s.migrateWebhooks(); err != nil {
		return err
	}
	if err := s.migrateOrganize(); err != nil {
		return err
	}
	if err := s.migrateAvatarCache(); err != nil {
		return err
	}
	if err := s.migrateArchiveRuns(); err != nil {
		return err
	}
	if err := s.migrateArchiveScheduleRuns(); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "backfill_tweets_fts", s.backfillTweetsFTS); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "rebuild_tweets_fts_trigram_rowid", s.rebuildTweetsFTSTrigramRowid); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "normalize_sortable_timestamps", s.normalizeSortableTimestamps); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "normalize_aux_sortable_timestamps", s.normalizeAuxSortableTimestamps); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "normalize_tweets_archived_at", s.normalizeTweetsArchivedAt); err != nil {
		return err
	}
	// backfill_tweets_is_root 必须在 backfill_archive_schedule_runs 之前执行：
	// 后者按 tweets.is_root = 1 统计历史调度任务采集的根推文数。
	if err := s.runMigrationOnceWithSet(applied, "backfill_tweets_is_root", backfillTweetsIsRoot); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "backfill_archive_schedule_runs", s.backfillArchiveScheduleRuns); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "index_job_search", indexJobSearch); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "rebuild_jobs_fts_history_cleared", rebuildJobsFTSHistoryCleared); err != nil {
		return err
	}
	if err := s.runMigrationOnceWithSet(applied, "rebuild_perf_indexes_v28", rebuildPerfIndexesV28); err != nil {
		return err
	}
	return s.setSchemaVersion()
}

// checkSchemaVersion 拒绝打开由更新版本写入的库。降级运行时旧二进制的结构体缺少新列，
// 约 20 处 SELECT * 会在扫描时失败，因此在迁移之前就明确拒绝，而不是让它带着不完整的
// 认知去改写结构。user_version 为 0 的旧库视为首次升级，正常向前迁移。
func (s *Store) checkSchemaVersion() (int, error) {
	var version int
	if err := s.db.Get(&version, `PRAGMA user_version`); err != nil {
		return 0, err
	}
	if version > schemaVersion {
		return 0, fmt.Errorf("%w：库为 v%d，当前程序只支持到 v%d。请升级到对应版本的程序，或从升级前的备份恢复该库",
			ErrSchemaTooNew, version, schemaVersion)
	}
	return version, nil
}

// setSchemaVersion 在迁移全部成功后写入版本号。PRAGMA 不支持绑定参数，故用常量拼接。
func (s *Store) setSchemaVersion() error {
	var version int
	if err := s.db.Get(&version, `PRAGMA user_version`); err != nil {
		return err
	}
	if version == schemaVersion {
		return nil
	}
	_, err := s.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
	return err
}

type migrationExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
	Get(dest any, query string, args ...any) error
	Select(dest any, query string, args ...any) error
}

// runMigrationOnce 在事务中执行一次性迁移并登记。进程如果在迁移中途崩溃，
// 数据变更和 schema_migrations 记录会一起回滚，避免下次启动误以为迁移已完成。
// 已应用的迁移先用一条无锁 SELECT 快速跳过：否则每次启动都要为 10+ 个迁移各开一个
// BEGIN IMMEDIATE 写事务（_txlock=immediate），与其它实例的启动/写入无谓竞争。
func (s *Store) runMigrationOnceWithSet(applied map[string]bool, name string, fn func(migrationExecutor) error) error {
	if applied[name] {
		return nil
	}
	if err := s.runMigrationOnce(name, fn); err != nil {
		return err
	}
	applied[name] = true
	return nil
}

func (s *Store) runMigrationOnce(name string, fn func(migrationExecutor) error) error {
	var applied int
	if err := s.db.Get(&applied, `SELECT COUNT(*) FROM schema_migrations WHERE name = ?`, name); err != nil {
		return err
	}
	if applied > 0 {
		return nil
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 事务内二次确认：上面的无锁检查与这里之间可能有其它实例完成了同一迁移。
	var count int
	if err := tx.Get(&count, `SELECT COUNT(*) FROM schema_migrations WHERE name = ?`, name); err != nil {
		return err
	}
	if count > 0 {
		return tx.Commit()
	}
	if err := fn(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations (name, applied_at) VALUES (?, ?)`, name, formatSortableTime(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
}

// addMissingColumns 补齐历史库缺失的列。"检查列是否存在"与 ALTER TABLE 之间必须原子，
// 否则多个进程同时首次启动时会有一方撞上 "duplicate column name" 而启动失败，
// 故整体放进一个事务（DSN 已设 _txlock=immediate，事务开头即取写锁）。
func (s *Store) addMissingColumns() error {
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback() // Commit 后为 no-op

	// 使用有序切片而不是 map：ALTER 顺序固定，失败/日志可复现（功能上各列独立）。
	columns := []struct {
		table     string
		name      string
		statement string
	}{
		{"app_config", "additional_cookies", `ALTER TABLE app_config ADD COLUMN additional_cookies TEXT NOT NULL DEFAULT ''`},
		{"app_config", "auto_follow_protected", `ALTER TABLE app_config ADD COLUMN auto_follow_protected BOOLEAN NOT NULL DEFAULT 0`},
		{"app_config", "include_nested_tweet_media", `ALTER TABLE app_config ADD COLUMN include_nested_tweet_media BOOLEAN NOT NULL DEFAULT 0`},
		{"app_config", "incremental_archive", `ALTER TABLE app_config ADD COLUMN incremental_archive BOOLEAN NOT NULL DEFAULT 0`},
		{"app_config", "file_naming_mode", `ALTER TABLE app_config ADD COLUMN file_naming_mode TEXT NOT NULL DEFAULT 'tweet_text'`},
		{"app_config", "max_filename_length", `ALTER TABLE app_config ADD COLUMN max_filename_length INTEGER NOT NULL DEFAULT 120`},
		{"app_config", "storage_type", `ALTER TABLE app_config ADD COLUMN storage_type TEXT NOT NULL DEFAULT 'local'`},
		{"app_config", "archive_filter_json", `ALTER TABLE app_config ADD COLUMN archive_filter_json TEXT NOT NULL DEFAULT ''`},
		{"app_config", "write_metadata_sidecar", `ALTER TABLE app_config ADD COLUMN write_metadata_sidecar BOOLEAN NOT NULL DEFAULT 0`},
		{"app_config", "offline_thumbnails", `ALTER TABLE app_config ADD COLUMN offline_thumbnails BOOLEAN NOT NULL DEFAULT 0`},
		// 旧计划可能混入已拒绝请求的分组，升级后须重新选择。
		{"media_dedup_groups", "cleanup_job_id", `ALTER TABLE media_dedup_groups ADD COLUMN cleanup_job_id INTEGER NOT NULL DEFAULT 0;
UPDATE media_dedup_groups SET status='pending',keep_path='' WHERE status='planned'`},
		{"jobs", "filter_json", `ALTER TABLE jobs ADD COLUMN filter_json TEXT NOT NULL DEFAULT ''`},
		{"jobs", "sqlite_busy_seconds", `ALTER TABLE jobs ADD COLUMN sqlite_busy_seconds INTEGER NOT NULL DEFAULT 0`},
		{"jobs", "target_status", `ALTER TABLE jobs ADD COLUMN target_status TEXT NOT NULL DEFAULT ''`},
		{"jobs", "history_cleared", `ALTER TABLE jobs ADD COLUMN history_cleared BOOLEAN NOT NULL DEFAULT 0`},
		{"archive_schedules", "cron_expr", `ALTER TABLE archive_schedules ADD COLUMN cron_expr TEXT NOT NULL DEFAULT ''`},
		{"archive_schedules", "timezone", `ALTER TABLE archive_schedules ADD COLUMN timezone TEXT NOT NULL DEFAULT ''`},
		{"downloads", "starred", `ALTER TABLE downloads ADD COLUMN starred BOOLEAN NOT NULL DEFAULT 0`},
		// 归档库按用户分组展示时用来显示头像；旧库的历史用户为空，由前端回退成首字母。
		{"users", "avatar_url", `ALTER TABLE users ADD COLUMN avatar_url TEXT NOT NULL DEFAULT ''`},
		// user_entities：增量归档早停游标（可配置开关）
		{"user_entities", "last_seen_tweet_id", `ALTER TABLE user_entities ADD COLUMN last_seen_tweet_id TEXT NOT NULL DEFAULT ''`},
		// user_entities：定时任务每 7 天全量扫描一次的基线（v9）。
		{"user_entities", "last_full_scan_at", `ALTER TABLE user_entities ADD COLUMN last_full_scan_at DATETIME`},
		{"downloads", "preview_url", `ALTER TABLE downloads ADD COLUMN preview_url TEXT NOT NULL DEFAULT ''`},
		// downloads：媒体身份键（同一媒体内容的稳定键），用于跨推文/跨目录去重与复用。
		{"downloads", "media_key", `ALTER TABLE downloads ADD COLUMN media_key TEXT NOT NULL DEFAULT ''`},
		{"downloads", "content_hash", `ALTER TABLE downloads ADD COLUMN content_hash TEXT NOT NULL DEFAULT ''`},
		// failed_tweets：指数退避重试（P1-8）
		{"failed_tweets", "retry_count", `ALTER TABLE failed_tweets ADD COLUMN retry_count INTEGER NOT NULL DEFAULT 0`},
		{"failed_tweets", "next_retry_at", `ALTER TABLE failed_tweets ADD COLUMN next_retry_at DATETIME`},
		// archive_schedules：计划领取的整数乐观锁（v5）。
		{"archive_schedules", "claim_version", `ALTER TABLE archive_schedules ADD COLUMN claim_version INTEGER NOT NULL DEFAULT 0`},
		// download_roots：最近登记/使用时间，供 PruneDownloadRoots 排序（v5）。
		{"download_roots", "last_seen_at", `ALTER TABLE download_roots ADD COLUMN last_seen_at DATETIME`},
		// jobs：排队公平性与限流冷却（v8）。
		{"jobs", "enqueued_at", `ALTER TABLE jobs ADD COLUMN enqueued_at DATETIME`},
		{"jobs", "available_at", `ALTER TABLE jobs ADD COLUMN available_at DATETIME`},
		{"jobs", "source", `ALTER TABLE jobs ADD COLUMN source TEXT NOT NULL DEFAULT 'manual'`},
		// jobs：整数排序/冷却键（v8）。避免依赖 SQLite 对 RFC3339Nano 的解析。
		{"jobs", "enqueue_ns", `ALTER TABLE jobs ADD COLUMN enqueue_ns INTEGER NOT NULL DEFAULT 0`},
		{"jobs", "available_ns", `ALTER TABLE jobs ADD COLUMN available_ns INTEGER NOT NULL DEFAULT 0`},
		// jobs：限流累计推迟时长（v9）。
		{"jobs", "deferred_seconds", `ALTER TABLE jobs ADD COLUMN deferred_seconds INTEGER NOT NULL DEFAULT 0`},
	}
	for _, column := range columns {
		var exists int
		// pragma_table_info 不接受绑定参数作为表名，这里拼接的是上方的常量表名。
		query := fmt.Sprintf(`SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name = ?`, column.table)
		if err := tx.Get(&exists, query, column.name); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := tx.Exec(column.statement); err != nil {
				return err
			}
		}
	}
	// 幂等回填：若上次在 ALTER 与回填之间崩溃，这里仍会补上。
	if _, err := tx.Exec(`UPDATE jobs SET enqueued_at = created_at WHERE enqueued_at IS NULL OR enqueued_at = ''`); err != nil {
		return err
	}
	// enqueue_ns 需要 Go 侧解析时间：SQLite 日期函数不接受驱动写入的 9 位小数秒。
	type legacyJob struct {
		ID         int64     `db:"id"`
		CreatedAt  time.Time `db:"created_at"`
		EnqueuedAt time.Time `db:"enqueued_at"`
	}
	var pendingNS []legacyJob
	if err := tx.Select(&pendingNS, `
SELECT id, created_at, COALESCE(enqueued_at, created_at) AS enqueued_at
FROM jobs WHERE enqueue_ns = 0`); err != nil {
		return err
	}
	for _, row := range pendingNS {
		at := row.EnqueuedAt
		if at.IsZero() {
			at = row.CreatedAt
		}
		if _, err := tx.Exec(`UPDATE jobs SET enqueue_ns = ? WHERE id = ?`, at.UnixNano(), row.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) deduplicateDownloads(exec migrationExecutor) error {
	_, err := exec.Exec(`
	DELETE FROM downloads
	WHERE tweet_id <> ''
	  AND id NOT IN (
		SELECT MIN(id)
		FROM downloads
		WHERE tweet_id <> ''
		GROUP BY tweet_id, media_url
	  )`)
	return err
}

// deduplicateDownloadsMediaURLOnly 清理 tweet_id 为空（直接媒体 URL 任务）的历史重复行，
// 为随后 addMissingIndexes 创建的 (media_url) WHERE tweet_id = ” 唯一索引扫清障碍。
func (s *Store) deduplicateDownloadsMediaURLOnly(exec migrationExecutor) error {
	_, err := exec.Exec(`
	DELETE FROM downloads
	WHERE tweet_id = ''
	  AND media_url <> ''
	  AND id NOT IN (
		SELECT MIN(id)
		FROM downloads
		WHERE tweet_id = '' AND media_url <> ''
		GROUP BY media_url
	  )`)
	return err
}

// normalizeDownloadsMediaURL 规范化历史 downloads 记录中的 media_url（去掉 ?tag= 等易变参数），
// 使旧记录与规范化后的去重键一致，随后由 deduplicateDownloads 清理因规范化产生的重复行。
// 幂等：无待规范化的行时直接返回，不动索引。
func (s *Store) normalizeDownloadsMediaURL(exec migrationExecutor) error {
	type downloadRow struct {
		ID       int64  `db:"id"`
		MediaURL string `db:"media_url"`
	}
	changed := false
	var lastID int64
	for {
		var rows []downloadRow
		if err := exec.Select(&rows, `SELECT id, media_url FROM downloads WHERE id > ? AND tweet_id <> '' AND media_url <> '' AND media_url LIKE '%tag=%' ORDER BY id LIMIT 1000`, lastID); err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			normalized := downloader.NormalizeMediaURL(row.MediaURL)
			if normalized == row.MediaURL {
				continue
			}
			if !changed {
				// The index must stay absent until duplicates across all batches are removed.
				if _, err := exec.Exec(`DROP INDEX IF EXISTS idx_downloads_tweet_media_unique`); err != nil {
					return err
				}
				changed = true
			}
			if _, err := exec.Exec(`UPDATE downloads SET media_url = ? WHERE id = ?`, normalized, row.ID); err != nil {
				return err
			}
		}
		lastID = rows[len(rows)-1].ID
	}
	if !changed {
		return nil
	}
	// 去重 + 重建索引必须留在本事务内：索引一旦随事务提交而持久缺失，后续每个
	// runMigrationOnce 都会各自提交，在 addMissingIndexes 重建之前的这段窗口里，
	// CreateDownload 的 ON CONFLICT(tweet_id, media_url) 会因为找不到对应唯一约束而
	// 全部失败（SQL logic error ... does not match any PRIMARY KEY or UNIQUE constraint）。
	// 规范化只会在 tweet_id <> '' 分组里造成重复，故这里复用 deduplicateDownloads 的清理；
	// 它是幂等的，随后作为独立迁移再跑一次即为空操作。
	if err := s.deduplicateDownloads(exec); err != nil {
		return err
	}
	if _, err := exec.Exec(`
	CREATE UNIQUE INDEX IF NOT EXISTS idx_downloads_tweet_media_unique
	ON downloads (tweet_id, media_url)
	WHERE tweet_id <> ''`); err != nil {
		return err
	}
	return nil
}

// backfillDownloadsMediaKey 为历史 downloads 记录补齐媒体身份键（新增列默认为空）。
// 身份键在写入入口由 downloader.MediaIdentity 计算，新记录无需回填；一次性执行，
// 只为让旧记录也能参与"同一媒体已有可用文件即跳过"的判定。
func (s *Store) backfillDownloadsMediaKey(exec migrationExecutor) error {
	type downloadRow struct {
		ID       int64  `db:"id"`
		MediaURL string `db:"media_url"`
	}
	var lastID int64
	for {
		var rows []downloadRow
		if err := exec.Select(&rows, `SELECT id, media_url FROM downloads WHERE id > ? AND media_key = '' AND media_url <> '' ORDER BY id LIMIT 1000`, lastID); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			key := downloader.MediaIdentity(row.MediaURL)
			if key == "" {
				continue
			}
			if _, err := exec.Exec(`UPDATE downloads SET media_key = ? WHERE id = ?`, key, row.ID); err != nil {
				return err
			}
		}
		lastID = rows[len(rows)-1].ID
	}
}

// rekeyDownloadsMediaFormats 按当前 downloader.MediaIdentity 重算全部 media_key。最初
// 用于 format 加入身份键后的重算；身份规则再变化时以新的迁移名重新登记它即可。
func (s *Store) rekeyDownloadsMediaFormats(exec migrationExecutor) error {
	type downloadRow struct {
		ID       int64  `db:"id"`
		MediaURL string `db:"media_url"`
		MediaKey string `db:"media_key"`
	}
	var lastID int64
	for {
		var rows []downloadRow
		if err := exec.Select(&rows, `SELECT id, media_url, media_key FROM downloads WHERE id > ? AND media_url <> '' ORDER BY id LIMIT 1000`, lastID); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			key := downloader.MediaIdentity(row.MediaURL)
			if key != row.MediaKey {
				if _, err := exec.Exec(`UPDATE downloads SET media_key = ? WHERE id = ?`, key, row.ID); err != nil {
					return err
				}
			}
		}
		lastID = rows[len(rows)-1].ID
	}
}

// backfillDownloadPreviewURLs restores the CDN poster URL for historical
// Twitter video records created before preview_url was persisted. It is a
// one-time migration so opening the gallery no longer needs to derive this
// value across the whole downloads table.
func (s *Store) backfillDownloadPreviewURLs(exec migrationExecutor) error {
	type row struct {
		ID       int64  `db:"id"`
		MediaURL string `db:"media_url"`
	}
	var lastID int64
	for {
		var rows []row
		if err := exec.Select(&rows, `
SELECT id, media_url
FROM downloads
WHERE id > ? AND preview_url = '' AND media_url <> '' ORDER BY id LIMIT 1000`, lastID); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, item := range rows {
			previewURL := deriveVideoPreviewURL(item.MediaURL)
			if previewURL == "" {
				continue
			}
			if _, err := exec.Exec(`UPDATE downloads SET preview_url = ? WHERE id = ? AND preview_url = ''`, previewURL, item.ID); err != nil {
				return err
			}
		}
		lastID = rows[len(rows)-1].ID
	}
}

// rederiveDownloadPreviewURLs re-derives stored poster URLs that were written
// by the earlier derivation. 旧版推导直接把 .mp4 换成 .jpg，得到 /vid/…jpg 形式的
// 死链（真实缩略图在 /img/ 下），历史媒体因此大面积 404。我们推导出的地址带有
// ?name=small 特征（API 解析到的 media_url_https 无查询串），据此挑出旧值并用
// 修正后的推导重写；解析得到真实海报地址的记录不受影响。
func (s *Store) rederiveDownloadPreviewURLs(exec migrationExecutor) error {
	type row struct {
		ID         int64  `db:"id"`
		MediaURL   string `db:"media_url"`
		PreviewURL string `db:"preview_url"`
	}
	var lastID int64
	for {
		var rows []row
		if err := exec.Select(&rows, `
SELECT id, media_url, preview_url
FROM downloads
WHERE id > ? AND media_url LIKE '%video.twimg.com%'
  AND (preview_url LIKE '%name=small%' OR preview_url LIKE '%/vid/%') ORDER BY id LIMIT 1000`, lastID); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, item := range rows {
			previewURL := deriveVideoPreviewURL(item.MediaURL)
			if previewURL == "" || previewURL == item.PreviewURL {
				continue
			}
			if _, err := exec.Exec(`UPDATE downloads SET preview_url = ? WHERE id = ? AND preview_url = ?`, previewURL, item.ID, item.PreviewURL); err != nil {
				return err
			}
		}
		lastID = rows[len(rows)-1].ID
	}
}

// dropSMBWebDAVConfigColumns 删除历史版本 app_config 中遗留的 SMB/WebDAV 配置列，
// 连同其中的明文密码一并清除（SMB/WebDAV 存储后端已移除）。
// dropUniqueUsersScreenName 把 users.screen_name 的唯一索引换成普通索引。X 允许改名，
// 旧用户名也可能被他人注册：库里残留旧名时，新用户的 UpsertUser（只处理 id 冲突）
// 会撞上唯一约束，导致该用户的归档每次都失败。代码里没有依赖 screen_name 唯一性的查询。
func (s *Store) dropUniqueUsersScreenName(exec migrationExecutor) error {
	_, err := exec.Exec(`
DROP INDEX IF EXISTS idx_users_screen_name;
CREATE INDEX IF NOT EXISTS idx_users_screen_name ON users (screen_name);`)
	return err
}

// migrateUserEntitiesToKindDirs 把旧版归档实体目录（<root>/users/<显示名(handle)>）
// 迁移到媒体存储的按类型目录（默认 <root>/image/<handle>、<root>/video/<handle>），
// 保留增量游标与媒体计数，避免升级后所有用户重新全量扫描。仅在存储策略启用、且目录
// 模板按资源类型分目录时迁移；无法确定目标目录时保持原样。磁盘上的旧 users 目录不会
// 被删除，由用户自行清理。
func (s *Store) migrateUserEntitiesToKindDirs(exec migrationExecutor) error {
	var storedRoot string
	if err := exec.Get(&storedRoot, `SELECT download_dir FROM app_config WHERE id = 1`); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	storedRoot = strings.TrimSpace(storedRoot)
	effectiveRoot := strings.TrimSpace(config.EffectiveDownloadDir(config.AppConfig{DownloadDir: storedRoot}))
	normalizeRoot := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return ""
		}
		if abs, err := filepath.Abs(raw); err == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(raw)
	}
	effectiveRoot = normalizeRoot(effectiveRoot)
	storedRoot = normalizeRoot(storedRoot)
	oldParents := make([]string, 0, 2)
	seenParents := make(map[string]struct{}, 2)
	for _, r := range []string{effectiveRoot, storedRoot} {
		if r == "" {
			continue
		}
		p := filepath.Join(r, "users")
		if _, dup := seenParents[p]; dup {
			continue
		}
		seenParents[p] = struct{}{}
		oldParents = append(oldParents, p)
	}
	if len(oldParents) == 0 {
		return nil
	}
	var raw string
	var document config.StorageDocument
	if err := exec.Get(&raw, `SELECT document FROM storage_versions ORDER BY version DESC LIMIT 1`); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			document = config.DefaultStorage(effectiveRoot)
		} else {
			return err
		}
	} else if err := json.Unmarshal([]byte(raw), &document); err != nil || !document.Enabled {
		return nil
	}

	type kindDir struct {
		parent string
		name   string
	}
	renderDirs := func(screen string) ([]kindDir, bool) {
		dirs := make([]kindDir, 0, len(config.AssetKinds))
		seen := make(map[string]struct{}, len(config.AssetKinds))
		for _, kind := range config.AssetKinds {
			rule, target, err := document.Rule(kind)
			if err != nil {
				return nil, false
			}
			rel, ok := renderUserKindDir(rule, kind, screen)
			if !ok {
				return nil, false
			}
			var kd kindDir
			if target.Type == "s3" {
				kd = kindDir{
					parent: path.Join("s3:"+target.ID, path.Dir(rel)),
					name:   path.Base(rel),
				}
			} else {
				targetRoot := normalizeRoot(target.Root)
				if targetRoot == "" {
					targetRoot = effectiveRoot
				}
				if targetRoot == "" {
					return nil, false
				}
				full := filepath.Join(targetRoot, filepath.FromSlash(rel))
				kd = kindDir{parent: filepath.Dir(full), name: filepath.Base(full)}
			}
			key := kd.parent + "\x00" + kd.name
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			dirs = append(dirs, kd)
		}
		return dirs, len(dirs) > 0
	}

	type oldEntity struct {
		ID              int64         `db:"id"`
		UserID          string        `db:"user_id"`
		ScreenName      string        `db:"screen_name"`
		LatestRelease   sql.NullTime  `db:"latest_release_time"`
		MediaCount      sql.NullInt64 `db:"media_count"`
		LastSeenTweetID string        `db:"last_seen_tweet_id"`
		LastFullScanAt  sql.NullTime  `db:"last_full_scan_at"`
	}
	now := time.Now().UTC()
	for _, oldParent := range oldParents {
		lastID := int64(0)
		for {
			rows := []oldEntity{}
			if err := exec.Select(&rows, `
SELECT ue.id, ue.user_id, COALESCE(u.screen_name, '') AS screen_name,
	ue.latest_release_time, ue.media_count, ue.last_seen_tweet_id, ue.last_full_scan_at
FROM user_entities ue LEFT JOIN users u ON u.id = ue.user_id
WHERE ue.parent_dir = ? AND ue.id > ?
ORDER BY ue.id
LIMIT 1000`, oldParent, lastID); err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			for _, row := range rows {
				lastID = row.ID
				if row.ScreenName == "" {
					continue
				}
				dirs, ok := renderDirs(row.ScreenName)
				if !ok {
					continue
				}
				primary := dirs[0]
				// 旧行升级为主目录行；若目标目录已有行（升级中途曾被新代码写过），把旧行上
				// 不冲突的 failed_tweets 迁移过去再删掉旧行，保留目标行及其游标。
				var targetID int64
				err := exec.Get(&targetID, `SELECT id FROM user_entities WHERE user_id = ? AND parent_dir = ?`, row.UserID, primary.parent)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if err == nil && targetID != row.ID {
					if _, err := exec.Exec(`UPDATE OR IGNORE failed_tweets SET entity_id = ? WHERE entity_id = ?`, targetID, row.ID); err != nil {
						return err
					}
					if _, err := exec.Exec(`DELETE FROM user_entities WHERE id = ?`, row.ID); err != nil {
						return err
					}
				} else {
					if _, err := exec.Exec(`UPDATE user_entities SET parent_dir = ?, name = ? WHERE id = ?`, primary.parent, primary.name, row.ID); err != nil {
						return err
					}
				}
				for _, extra := range dirs[1:] {
					if _, err := exec.Exec(`
INSERT OR IGNORE INTO user_entities
	(user_id, name, parent_dir, latest_release_time, media_count, last_seen_tweet_id, last_full_scan_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
						row.UserID, extra.name, extra.parent, row.LatestRelease, row.MediaCount, row.LastSeenTweetID, row.LastFullScanAt, now); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// cleanPollutedS3ParentDir 从被旧 normalizeParentDir 拼上当前工作目录的 S3 虚拟路径
// （如 /app/s3:<targetID>/image 或 C:\app\s3:<targetID>\image）中提取出规范的
// s3:<targetID>/... 形式。已是规范形式或不含 S3 标记时返回 false。
func cleanPollutedS3ParentDir(parent string) (string, bool) {
	trimmed := strings.TrimSpace(parent)
	if trimmed == "" || strings.HasPrefix(strings.ToLower(trimmed), "s3:") {
		return "", false
	}
	normalized := strings.ReplaceAll(trimmed, `\`, "/")
	lower := strings.ToLower(normalized)
	found := -1
	search := 0
	for {
		idx := strings.Index(lower[search:], "s3:")
		if idx < 0 {
			break
		}
		pos := search + idx
		if pos == 0 || normalized[pos-1] == '/' {
			rest := normalized[pos+4:]
			id := rest
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				id = rest[:slash]
			}
			if id != "" && !strings.ContainsAny(id, " \t\r\n:") {
				found = pos
			}
		}
		search = pos + 3
	}
	if found < 0 {
		return "", false
	}
	cleaned := path.Clean(strings.TrimRight(normalized[found:], "/"))
	if cleaned == "" || cleaned == "." || strings.EqualFold(cleaned, trimmed) {
		return "", false
	}
	return cleaned, true
}

func migrationTimestampAfter(a, b string) bool {
	pa, okA := parseStoredTimestamp(a)
	pb, okB := parseStoredTimestamp(b)
	if okA && okB {
		return pa.After(pb)
	}
	return a > b
}

// normalizeLegacyS3ParentDirs 清洗历史污染的用户/列表实体目录并合并同实体的规范副本。
func (s *Store) normalizeLegacyS3ParentDirs(exec migrationExecutor) error {
	type userEntityRow struct {
		ID              int64          `db:"id"`
		UserID          string         `db:"user_id"`
		Name            string         `db:"name"`
		ParentDir       string         `db:"parent_dir"`
		LatestRelease   sql.NullString `db:"latest_release_time"`
		MediaCount      sql.NullInt64  `db:"media_count"`
		LastSeenTweetID string         `db:"last_seen_tweet_id"`
		LastFullScanAt  sql.NullString `db:"last_full_scan_at"`
		UpdatedAt       string         `db:"updated_at"`
	}
	selectUserEntity := `SELECT id AS id, user_id AS user_id, name AS name, parent_dir AS parent_dir,
		CAST(latest_release_time AS TEXT) AS latest_release_time,
		CAST(media_count AS INTEGER) AS media_count,
		last_seen_tweet_id AS last_seen_tweet_id,
		CAST(last_full_scan_at AS TEXT) AS last_full_scan_at,
		COALESCE(CAST(updated_at AS TEXT), '') AS updated_at
		FROM user_entities`
	lastID := int64(0)
	for {
		rows := []userEntityRow{}
		if err := exec.Select(&rows, selectUserEntity+` WHERE id > ? AND parent_dir LIKE '%s3:%' ORDER BY id LIMIT 500`, lastID); err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastID = row.ID
			clean, dirty := cleanPollutedS3ParentDir(row.ParentDir)
			if !dirty {
				continue
			}
			var target userEntityRow
			err := exec.Get(&target, selectUserEntity+` WHERE user_id = ? AND parent_dir = ? ORDER BY id LIMIT 1`, row.UserID, clean)
			if errors.Is(err, sql.ErrNoRows) {
				if _, err := exec.Exec(`UPDATE user_entities SET parent_dir = ? WHERE id = ?`, clean, row.ID); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if target.ID != row.ID {
				if _, err := exec.Exec(`UPDATE OR IGNORE failed_tweets SET entity_id = ? WHERE entity_id = ?`, target.ID, row.ID); err != nil {
					return err
				}
				preferPolluted := migrationTimestampAfter(row.UpdatedAt, target.UpdatedAt) || (row.LastSeenTweetID != "" && target.LastSeenTweetID == "")
				if preferPolluted {
					name := row.Name
					if name == "" {
						name = target.Name
					}
					updatedAt := row.UpdatedAt
					if updatedAt == "" {
						updatedAt = target.UpdatedAt
					}
					if _, err := exec.Exec(`UPDATE user_entities SET name = ?, latest_release_time = ?, media_count = ?, last_seen_tweet_id = ?, last_full_scan_at = ?, updated_at = ? WHERE id = ?`,
						name, row.LatestRelease, row.MediaCount, row.LastSeenTweetID, row.LastFullScanAt, updatedAt, target.ID); err != nil {
						return err
					}
				}
				if _, err := exec.Exec(`DELETE FROM user_entities WHERE id = ?`, row.ID); err != nil {
					return err
				}
			}
		}
	}

	type listEntityRow struct {
		ID        int64  `db:"id"`
		ListID    string `db:"list_id"`
		Name      string `db:"name"`
		ParentDir string `db:"parent_dir"`
		UpdatedAt string `db:"updated_at"`
	}
	selectListEntity := `SELECT id AS id, list_id AS list_id, name AS name, parent_dir AS parent_dir,
		COALESCE(CAST(updated_at AS TEXT), '') AS updated_at FROM list_entities`
	lastID = 0
	for {
		rows := []listEntityRow{}
		if err := exec.Select(&rows, selectListEntity+` WHERE id > ? AND parent_dir LIKE '%s3:%' ORDER BY id LIMIT 500`, lastID); err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastID = row.ID
			clean, dirty := cleanPollutedS3ParentDir(row.ParentDir)
			if !dirty {
				continue
			}
			var target listEntityRow
			err := exec.Get(&target, selectListEntity+` WHERE list_id = ? AND parent_dir = ? ORDER BY id LIMIT 1`, row.ListID, clean)
			if errors.Is(err, sql.ErrNoRows) {
				if _, err := exec.Exec(`UPDATE list_entities SET parent_dir = ? WHERE id = ?`, clean, row.ID); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if target.ID != row.ID {
				if _, err := exec.Exec(`UPDATE OR IGNORE user_links SET list_entity_id = ? WHERE list_entity_id = ?`, target.ID, row.ID); err != nil {
					return err
				}
				if migrationTimestampAfter(row.UpdatedAt, target.UpdatedAt) {
					name := row.Name
					if name == "" {
						name = target.Name
					}
					if _, err := exec.Exec(`UPDATE list_entities SET name = ?, updated_at = ? WHERE id = ?`, name, row.UpdatedAt, target.ID); err != nil {
						return err
					}
				}
				if _, err := exec.Exec(`DELETE FROM list_entities WHERE id = ?`, row.ID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// renderUserKindDir 渲染只依赖 {kind}/{username} 的资产目录模板。模板含推文级变量
// 时返回 ok=false，让迁移保持旧布局。
func renderUserKindDir(rule config.AssetRule, kind config.AssetKind, screen string) (string, bool) {
	template := strings.ReplaceAll(rule.DirectoryTemplate, "{kind}", string(kind))
	template = strings.ReplaceAll(template, "{username}", screen)
	if strings.ContainsAny(template, "{}") {
		return "", false
	}
	separate := rule.SeparateFolder != nil && *rule.SeparateFolder && !strings.Contains(rule.DirectoryTemplate, "{kind}")
	if !separate && !strings.Contains(rule.DirectoryTemplate, "{kind}") {
		return "", false
	}
	if separate {
		template = path.Join(string(kind), template)
	}
	cleaned := path.Join(rule.Prefix, template)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func (s *Store) dropSMBWebDAVConfigColumns(exec migrationExecutor) error {
	columns := []string{
		"smb_host", "smb_port", "smb_share", "smb_path", "smb_domain",
		"smb_username", "smb_password", "webdav_url", "webdav_path",
		"webdav_username", "webdav_password",
	}
	for _, name := range columns {
		var exists int
		if err := exec.Get(&exists, `SELECT COUNT(*) FROM pragma_table_info('app_config') WHERE name = ?`, name); err != nil {
			return err
		}
		if exists > 0 {
			// 列名来自上面的硬编码白名单（不是用户输入），ALTER TABLE 不支持绑定列名。
			if _, err := exec.Exec(`ALTER TABLE app_config DROP COLUMN ` + name); err != nil {
				return err
			}
		}
	}
	return nil
}

// dropUserPreviousNames 删除只写不读的 user_previous_names 表及其触发器（v5）。
// 触发器必须在表之前删除；DROP ... IF EXISTS 保证重复执行幂等。
func (s *Store) dropUserPreviousNames(exec migrationExecutor) error {
	_, err := exec.Exec(`
DROP TRIGGER IF EXISTS trg_users_name_history;
DROP TABLE IF EXISTS user_previous_names;`)
	return err
}

func (s *Store) addMissingIndexes() error {
	_, err := s.db.Exec(`
	CREATE INDEX IF NOT EXISTS idx_jobs_pending_queue
	ON jobs (status, available_ns, enqueue_ns, id);
	CREATE INDEX IF NOT EXISTS idx_jobs_kind_status
	ON jobs (kind, status);
	CREATE INDEX IF NOT EXISTS idx_jobs_kind_input_id
	ON jobs (kind, input, id DESC);
	CREATE INDEX IF NOT EXISTS idx_jobs_kind_created_at_id
	ON jobs (kind, created_at DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_jobs_status_created_at_id
	ON jobs (status, created_at DESC, id DESC);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_downloads_tweet_media_unique
	ON downloads (tweet_id, media_url)
	WHERE tweet_id <> '';
	CREATE UNIQUE INDEX IF NOT EXISTS idx_downloads_media_url_unique
	ON downloads (media_url)
	WHERE tweet_id = '' AND media_url <> '';
	CREATE INDEX IF NOT EXISTS idx_downloads_job_created_at
	ON downloads (job_id, created_at DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_downloads_media_key
	ON downloads (media_key);
	CREATE INDEX IF NOT EXISTS idx_downloads_media_key_path
	ON downloads (media_key, file_path)
	WHERE media_key <> '' AND file_path <> '';
	CREATE INDEX IF NOT EXISTS idx_downloads_file_path_created
	ON downloads (file_path, created_at DESC, id DESC)
	WHERE file_path <> '';
	CREATE INDEX IF NOT EXISTS idx_failed_media_job_created_at
	ON failed_media (job_id, created_at DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_failed_tweets_updated_at
	ON failed_tweets (updated_at);
	-- 自动重试（AutoRetryFailed 默认开启）的到期判断每 2s 触发一次，没有索引就是全表扫描。
	CREATE INDEX IF NOT EXISTS idx_failed_tweets_next_retry_at
	ON failed_tweets (next_retry_at);
	-- 保留策略 PruneFailedRecords 按时间删除；列表按时间倒序，均无可用前缀列。
	CREATE INDEX IF NOT EXISTS idx_failed_media_created_at
	ON failed_media (created_at);
	CREATE INDEX IF NOT EXISTS idx_unavailable_media_updated_at
	ON unavailable_media (updated_at);
	CREATE INDEX IF NOT EXISTS idx_user_entities_parent_user
	ON user_entities (parent_dir, user_id);
	-- 媒体库分页按 file_path 去重分组（ROW_NUMBER PARTITION BY + GROUP BY）。
	CREATE INDEX IF NOT EXISTS idx_downloads_file_path
	ON downloads (file_path);
	-- 归档循环里每条成功推文都会 DeleteFailedTweetsByTweetID；没有该索引时是
	-- 全表扫描 + 写锁持有。job_id 供按任务统计失败数。
	CREATE INDEX IF NOT EXISTS idx_failed_tweets_tweet_id
	ON failed_tweets (tweet_id);
	CREATE INDEX IF NOT EXISTS idx_failed_tweets_job_id
	ON failed_tweets (job_id);
	CREATE INDEX IF NOT EXISTS idx_failed_media_media_url
	ON failed_media (media_url);
	-- 部分索引：归一化完成后保持 0 字节，使 hasLegacyDownloadCreatedAt 常量时间返回。
	CREATE INDEX IF NOT EXISTS idx_downloads_legacy_created_at
	ON downloads (id)
	WHERE created_at <> '' AND (length(created_at) <> 30 OR substr(created_at, 11, 1) <> 'T' OR substr(created_at, 30, 1) <> 'Z');
	-- 重复哈希统计（GetStorageStats）的覆盖索引。
	CREATE INDEX IF NOT EXISTS idx_downloads_content_hash_path
	ON downloads (content_hash, file_path)
	WHERE content_hash <> '' AND file_path <> '';
	`)
	return err
}

func rebuildPerfIndexesV28(exec migrationExecutor) error {
	_, err := exec.Exec(`
	DROP INDEX IF EXISTS idx_jobs_status_created_at;
	DROP INDEX IF EXISTS idx_user_links_user_id;
	DROP INDEX IF EXISTS idx_avatar_cache_user_id;
	DROP INDEX IF EXISTS idx_api_tokens_hash;
	DROP INDEX IF EXISTS idx_downloads_content_hash;
	DROP INDEX IF EXISTS idx_downloads_job_created_at;
	CREATE INDEX idx_downloads_job_created_at ON downloads (job_id, created_at DESC, id DESC);
	DROP INDEX IF EXISTS idx_failed_media_job_created_at;
	CREATE INDEX idx_failed_media_job_created_at ON failed_media (job_id, created_at DESC, id DESC);
	DROP INDEX IF EXISTS idx_tweets_starred;
	CREATE INDEX idx_tweets_starred ON tweets (starred, published_at DESC, id DESC);
	DROP INDEX IF EXISTS idx_tweets_author;
	CREATE INDEX idx_tweets_author ON tweets (author_id, published_at DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_jobs_kind_created_at_id ON jobs (kind, created_at DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_downloads_media_key_path ON downloads (media_key, file_path) WHERE media_key <> '' AND file_path <> '';
	CREATE INDEX IF NOT EXISTS idx_downloads_file_path_created ON downloads (file_path, created_at DESC, id DESC) WHERE file_path <> '';
	CREATE INDEX IF NOT EXISTS idx_tweet_jobs_pending ON tweet_jobs (job_id, tweet_id) WHERE media_status = 'pending';
	`)
	return err
}

// normalizeAuxSortableTimestamps 将辅助表（archive_schedules / jobs / failed_tweets /
// failed_media / unavailable_media）中的历史时间戳统一改写为定宽 UTC sortableTimestampLayout。
func (s *Store) normalizeAuxSortableTimestamps(exec migrationExecutor) error {
	type tsBatchRow struct {
		Key int64  `db:"row_key"`
		V0  string `db:"v0"`
		V1  string `db:"v1"`
		V2  string `db:"v2"`
		V3  string `db:"v3"`
	}
	type tableSpec struct {
		table   string
		keyCol  string
		columns []string
	}
	specs := []tableSpec{
		{"archive_schedules", "id", []string{"last_run_at", "next_run_at", "created_at", "updated_at"}},
		{"jobs", "id", []string{"created_at", "updated_at", "enqueued_at", "available_at"}},
		{"failed_tweets", "id", []string{"next_retry_at", "created_at", "updated_at"}},
		{"failed_media", "id", []string{"created_at"}},
		{"unavailable_media", "rowid", []string{"created_at", "updated_at"}},
	}
	for _, spec := range specs {
		nonSortableConds := make([]string, len(spec.columns))
		selectExprs := make([]string, 4)
		for i := 0; i < 4; i++ {
			if i < len(spec.columns) {
				col := spec.columns[i]
				nonSortableConds[i] = fmt.Sprintf(`(%[1]s IS NOT NULL AND %[1]s <> '' AND (length(%[1]s) <> 30 OR substr(%[1]s, 11, 1) <> 'T' OR substr(%[1]s, 30, 1) <> 'Z'))`, col)
				selectExprs[i] = fmt.Sprintf(`COALESCE('' || %s, '') AS v%d`, col, i)
			} else {
				selectExprs[i] = fmt.Sprintf(`'' AS v%d`, i)
			}
		}
		whereNonSortable := strings.Join(nonSortableConds, " OR ")
		query := fmt.Sprintf(`SELECT %s AS row_key, %s FROM %s WHERE %s > ? AND (%s) ORDER BY %s LIMIT 500`,
			spec.keyCol, strings.Join(selectExprs, ", "), spec.table, spec.keyCol, whereNonSortable, spec.keyCol)
		var lastKey int64
		for {
			var rows []tsBatchRow
			if err := exec.Select(&rows, query, lastKey); err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			for _, row := range rows {
				vals := [4]string{row.V0, row.V1, row.V2, row.V3}
				var sets []string
				var args []any
				for i, col := range spec.columns {
					raw := vals[i]
					if raw == "" || isSortableTimestamp(raw) {
						continue
					}
					if parsed, ok := parseStoredTimestamp(raw); ok {
						norm := formatSortableTime(parsed)
						if norm != raw {
							sets = append(sets, col+" = ?")
							args = append(args, norm)
						}
					}
				}
				if len(sets) > 0 {
					args = append(args, row.Key)
					if _, err := exec.Exec(fmt.Sprintf(`UPDATE %s SET %s WHERE %s = ?`, spec.table, strings.Join(sets, ", "), spec.keyCol), args...); err != nil {
						return err
					}
				}
			}
			lastKey = rows[len(rows)-1].Key
		}
	}
	return nil
}

func (s *Store) EnsureConfig(ctx context.Context) error {
	var count int
	if err := s.db.GetContext(ctx, &count, `SELECT COUNT(*) FROM app_config WHERE id = 1`); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	// max_concurrency 保留为兼容列/API 字段：串行执行（=1）是产品决策，
	// config.AppConfig.Normalized() 与 jobs.Manager.availableSlots() 都会强制为 1。
	// 这里不"修复"该值，也不要因为字段存在就尝试放开并发。
	cfg := config.Default()
	// OR IGNORE：上面的存在性检查与 INSERT 之间不是原子的，多个进程同时首次启动时
	// 会有一方撞上 app_config.id 唯一约束并让启动失败。行已存在即跳过，语义不变。
	_, err := s.db.NamedExecContext(ctx, `
		INSERT OR IGNORE INTO app_config (
			id, download_dir, max_concurrency, proxy_url, auth_token, csrf_token,
			additional_cookies, auto_retry_failed, auto_follow_protected,
			include_nested_tweet_media, incremental_archive,
			file_naming_mode, max_filename_length, storage_type, updated_at
		) VALUES (
			1, :download_dir, :max_concurrency, :proxy_url, :auth_token, :csrf_token,
			:additional_cookies, :auto_retry_failed, :auto_follow_protected,
			:include_nested_tweet_media, :incremental_archive,
			:file_naming_mode, :max_filename_length, :storage_type, :updated_at
		)`, map[string]any{
		"download_dir":               cfg.DownloadDir,
		"max_concurrency":            cfg.MaxConcurrency,
		"proxy_url":                  cfg.ProxyURL,
		"auth_token":                 cfg.AuthToken,
		"csrf_token":                 cfg.CSRFToken,
		"additional_cookies":         cfg.AdditionalCookies,
		"auto_retry_failed":          cfg.AutoRetryFailed,
		"auto_follow_protected":      cfg.AutoFollowProtected,
		"include_nested_tweet_media": cfg.IncludeNestedTweetMedia,
		"incremental_archive":        cfg.IncrementalArchive,
		"file_naming_mode":           cfg.FileNamingMode,
		"max_filename_length":        cfg.MaxFilenameLength,
		"storage_type":               cfg.StorageType,
		"updated_at":                 time.Now().UTC(),
	})
	return err
}

// storedConfigQuery 显式列出列（不用 SELECT *）：新增"仅展示"字段（如 EnvOverridden）时
// 不会破坏扫描。max_concurrency 仍是串行产品决策的兼容字段，见 EnsureConfig 注释。
const storedConfigQuery = `
SELECT download_dir, max_concurrency, proxy_url, auth_token, csrf_token,
	additional_cookies, auto_retry_failed, auto_follow_protected,
	include_nested_tweet_media, incremental_archive,
	file_naming_mode, max_filename_length, storage_type,
	archive_filter_json, write_metadata_sidecar, offline_thumbnails
FROM app_config WHERE id = 1`

func cloneArchiveFilter(src *config.ArchiveFilter) *config.ArchiveFilter {
	if src == nil {
		return nil
	}
	dst := *src
	if src.MediaTypes != nil {
		dst.MediaTypes = append([]string(nil), src.MediaTypes...)
	}
	return &dst
}

func cloneAppConfig(cfg config.AppConfig) config.AppConfig {
	cfg.ArchiveFilter = cloneArchiveFilter(cfg.ArchiveFilter)
	if cfg.EnvOverridden != nil {
		cfg.EnvOverridden = append([]string(nil), cfg.EnvOverridden...)
	}
	return cfg
}

// GetStoredConfig 返回数据库中的配置，不套用环境变量。供占位符合并与 UpdateConfig 写库使用。
// 若库内 download_dir 不可信（文件系统根/家目录），返回值会降级为安全兜底目录（并 warning），
// 保证调用方拿到的永远是可用于媒体库沙箱的路径；Open 会把该兜底值持久化。
func (s *Store) GetStoredConfig(ctx context.Context) (config.AppConfig, error) {
	s.configMu.RLock()
	if s.cachedStored != nil && time.Since(s.cachedStoredAt) < storedConfigCacheTTL {
		cfg := cloneAppConfig(*s.cachedStored)
		s.configMu.RUnlock()
		return cfg, nil
	}
	s.configMu.RUnlock()

	gen := s.configGen.Load()
	cfg := config.AppConfig{}
	err := s.reader().GetContext(ctx, &cfg, storedConfigQuery)
	if errors.Is(err, sql.ErrNoRows) {
		cfg = s.guardStoredDownloadDir(config.Default())
	} else if err != nil {
		return config.AppConfig{}, err
	} else {
		cfg = s.guardStoredDownloadDir(cfg.Normalized())
	}
	s.configMu.Lock()
	if s.configGen.Load() == gen {
		cached := cloneAppConfig(cfg)
		s.cachedStored = &cached
		s.cachedStoredAt = time.Now()
	}
	s.configMu.Unlock()
	return cfg, nil
}

// guardStoredDownloadDir 把不可信的下载目录替换为安全兜底目录（<dataDir>/downloads）。
// 只影响返回值，不写库：写库由 Open 的 repairDownloadDir 负责，避免读路径产生副作用。
func (s *Store) guardStoredDownloadDir(cfg config.AppConfig) config.AppConfig {
	rootErr := validateTrustedDownloadRoot(cfg.DownloadDir)
	if rootErr == nil {
		return cfg
	}
	fallback := s.fallbackDownloadDir
	if strings.TrimSpace(fallback) == "" || validateTrustedDownloadRoot(fallback) != nil {
		s.warnUnsafeDownloadDir(cfg.DownloadDir, rootErr)
		// 兜底目录本身也不可信：返回空值而非被拒绝的原路径，避免 WalkDir 扫描整个
		// 文件系统。所有 library walker 和下载路径构造都已跳过空 DownloadDir。
		cfg.DownloadDir = ""
		return cfg
	}
	s.warnUnsafeDownloadDir(cfg.DownloadDir, rootErr)
	cfg.DownloadDir = fallback
	return cfg
}

func (s *Store) GetConfig(ctx context.Context) (config.AppConfig, error) {
	stored, err := s.GetStoredConfig(ctx)
	if err != nil {
		return config.AppConfig{}, err
	}
	cfg := config.ApplyEnvOverrides(stored)
	// env 覆盖的下载目录同样不能是 `/`/家目录：此时忽略该 env 值，退回库内（已守卫的）
	// 有效目录。不要写库——env 是部署方的输入，重启后还可能变化。
	if config.IsEnvOverridden("DownloadDir") {
		s.configMu.RLock()
		envValid := cfg.DownloadDir != "" && s.lastValidEnvDir == cfg.DownloadDir
		s.configMu.RUnlock()
		if !envValid {
			if rootErr := validateTrustedDownloadRoot(cfg.DownloadDir); rootErr != nil {
				s.warnUnsafeDownloadDir(cfg.DownloadDir, rootErr)
				cfg.DownloadDir = stored.DownloadDir
			} else {
				s.configMu.Lock()
				s.lastValidEnvDir = cfg.DownloadDir
				s.configMu.Unlock()
			}
		}
	}
	return cfg, nil
}

func (s *Store) UpdateConfig(ctx context.Context, cfg config.AppConfig) (config.AppConfig, error) {
	return s.updateConfig(ctx, cfg, nil)
}

func (s *Store) UpdateConfigPatch(ctx context.Context, fields map[string]json.RawMessage) (config.AppConfig, error) {
	return s.updateConfig(ctx, config.AppConfig{}, fields)
}

func (s *Store) updateConfig(ctx context.Context, cfg config.AppConfig, fields map[string]json.RawMessage) (config.AppConfig, error) {
	overrides := config.EnvOverrides()
	// 在获取 SQLite 写锁之前预先校验提交的下载目录和当前已存目录，避免持有 BEGIN IMMEDIATE
	// 写事务跨越文件系统 EvalSymlinks / Stat I/O。
	validatedDirs := make(map[string]error, 2)
	validateDirCached := func(dir string) error {
		trimmed := strings.TrimSpace(dir)
		if err, ok := validatedDirs[trimmed]; ok {
			return err
		}
		err := validateTrustedDownloadRoot(trimmed)
		validatedDirs[trimmed] = err
		return err
	}
	var submittedDir string
	if fields == nil {
		submittedDir = strings.TrimSpace(cfg.DownloadDir)
	} else {
		for key, raw := range fields {
			if strings.EqualFold(key, "downloadDir") {
				if !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
					var dir string
					if err := json.Unmarshal(raw, &dir); err == nil {
						submittedDir = strings.TrimSpace(dir)
					}
				}
				break
			}
		}
	}
	if !overrides["DownloadDir"] && submittedDir != "" {
		if err := validateDirCached(submittedDir); err != nil {
			return config.AppConfig{}, ErrValidation(err.Error())
		}
	}
	if preStored, err := s.GetStoredConfig(ctx); err == nil {
		if prevDir := strings.TrimSpace(preStored.DownloadDir); prevDir != "" {
			_ = validateDirCached(prevDir)
		}
	}
	// GetStoredConfig 对不可信目录会返回兜底目录，这里再预取库内原始值，
	// 保证事务内 current.DownloadDir 的校验也命中缓存、不触发文件系统 I/O。
	var rawStoredDir string
	if err := s.reader().GetContext(ctx, &rawStoredDir, `SELECT download_dir FROM app_config WHERE id = 1`); err == nil {
		if trimmed := strings.TrimSpace(rawStoredDir); trimmed != "" {
			_ = validateDirCached(trimmed)
		}
	}

	// 单连接 + 事务：把"读取当前值 → 合并占位符/还原 URL 凭据 → 写回"封装在一个事务里，
	// 避免两个并发 PUT /api/config 各自读到旧值再先后写回，导致其中一方的新凭据被静默覆盖。
	// 不再跨事务与文件系统校验持有 s.configMu，避免阻塞并发读配置。
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return config.AppConfig{}, err
	}
	defer tx.Rollback() // Commit 后为 no-op

	current := config.AppConfig{}
	if err := tx.GetContext(ctx, &current, storedConfigQuery); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return config.AppConfig{}, err
	}
	current = current.Normalized()
	if fields != nil {
		cfg = current
		for key, raw := range fields {
			switch {
			case strings.EqualFold(key, "archiveFilter"):
				cfg.ArchiveFilter = nil
				cfg.ArchiveFilterJSON = ""
			case strings.EqualFold(key, "proxyUrl") && bytes.Equal(bytes.TrimSpace(raw), []byte("null")):
				cfg.ProxyURL = ""
			}
		}
		payload, err := json.Marshal(fields)
		if err != nil {
			return config.AppConfig{}, ErrValidation("配置格式无效")
		}
		if err := json.Unmarshal(payload, &cfg); err != nil {
			return config.AppConfig{}, ErrValidation("配置字段类型无效")
		}
	}
	if !overrides["ProxyURL"] {
		switch strings.TrimSpace(cfg.ProxyURL) {
		case config.ClearSentinel:
			cfg.ProxyURL = ""
		case config.SecretPlaceholder:
			if strings.TrimSpace(current.ProxyURL) == "" {
				return config.AppConfig{}, ErrValidation("代理地址包含脱敏占位符，请填写完整地址")
			}
			cfg.ProxyURL = current.ProxyURL
		}
	}

	cfg, err = config.ResolveSubmission(cfg, current)
	if err != nil {
		return config.AppConfig{}, ErrValidation(err.Error())
	}
	if err := validateDirCached(cfg.DownloadDir); err != nil {
		return config.AppConfig{}, ErrValidation(err.Error())
	}
	// 旧 proxyUrl 字段兼容：提交值同步到代理列表的默认代理，随后把 app_config.proxy_url
	// 写回兼容镜像（默认代理或第一个启用的 API 代理），保证所有读取 cfg.ProxyURL 的旧调用点一致。
	if err := syncProxyFromLegacyURL(tx, current.ProxyURL, cfg.ProxyURL, time.Now().UTC()); err != nil {
		return config.AppConfig{}, err
	}
	mirror, err := legacyAPIProxyURL(tx)
	if err != nil {
		return config.AppConfig{}, err
	}
	cfg.ProxyURL = mirror
	// Keep the trusted roots with the config change; existing files stay at
	// their original absolute paths, including downloads still in flight.
	// 旧根与新根都必须通过安全校验：历史遗留的 `/`/家目录会被跳过而不是登记成可信根，
	// 否则媒体库会退化为任意文件读取面（VERIFY R-F）。
	rootsToKeep := make([]string, 0, 2)
	for _, root := range []string{current.DownloadDir, cfg.DownloadDir} {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if rootErr := validateDirCached(root); rootErr != nil {
			log.Printf("[storage][WARNING] 跳过不可信的下载根 %q：%v", root, rootErr)
			continue
		}
		abs, absErr := filepath.Abs(root)
		if absErr != nil {
			continue
		}
		clean := filepath.Clean(abs)
		if _, err := tx.ExecContext(ctx, `
INSERT INTO download_roots(path, last_seen_at) VALUES (?, ?)
ON CONFLICT(path) DO UPDATE SET last_seen_at = excluded.last_seen_at`, clean, time.Now().UTC()); err != nil {
			return config.AppConfig{}, err
		}
		rootsToKeep = append(rootsToKeep, clean)
	}

	_, err = tx.NamedExecContext(ctx, `
	INSERT INTO app_config (
		id, download_dir, max_concurrency, proxy_url, auth_token, csrf_token,
		additional_cookies, auto_retry_failed, auto_follow_protected,
		include_nested_tweet_media, incremental_archive,
		file_naming_mode, max_filename_length, storage_type,
		archive_filter_json, write_metadata_sidecar, offline_thumbnails, updated_at
	) VALUES (
		1, :download_dir, :max_concurrency, :proxy_url, :auth_token, :csrf_token,
		:additional_cookies, :auto_retry_failed, :auto_follow_protected,
		:include_nested_tweet_media, :incremental_archive,
		:file_naming_mode, :max_filename_length, :storage_type,
		:archive_filter_json, :write_metadata_sidecar, :offline_thumbnails, :updated_at
	) ON CONFLICT(id) DO UPDATE SET
		download_dir = excluded.download_dir,
		max_concurrency = excluded.max_concurrency,
		proxy_url = excluded.proxy_url,
		auth_token = excluded.auth_token,
		csrf_token = excluded.csrf_token,
		additional_cookies = excluded.additional_cookies,
		auto_retry_failed = excluded.auto_retry_failed,
		auto_follow_protected = excluded.auto_follow_protected,
		include_nested_tweet_media = excluded.include_nested_tweet_media,
		incremental_archive = excluded.incremental_archive,
		file_naming_mode = excluded.file_naming_mode,
		max_filename_length = excluded.max_filename_length,
		storage_type = excluded.storage_type,
		archive_filter_json = excluded.archive_filter_json,
		write_metadata_sidecar = excluded.write_metadata_sidecar,
		offline_thumbnails = excluded.offline_thumbnails,
		updated_at = excluded.updated_at`, map[string]any{
		"download_dir":               cfg.DownloadDir,
		"max_concurrency":            cfg.MaxConcurrency,
		"proxy_url":                  cfg.ProxyURL,
		"auth_token":                 cfg.AuthToken,
		"csrf_token":                 cfg.CSRFToken,
		"additional_cookies":         cfg.AdditionalCookies,
		"auto_retry_failed":          cfg.AutoRetryFailed,
		"auto_follow_protected":      cfg.AutoFollowProtected,
		"include_nested_tweet_media": cfg.IncludeNestedTweetMedia,
		"incremental_archive":        cfg.IncrementalArchive,
		"file_naming_mode":           cfg.FileNamingMode,
		"max_filename_length":        cfg.MaxFilenameLength,
		"storage_type":               cfg.StorageType,
		"archive_filter_json":        cfg.ArchiveFilterJSON,
		"write_metadata_sidecar":     cfg.WriteMetadataSidecar,
		"offline_thumbnails":         cfg.OfflineThumbnails,
		"updated_at":                 time.Now().UTC(),
	})
	if err != nil {
		return config.AppConfig{}, err
	}
	if err := tx.Commit(); err != nil {
		return config.AppConfig{}, err
	}
	s.configMu.Lock()
	s.configGen.Add(1)
	s.cachedStored = nil
	s.cachedStoredAt = time.Time{}
	s.configMu.Unlock()
	s.invalidateDownloadRootsCache()
	s.invalidateLibraryDownloadsCache()
	// 可信根只增不减会永久扩大媒体库的解析面；按最近使用/最长前缀保留有限条数。
	// 清理失败不影响已提交的配置保存。
	if _, err := s.PruneDownloadRoots(ctx, rootsToKeep); err != nil {
		log.Printf("storage: prune download roots: %v", err)
	}
	return cloneAppConfig(cfg), nil
}

// DownloadRoots returns roots registered by successful configuration changes.
// These are used only for recorded downloads, not arbitrary library paths.
//
// 返回值保证对调用方友好且安全：每个路径都是绝对路径 + filepath.Clean 过的形态
// （调用方会直接把它交给 httpapi 的路径沙箱解析，相对路径或尾斜杠差异会让"最长前缀
// 优先"的匹配顺序退化）、已去重、已过滤不可信根（`/`、家目录），并按路径长度降序
// 返回（更具体的根先匹配）。过滤只在读侧进行，写侧由 seed/updateConfig/Prune 负责清理。
func (s *Store) invalidateDownloadRootsCache() {
	s.downloadRootsGen.Add(1)
	s.downloadRootsMu.Lock()
	s.downloadRootsCache = nil
	s.downloadRootsOK = false
	s.downloadRootsMu.Unlock()
}

func (s *Store) DownloadRoots(ctx context.Context) ([]string, error) {
	s.downloadRootsMu.RLock()
	if s.downloadRootsOK {
		cached := append([]string(nil), s.downloadRootsCache...)
		s.downloadRootsMu.RUnlock()
		return cached, nil
	}
	s.downloadRootsMu.RUnlock()

	gen := s.downloadRootsGen.Load()
	raw := []string{}
	if err := s.reader().SelectContext(ctx, &raw, `SELECT path FROM download_roots`); err != nil {
		return nil, err
	}
	roots := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		clean := filepath.Clean(abs)
		if rootErr := validateTrustedDownloadRoot(clean); rootErr != nil {
			continue
		}
		if _, exists := seen[clean]; exists {
			continue
		}
		seen[clean] = struct{}{}
		roots = append(roots, clean)
	}
	sort.SliceStable(roots, func(i, j int) bool { return len(roots[i]) > len(roots[j]) })

	s.downloadRootsMu.Lock()
	if s.downloadRootsGen.Load() == gen {
		s.downloadRootsCache = append([]string(nil), roots...)
		s.downloadRootsOK = true
	}
	s.downloadRootsMu.Unlock()
	return roots, nil
}

// seedDownloadRoots 在启动时把"库内下载目录"和"运行时生效目录（env 优先）"幂等登记为
// 可信根。存量库升级前可能已经改过下载目录，旧目录从未登记；不播种的话这些历史媒体
// 仍然解析不到（只有再保存一次配置才会登记）。
func (s *Store) seedDownloadRoots(ctx context.Context) error {
	stored := config.AppConfig{}
	if err := s.db.GetContext(ctx, &stored, storedConfigQuery); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	stored = stored.Normalized()
	effective := config.EffectiveDownloadDir(stored)
	keep := make([]string, 0, 2)
	roots := []string{stored.DownloadDir, effective}
	var documents []string
	if err := s.db.SelectContext(ctx, &documents, `SELECT document FROM storage_versions`); err != nil {
		return err
	}
	for _, raw := range documents {
		var document config.StorageDocument
		if err := json.Unmarshal([]byte(raw), &document); err != nil {
			return err
		}
		for _, target := range document.Targets {
			if target.Type == "local" || target.Type == "nas" {
				roots = append(roots, target.Root)
			}
		}
	}
	validRoots := make([]string, 0, len(roots))
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if rootErr := validateTrustedDownloadRoot(root); rootErr != nil {
			// `/`/家目录永远不登记为可信根（即便是 env 显式指定）。
			log.Printf("[storage][WARNING] 启动时跳过不可信的下载根 %q：%v", root, rootErr)
			continue
		}
		abs, absErr := filepath.Abs(root)
		if absErr != nil {
			continue
		}
		clean := filepath.Clean(abs)
		validRoots = append(validRoots, clean)
		keep = append(keep, clean)
	}
	if len(validRoots) > 0 {
		tx, err := s.db.BeginTxx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		now := time.Now().UTC()
		for _, clean := range validRoots {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO download_roots(path, last_seen_at) VALUES (?, ?)
ON CONFLICT(path) DO UPDATE SET last_seen_at = excluded.last_seen_at`, clean, now); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	s.invalidateDownloadRootsCache()
	// Pre-v4 databases did not register historical roots. Recover only the
	// immediate parents of existing, regular, recorded media files, once. This
	// never promotes a filesystem/home root or follows a file symlink.
	// Cap retries across startups so permanently missing pre-v4 files do not
	// re-scan the entire downloads table on every boot forever.
	const maxLegacyRootRecoveryAttempts = 5
	var recovered int
	if err := s.db.GetContext(ctx, &recovered, `SELECT COUNT(*) FROM schema_migrations WHERE name='recover_recorded_download_roots'`); err != nil {
		return err
	}
	if recovered == 0 {
		knownRoots, err := s.DownloadRoots(ctx)
		if err != nil {
			return err
		}
		var paths []string
		if err := s.db.SelectContext(ctx, &paths, `SELECT DISTINCT file_path FROM downloads WHERE file_path<>''`); err != nil {
			return err
		}
		knownRootSet := make(map[string]struct{}, len(knownRoots))
		seenDirs := make(map[string]struct{}, len(knownRoots))
		for _, root := range knownRoots {
			cleaned := filepath.Clean(root)
			knownRootSet[cleaned] = struct{}{}
			seenDirs[cleaned] = struct{}{}
		}
		isCovered := func(filePath string) bool {
			dir := filepath.Dir(filepath.Clean(filePath))
			for {
				if _, ok := knownRootSet[dir]; ok {
					return true
				}
				parent := filepath.Dir(dir)
				if parent == dir {
					return false
				}
				dir = parent
			}
		}
		var missingPaths []string
		var newRoots []string
		unresolved := false
		for _, filePath := range paths {
			if !filepath.IsAbs(filePath) || !IsLibraryMediaPath(filePath) {
				continue
			}
			if isCovered(filePath) {
				continue
			}
			root := filepath.Dir(filepath.Clean(filePath))
			if _, seen := seenDirs[root]; seen {
				continue
			}
			info, err := os.Lstat(filePath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					missingPaths = append(missingPaths, filePath)
				} else {
					unresolved = true
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			seenDirs[root] = struct{}{}
			resolvedRoot, err := filepath.EvalSymlinks(root)
			if err != nil || !sameFilesystemPath(root, resolvedRoot) {
				continue
			}
			if err := validateTrustedDownloadRoot(root); err != nil {
				continue
			}
			newRoots = append(newRoots, root)
			knownRootSet[root] = struct{}{}
		}
		if len(newRoots) > 0 {
			tx, err := s.db.BeginTxx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			now := time.Now().UTC()
			for _, root := range newRoots {
				if _, err := tx.ExecContext(ctx, `INSERT INTO download_roots(path,last_seen_at) VALUES(?,?) ON CONFLICT(path) DO NOTHING`, root, now); err != nil {
					return err
				}
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		if !unresolved {
			for _, filePath := range missingPaths {
				root := filepath.Dir(filepath.Clean(filePath))
				if _, seen := seenDirs[root]; seen {
					continue
				}
				if !isCovered(filePath) {
					unresolved = true
					break
				}
			}
		}
		finalize := !unresolved
		if unresolved {
			var attempts int
			if err := s.db.GetContext(ctx, &attempts, `SELECT COUNT(*) FROM schema_migrations WHERE name LIKE 'recover_recorded_download_roots_attempt_%'`); err != nil {
				return err
			}
			nextAttempt := attempts + 1
			if nextAttempt >= maxLegacyRootRecoveryAttempts {
				finalize = true
			} else if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations(name,applied_at) VALUES(?,?) ON CONFLICT(name) DO NOTHING`, fmt.Sprintf("recover_recorded_download_roots_attempt_%d", nextAttempt), formatSortableTime(time.Now().UTC())); err != nil {
				return err
			}
		}
		if finalize {
			tx, err := s.db.BeginTxx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migrations WHERE name LIKE 'recover_recorded_download_roots_attempt_%'`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(name,applied_at) VALUES('recover_recorded_download_roots',?) ON CONFLICT(name) DO NOTHING`, formatSortableTime(time.Now().UTC())); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
	}
	if _, err := s.PruneDownloadRoots(ctx, keep); err != nil {
		return err
	}
	return nil
}

// PruneDownloadRoots 清理可信下载根表：删除不可信根（`/`、家目录等历史遗留值），并把
// 未被文件引用的根数量限制在 MaxDownloadRoots。keep 和下载记录仍引用的根永远保留；其余按 last_seen_at 降序，
// 同时间按路径长度降序（更长/更具体的根优先）。返回删除行数。
func (s *Store) PruneDownloadRoots(ctx context.Context, keep []string) (int, error) {
	type rootRow struct {
		Path     string       `db:"path"`
		LastSeen sql.NullTime `db:"last_seen_at"`
	}
	// 在开启写事务之前完成 validateTrustedDownloadRoot 文件系统检查，避免持写锁执行 symlink syscall。
	preRows := []rootRow{}
	if err := s.reader().SelectContext(ctx, &preRows, `SELECT path, last_seen_at FROM download_roots`); err != nil {
		return 0, err
	}
	trustedCache := make(map[string]bool, len(preRows))
	for _, row := range preRows {
		clean := filepath.Clean(row.Path)
		if abs, err := filepath.Abs(row.Path); err == nil {
			clean = filepath.Clean(abs)
		}
		if _, checked := trustedCache[clean]; !checked {
			trustedCache[clean] = validateTrustedDownloadRoot(clean) == nil
		}
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	rows := []rootRow{}
	if err := tx.SelectContext(ctx, &rows, `SELECT path, last_seen_at FROM download_roots`); err != nil {
		return 0, err
	}
	keepSet := make(map[string]struct{}, len(keep)+4)
	keepFolded := make(map[string]struct{}, len(keep)+4)
	addKeep := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if abs, err := filepath.Abs(raw); err == nil {
			clean := filepath.Clean(abs)
			keepSet[clean] = struct{}{}
			keepFolded[asciiLowerPath(clean)] = struct{}{}
		}
	}
	for _, root := range keep {
		addKeep(root)
	}
	// 自动保护当前配置目录、环境变量下载目录与活跃存储策略（最新版及被资产/活跃任务引用的版本）的本地/NAS 根，
	// 防止任意调用方漏传 keep 时把仍在使用的存储根误删。
	var storedDir string
	if err := tx.GetContext(ctx, &storedDir, `SELECT download_dir FROM app_config WHERE id = 1`); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	addKeep(storedDir)
	addKeep(config.EffectiveDownloadDir(config.AppConfig{DownloadDir: storedDir}))

	var activeDocs []string
	if err := tx.SelectContext(ctx, &activeDocs, `
SELECT document FROM storage_versions
WHERE version = (SELECT MAX(version) FROM storage_versions)
   OR version IN (SELECT DISTINCT policy_version FROM assets)
   OR version IN (
       SELECT DISTINCT js.policy_version FROM job_storage js
       JOIN jobs j ON j.id = js.job_id
       WHERE j.status IN (`+activeJobStatusesSQL+`)
   )`); err != nil {
		return 0, err
	}
	for _, rawDoc := range activeDocs {
		var doc config.StorageDocument
		if err := json.Unmarshal([]byte(rawDoc), &doc); err != nil {
			continue
		}
		for _, target := range doc.Targets {
			if target.Type == "local" || target.Type == "nas" {
				addKeep(target.Root)
			}
		}
	}

	type candidate struct {
		path     string
		lastSeen time.Time
		kept     bool
	}
	candidates := make([]candidate, 0, len(rows))
	remove := make([]string, 0)
	keptCount := 0
	for _, row := range rows {
		clean := filepath.Clean(row.Path)
		if abs, err := filepath.Abs(row.Path); err == nil {
			clean = filepath.Clean(abs)
		}
		trusted, checked := trustedCache[clean]
		if !checked {
			trusted = validateTrustedDownloadRoot(clean) == nil
			trustedCache[clean] = trusted
		}
		if !trusted {
			remove = append(remove, row.Path)
			continue
		}
		_, kept := keepSet[clean]
		caseInsensitive := isPathCaseInsensitive(clean)
		if !kept && caseInsensitive {
			_, kept = keepFolded[asciiLowerPath(clean)]
		}
		if !kept {
			// 用前缀区间而不是 substr(file_path,...)：后者无法使用
			// idx_downloads_file_path，每个历史根都要全表扫描一次。
			// 上界取"前缀最后一个字节 +1"：BINARY 排序下所有以 prefix 开头的字符串
			// 都落在 [prefix, 上界) 内，且不会误伤兄弟目录（/data 与 /data2）。
			// 大小写不敏感卷上对齐 ASCII lower 比较，避免大小写不同的记录被误判为未引用。
			prefix, upper := pathPrefixRangeFor(clean, caseInsensitive)
			query := `SELECT EXISTS(SELECT 1 FROM downloads WHERE ` + pathPrefixMatchSQL("file_path", caseInsensitive) + `)`
			if err := tx.GetContext(ctx, &kept, query, prefix, upper); err != nil {
				return 0, err
			}
		}
		if kept {
			keptCount++
		}
		candidates = append(candidates, candidate{path: row.Path, lastSeen: row.LastSeen.Time, kept: kept})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].kept != candidates[j].kept {
			return candidates[i].kept
		}
		if !candidates[i].lastSeen.Equal(candidates[j].lastSeen) {
			return candidates[i].lastSeen.After(candidates[j].lastSeen)
		}
		if len(candidates[i].path) != len(candidates[j].path) {
			return len(candidates[i].path) > len(candidates[j].path)
		}
		return candidates[i].path < candidates[j].path
	})
	// MaxDownloadRoots 只限制未被保护/未被文件引用的历史根数量，受保护根数量再多也不应把
	// 未引用根的配额挤压成 0。
	limit := keptCount + MaxDownloadRoots
	for index := limit; index < len(candidates); index++ {
		remove = append(remove, candidates[index].path)
	}
	for _, path := range remove {
		if _, err := tx.ExecContext(ctx, `DELETE FROM download_roots WHERE path = ?`, path); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.invalidateDownloadRootsCache()
	return len(remove), nil
}

func (s *Store) CreateJob(ctx context.Context, kind JobKind, input string, title string) (Job, error) {
	return s.CreateJobFromSource(ctx, kind, input, title, JobSourceManual)
}

// CreateJobFromSource 创建任务并显式标记来源。enqueued_at 与 created_at 都取当前时间；
// 自动重试复用旧行时必须调用 Requeue* 刷新 enqueued_at，而不是依赖 created_at。
func (s *Store) CreateJobFromSource(ctx context.Context, kind JobKind, input string, title string, source JobSource) (Job, error) {
	jobs, err := s.createJobs(ctx, []JobDraft{{Kind: kind, Input: input, Title: title, Source: source}}, false)
	if err != nil {
		return Job{}, err
	}
	return jobs[0], nil
}

func hydrateJob(job Job) Job {
	if job.Filter == nil && strings.TrimSpace(job.FilterJSON) != "" {
		if parsed, err := config.ParseArchiveFilterJSON(job.FilterJSON); err == nil {
			job.Filter = parsed
		}
	}
	return job
}

func hydrateJobs(jobs []Job) []Job {
	for i := range jobs {
		jobs[i] = hydrateJob(jobs[i])
	}
	return jobs
}

func (s *Store) GetJob(ctx context.Context, id int64) (Job, error) {
	job := Job{}
	err := s.reader().GetContext(ctx, &job, `SELECT * FROM jobs WHERE id = ?`, id)
	return hydrateJob(job), err
}

// GetVisibleJob returns a task that still appears in task history. Internal
// callers can use GetJob to resolve the source of an archived or retryable item.
func (s *Store) GetVisibleJob(ctx context.Context, id int64) (Job, error) {
	job := Job{}
	err := s.reader().GetContext(ctx, &job, `SELECT * FROM jobs WHERE id = ? AND history_cleared = 0`, id)
	return hydrateJob(job), err
}

// UserArchiveInputs 返回已排队、执行中或已完成的单用户归档输入。
// 关注归档用它标识潜在重叠，默认只提示，不改变既有归档行为。
func (s *Store) UserArchiveInputs(ctx context.Context) ([]string, error) {
	var inputs []string
	err := s.reader().SelectContext(ctx, &inputs, `
SELECT DISTINCT input FROM jobs
WHERE kind = ? AND status IN (?, ?, ?, ?, ?)
`, JobKindUser, JobPending, JobResolving, JobDownloading, JobCompleted, JobCompletedWithErrors)
	return inputs, err
}

func (s *Store) ListJobs(ctx context.Context, limit int) ([]Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	jobs := []Job{}
	err := s.reader().SelectContext(ctx, &jobs, `SELECT * FROM jobs WHERE history_cleared = 0 ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	return hydrateJobs(jobs), err
}

func (s *Store) ListJobsPage(ctx context.Context, limit int, offset int) ([]Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	jobs := []Job{}
	err := s.reader().SelectContext(ctx, &jobs, `
SELECT * FROM jobs
WHERE history_cleared = 0
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`, limit, offset)
	return hydrateJobs(jobs), err
}

func jobSearchTriggersSQL() string {
	insert := `INSERT INTO jobs_fts(rowid, search_text)
SELECT id, hex(lower(title)) || ' ' || hex(lower(input)) || ' ' ||
       hex(lower(message)) || ' ' || hex(lower(error)) || ' ' || hex(CAST(id AS TEXT))
FROM jobs WHERE history_cleared = 0 AND status NOT IN (` + activeJobStatusesSQL + `)`
	return `
CREATE TRIGGER jobs_fts_insert AFTER INSERT ON jobs
WHEN new.history_cleared = 0 AND new.status NOT IN (` + activeJobStatusesSQL + `)
BEGIN
    ` + insert + ` AND id = new.id;
END;
CREATE TRIGGER jobs_fts_delete AFTER DELETE ON jobs
WHEN old.history_cleared = 0 AND old.status NOT IN (` + activeJobStatusesSQL + `)
BEGIN
    DELETE FROM jobs_fts WHERE rowid = old.id;
END;
CREATE TRIGGER jobs_fts_update AFTER UPDATE OF status, history_cleared, id, title, input, message, error ON jobs
WHEN ((old.history_cleared = 0 AND old.status NOT IN (` + activeJobStatusesSQL + `)) <> (new.history_cleared = 0 AND new.status NOT IN (` + activeJobStatusesSQL + `)))
    OR (new.history_cleared = 0 AND new.status NOT IN (` + activeJobStatusesSQL + `) AND (
        old.id IS NOT new.id OR old.title IS NOT new.title OR old.input IS NOT new.input OR
        old.message IS NOT new.message OR old.error IS NOT new.error
    ))
BEGIN
    DELETE FROM jobs_fts WHERE rowid = old.id AND old.history_cleared = 0 AND old.status NOT IN (` + activeJobStatusesSQL + `);
    ` + insert + ` AND id = new.id;
END;
`
}

func indexJobSearch(exec migrationExecutor) error {
	// 对原始字节做十六进制编码，保留 NUL 和非 UTF-8 字节附近的子串。
	// lower 与原 instr 使用同一个 SQLite 大小写规则，各字段用空格隔开。
	insert := `INSERT INTO jobs_fts(rowid, search_text)
SELECT id, hex(lower(title)) || ' ' || hex(lower(input)) || ' ' ||
       hex(lower(message)) || ' ' || hex(lower(error)) || ' ' || hex(CAST(id AS TEXT))
FROM jobs WHERE history_cleared = 0 AND status NOT IN (` + activeJobStatusesSQL + `)`
	// 活动任务的消息随进度频繁改变，搜索时通过状态索引读取这些行。
	_, err := exec.Exec(`
CREATE VIRTUAL TABLE jobs_fts USING fts5(search_text, content='', contentless_delete=1, tokenize='trigram case_sensitive 1');` +
		jobSearchTriggersSQL() + insert + `;`)
	return err
}

func rebuildJobsFTSHistoryCleared(exec migrationExecutor) error {
	_, err := exec.Exec(`
DROP TRIGGER IF EXISTS jobs_fts_insert;
DROP TRIGGER IF EXISTS jobs_fts_update;
DROP TRIGGER IF EXISTS jobs_fts_delete;` +
		jobSearchTriggersSQL() + `
DELETE FROM jobs_fts WHERE rowid IN (SELECT id FROM jobs WHERE history_cleared = 1);`)
	return err
}

const jobSearchMatchSQL = `jobs_fts MATCH ('"' || hex(lower(?)) || '"')`

var jobSearchFromSQL = `(
    SELECT rowid AS job_id FROM jobs_fts WHERE ` + jobSearchMatchSQL + `
    UNION ALL
    SELECT id FROM jobs WHERE status IN (` + activeJobStatusesSQL + `)
) AS candidates CROSS JOIN jobs ON jobs.id = candidates.job_id`

// ListJobsPageFiltered 返回服务端筛选后的任务页，以及同一类型/关键词条件下的全量状态计数。
// 状态计数不受 filter.Status 影响，便于前端在状态标签上展示可用总数。
func (s *Store) ListJobsPageFiltered(ctx context.Context, limit int, page int, filter JobListFilter) (JobListPage, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	if page < 1 {
		page = 1
	}

	keyword := strings.TrimSpace(filter.Keyword)
	from := "jobs"
	var fromArgs []any
	if len(keyword) >= 2 {
		// hex 编码后 2 字节即 4 个十六进制字符，可命中 trigram；截断时保持 UTF-8 rune 边界 ≤ 64 字节。
		prefix := keyword
		if len(prefix) > 64 {
			n := 64
			for n > 0 && !utf8.RuneStart(prefix[n]) {
				n--
			}
			prefix = prefix[:n]
		}
		if len(prefix) >= 2 {
			var broadMatch bool
			// 高频词直接走原查询，避免分页为大量候选执行主键查询及排序。
			if err := s.reader().GetContext(ctx, &broadMatch, `SELECT EXISTS(
				SELECT 1 FROM jobs_fts WHERE `+jobSearchMatchSQL+` LIMIT 1 OFFSET 4096
			)`, prefix); err != nil {
				return JobListPage{}, err
			}
			if !broadMatch {
				from = jobSearchFromSQL
				fromArgs = []any{prefix}
			}
		}
	}
	result := JobListPage{Items: []Job{}, Page: page, PageSize: limit, Counts: JobListCounts{}}
	if filter.Kind == "" && keyword == "" {
		stats, _, err := s.DashboardMeta(ctx)
		if err != nil {
			return JobListPage{}, err
		}
		result.Counts = JobListCounts{
			All:        stats.Total,
			Active:     stats.Active,
			Completed:  stats.Completed,
			Failed:     stats.Failed,
			WithErrors: stats.WithErrors,
		}
	} else {
		countWhere, countArgs := jobListWhere(filter, true)
		countSQL := fmt.Sprintf(`SELECT COUNT(*),
	COALESCE(SUM(CASE WHEN status IN (%s) THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN status = '%s' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN status = '%s' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN status = '%s' THEN 1 ELSE 0 END), 0)
	FROM %s WHERE %s`, activeJobStatusesSQL, JobCompleted, JobFailed, JobCompletedWithErrors, from, countWhere)
		if err := s.reader().QueryRowContext(ctx, countSQL, append(fromArgs, countArgs...)...).Scan(&result.Counts.All, &result.Counts.Active, &result.Counts.Completed, &result.Counts.Failed, &result.Counts.WithErrors); err != nil {
			return JobListPage{}, err
		}
	}
	switch filter.Status {
	case "active":
		result.Total = result.Counts.Active
	case "completed":
		result.Total = result.Counts.Completed
	case "failed":
		result.Total = result.Counts.Failed
	case "with_errors":
		result.Total = result.Counts.WithErrors
	default:
		result.Total = result.Counts.All
	}

	if page-1 > math.MaxInt/limit {
		return result, nil
	}
	offset := (page - 1) * limit
	if offset >= result.Total {
		return result, nil
	}
	baseWhere, baseArgs := jobListWhere(filter, false)
	if err := s.reader().SelectContext(ctx, &result.Items, `
SELECT jobs.* FROM `+from+`
WHERE `+baseWhere+`
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`, append(append(fromArgs, baseArgs...), limit, offset)...); err != nil {
		return JobListPage{}, err
	}
	result.Items = hydrateJobs(result.Items)
	return result, nil
}

func jobListWhere(filter JobListFilter, ignoreStatus bool) (string, []any) {
	where := []string{"history_cleared = 0"}
	args := []any{}
	if !ignoreStatus {
		switch filter.Status {
		case "active":
			where = append(where, "status IN ("+activeJobStatusesSQL+")")
		case "completed":
			where = append(where, "status = ?")
			args = append(args, string(JobCompleted))
		case "failed":
			where = append(where, "status = ?")
			args = append(args, string(JobFailed))
		case "with_errors":
			where = append(where, "status = ?")
			args = append(args, string(JobCompletedWithErrors))
		}
	}
	if filter.Kind != "" {
		where = append(where, "kind = ?")
		args = append(args, string(filter.Kind))
	}
	if keyword := strings.TrimSpace(filter.Keyword); keyword != "" {
		where = append(where, "(instr(lower(title), lower(?)) > 0 OR instr(lower(input), lower(?)) > 0 OR instr(lower(message), lower(?)) > 0 OR instr(lower(error), lower(?)) > 0 OR instr(CAST(id AS TEXT), ?) > 0)")
		args = append(args, keyword, keyword, keyword, keyword, keyword)
	}
	return strings.Join(where, " AND "), args
}

func (s *Store) JobStats(ctx context.Context) (JobStats, error) {
	stats, _, err := s.DashboardMeta(ctx)
	return stats, err
}

// HasClaimablePendingJobs 报告当前是否存在可被 ClaimPendingJobs 领取的待执行任务
// （包含 history_cleared=1 的媒体库补下载任务，即使 DashboardMeta().Active == 0）。
// 条件与 ClaimPendingJobs 严格一致，命中 idx_jobs_pending_queue 索引。
func (s *Store) HasClaimablePendingJobs(ctx context.Context) (bool, error) {
	var exists bool
	err := s.reader().GetContext(ctx, &exists, `
SELECT EXISTS(
	SELECT 1 FROM jobs
	WHERE status = ?
	  AND available_ns <= ?
	  AND (history_cleared = 0 OR (history_cleared = 1 AND source = ? AND kind = ?))
)`, JobPending, time.Now().UTC().UnixNano(), JobSourceMediaLibrary, JobKindMediaURL)
	return exists, err
}

func (s *Store) ClaimPendingJobs(ctx context.Context, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 1
	}
	if limit > 64 {
		limit = 64
	}
	now := time.Now().UTC()
	// 排序键是 enqueued_at（最近一次入队），而不是 created_at（首次创建）：自动重试
	// 复用旧行并刷新 enqueued_at 后，不会凭首次创建时间插到新手动任务前面。
	// 各来源附加固定“迟到量”形成加权轮转：manual 立即参与，schedule/auto_retry/
	// maintenance 依次靠后；但这些任务等待越久，enqueued_at 越早，最终仍会越过
	// 新入队的低优先级任务，从而获得有保证的执行份额（不会饥饿）。
	rows, err := s.db.QueryxContext(ctx, `
	UPDATE jobs SET
		status = ?,
		progress = CASE WHEN kind = 'following' THEN progress ELSE ? END,
		message = ?,
		error = '',
		available_at = NULL,
		available_ns = 0,
		updated_at = ?
	WHERE id IN (
		SELECT id FROM jobs
		WHERE status = ?
		  AND (history_cleared = 0 OR (history_cleared = 1 AND source = ? AND kind = ?))
		  AND available_ns <= ?
		ORDER BY
			-- 整数纳秒保留完整精度；各来源附加固定“迟到量”形成加权轮转：
			-- manual 立即参与，schedule/auto_retry/maintenance 依次靠后，但等待
			-- 越久 enqueue_ns 越小，最终仍会越过新入队的低优先级任务。
			-- 偏移量与"一个批次排空时间"同量级：手动任务立即参与；后台任务
			-- 等够 30/60/120 分钟后 enqueue_ns 自然追平并越过新入队任务。
			enqueue_ns +
			CASE source
				WHEN 'schedule' THEN 1800000000000
				WHEN 'auto_retry' THEN 3600000000000
				WHEN 'maintenance' THEN 7200000000000
				ELSE 0
			END ASC,
			id ASC
		LIMIT ?
	)
	RETURNING *`, JobResolving, 0.1, "正在解析", formatSortableTime(now), JobPending, JobSourceMediaLibrary, JobKindMediaURL, now.UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	jobs := []Job{}
	for rows.Next() {
		var job Job
		if err := rows.StructScan(&job); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(jobs) > 1 {
		sort.Slice(jobs, func(i, j int) bool {
			pi := jobs[i].EnqueueNS + jobSourcePriorityOffsetNS(jobs[i].Source)
			pj := jobs[j].EnqueueNS + jobSourcePriorityOffsetNS(jobs[j].Source)
			if pi != pj {
				return pi < pj
			}
			return jobs[i].ID < jobs[j].ID
		})
	}
	return hydrateJobs(jobs), nil
}

func jobSourcePriorityOffsetNS(source JobSource) int64 {
	switch source {
	case JobSourceSchedule:
		return 1800000000000
	case JobSourceAutoRetry:
		return 3600000000000
	case JobSourceMaintenance:
		return 7200000000000
	default:
		return 0
	}
}

func (s *Store) UpdateJob(ctx context.Context, job Job) error {
	_, err := s.UpdateJobAndGet(ctx, job)
	return err
}

// UpdateJobAndGet returns the stored row, or nil when a terminal state rejected
// the update. Event publishers must use this result rather than their stale copy.
func (s *Store) UpdateJobAndGet(ctx context.Context, job Job) (*Job, error) {
	// 终态和检查点一起提交。写锁超时或进程中断时，仍可从原检查点恢复。
	var getter sqlxContextGetter = s.db
	var tx *sqlx.Tx
	if IsTerminalJobStatus(job.Status) {
		var err error
		tx, err = s.db.BeginTxx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		getter = tx
	}
	var updated Job
	err := getter.GetContext(ctx, &updated, `
UPDATE jobs SET
	status = ?, title = ?, progress = ?, message = ?, error = ?, target_status = ?, updated_at = ?
WHERE id = ? AND (history_cleared = 0 OR (history_cleared = 1 AND source = ? AND kind = ?))
  AND (status NOT IN (`+terminalStatusesSQL+`) OR status = ?)
RETURNING *`, job.Status, job.Title, job.Progress, job.Message, job.Error, job.TargetStatus, formatSortableTime(time.Now().UTC()), job.ID, JobSourceMediaLibrary, JobKindMediaURL, job.Status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if tx != nil {
		// 取消可能抢先写入终态，退出中的 worker 仍需清理最后一次保存的检查点。
		if err := deleteJobCheckpointTx(ctx, tx, job.ID); err != nil {
			return nil, err
		}
		if err == nil {
			if err := s.syncArchiveScheduleRunJobTx(ctx, tx, &updated, job.CollectedStatsKnown, job.CollectedTweets, job.CollectedMedia); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	hydrated := hydrateJob(updated)
	return &hydrated, nil
}

func (s *Store) CancelJob(ctx context.Context, id int64) (Job, error) {
	// 单条条件 UPDATE：只把非终态（=活动状态集合）任务改为 canceled，避免 GetJob→UpdateJob
	// 两步之间与 worker 的终态保存竞争（worker 把任务标为 completed 后，这里不会再覆盖）。
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	job := Job{}
	err = tx.GetContext(ctx, &job, `
UPDATE jobs SET status = ?, message = ?, progress = 1, error = '', available_at = NULL, available_ns = 0, updated_at = ?
	WHERE id = ? AND history_cleared = 0 AND status IN (`+activeJobStatusesSQL+`)
	RETURNING *`,
		JobCanceled, "已取消", formatSortableTime(time.Now().UTC()), id)
	if err == nil {
		if err := deleteJobCheckpointTx(ctx, tx, id); err != nil {
			return Job{}, err
		}
		if err := s.syncArchiveScheduleRunJobTx(ctx, tx, &job, false, 0, 0); err != nil {
			return Job{}, err
		}
		if err := tx.Commit(); err != nil {
			return Job{}, err
		}
		return hydrateJob(job), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Job{}, err
	}
	_ = tx.Rollback()
	// 已是终态或任务不存在时，返回当前状态以保留原有语义。
	return s.GetVisibleJob(ctx, id)
}

// ErrJobRetryBusy 表示原任务或同一目标的任务仍在运行或排队中。
var ErrJobRetryBusy = errors.New("任务仍在运行或排队中，不能重试")

// ErrJobActive 表示任务仍在排队或运行中，不能直接删除。
var ErrJobActive = errors.New("任务仍在排队或运行中，请先取消")

// DeleteJob 删除一条已结束的任务及其关联记录（下载索引、失败媒体、失败推文、检查点、
// 推文任务、存储策略与媒体资产）。磁盘上的文件不会被删除。
//
// 活动状态的任务必须先取消：直接删除会让 worker 正在写入的行消失，任务结束时再保存
// 终态就会失败。部分以 job_id 关联的表（如 media_assets）没有 ON DELETE CASCADE，
// 这里显式清理所有关联表，避免依赖外键级联的具体配置。
func (s *Store) DeleteJob(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // Commit 后为 no-op

	var status JobStatus
	if err := tx.GetContext(ctx, &status, `SELECT status FROM jobs WHERE id = ? AND history_cleared = 0`, id); err != nil {
		return err
	}
	if !IsTerminalJobStatus(status) {
		return ErrJobActive
	}
	// 若其他任务仍有下载记录引用同一 asset_id，则把 media_assets.job_id 转移过去，
	// 避免删除单个历史任务时抹掉仍在使用的去重索引。
	if _, err := tx.ExecContext(ctx, `
UPDATE media_assets
SET job_id = (
	SELECT d.job_id
	FROM download_assets da
	JOIN downloads d ON d.id = da.download_id
	WHERE da.asset_id = media_assets.asset_id AND d.job_id <> ?
	ORDER BY d.id DESC
	LIMIT 1
)
WHERE job_id = ? AND EXISTS (
	SELECT 1
	FROM download_assets da
	JOIN downloads d ON d.id = da.download_id
	WHERE da.asset_id = media_assets.asset_id AND d.job_id <> ?
)`, id, id, id); err != nil {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM downloads WHERE job_id = ?`,
		`DELETE FROM failed_media WHERE job_id = ?`,
		`DELETE FROM failed_tweets WHERE job_id = ?`,
		`DELETE FROM job_checkpoints WHERE job_id = ?`,
		`DELETE FROM job_checkpoint_tasks WHERE job_id = ?`,
		`DELETE FROM tweet_jobs WHERE job_id = ?`,
		`DELETE FROM job_storage WHERE job_id = ?`,
		`DELETE FROM media_assets WHERE job_id = ?`,
		`DELETE FROM asset_migration_progress WHERE job_id = ?`,
		`DELETE FROM archive_user_runs WHERE job_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateLibraryDownloadsCache()
	return nil
}

// RetryJob 为已结束的任务创建一个同目标的新任务。检查与插入放在同一个写事务里：先读后
// 写时，双击"重试"或两个标签页同时点会各自看到终态、各插入一条，同一目标被重复归档。
// 同一目标已有排队/运行中的任务时同样拒绝。
func (s *Store) RetryJob(ctx context.Context, id int64) (Job, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback() // Commit 后为 no-op

	job := Job{}
	if err := tx.GetContext(ctx, &job, `SELECT * FROM jobs WHERE id = ? AND history_cleared = 0`, id); err != nil {
		return Job{}, err
	}
	if IsActiveJobStatus(job.Status) {
		return Job{}, ErrJobRetryBusy
	}
	var active int
	if err := tx.GetContext(ctx, &active, `
SELECT COUNT(*) FROM jobs WHERE kind = ? AND input = ? AND status IN (`+activeJobStatusesSQL+`)`,
		job.Kind, job.Input); err != nil {
		return Job{}, err
	}
	if active > 0 {
		return Job{}, ErrJobRetryBusy
	}
	if err := checkJobQueueCapacity(ctx, tx, 1); err != nil {
		return Job{}, err
	}
	now := time.Now().UTC()
	nowTS := formatSortableTime(now)
	retried := Job{}
	if err := tx.GetContext(ctx, &retried, `
INSERT INTO jobs (kind, status, input, title, progress, message, created_at, updated_at, enqueued_at, enqueue_ns, source, archive_mode, backfill, batch_size, filter_json)
VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *`, job.Kind, JobPending, job.Input, job.Title, "排队中", nowTS, nowTS, nowTS, now.UnixNano(), JobSourceManual,
		job.ArchiveMode, job.Backfill, job.BatchSize, job.FilterJSON); err != nil {
		return Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return Job{}, err
	}
	return hydrateJob(retried), nil
}

func (s *Store) RequeueInterruptedJobs(ctx context.Context) ([]Job, error) {
	now := time.Now().UTC()
	nowTS := formatSortableTime(now)
	// 中断恢复重新入队：刷新 enqueued_at 让它们与启动后新建任务公平竞争；
	// 清空 available_at 立即恢复执行。
	rows, err := s.db.QueryxContext(ctx, `
	UPDATE jobs SET
		status = ?,
		progress = 0,
		message = ?,
		error = '',
		available_at = NULL,
		available_ns = 0,
		enqueued_at = ?,
		enqueue_ns = ?,
		updated_at = ?
	WHERE status IN (`+interruptedStatusesSQL+`)
	RETURNING *`,
		JobPending, "上次运行中断，等待恢复", nowTS, now.UnixNano(), nowTS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	jobs := []Job{}
	for rows.Next() {
		var job Job
		if err := rows.StructScan(&job); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return hydrateJobs(jobs), rows.Err()
}

// RequeueJobAt 把仍在活动中的任务重新置为 pending，并在 availableAt 之前不再领取。
// 用于两类让出调度槽的场景：
//   - 账号池全部限流：避免任务在唯一执行槽里等待 15 分钟，冷却结束后再竞争；
//   - 长任务分段：在用户/批次边界保存检查点后让出，让其他任务获得执行机会。
//
// 刷新 enqueued_at，使刚让出的任务与新建任务公平排队；available_at 负责冷却。
// 用户取消（canceled）或已终态的任务不会被复活，此时返回 (nil, nil)。
func (s *Store) RequeueJobAt(ctx context.Context, id int64, availableAt time.Time, message string) (*Job, error) {
	return s.requeueJobAt(ctx, id, availableAt, message, 0, 0, false, 0)
}

// RequeueJobSegment 是分段让出的重排：resetDefer 语义同 RequeueJobAfterProgress；
// yieldDelay > 0 时把排序键 enqueue_ns 推后这么久（enqueued_at 仍记实际入队时间），
// 让大任务在下一轮领取时排在其他等待任务之后。它不设冷却：队列里没有别的任务时
// 照常被领取；等待超过 yieldDelay 后排序键自然追平新任务，不会饥饿。
func (s *Store) RequeueJobSegment(ctx context.Context, id int64, availableAt time.Time, message string, resetDefer bool, yieldDelay time.Duration) (*Job, error) {
	return s.requeueJobAt(ctx, id, availableAt, message, 0, 0, resetDefer, max(0, yieldDelay))
}

// RequeueJobAtWithDefer 与 RequeueJobAt 相同，并把本次等待时长累加到 deferred_seconds。
// 只用于限流重排：累计值达到调用方上限后，任务应明确失败而不是无限推迟。
// resetDefer 为 true 表示本次执行已有进展：先清零旧的累计值，再记入本次等待。
func (s *Store) RequeueJobAtWithDefer(ctx context.Context, id int64, availableAt time.Time, message string, deferFor time.Duration, resetDefer bool) (*Job, error) {
	return s.requeueJobAt(ctx, id, availableAt, message, int64(deferFor/time.Second), 0, resetDefer, 0)
}

// RequeueJobForSQLiteBusy 在重排时原子累计锁冲突退避，不消耗账号限流预算。
// resetDefer 语义同 RequeueJobAtWithDefer。
func (s *Store) RequeueJobForSQLiteBusy(ctx context.Context, id int64, availableAt time.Time, message string, wait time.Duration, resetDefer bool) (*Job, error) {
	return s.requeueJobAt(ctx, id, availableAt, message, 0, int64(wait/time.Second), resetDefer, 0)
}

func (s *Store) requeueJobAt(ctx context.Context, id int64, availableAt time.Time, message string, deferSeconds, busySeconds int64, resetDefer bool, yieldDelay time.Duration) (*Job, error) {
	now := time.Now().UTC()
	nowTS := formatSortableTime(now)
	var availableAtArg any
	var availableNS int64
	if !availableAt.IsZero() {
		utc := availableAt.UTC()
		availableAtArg = formatSortableTime(utc)
		availableNS = utc.UnixNano()
	}
	job := Job{}
	err := s.db.GetContext(ctx, &job, `
UPDATE jobs SET
	status = ?,
	message = ?,
	error = '',
	available_at = ?,
	available_ns = ?,
	enqueued_at = ?,
	enqueue_ns = ?,
	deferred_seconds = CASE WHEN ? THEN 0 ELSE deferred_seconds END + ?,
	sqlite_busy_seconds = CASE WHEN ? THEN 0 ELSE sqlite_busy_seconds END + ?,
	updated_at = ?
WHERE id = ? AND status IN (`+activeJobStatusesSQL+`)
RETURNING *`, JobPending, message, availableAtArg, availableNS, nowTS, now.Add(yieldDelay).UnixNano(), resetDefer, max(0, deferSeconds), resetDefer, max(0, busySeconds), nowTS, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	hydrated := hydrateJob(job)
	return &hydrated, nil
}

func (s *Store) CreateJobs(ctx context.Context, drafts []JobDraft) ([]Job, error) {
	return s.createJobs(ctx, drafts, true)
}

const MaxQueuedJobs = 500

var ErrJobQueueFull = errors.New("任务队列已满")

// 调用方必须持有写事务；冷却和运行中的任务也保留已接纳的队列容量。
func checkJobQueueCapacity(ctx context.Context, tx *sqlx.Tx, additional int) error {
	var active int
	if err := tx.GetContext(ctx, &active, `SELECT COUNT(*) FROM jobs WHERE status IN (`+activeJobStatusesSQL+`)`); err != nil {
		return err
	}
	if additional > MaxQueuedJobs-active {
		return &UserFacingError{
			Status:  http.StatusTooManyRequests,
			Message: fmt.Sprintf("任务队列已满（最多 %d 个未完成任务），请等待任务完成后重试", MaxQueuedJobs),
			Cause:   ErrJobQueueFull,
		}
	}
	return nil
}

func (s *Store) createJobs(ctx context.Context, drafts []JobDraft, dedupe bool) ([]Job, error) {
	if len(drafts) == 0 {
		return []Job{}, nil
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	jobs, err := s.insertJobs(ctx, tx, drafts, "排队中", now, dedupe)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (s *Store) insertJobs(ctx context.Context, tx *sqlx.Tx, drafts []JobDraft, message string, now time.Time, dedupe bool) ([]Job, error) {
	if len(drafts) == 0 {
		return []Job{}, nil
	}
	if dedupe {
		// 入队去重：相同 kind+input 已有活动任务（pending/resolving/downloading）时不再插入。
		// 批量创建与计划触发的目标清单常有重复（多个计划/一次粘贴多行），重复任务只会
		// 各自占用执行槽并重复请求 X 接口。RetryJob 已有同样的检查，这里补齐批量路径。
		type activeJobKey struct {
			Kind  JobKind `db:"kind"`
			Input string  `db:"input"`
		}
		activeRows := []activeJobKey{}
		if err := tx.SelectContext(ctx, &activeRows, `
SELECT kind, input FROM jobs WHERE status IN (`+activeJobStatusesSQL+`)`); err != nil {
			return nil, err
		}
		active := make(map[string]struct{}, len(activeRows))
		for _, row := range activeRows {
			active[string(row.Kind)+"\x00"+row.Input] = struct{}{}
		}
		filtered := make([]JobDraft, 0, len(drafts))
		seen := make(map[string]struct{}, len(drafts))
		for _, draft := range drafts {
			key := string(draft.Kind) + "\x00" + draft.Input
			if _, exists := active[key]; exists {
				continue
			}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			filtered = append(filtered, draft)
		}
		if len(filtered) == 0 {
			return []Job{}, nil
		}
		drafts = filtered
	}
	if err := checkJobQueueCapacity(ctx, tx, len(drafts)); err != nil {
		return nil, err
	}

	var query strings.Builder
	query.WriteString(`
INSERT INTO jobs (kind, status, input, title, progress, message, created_at, updated_at, enqueued_at, enqueue_ns, source, archive_mode, backfill, batch_size, filter_json, target_status, history_cleared)
VALUES `)
	args := make([]any, 0, len(drafts)*16)
	nowTS := formatSortableTime(now)
	for index, draft := range drafts {
		if index > 0 {
			query.WriteString(",")
		}
		if !draft.ArchiveMode.Valid() {
			return nil, ErrValidation("无效的归档模式")
		}
		if draft.BatchSize < 0 || draft.BatchSize > MaxArchiveBatchSize {
			return nil, ErrValidation(fmt.Sprintf("每轮用户数必须在 0 到 %d 之间", MaxArchiveBatchSize))
		}
		filterJSON, err := config.MarshalArchiveFilter(draft.Filter)
		if err != nil {
			return nil, ErrValidation(err.Error())
		}
		query.WriteString("(?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
		args = append(args, draft.Kind, JobPending, draft.Input, draft.Title, message, nowTS, nowTS, nowTS, now.UnixNano(), draft.Source.Normalized(), draft.ArchiveMode.Normalized(), draft.Backfill, draft.BatchSize, filterJSON, draft.TargetStatus, draft.HistoryCleared)
	}
	query.WriteString(" RETURNING *")

	jobs := make([]Job, 0, len(drafts))
	if err := tx.SelectContext(ctx, &jobs, query.String(), args...); err != nil {
		return nil, err
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })
	return hydrateJobs(jobs), nil
}

func (s *Store) CreateArchiveSchedule(ctx context.Context, schedule ArchiveSchedule) (ArchiveSchedule, error) {
	now := time.Now().UTC()
	schedule, err := prepareArchiveScheduleForSave(schedule)
	if err != nil {
		return ArchiveSchedule{}, err
	}
	schedule.NextRunAt, err = nextArchiveScheduleRunFor(now, schedule)
	if err != nil {
		return ArchiveSchedule{}, ErrValidation(err.Error())
	}
	nowTS := formatSortableTime(now)
	err = s.db.GetContext(ctx, &schedule, `
INSERT INTO archive_schedules (
	name, enabled, interval_minutes, cron_expr, timezone, items_json, next_run_at, last_job_ids, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *`,
		schedule.Name, schedule.Enabled, schedule.IntervalMinutes, schedule.CronExpr, schedule.Timezone, schedule.ItemsJSON,
		formatSortableTime(schedule.NextRunAt), "[]", nowTS, nowTS)
	if err != nil {
		return ArchiveSchedule{}, err
	}
	return hydrateArchiveSchedule(schedule)
}

func (s *Store) UpdateArchiveSchedule(ctx context.Context, schedule ArchiveSchedule) (ArchiveSchedule, error) {
	schedule, err := prepareArchiveScheduleForSave(schedule)
	if err != nil {
		return ArchiveSchedule{}, err
	}
	// 与 UpdateConfig 同理：next_run_at 是从当前的 enabled / interval_minutes / cron_expr 推算出来的，
	// "读当前值 → 推算 → 写回"必须在一个事务里，否则两个并发编辑会各自读到旧值，
	// 后写入的一方按过期的开关/间隔重算 next_run_at。
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return ArchiveSchedule{}, err
	}
	defer tx.Rollback() // Commit 后为 no-op

	current := ArchiveSchedule{}
	if err := tx.GetContext(ctx, &current, `SELECT * FROM archive_schedules WHERE id = ?`, schedule.ID); err != nil {
		return ArchiveSchedule{}, err
	}
	now := time.Now().UTC()
	nextRunAt := current.NextRunAt
	scheduleTimingChanged := current.IntervalMinutes != schedule.IntervalMinutes ||
		current.CronExpr != schedule.CronExpr ||
		current.Timezone != schedule.Timezone
	if schedule.Enabled && (!current.Enabled || scheduleTimingChanged) {
		nextRunAt, err = nextArchiveScheduleRunFor(now, schedule)
		if err != nil {
			return ArchiveSchedule{}, ErrValidation(err.Error())
		}
	}
	if nextRunAt.IsZero() {
		nextRunAt, err = nextArchiveScheduleRunFor(now, schedule)
		if err != nil {
			return ArchiveSchedule{}, ErrValidation(err.Error())
		}
	}
	// claim_version 只在 next_run_at 真的变化时递增：编辑目标清单（间隔不变）应让调度器
	// 手里的快照继续有效，并按库里最新的清单执行（见 TestScheduleClaimUsesItemsFromClaimTransaction）；
	// 而改开关/间隔会移动 next_run_at，此时旧快照必须失效。
	claimVersion := current.ClaimVersion
	if !nextRunAt.Equal(current.NextRunAt) {
		claimVersion++
	}
	if err := tx.GetContext(ctx, &schedule, `
UPDATE archive_schedules SET
	name = ?,
	enabled = ?,
	interval_minutes = ?,
	cron_expr = ?,
	timezone = ?,
	items_json = ?,
	next_run_at = ?,
	claim_version = ?,
	updated_at = ?
WHERE id = ?
RETURNING *`,
		schedule.Name, schedule.Enabled, schedule.IntervalMinutes, schedule.CronExpr, schedule.Timezone, schedule.ItemsJSON,
		formatSortableTime(nextRunAt), claimVersion, formatSortableTime(now), schedule.ID); err != nil {
		return ArchiveSchedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return ArchiveSchedule{}, err
	}
	if schedule, err = hydrateArchiveSchedule(schedule); err != nil {
		return ArchiveSchedule{}, err
	}
	return s.enrichArchiveScheduleRunStatus(ctx, schedule)
}

func (s *Store) GetArchiveSchedule(ctx context.Context, id int64) (ArchiveSchedule, error) {
	schedule := ArchiveSchedule{}
	err := s.reader().GetContext(ctx, &schedule, `SELECT * FROM archive_schedules WHERE id = ?`, id)
	if err != nil {
		return ArchiveSchedule{}, err
	}
	if schedule, err = hydrateArchiveSchedule(schedule); err != nil {
		return ArchiveSchedule{}, err
	}
	return s.enrichArchiveScheduleRunStatus(ctx, schedule)
}

func (s *Store) ListArchiveSchedules(ctx context.Context) ([]ArchiveSchedule, error) {
	items := []ArchiveSchedule{}
	if err := s.reader().SelectContext(ctx, &items, `
SELECT * FROM archive_schedules
ORDER BY enabled DESC, next_run_at ASC, updated_at DESC, id ASC`); err != nil {
		return nil, err
	}
	items, err := hydrateArchiveSchedules(items)
	if err != nil {
		return nil, err
	}
	return s.enrichArchiveScheduleRunStatuses(ctx, items)
}

func (s *Store) ListDueArchiveSchedules(ctx context.Context, now time.Time, limit int) ([]ArchiveSchedule, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	nowUTC := now.UTC()
	var hasLegacy bool
	if err := s.reader().GetContext(ctx, &hasLegacy, `
SELECT EXISTS(
	SELECT 1 FROM archive_schedules
	WHERE enabled = 1
	  AND (length(next_run_at) <> 30 OR substr(next_run_at, 11, 1) <> 'T' OR substr(next_run_at, 30, 1) <> 'Z')
)`); err != nil {
		return nil, err
	}
	items := []ArchiveSchedule{}
	if !hasLegacy {
		if err := s.reader().SelectContext(ctx, &items, `
SELECT * FROM archive_schedules
WHERE enabled = 1 AND next_run_at <= ?
ORDER BY next_run_at ASC, id ASC
LIMIT ?`, formatSortableTime(nowUTC), limit); err != nil {
			return nil, err
		}
		return hydrateArchiveSchedules(items)
	}
	all := []ArchiveSchedule{}
	if err := s.reader().SelectContext(ctx, &all, `SELECT * FROM archive_schedules WHERE enabled = 1`); err != nil {
		return nil, err
	}
	for _, item := range all {
		if !item.NextRunAt.After(nowUTC) {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].NextRunAt.Equal(items[j].NextRunAt) {
			return items[i].NextRunAt.Before(items[j].NextRunAt)
		}
		return items[i].ID < items[j].ID
	})
	if len(items) > limit {
		items = items[:limit]
	}
	return hydrateArchiveSchedules(items)
}

type scheduleJobRunSummary struct {
	ID      int64     `db:"id"`
	Status  JobStatus `db:"status"`
	Message string    `db:"message"`
	Error   string    `db:"error"`
}

func (s *Store) enrichArchiveScheduleRunStatuses(ctx context.Context, schedules []ArchiveSchedule) ([]ArchiveSchedule, error) {
	if len(schedules) == 0 {
		return schedules, nil
	}
	statsIDs := make([]int64, 0, len(schedules))
	for _, schedule := range schedules {
		statsIDs = append(statsIDs, schedule.ID)
	}
	statsByID, err := s.archiveScheduleStatsByIDs(ctx, statsIDs)
	if err != nil {
		return nil, err
	}
	for i := range schedules {
		schedules[i].Stats = statsByID[schedules[i].ID]
	}
	seenIDs := make(map[int64]struct{})
	var allIDs []int64
	for _, sc := range schedules {
		for _, id := range sc.LastJobIDs {
			if id <= 0 {
				continue
			}
			if _, ok := seenIDs[id]; !ok {
				seenIDs[id] = struct{}{}
				allIDs = append(allIDs, id)
			}
		}
	}
	if len(allIDs) == 0 {
		return schedules, nil
	}
	byID := make(map[int64]scheduleJobRunSummary, len(allIDs))
	const chunkSize = 500
	for start := 0; start < len(allIDs); start += chunkSize {
		chunk := allIDs[start:min(start+chunkSize, len(allIDs))]
		query, args, err := sqlx.In(`SELECT id, status, message, error FROM jobs WHERE id IN (?)`, chunk)
		if err != nil {
			return nil, err
		}
		var rows []scheduleJobRunSummary
		if err := s.reader().SelectContext(ctx, &rows, s.db.Rebind(query), args...); err != nil {
			return nil, err
		}
		for _, row := range rows {
			byID[row.ID] = row
		}
	}
	for i := range schedules {
		schedules[i] = applyArchiveScheduleRunStatus(schedules[i], byID)
	}
	return schedules, nil
}

func (s *Store) enrichArchiveScheduleRunStatus(ctx context.Context, schedule ArchiveSchedule) (ArchiveSchedule, error) {
	items, err := s.enrichArchiveScheduleRunStatuses(ctx, []ArchiveSchedule{schedule})
	if err != nil {
		return schedule, err
	}
	return items[0], nil
}

func applyArchiveScheduleRunStatus(schedule ArchiveSchedule, jobsByID map[int64]scheduleJobRunSummary) ArchiveSchedule {
	if len(schedule.LastJobIDs) == 0 {
		return schedule
	}
	matched := 0
	hasActive := false
	hasFailed := false
	hasCanceled := false
	message := ""
	failureMessage := ""
	for _, id := range schedule.LastJobIDs {
		result, ok := jobsByID[id]
		if !ok {
			continue
		}
		matched++
		if IsActiveJobStatus(result.Status) {
			hasActive = true
		}
		if slices.Contains(FailedJobStatuses, result.Status) || strings.TrimSpace(result.Error) != "" {
			hasFailed = true
			if failureMessage == "" {
				failureMessage = strings.TrimSpace(result.Error)
				if failureMessage == "" {
					failureMessage = strings.TrimSpace(result.Message)
				}
			}
		}
		if result.Status == JobCanceled {
			hasCanceled = true
		}
		if message == "" {
			message = strings.TrimSpace(result.Error)
			if message == "" {
				message = strings.TrimSpace(result.Message)
			}
		}
	}
	if matched == 0 {
		return schedule
	}
	switch {
	case hasActive:
		schedule.LastRunStatus = "running"
	case hasFailed:
		schedule.LastRunStatus = "failed"
		message = failureMessage
	case hasCanceled:
		schedule.LastRunStatus = "canceled"
	default:
		schedule.LastRunStatus = "success"
	}
	schedule.LastRunMessage = message
	return schedule
}

func (s *Store) DeleteArchiveSchedule(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM archive_schedules WHERE id = ?`, id)
	return err
}

func (s *Store) RescheduleArchiveSchedule(ctx context.Context, id int64, nextRunAt time.Time) (ArchiveSchedule, error) {
	schedule := ArchiveSchedule{}
	// 移动 next_run_at 意味着"旧的领取条件"失效：同时递增 claim_version，让调度器手里的
	// 旧快照无法再领取（例如自动重试退避把计划推后 10 分钟时，不能按旧快照立即触发）。
	err := s.db.GetContext(ctx, &schedule, `
UPDATE archive_schedules SET next_run_at = ?, claim_version = claim_version + 1, updated_at = ? WHERE id = ?
RETURNING *`, formatSortableTime(nextRunAt.UTC()), formatSortableTime(time.Now().UTC()), id)
	if err != nil {
		return ArchiveSchedule{}, err
	}
	return hydrateArchiveSchedule(schedule)
}

func (s *Store) HasActiveJobs(ctx context.Context, ids []int64) (bool, error) {
	if len(ids) == 0 {
		return false, nil
	}
	query, args, err := sqlx.In(`
SELECT COUNT(*) FROM jobs
WHERE id IN (?) AND status IN (`+activeJobStatusesSQL+`)`, ids)
	if err != nil {
		return false, err
	}
	var count int
	err = s.reader().GetContext(ctx, &count, s.db.Rebind(query), args...)
	return count > 0, err
}

// CreateJobsForArchiveSchedule 手动"立即运行"：领取计划并按其目标创建任务。已暂停的
// 计划也允许手动运行。
func (s *Store) CreateJobsForArchiveSchedule(ctx context.Context, schedule ArchiveSchedule, runAt time.Time) ([]Job, error) {
	return s.claimArchiveScheduleJobs(ctx, schedule, runAt, false)
}

// CreateScheduledArchiveJobs 调度器到期触发：与手动运行相同，但只领取仍启用的计划。
// 调度器从 ListDueArchiveSchedules 读到快照后、领取前，用户可能刚停用了计划，而
// 停用会保留 next_run_at，只比对 next_run_at 会让已停用的计划再跑一次。
func (s *Store) CreateScheduledArchiveJobs(ctx context.Context, schedule ArchiveSchedule, runAt time.Time) ([]Job, error) {
	return s.claimArchiveScheduleJobs(ctx, schedule, runAt, true)
}

// claimArchiveScheduleJobs 以 claim_version 做乐观锁领取计划，并在同一事务里按库中最新的
// 目标清单与间隔创建任务。调用方手里的 schedule 只是快照：编辑目标清单（间隔不变、不移动
// next_run_at）不会改变 claim_version，因此仍会按库里最新的 Items 执行（不会被旧快照的
// 目标继续归档）；而停用/改间隔/重新排期会递增版本，旧快照的领取自然失败。
//
// 旧实现比较 next_run_at 时间是否相等：DATETIME 实际以 TEXT 存储，格式/精度/时区表示的
// 任何差异都会让领取永远失败（上层把 AlreadyClaimed 当成"已被领走"静默跳过），因此改为
// 与时间表示无关的整数版本号。
func (s *Store) claimArchiveScheduleJobs(ctx context.Context, snapshot ArchiveSchedule, runAt time.Time, requireEnabled bool) ([]Job, error) {
	runAt = runAt.UTC()
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	current := ArchiveSchedule{}
	query := `SELECT * FROM archive_schedules WHERE id = ?`
	if requireEnabled {
		query += ` AND enabled = 1`
	}
	if err := tx.GetContext(ctx, &current, query, snapshot.ID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrArchiveScheduleAlreadyClaimed
		}
		return nil, err
	}
	if current.ClaimVersion != snapshot.ClaimVersion {
		return nil, ErrArchiveScheduleAlreadyClaimed
	}
	current, err = hydrateArchiveSchedule(current)
	if err != nil {
		return nil, err
	}
	schedule, err := prepareArchiveScheduleForSave(current)
	if err != nil {
		return nil, err
	}
	nextRunAt, err := nextArchiveScheduleRunFor(runAt, schedule)
	if err != nil {
		return nil, err
	}
	// 到期自动触发属于后台来源；用户点“立即运行”走 CreateJobsForArchiveSchedule
	// （requireEnabled=false），按手动任务优先响应。
	source := JobSourceManual
	if requireEnabled {
		source = JobSourceSchedule
	}
	drafts := make([]JobDraft, 0, len(schedule.Items))
	for _, item := range schedule.Items {
		drafts = append(drafts, JobDraft{Kind: item.Kind, Input: item.Input, Title: item.Title, ArchiveMode: item.ArchiveMode, Backfill: item.Backfill, BatchSize: item.BatchSize, Filter: item.Filter, Source: source})
	}
	jobs, err := s.insertJobs(ctx, tx, drafts, "定时归档排队中", runAt, true)
	if err != nil {
		return nil, err
	}
	hasJobs := len(jobs) > 0
	lastJobIDsStr := ""
	if hasJobs {
		jobIDs := make([]int64, 0, len(jobs))
		for _, job := range jobs {
			jobIDs = append(jobIDs, job.ID)
		}
		lastJobIDs, err := json.Marshal(jobIDs)
		if err != nil {
			return nil, err
		}
		lastJobIDsStr = string(lastJobIDs)
	}
	// 事务开头已取写锁（_txlock=immediate），合并为单条 UPDATE 原子推进版本与 last_job_ids。
	runAtTS := formatSortableTime(runAt)
	if _, err := tx.ExecContext(ctx, `
UPDATE archive_schedules SET
	last_run_at = ?,
	next_run_at = ?,
	claim_version = claim_version + 1,
	last_job_ids = CASE WHEN ? THEN ? ELSE last_job_ids END,
	updated_at = ?
WHERE id = ?`,
		runAtTS, formatSortableTime(nextRunAt), hasJobs, lastJobIDsStr, runAtTS, schedule.ID); err != nil {
		return nil, err
	}
	if hasJobs {
		trigger := "manual"
		if source == JobSourceSchedule {
			trigger = "schedule"
		}
		if err := insertArchiveScheduleRunTx(ctx, tx, schedule, jobs, trigger, runAt); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return jobs, nil
}

type sqlxContextGetter interface {
	GetContext(ctx context.Context, dest any, query string, args ...any) error
}

func createDownloadTx(ctx context.Context, getter sqlxContextGetter, record DownloadRecord) (DownloadRecord, error) {
	now := formatSortableTime(time.Now())
	// 媒体身份键：同一媒体内容的稳定键，供跨推文/跨目录复用查找（见 FindDownloadsByMediaKey）。
	record.MediaKey = downloader.MediaIdentity(record.MediaURL)
	// 统一 trim，避免空白 tweet_id 绕过唯一索引导致重复行。
	record.TweetID = strings.TrimSpace(record.TweetID)
	if record.TweetID != "" {
		err := getter.GetContext(ctx, &record, `
	INSERT INTO downloads (job_id, tweet_id, media_url, media_key, content_hash, preview_url, file_path, bytes, created_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(tweet_id, media_url) WHERE tweet_id <> '' DO UPDATE SET
		media_key = excluded.media_key,
		content_hash = CASE WHEN excluded.content_hash <> '' THEN excluded.content_hash ELSE downloads.content_hash END,
		preview_url = CASE WHEN excluded.preview_url <> '' THEN excluded.preview_url ELSE downloads.preview_url END,
		file_path = excluded.file_path,
		bytes = excluded.bytes,
		created_at = excluded.created_at
	RETURNING *`,
			record.JobID, record.TweetID, record.MediaURL, record.MediaKey, record.ContentHash, record.PreviewURL, record.FilePath, record.Bytes, now)
		return record, err
	}
	// tweet_id 为空（直接媒体 URL 任务）：按 media_url 去重，避免同一 URL 重复跑产生重复行。
	err := getter.GetContext(ctx, &record, `
INSERT INTO downloads (job_id, tweet_id, media_url, media_key, content_hash, preview_url, file_path, bytes, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(media_url) WHERE tweet_id = '' AND media_url <> '' DO UPDATE SET
		media_key = excluded.media_key,
		content_hash = CASE WHEN excluded.content_hash <> '' THEN excluded.content_hash ELSE downloads.content_hash END,
		preview_url = CASE WHEN excluded.preview_url <> '' THEN excluded.preview_url ELSE downloads.preview_url END,
		file_path = excluded.file_path,
	bytes = excluded.bytes,
	created_at = excluded.created_at
RETURNING *`,
		record.JobID, record.TweetID, record.MediaURL, record.MediaKey, record.ContentHash, record.PreviewURL, record.FilePath, record.Bytes, now)
	return record, err
}

func (s *Store) CreateDownload(ctx context.Context, record DownloadRecord) (DownloadRecord, error) {
	created, err := createDownloadTx(ctx, s.db, record)
	if err == nil {
		s.noteLibraryDownloadWrite(created.ID)
	}
	return created, err
}

func (s *Store) ListDownloads(ctx context.Context, limit int) ([]DownloadRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	items := []DownloadRecord{}
	query := `SELECT * FROM downloads ORDER BY created_at DESC, id DESC LIMIT ?`
	if s.hasLegacyDownloadCreatedAt(ctx) {
		query = `SELECT * FROM downloads ORDER BY COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), created_at) DESC, created_at DESC, id DESC LIMIT ?`
	}
	err := s.reader().SelectContext(ctx, &items, query, limit)
	return items, err
}

// WarmLibrarySnapshot 在后台预先构建推文归档与媒体库快照（作者/月度统计/全表扫描 +
// 下载目录扫描），避免服务启动后首次打开推文归档、媒体库或统计页时才同步冷构建。
func (s *Store) WarmLibrarySnapshot(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := s.ListTweetAuthors(ctx); err != nil && ctx.Err() == nil {
			log.Printf("storage: warm tweet authors: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, _, err := s.tweetSummary(ctx); err != nil && ctx.Err() == nil {
			log.Printf("storage: warm tweet summary: %v", err)
		}
	}()
	if _, err := s.librarySnapshot(ctx); err != nil && ctx.Err() == nil {
		log.Printf("storage: warm library snapshot: %v", err)
	}
	wg.Wait()
}

// ListLibraryDownloads enriches records with the archived tweet author, falling
// back to the owning user entity directory for older records.
//
// 用户归属在 Go 侧按路径前缀匹配完成（而非 SQL LIKE）：目录名来自用户显示名，
// 常含 `_`/`%` 等字符，LIKE 会把它们当通配符产生误归属。匹配不区分大小写，
// 以兼容 macOS/Windows 等大小写不敏感文件系统记录的路径。
// 注意：从磁盘删除的文件在下一次缓存失效（最长 5 分钟）前仍会出现在结果里。
func (s *Store) ListLibraryDownloads(ctx context.Context, limit int) ([]DownloadRecord, error) {
	items, _, err := s.ListLibraryDownloadsWithStatus(ctx, limit)
	return items, err
}

func (s *Store) ListLibraryDownloadsWithStatus(ctx context.Context, limit int) ([]DownloadRecord, bool, error) {
	if limit <= 0 || limit > MaxLibraryDownloadsLimit {
		limit = MaxLibraryDownloadsLimit
	}
	s.invalidateStaleLibraryDownloadsCache()
	// Only cache misses wait for the builder; recheck after acquiring its lock.
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			s.invalidateStaleLibraryDownloadsCache()
		}
		s.libraryCacheMu.RLock()
		if s.libraryCacheOK && s.libraryCacheGenBuilt == s.libraryCacheGen.Load() && !s.libraryStale.Load() && time.Since(s.libraryCacheAt) < libraryDownloadsCacheTTL && s.libraryCacheLimit >= limit {
			cached := s.libraryCache
			truncated := s.libraryCacheTruncated || len(cached) > limit
			if len(cached) > limit {
				cached = cached[:limit]
			}
			items := append([]DownloadRecord(nil), cached...)
			s.libraryCacheMu.RUnlock()
			return items, truncated, nil
		}
		s.libraryCacheMu.RUnlock()
		if attempt == 0 {
			s.libraryBuildMu.Lock()
			defer s.libraryBuildMu.Unlock()
		}
	}

	generation := s.libraryCacheGen.Load()

	items := []DownloadRecord{}
	listQuery := `
SELECT d.*, COALESCE(t.screen_name, '') AS user_screen_name, COALESCE(t.author_name, '') AS user_name
FROM downloads d LEFT JOIN tweets t ON t.id = d.tweet_id
ORDER BY d.created_at DESC, d.id DESC LIMIT ?`
	if s.hasLegacyDownloadCreatedAt(ctx) {
		listQuery = `
SELECT d.*, COALESCE(t.screen_name, '') AS user_screen_name, COALESCE(t.author_name, '') AS user_name
FROM downloads d LEFT JOIN tweets t ON t.id = d.tweet_id
ORDER BY COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', d.created_at), d.created_at) DESC, d.created_at DESC, d.id DESC LIMIT ?`
	}
	err := s.reader().SelectContext(ctx, &items, listQuery, limit+1)
	if err != nil {
		return nil, false, err
	}
	if err := s.attributeLibraryUsers(ctx, items); err != nil {
		return nil, false, err
	}
	for index := range items {
		if items[index].PreviewURL == "" {
			items[index].PreviewURL = deriveVideoPreviewURL(items[index].MediaURL)
		}
	}
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return nil, false, err
	}
	if cfg.StorageType != config.StorageLocal || strings.TrimSpace(cfg.DownloadDir) == "" {
		truncated := len(items) > limit
		if truncated {
			items = items[:limit]
		}
		s.cacheLibraryDownloads(items, limit, truncated, generation)
		return append([]DownloadRecord(nil), items...), truncated, nil
	}
	root, err := filepath.Abs(cfg.DownloadDir)
	if err != nil {
		return nil, false, err
	}
	// 孤儿扫描只遍历当前下载根，根外的历史路径不可能命中；使用 [prefix, upper)
	// 范围谓词直接命中 idx_downloads_file_path_created，避免 LIKE 通配符与全表扫描。
	// 大小写不敏感卷上改为 lower(file_path) 范围查询，避免漏掉根路径大小写不同的记录。
	rootCaseInsensitive := isPathCaseInsensitive(root)
	prefix, upper := pathPrefixRangeFor(root, rootCaseInsensitive)
	query := `SELECT file_path FROM downloads WHERE ` + pathPrefixMatchSQL("file_path", rootCaseInsensitive)
	var recordedPaths []string
	if err := s.reader().SelectContext(ctx, &recordedPaths, query, prefix, upper); err != nil {
		return nil, false, err
	}
	hiddenPaths, hiddenFolded, err := s.hiddenLibraryPaths(ctx, root)
	if err != nil {
		return nil, false, err
	}
	orphanFiles, orphansCached := s.cachedOrphanDiskFiles(root)
	known := make(map[string]struct{}, len(recordedPaths))
	singleVariant := make(map[string]string, len(recordedPaths))
	var pathVariants map[string][]string
	var orphanKeys map[string]struct{}
	if orphansCached && len(orphanFiles) > 0 {
		orphanKeys = make(map[string]struct{}, len(orphanFiles))
		for _, f := range orphanFiles {
			orphanKeys[libraryMatchPath(f.filePath)] = struct{}{}
		}
	}
	for _, recordedPath := range recordedPaths {
		if abs, absErr := filepath.Abs(recordedPath); absErr == nil {
			cleaned := filepath.Clean(abs)
			if _, exists := known[cleaned]; exists {
				continue
			}
			known[cleaned] = struct{}{}
			key := libraryMatchPath(cleaned)
			if orphansCached {
				if _, candidate := orphanKeys[key]; !candidate {
					continue
				}
			}
			if first, hasFirst := singleVariant[key]; !hasFirst {
				singleVariant[key] = cleaned
			} else if variants, hasMulti := pathVariants[key]; hasMulti {
				pathVariants[key] = append(variants, cleaned)
			} else {
				if pathVariants == nil {
					pathVariants = make(map[string][]string)
				}
				pathVariants[key] = []string{first, cleaned}
			}
		}
	}
	if !orphansCached {
		orphanFiles, err = s.scanOrphanDiskFiles(ctx, root, known, singleVariant, pathVariants, generation)
		if err != nil {
			// 请求被取消：不完整的结果不能写进缓存。
			return nil, false, err
		}
	}
	beforeOrphans := len(items)
	for _, f := range orphanFiles {
		if _, hidden := hiddenPaths[pathMatchKey(f.filePath, hiddenFolded)]; hidden {
			continue
		}
		if _, recorded := known[f.filePath]; recorded {
			continue
		}
		if matchesSameRecordedFile(f.filePath, libraryMatchPath(f.filePath), singleVariant, pathVariants) {
			continue
		}
		items = append(items, DownloadRecord{FilePath: f.filePath, Bytes: f.bytes, CreatedAt: f.modTime})
	}
	if len(items) > beforeOrphans {
		if err := s.attributeLibraryUsers(ctx, items[beforeOrphans:]); err != nil {
			return nil, false, err
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].CreatedAt.After(items[j].CreatedAt) })
	truncated := len(items) > limit
	if truncated {
		items = items[:limit]
	}
	s.cacheLibraryDownloads(items, limit, truncated, generation)
	return append([]DownloadRecord(nil), items...), truncated, nil
}

// collectOrphanLibraryFiles 遍历下载目录，把不在 known 中的媒体文件（没有下载记录的
// 孤儿文件）追加到 items。遍历响应 ctx 取消：否则用户切走页面后，服务端仍会走完整个
// 下载目录。
func collectOrphanLibraryFiles(ctx context.Context, root string, known map[string]struct{}, items []DownloadRecord) ([]DownloadRecord, error) {
	caseVariants := make(map[string][]string, len(known))
	for recorded := range known {
		key := strings.ToLower(recorded)
		caseVariants[key] = append(caseVariants[key], recorded)
	}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		if !IsLibraryMediaPath(path) || strings.HasSuffix(strings.ToLower(path), ".preview.jpg") {
			return nil
		}
		cleaned := filepath.Clean(path)
		if _, exists := known[cleaned]; exists {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		for _, recorded := range caseVariants[strings.ToLower(cleaned)] {
			if recordedInfo, err := os.Stat(recorded); err == nil && os.SameFile(info, recordedInfo) {
				return nil
			}
		}
		items = append(items, DownloadRecord{FilePath: cleaned, Bytes: info.Size(), CreatedAt: info.ModTime().UTC()})
		known[cleaned] = struct{}{}
		return nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	_ = err // 其余遍历错误（根目录不存在等）沿用原行为：忽略，返回已收集的结果。
	return items, nil
}

// ListLibraryUsers 按归档账号聚合已下载媒体，供归档库的用户卡片视图使用。
// 与媒体列表页保持一致：按 file_path 去重，归属沿用 attributeLibraryUsers（含目录前缀推断），
// 并随 libraryCacheGen 统一失效。
func (s *Store) ListLibraryUsers(ctx context.Context) ([]LibraryUserSummary, error) {
	s.invalidateStaleLibraryDownloadsCache()
	s.libraryCacheMu.RLock()
	if s.libraryUsersCacheOK && s.libraryUsersCacheGen == s.libraryCacheGen.Load() && !s.libraryStale.Load() && time.Since(s.libraryUsersCacheAt) < libraryDownloadsCacheTTL {
		cached := append([]LibraryUserSummary(nil), s.libraryUsersCache...)
		s.libraryCacheMu.RUnlock()
		return cached, nil
	}
	s.libraryCacheMu.RUnlock()

	s.libraryUsersBuildMu.Lock()
	defer s.libraryUsersBuildMu.Unlock()

	s.invalidateStaleLibraryDownloadsCache()
	s.libraryCacheMu.RLock()
	if s.libraryUsersCacheOK && s.libraryUsersCacheGen == s.libraryCacheGen.Load() && !s.libraryStale.Load() && time.Since(s.libraryUsersCacheAt) < libraryDownloadsCacheTTL {
		cached := append([]LibraryUserSummary(nil), s.libraryUsersCache...)
		s.libraryCacheMu.RUnlock()
		return cached, nil
	}
	s.libraryCacheMu.RUnlock()

	// 复用媒体库快照：它已经流式扫描过 downloads 并按 file_path 去重、按目录前缀补全
	// 归属，并包含已归属到用户目录的磁盘孤儿文件。
	snap, err := s.librarySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return s.listLibraryUsersFromSnapshot(ctx, snap)
}

// listLibraryUsersFromSnapshot 基于已有快照聚合账号摘要；供 GetStorageStats 与媒体库
// 页复用同一份快照，避免同一请求内因期间有写入而重复重建快照。
func (s *Store) listLibraryUsersFromSnapshot(ctx context.Context, snap *librarySnapshot) ([]LibraryUserSummary, error) {
	generation := snap.gen

	users := []User{}
	if err := s.reader().SelectContext(ctx, &users, `SELECT id, screen_name, name, avatar_url FROM users ORDER BY updated_at ASC, id ASC`); err != nil {
		return nil, err
	}
	byScreenName := make(map[string]User, len(users))
	for _, user := range users {
		byScreenName[strings.ToLower(user.ScreenName)] = user
	}

	aggregates := snap.userAggregates
	if aggregates == nil {
		aggregates = map[string]*libraryUserAggregate{}
		addItems := func(items []DownloadRecord) {
			for _, item := range items {
				if item.UserScreenName == "" {
					continue
				}
				key := strings.ToLower(item.UserScreenName)
				entry := aggregates[key]
				if entry == nil {
					entry = &libraryUserAggregate{screenName: item.UserScreenName}
					aggregates[key] = entry
				}
				entry.mediaCount++
				entry.totalBytes += item.Bytes
				if item.CreatedAt.After(entry.latestAt) {
					entry.latestAt = item.CreatedAt
				}
				if entry.displayName == "" {
					entry.displayName = item.UserName
				}
			}
		}
		addItems(snap.entries)
		addItems(snap.orphans)
	}

	summaries := make([]LibraryUserSummary, 0, len(aggregates))
	for key, entry := range aggregates {
		user := byScreenName[key]
		screenName := entry.screenName
		if user.ScreenName != "" {
			screenName = user.ScreenName
		}
		displayName := user.Name
		if displayName == "" {
			displayName = entry.displayName
		}
		summaries = append(summaries, LibraryUserSummary{
			UserID:      user.ID,
			ScreenName:  screenName,
			DisplayName: displayName,
			AvatarURL:   user.AvatarURL,
			MediaCount:  entry.mediaCount,
			TotalBytes:  entry.totalBytes,
			LatestAt:    entry.latestAt,
		})
	}
	sort.Slice(summaries, func(i, j int) bool {
		if !summaries[i].LatestAt.Equal(summaries[j].LatestAt) {
			return summaries[i].LatestAt.After(summaries[j].LatestAt)
		}
		return strings.ToLower(summaries[i].ScreenName) < strings.ToLower(summaries[j].ScreenName)
	})

	s.libraryCacheMu.Lock()
	if s.libraryCacheGen.Load() == generation && !s.libraryStale.Load() {
		s.libraryUsersCache = append([]LibraryUserSummary(nil), summaries...)
		s.libraryUsersCacheAt = time.Now()
		s.libraryUsersCacheOK = true
		s.libraryUsersCacheGen = generation
	}
	s.libraryCacheMu.Unlock()
	return summaries, nil
}

// attributeLibraryUsers 按 file_path 前缀为下载记录补充归属用户。
// 多个实体同时命中时沿用原 SQL 行为：取 id 最小的实体。
func (s *Store) attributeLibraryUsers(ctx context.Context, items []DownloadRecord) error {
	if len(items) == 0 {
		return nil
	}
	type entityPrefix struct {
		ScreenName string `db:"screen_name"`
		UserName   string `db:"user_name"`
		Prefix     string `db:"prefix"` // 小写、正斜杠化的 "parent_dir/name/" 前缀
	}
	entities := []entityPrefix{}
	err := s.reader().SelectContext(ctx, &entities, `
SELECT COALESCE(u.screen_name, '') AS screen_name, COALESCE(u.name, '') AS user_name,
  REPLACE(ue.parent_dir, char(92), '/') || '/' || REPLACE(ue.name, char(92), '/') || '/' AS prefix
FROM user_entities ue JOIN users u ON u.id = ue.user_id
ORDER BY ue.id`)
	if err != nil {
		return err
	}
	if len(entities) == 0 {
		return nil
	}
	prefixes := make(map[string]int, len(entities))
	for index, entity := range entities {
		prefix := strings.ToLower(entity.Prefix)
		if _, exists := prefixes[prefix]; !exists {
			prefixes[prefix] = index
		}
	}
	for index := range items {
		if items[index].UserScreenName != "" {
			continue
		}
		pathLower := strings.ToLower(strings.ReplaceAll(items[index].FilePath, `\`, `/`))
		match := len(entities)
		for slash := strings.LastIndexByte(pathLower, '/'); slash >= 0; slash = strings.LastIndexByte(pathLower[:slash], '/') {
			if candidate, ok := prefixes[pathLower[:slash+1]]; ok && candidate < match {
				match = candidate
			}
		}
		if match < len(entities) {
			items[index].UserScreenName = entities[match].ScreenName
			items[index].UserName = entities[match].UserName
		}
	}
	return nil
}

func (s *Store) cacheLibraryDownloads(items []DownloadRecord, limit int, truncated bool, generation uint64) {
	s.libraryCacheMu.Lock()
	if s.libraryCacheGen.Load() != generation || s.libraryStale.Load() {
		// 查询期间发生过失效：本结果可能缺少新记录，放弃回填，避免脏缓存。
		s.libraryCacheMu.Unlock()
		return
	}
	s.libraryCache = append([]DownloadRecord(nil), items...)
	s.libraryCacheAt = time.Now()
	s.libraryCacheOK = true
	s.libraryCacheLimit = limit
	s.libraryCacheTruncated = truncated
	s.libraryCacheGenBuilt = generation
	s.libraryCacheMu.Unlock()
}

func (s *Store) clearLibraryCachesOnly() {
	s.librarySnapMu.Lock()
	s.libraryStale.Store(false)
	s.libraryCacheGen.Add(1)
	s.librarySnap = nil
	s.libraryMinChangedID = -1
	s.librarySnapMu.Unlock()
	s.libraryCacheMu.Lock()
	s.libraryCache = nil
	s.libraryCacheAt = time.Time{}
	s.libraryCacheOK = false
	s.libraryCacheLimit = 0
	s.libraryCacheTruncated = false
	s.libraryCacheGenBuilt = 0
	s.libraryUsersCache = nil
	s.libraryUsersCacheAt = time.Time{}
	s.libraryUsersCacheOK = false
	s.libraryUsersCacheGen = 0
	s.libraryCacheMu.Unlock()
}

func (s *Store) invalidateLibraryDownloadsCache() {
	s.orphanCacheMu.Lock()
	s.clearLibraryCachesOnly()
	s.orphanCacheMinGen = s.libraryCacheGen.Load()
	s.orphanCacheRoot = ""
	s.orphanCacheFiles = nil
	s.orphanCacheAt = time.Time{}
	s.orphanCacheOK = false
	s.orphanCacheMu.Unlock()
}

// InvalidateLibraryDownloadsCache 供外部包（如批量去重清理收尾）显式清空媒体库与孤儿文件缓存。
func (s *Store) InvalidateLibraryDownloadsCache() {
	s.invalidateLibraryDownloadsCache()
}

// 下载写入仍立即推进代数。只有全部 ID 都大于上次扫描的最大 ID 时，
// 分页快照才可增量读取；ON CONFLICT 更新已有记录必须重新判断旧路径的归属。
func (s *Store) noteLibraryDownloadWrite(id int64) {
	s.librarySnapMu.Lock()
	if s.libraryMinChangedID == 0 || id < s.libraryMinChangedID {
		s.libraryMinChangedID = id
	}
	s.libraryCacheGen.Add(1)
	s.librarySnapMu.Unlock()
}

// markLibraryDownloadsCacheStale 标记缓存待失效并推进代数。真正的清理在读取路径上执行
// （见 invalidateStaleLibraryDownloadsCache），因此并发构造的旧快照不会覆盖新写入，
// 下一次读取也一定会看到新数据。
func (s *Store) markLibraryDownloadsCacheStale() {
	s.librarySnapMu.Lock()
	s.libraryMinChangedID = -1
	s.libraryCacheGen.Add(1)
	s.libraryStale.Store(true)
	s.librarySnapMu.Unlock()
}

// invalidateStaleLibraryDownloadsCache 在读取路径上执行写路径推迟的失效。
// 保留磁盘孤儿文件缓存（由 TTL 或全量失效控制），避免后台持续写入时每次翻页重走 HDD WalkDir。
func (s *Store) invalidateStaleLibraryDownloadsCache() {
	if s.libraryStale.Swap(false) {
		s.clearLibraryCachesOnly()
	}
}

// IsLibraryMediaPath reports whether path has a media extension that the
// gallery indexes and the library file endpoint may serve. Preview temp files
// (.preview-* and *.preview.jpg) are excluded.
func IsLibraryMediaPath(path string) bool {
	base := filepath.Base(path)
	if strings.HasPrefix(base, ".preview-") || strings.HasSuffix(strings.ToLower(base), ".preview.jpg") {
		return false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".mp4", ".mov", ".m4v", ".webm", ".ogv":
		return true
	default:
		return false
	}
}

// VideoPreviewURL returns the public Twitter thumbnail URL for a video CDN URL.
func VideoPreviewURL(mediaURL string) string { return deriveVideoPreviewURL(mediaURL) }

// deriveVideoPreviewURL maps Twitter's video CDN path to its public thumbnail
// path. It provides posters for records created before preview_url was stored.
//
// 现代 X 视频 CDN 路径形如 video.twimg.com/ext_tw_video/<id>/pu/vid/avc1/1280x720/<stem>.mp4，
// 对应缩略图为 pbs.twimg.com/ext_tw_video_thumb/<id>/pu/img/<stem>.jpg：目录段
// ext_tw_video→ext_tw_video_thumb、视频轨目录 /vid/<codec>/<分辨率>/→/img/、扩展名
// mp4→jpg。旧版直接把 .mp4 换成 .jpg，得到的 /vid/…jpg 地址并不存在，是历史媒体
// 缩略图大面积 404 的原因。GIF（tweet_video）缩略图约定为 .png。
func deriveVideoPreviewURL(mediaURL string) string {
	u, err := url.Parse(mediaURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "video.twimg.com" && !strings.HasSuffix(host, ".video.twimg.com") {
		return ""
	}
	lowerPath := strings.ToLower(u.Path)
	if !strings.HasSuffix(lowerPath, ".mp4") {
		return ""
	}
	thumbExt := ".jpg"
	switch {
	case strings.Contains(u.Path, "/ext_tw_video/"):
		u.Path = strings.Replace(u.Path, "/ext_tw_video/", "/ext_tw_video_thumb/", 1)
	case strings.Contains(u.Path, "/amplify_video/"):
		u.Path = strings.Replace(u.Path, "/amplify_video/", "/amplify_video_thumb/", 1)
	case strings.Contains(u.Path, "/tweet_video/"):
		u.Path = strings.Replace(u.Path, "/tweet_video/", "/tweet_video_thumb/", 1)
		thumbExt = ".png"
	default:
		return ""
	}
	u.Path = videoThumbImagePath(u.Path, thumbExt)
	u.RawQuery = "name=small"
	u.Host = "pbs.twimg.com"
	return u.String()
}

// videoThumbImagePath rewrites the video track directory (`/vid/<codec>/<res>/`
// on modern URLs) to the thumbnail directory `/img/`, keeping only the file
// stem. URLs without a `/vid/` segment keep their directory and just swap the
// extension (older amplify/tweet_video layouts).
func videoThumbImagePath(videoPath string, thumbExt string) string {
	slash := strings.LastIndex(videoPath, "/")
	dir, file := videoPath[:slash+1], videoPath[slash+1:]
	stem := strings.TrimSuffix(file, path.Ext(file))
	if index := indexASCIIFold(dir, "/vid/"); index >= 0 {
		dir = dir[:index+1] + "img/"
	}
	return dir + stem + thumbExt
}

// indexASCIIFold performs a case-insensitive ASCII search while preserving exact
// 1:1 byte offsets in s, avoiding panics when Unicode strings expand on ToLower.
func indexASCIIFold(s, lowerSub string) int {
	if len(lowerSub) == 0 {
		return 0
	}
	if len(lowerSub) > len(s) {
		return -1
	}
	limit := len(s) - len(lowerSub)
	for i := 0; i <= limit; i++ {
		matched := true
		for j := 0; j < len(lowerSub); j++ {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerSub[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

// UpdateDownloadPreviewURL backfills a stored preview URL for records created
// before preview_url was captured. It never reorders the record: only
// preview_url changes, so gallery 排序与创建时间保持不变。
func (s *Store) UpdateDownloadPreviewURL(ctx context.Context, id int64, previewURL string) error {
	if id <= 0 || strings.TrimSpace(previewURL) == "" {
		return nil
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE downloads SET preview_url = ? WHERE id = ? AND preview_url <> ?`, previewURL, id, previewURL)
	if err != nil {
		return err
	}
	if changed, _ := result.RowsAffected(); changed > 0 {
		s.noteLibraryDownloadWrite(id)
	}
	return nil
}

func pathPrefixRange(dir string) (string, string) {
	return pathPrefixRangeFor(dir, false)
}

// RewriteDownloadPathPrefix 在目录被重命名（如用户改显示名）后，把位于 oldDir 之下的
// 下载记录的 file_path 改写到 newDir 之下，返回改写行数。使用 [oldPrefix, oldUpper)
// 范围谓词直接命中 idx_downloads_file_path 索引，并避免 LIKE 通配符误伤。
func (s *Store) RewriteDownloadPathPrefix(ctx context.Context, oldDir string, newDir string) (int64, error) {
	oldDirClean := filepath.Clean(oldDir)
	caseInsensitive := isPathCaseInsensitive(oldDirClean)
	oldPrefix, oldUpper := pathPrefixRangeFor(oldDirClean, caseInsensitive)
	newPrefix := strings.TrimRight(filepath.Clean(newDir), `/\`) + string(filepath.Separator)
	if oldPrefix == newPrefix || (caseInsensitive && oldPrefix == asciiLowerPath(newPrefix)) {
		return 0, nil
	}
	// 大小写不敏感模式下 oldPrefix 是 ASCII lower 后的值，但字符数与原路径一致
	// （SQLite lower 只作用于 ASCII），substr 的位置参数仍可直接复用。
	prefixChars := utf8.RuneCountInString(oldPrefix)
	query := `UPDATE downloads SET file_path = ? || substr(file_path, ?) WHERE ` + pathPrefixMatchSQL("file_path", caseInsensitive)

	result, err := s.db.ExecContext(ctx, query, newPrefix, prefixChars+1, oldPrefix, oldUpper)
	if err != nil {
		return 0, err
	}
	total, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if total > 0 {
		s.invalidateLibraryDownloadsCache()
	}
	return total, nil
}

// GetDownloadsByIDs 按输入顺序批量读取下载记录（自动去重、跳过 <=0 或不存在的 ID），
// 按 500 条分块查询以规避 SQLite 单语句参数上限，避免导出 ZIP 时 N+1 查询。
func (s *Store) GetDownloadsByIDs(ctx context.Context, ids []int64) ([]DownloadRecord, error) {
	if len(ids) == 0 {
		return []DownloadRecord{}, nil
	}
	unique := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return []DownloadRecord{}, nil
	}
	byID := make(map[int64]DownloadRecord, len(unique))
	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		chunk := unique[start:min(start+chunkSize, len(unique))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		var rows []DownloadRecord
		if err := s.reader().SelectContext(ctx, &rows, `SELECT * FROM downloads WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, args...); err != nil {
			return nil, err
		}
		for _, row := range rows {
			byID[row.ID] = row
		}
	}
	result := make([]DownloadRecord, 0, len(byID))
	for _, id := range unique {
		if rec, ok := byID[id]; ok {
			result = append(result, rec)
		}
	}
	return result, nil
}

// GetDownload returns one archived media record by its stable database ID.
// Unknown and non-positive IDs both yield (nil, nil) so HTTP callers can map
// them uniformly to 404.
func (s *Store) GetDownload(ctx context.Context, id int64) (*DownloadRecord, error) {
	if id <= 0 {
		return nil, nil
	}
	var record DownloadRecord
	if err := s.reader().GetContext(ctx, &record, `SELECT * FROM downloads WHERE id = ?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &record, nil
}

// MaxJobFilesPerKind 是单个任务的文件列表里下载记录 / 失败记录各自返回的条数上限。
// JobFiles 的结果会被整体序列化进一个 JSON 响应，五万个媒体的归档任务不加限制会产生
// 极大的响应体。前端不分页、直接展示全部并按数组长度显示"文件数"，因此这里不取其他
// 列表方法的 100~500，而给一个足够覆盖真实任务规模的上限，只截断异常量级的任务。
const MaxJobFilesPerKind = 5000

func (s *Store) JobFiles(ctx context.Context, jobID int64) ([]DownloadRecord, []FailedMedia, bool, error) {
	type jobFileRow struct {
		SortOrder  int            `db:"sort_order"`
		RecordKind string         `db:"record_kind"`
		ID         int64          `db:"id"`
		JobID      int64          `db:"job_id"`
		TweetID    sql.NullString `db:"tweet_id"`
		MediaURL   sql.NullString `db:"media_url"`
		PreviewURL sql.NullString `db:"preview_url"`
		FilePath   sql.NullString `db:"file_path"`
		Bytes      sql.NullInt64  `db:"bytes"`
		Starred    bool           `db:"starred"`
		Error      sql.NullString `db:"error"`
		CreatedAt  sql.NullTime   `db:"created_at"`
		SortTS     sql.NullString `db:"sort_ts"`
	}
	rows := []jobFileRow{}
	legacyTS := s.hasLegacyDownloadCreatedAt(ctx)
	downloadOrder := `created_at DESC, id DESC`
	dlSortTS := `'' || created_at`
	failedSortTS := `'' || created_at`
	if legacyTS {
		downloadOrder = `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), created_at) DESC, created_at DESC, id DESC`
		dlSortTS = `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), '' || created_at)`
		failedSortTS = `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), '' || created_at)`
	}
	// 两个明细分支各自限流，而不是给整条 UNION ALL 加一个 LIMIT：后者在下载记录超额时
	// 会把 failed_media 整段挤掉（排序键 sort_order 让 downloads 永远排在 failed 之前）。
	err := s.reader().SelectContext(ctx, &rows, `
SELECT * FROM (
	SELECT * FROM (
		SELECT 1 AS sort_order, 'download' AS record_kind, id, job_id,
			tweet_id, media_url, preview_url, file_path, bytes, starred, NULL AS error, created_at,
			`+dlSortTS+` AS sort_ts
		FROM downloads
		WHERE job_id = ?
		ORDER BY `+downloadOrder+`
		LIMIT ?
	)
	UNION ALL
	SELECT * FROM (
		SELECT 2 AS sort_order, 'failed' AS record_kind, id, job_id,
			NULL AS tweet_id, media_url, NULL AS preview_url, NULL AS file_path, NULL AS bytes, 0 AS starred, error, created_at,
			`+failedSortTS+` AS sort_ts
		FROM failed_media
		WHERE job_id = ?
		ORDER BY `+failedSortTS+` DESC, created_at DESC, id DESC
		LIMIT ?
	)
	UNION ALL
	SELECT * FROM (
		SELECT 0 AS sort_order, 'job' AS record_kind, id, id AS job_id,
			NULL AS tweet_id, NULL AS media_url, NULL AS preview_url, NULL AS file_path, NULL AS bytes,
			0 AS starred, NULL AS error, NULL AS created_at, '' AS sort_ts
		FROM jobs
		WHERE id = ?
	)
)
WHERE EXISTS (SELECT 1 FROM jobs WHERE id = ? AND history_cleared = 0)
ORDER BY sort_order, sort_ts DESC, created_at DESC, id DESC`, jobID, MaxJobFilesPerKind+1, jobID, MaxJobFilesPerKind+1, jobID, jobID)
	if err != nil {
		return nil, nil, false, err
	}
	if len(rows) == 0 {
		return nil, nil, false, sql.ErrNoRows
	}

	downloads := make([]DownloadRecord, 0, len(rows))
	failed := make([]FailedMedia, 0, len(rows))
	truncated := false
	for _, row := range rows {
		switch row.RecordKind {
		case "job":
			continue
		case "download":
			if len(downloads) == MaxJobFilesPerKind {
				truncated = true
				continue
			}
			downloads = append(downloads, DownloadRecord{
				ID:         row.ID,
				JobID:      row.JobID,
				TweetID:    row.TweetID.String,
				MediaURL:   row.MediaURL.String,
				PreviewURL: row.PreviewURL.String,
				FilePath:   row.FilePath.String,
				Bytes:      row.Bytes.Int64,
				Starred:    row.Starred,
				CreatedAt:  row.CreatedAt.Time,
			})
		case "failed":
			if len(failed) == MaxJobFilesPerKind {
				truncated = true
				continue
			}
			failed = append(failed, FailedMedia{
				ID:        row.ID,
				JobID:     row.JobID,
				MediaURL:  row.MediaURL.String,
				Error:     row.Error.String,
				CreatedAt: row.CreatedAt.Time,
			})
		default:
			return nil, nil, false, fmt.Errorf("unknown job file record kind %q", row.RecordKind)
		}
	}
	return downloads, failed, truncated, nil
}

func dedupeInt64Slice(ids []int64) []int64 {
	if len(ids) <= 1 {
		return ids
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (s *Store) ListDownloadsForJobs(ctx context.Context, jobIDs []int64) ([]DownloadRecord, error) {
	if len(jobIDs) == 0 {
		return []DownloadRecord{}, nil
	}
	uniqueIDs := dedupeInt64Slice(jobIDs)
	orderBy := `job_id DESC, created_at DESC, id DESC`
	if s.hasLegacyDownloadCreatedAt(ctx) {
		orderBy = `job_id DESC, COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), created_at) DESC, created_at DESC, id DESC`
	}
	items := []DownloadRecord{}
	for start := 0; start < len(uniqueIDs); start += deleteChunkSize {
		chunk := uniqueIDs[start:min(start+deleteChunkSize, len(uniqueIDs))]
		query, args, err := sqlx.In(`
SELECT * FROM downloads
WHERE job_id IN (?)
ORDER BY `+orderBy, chunk)
		if err != nil {
			return nil, err
		}
		var chunkItems []DownloadRecord
		if err := s.reader().SelectContext(ctx, &chunkItems, s.db.Rebind(query), args...); err != nil {
			return nil, err
		}
		items = append(items, chunkItems...)
	}
	if len(uniqueIDs) > deleteChunkSize {
		sort.Slice(items, func(i, j int) bool {
			if items[i].JobID != items[j].JobID {
				return items[i].JobID > items[j].JobID
			}
			if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
				return items[i].CreatedAt.After(items[j].CreatedAt)
			}
			return items[i].ID > items[j].ID
		})
	}
	return items, nil
}

// downloads 的去重键由两个部分唯一索引覆盖：tweet_id 非空走
// idx_downloads_tweet_media_unique，tweet_id 为空（直接媒体 URL 任务）走
// idx_downloads_media_url_unique。SQLite 只在查询能"证明"满足部分索引谓词时才会使用
// 该索引，而绑定参数证明不了，因此下面按 tweet_id 是否为空拆成两条查询，把索引谓词
// 写成字面量。否则每次查找都退化为 downloads 全表扫描（5 万行约 2.5ms，而归档时每个
// 媒体文件都要查一次）。tweet_id = ? 已隐含 tweet_id <> ”，语义不变。
const (
	downloadByTweetMediaQuery = `SELECT * FROM downloads WHERE tweet_id = ? AND media_url = ? AND tweet_id <> ''`
	downloadByMediaURLQuery   = `SELECT * FROM downloads WHERE tweet_id = '' AND media_url = ? AND media_url <> ''`
)

func getDownloadByTweetMediaTx(ctx context.Context, getter sqlxContextGetter, tweetID string, mediaURL string) (*DownloadRecord, error) {
	tweetID = strings.TrimSpace(tweetID)
	record := DownloadRecord{}
	query, args := downloadByTweetMediaQuery, []any{tweetID, mediaURL}
	if tweetID == "" {
		query, args = downloadByMediaURLQuery, []any{mediaURL}
	}
	err := getter.GetContext(ctx, &record, query, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &record, nil
}

func (s *Store) GetDownloadByTweetMedia(ctx context.Context, tweetID string, mediaURL string) (*DownloadRecord, error) {
	return getDownloadByTweetMediaTx(ctx, s.reader(), tweetID, mediaURL)
}

// MaxMediaCopyLookup 是单页上限；调用方可继续翻页查找仍存在的副本。
const MaxMediaCopyLookup = 500

func normalizedMediaCopyLimit(limit int) int {
	if limit <= 0 || limit > MaxMediaCopyLookup {
		return MaxMediaCopyLookup
	}
	return limit
}

// FindDownloadsByMediaKey 按媒体身份键回查已归档的副本，用于跨推文复用同一份本地文件。
//
// 按 file_path 归并（每个路径取最小 id 的记录）：同一份媒体被转推/引用时会写入多条
// downloads 记录，但它们复用同一个 file_path。不归并时这些重复记录会挤满 LIMIT，
// 把真正还在磁盘上的那份文件挤出结果之外，导致调用方误判"没有副本"而重新下载一次。
// 记录里的文件未必仍然存在，调用方必须自行校验。
func (s *Store) FindDownloadsByMediaKey(ctx context.Context, mediaKey string, limit int) ([]DownloadRecord, error) {
	return s.FindDownloadsByMediaKeyPage(ctx, mediaKey, limit, 0)
}

func (s *Store) FindDownloadsByMediaKeyPage(ctx context.Context, mediaKey string, limit int, offset int) ([]DownloadRecord, error) {
	mediaKey = strings.TrimSpace(mediaKey)
	if mediaKey == "" {
		return nil, nil
	}
	if offset < 0 {
		offset = 0
	}
	items := []DownloadRecord{}
	err := s.reader().SelectContext(ctx, &items, `
SELECT * FROM downloads
WHERE id IN (
	SELECT MIN(id) FROM downloads
	WHERE media_key = ? AND media_key <> '' AND file_path <> ''
	GROUP BY file_path
)
ORDER BY id ASC
LIMIT ? OFFSET ?`, mediaKey, normalizedMediaCopyLimit(limit), offset)
	return items, err
}

func (s *Store) FindDownloadsByContentHashPage(ctx context.Context, contentHash string, limit int, offset int) ([]DownloadRecord, error) {
	contentHash = strings.TrimSpace(contentHash)
	if contentHash == "" {
		return nil, nil
	}
	if offset < 0 {
		offset = 0
	}
	items := []DownloadRecord{}
	err := s.reader().SelectContext(ctx, &items, `
SELECT * FROM downloads
WHERE id IN (
	SELECT MIN(id) FROM downloads
	WHERE content_hash = ? AND content_hash <> '' AND file_path <> ''
	GROUP BY file_path
)
ORDER BY id ASC
LIMIT ? OFFSET ?`, contentHash, normalizedMediaCopyLimit(limit), offset)
	return items, err
}

type mediaDownloadStateRow struct {
	Unavailable int            `db:"unavailable"`
	ID          sql.NullInt64  `db:"id"`
	JobID       sql.NullInt64  `db:"job_id"`
	TweetID     sql.NullString `db:"tweet_id"`
	MediaURL    sql.NullString `db:"media_url"`
	ContentHash sql.NullString `db:"content_hash"`
	PreviewURL  sql.NullString `db:"preview_url"`
	FilePath    sql.NullString `db:"file_path"`
	Bytes       sql.NullInt64  `db:"bytes"`
	CreatedAt   sql.NullTime   `db:"created_at"`
}

// 同 downloadByTweetMediaQuery：JOIN 条件里也必须带上部分索引自己的谓词字面量，
// 否则 downloads 侧是 SCAN 而不是 SEARCH。
const (
	mediaDownloadStateByTweetQuery = `
SELECT
	CASE WHEN um.media_url IS NOT NULL THEN 1 ELSE 0 END AS unavailable,
	d.id, d.job_id, d.tweet_id, d.media_url, d.content_hash, d.preview_url, d.file_path, d.bytes, d.created_at
FROM (SELECT ? AS tweet_id, ? AS media_url) request
LEFT JOIN unavailable_media um ON um.media_url = request.media_url
LEFT JOIN downloads d ON d.tweet_id = request.tweet_id AND d.media_url = request.media_url AND d.tweet_id <> ''`
	mediaDownloadStateByMediaURLQuery = `
SELECT
	CASE WHEN um.media_url IS NOT NULL THEN 1 ELSE 0 END AS unavailable,
	d.id, d.job_id, d.tweet_id, d.media_url, d.content_hash, d.preview_url, d.file_path, d.bytes, d.created_at
FROM (SELECT ? AS media_url) request
LEFT JOIN unavailable_media um ON um.media_url = request.media_url
LEFT JOIN downloads d ON d.tweet_id = '' AND d.media_url = request.media_url AND d.media_url <> ''`
)

func (s *Store) GetMediaDownloadState(ctx context.Context, tweetID string, mediaURL string) (*DownloadRecord, bool, error) {
	tweetID = strings.TrimSpace(tweetID)
	row := mediaDownloadStateRow{}
	query, args := mediaDownloadStateByTweetQuery, []any{tweetID, mediaURL}
	if tweetID == "" {
		query, args = mediaDownloadStateByMediaURLQuery, []any{mediaURL}
	}
	err := s.reader().GetContext(ctx, &row, query, args...)
	if err != nil {
		return nil, false, err
	}
	if !row.ID.Valid {
		return nil, row.Unavailable != 0, nil
	}
	return &DownloadRecord{
		ID:          row.ID.Int64,
		JobID:       row.JobID.Int64,
		TweetID:     row.TweetID.String,
		MediaURL:    row.MediaURL.String,
		ContentHash: row.ContentHash.String,
		PreviewURL:  row.PreviewURL.String,
		FilePath:    row.FilePath.String,
		Bytes:       row.Bytes.Int64,
		CreatedAt:   row.CreatedAt.Time,
	}, row.Unavailable != 0, nil
}

func (s *Store) CreateFailedMedia(ctx context.Context, failed FailedMedia) (FailedMedia, error) {
	now := time.Now().UTC()
	result, err := s.db.ExecContext(ctx, `
INSERT INTO failed_media (job_id, media_url, error, created_at)
VALUES (?, ?, ?, ?)`, failed.JobID, failed.MediaURL, failed.Error, formatSortableTime(now))
	if err != nil {
		return FailedMedia{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return FailedMedia{}, err
	}
	failed.ID = id
	failed.CreatedAt = now
	return failed, nil
}

// HasPermanentFailedMediaForURL 报告 failed_media 表中是否已有该 media_url 的永久性失败记录
// （HTTP 404 / 410 或 403 DMCA），用于区分瞬态网络抖动与真实的永久不可用二次确认。
func (s *Store) HasPermanentFailedMediaForURL(ctx context.Context, mediaURL string) (bool, error) {
	var errs []string
	if err := s.reader().SelectContext(ctx, &errs, `SELECT error FROM failed_media WHERE media_url = ?`, mediaURL); err != nil {
		return false, err
	}
	for _, errMsg := range errs {
		lower := strings.ToLower(errMsg)
		if strings.Contains(lower, "http 404") || strings.Contains(lower, "http 410") ||
			(strings.Contains(lower, "http 403") && strings.Contains(lower, "dmca")) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) ListFailedMedia(ctx context.Context, limit int) ([]FailedMedia, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	items := []FailedMedia{}
	err := s.reader().SelectContext(ctx, &items, `SELECT * FROM failed_media ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	return items, err
}

func (s *Store) ListFailedMediaForJobs(ctx context.Context, jobIDs []int64) ([]FailedMedia, error) {
	if len(jobIDs) == 0 {
		return []FailedMedia{}, nil
	}
	uniqueIDs := dedupeInt64Slice(jobIDs)
	items := []FailedMedia{}
	for start := 0; start < len(uniqueIDs); start += deleteChunkSize {
		chunk := uniqueIDs[start:min(start+deleteChunkSize, len(uniqueIDs))]
		query, args, err := sqlx.In(`
SELECT * FROM failed_media
WHERE job_id IN (?)
ORDER BY job_id DESC, created_at DESC, id DESC`, chunk)
		if err != nil {
			return nil, err
		}
		var chunkItems []FailedMedia
		if err := s.reader().SelectContext(ctx, &chunkItems, s.db.Rebind(query), args...); err != nil {
			return nil, err
		}
		items = append(items, chunkItems...)
	}
	if len(uniqueIDs) > deleteChunkSize {
		sort.Slice(items, func(i, j int) bool {
			if items[i].JobID != items[j].JobID {
				return items[i].JobID > items[j].JobID
			}
			if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
				return items[i].CreatedAt.After(items[j].CreatedAt)
			}
			return items[i].ID > items[j].ID
		})
	}
	return items, nil
}

func (s *Store) RecentAutomaticMediaRetryErrors(ctx context.Context, mediaURL string, since time.Time, limit int) ([]string, error) {
	var messages []string
	err := s.reader().SelectContext(ctx, &messages, `
SELECT f.error FROM failed_media f JOIN jobs j ON j.id = f.job_id
WHERE f.media_url = ? AND f.created_at >= ? AND j.kind = ? AND j.input = ?
ORDER BY f.id DESC LIMIT ?`, mediaURL, formatSortableTime(since.UTC()), JobKindFailedRetry, AutomaticFailedRetryInput, limit)
	return messages, err
}

func (s *Store) DeleteUnavailableMediaIfReason(ctx context.Context, mediaURL, reason string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM unavailable_media WHERE media_url = ? AND error = ?`, mediaURL, reason)
	return err
}

func (s *Store) GetUnavailableMedia(ctx context.Context, mediaURL string) (*UnavailableMedia, error) {
	item := UnavailableMedia{}
	err := s.reader().GetContext(ctx, &item, `SELECT * FROM unavailable_media WHERE media_url = ?`, mediaURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *Store) UpsertUnavailableMedia(ctx context.Context, item UnavailableMedia) error {
	nowTS := formatSortableTime(time.Now().UTC())
	_, err := s.db.ExecContext(ctx, `
INSERT INTO unavailable_media (media_url, tweet_id, error, created_at, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(media_url) DO UPDATE SET
	tweet_id = CASE WHEN excluded.tweet_id <> '' THEN excluded.tweet_id ELSE unavailable_media.tweet_id END,
	error = excluded.error,
	updated_at = excluded.updated_at`,
		item.MediaURL, item.TweetID, item.Error, nowTS, nowTS)
	return err
}

func (s *Store) MarkTargetSuspended(ctx context.Context, id, screenName string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO suspended_targets(user_id, screen_name)
		VALUES (?, ?) ON CONFLICT DO NOTHING`, id, screenName)
	return err
}

func (s *Store) IsTargetSuspended(ctx context.Context, id, screenName string) (bool, error) {
	var suspended bool
	err := s.reader().GetContext(ctx, &suspended, `SELECT EXISTS (
		SELECT 1 FROM suspended_targets WHERE (user_id = ? AND user_id <> '')
			OR (screen_name = ? AND screen_name <> '' AND (user_id = '' OR ? = ''))
	)`, id, screenName, id)
	return suspended, err
}

// SuspendedMembers 一次读取批次过滤所需的标记。已有 ID 时按 ID 匹配，避免同名的新账户被跳过。
func (s *Store) SuspendedMembers(ctx context.Context) (map[string]bool, map[string]bool, error) {
	var targets []User
	if err := s.reader().SelectContext(ctx, &targets, `SELECT user_id AS id, screen_name FROM suspended_targets`); err != nil {
		return nil, nil, err
	}
	ids, names := map[string]bool{}, map[string]bool{}
	for _, target := range targets {
		if target.ID != "" {
			ids[target.ID] = true
		} else {
			names[strings.ToLower(target.ScreenName)] = true
		}
	}
	return ids, names, nil
}

func (s *Store) UpsertUser(ctx context.Context, user User) (User, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback()
	var prev struct {
		ScreenName string `db:"screen_name"`
		Name       string `db:"name"`
		AvatarURL  string `db:"avatar_url"`
	}
	prevErr := tx.GetContext(ctx, &prev, `SELECT screen_name, name, avatar_url FROM users WHERE id = ?`, user.ID)
	nowTS := formatSortableTime(time.Now().UTC())
	err = tx.GetContext(ctx, &user, `
INSERT INTO users (id, screen_name, name, avatar_url, protected, friends_count, media_count, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	screen_name = excluded.screen_name,
	name = excluded.name,
	avatar_url = CASE WHEN excluded.avatar_url <> '' THEN excluded.avatar_url ELSE users.avatar_url END,
	protected = excluded.protected,
	friends_count = excluded.friends_count,
	media_count = excluded.media_count,
	updated_at = excluded.updated_at
RETURNING *`,
		user.ID, user.ScreenName, user.Name, user.AvatarURL, user.Protected, user.FriendsCount, user.MediaCount, nowTS)
	if err != nil {
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}
	// 仅在新增用户或媒体库展示字段（screen_name / name / avatar_url）真正变化时才失效快照，
	// 避免后台 following 轮询每个账号刷新计数时反复打穿媒体库缓存。
	if prevErr != nil || prev.ScreenName != user.ScreenName || prev.Name != user.Name || prev.AvatarURL != user.AvatarURL {
		s.markLibraryDownloadsCacheStale()
	}
	return user, nil
}

func (s *Store) LocateUserEntity(ctx context.Context, userID string, parentDir string) (*UserEntity, error) {
	parentDir, err := normalizeParentDir(parentDir)
	if err != nil {
		return nil, err
	}
	entity := UserEntity{}
	err = s.reader().GetContext(ctx, &entity, `SELECT * FROM user_entities WHERE user_id = ? AND parent_dir = ?`, userID, parentDir)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &entity, nil
}

func (s *Store) UserEntityDirectoryShared(ctx context.Context, userID, parentDir, name string) (bool, error) {
	parentDir, err := normalizeParentDir(parentDir)
	if err != nil {
		return false, err
	}
	var shared bool
	err = s.reader().GetContext(ctx, &shared, `SELECT EXISTS (
		SELECT 1 FROM user_entities WHERE parent_dir = ? AND name = ? COLLATE NOCASE AND user_id <> ?
	)`, parentDir, name, userID)
	return shared, err
}

// LocateUserEntities loads all existing entities for one archive root in a
// bounded number of queries. Archive jobs commonly process hundreds of users;
// doing one SELECT per user needlessly serializes SQLite round trips.
func (s *Store) LocateUserEntities(ctx context.Context, userIDs []string, parentDir string) (map[string]UserEntity, error) {
	parentDir, err := normalizeParentDir(parentDir)
	if err != nil {
		return nil, err
	}
	entities := make(map[string]UserEntity, len(userIDs))
	uniqueIDs := make([]string, 0, len(userIDs))
	seen := make(map[string]struct{}, len(userIDs))
	for _, userID := range userIDs {
		if userID == "" {
			continue
		}
		if _, ok := seen[userID]; ok {
			continue
		}
		seen[userID] = struct{}{}
		uniqueIDs = append(uniqueIDs, userID)
	}
	if len(uniqueIDs) == 0 {
		return entities, nil
	}

	const batchSize = 500
	for start := 0; start < len(uniqueIDs); start += batchSize {
		end := min(start+batchSize, len(uniqueIDs))
		query, args, err := sqlx.In(`
SELECT * FROM user_entities
WHERE parent_dir = ? AND user_id IN (?)`, parentDir, uniqueIDs[start:end])
		if err != nil {
			return nil, err
		}
		items := []UserEntity{}
		if err := s.reader().SelectContext(ctx, &items, s.db.Rebind(query), args...); err != nil {
			return nil, err
		}
		for _, entity := range items {
			entities[entity.UserID] = entity
		}
	}
	return entities, nil
}

// UserEntityMediaCounts returns the archived media count per user. A user may own
// several entity rows once archive directories follow the storage policy
// (image/<handle>, video/<handle>); only rows with a recorded count participate and
// the largest value wins, which matches the previous single-row behaviour.
func (s *Store) UserEntityMediaCounts(ctx context.Context, userIDs []string) (map[string]int, error) {
	counts := make(map[string]int, len(userIDs))
	uniqueIDs := make([]string, 0, len(userIDs))
	seen := make(map[string]struct{}, len(userIDs))
	for _, userID := range userIDs {
		if userID == "" {
			continue
		}
		if _, ok := seen[userID]; ok {
			continue
		}
		seen[userID] = struct{}{}
		uniqueIDs = append(uniqueIDs, userID)
	}
	if len(uniqueIDs) == 0 {
		return counts, nil
	}
	type row struct {
		UserID     string `db:"user_id"`
		MediaCount int    `db:"media_count"`
	}
	const batchSize = 500
	for start := 0; start < len(uniqueIDs); start += batchSize {
		end := min(start+batchSize, len(uniqueIDs))
		query, args, err := sqlx.In(`
SELECT user_id, MAX(media_count) AS media_count FROM user_entities
WHERE media_count IS NOT NULL AND user_id IN (?)
GROUP BY user_id`, uniqueIDs[start:end])
		if err != nil {
			return nil, err
		}
		items := []row{}
		if err := s.reader().SelectContext(ctx, &items, s.db.Rebind(query), args...); err != nil {
			return nil, err
		}
		for _, item := range items {
			counts[item.UserID] = item.MediaCount
		}
	}
	return counts, nil
}

func (s *Store) EnsureUserEntity(ctx context.Context, userID string, parentDir string, name string) (UserEntity, error) {
	parentDir, err := normalizeParentDir(parentDir)
	if err != nil {
		return UserEntity{}, err
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return UserEntity{}, err
	}
	defer tx.Rollback()
	var prevName string
	prevErr := tx.GetContext(ctx, &prevName, `SELECT name FROM user_entities WHERE user_id = ? AND parent_dir = ?`, userID, parentDir)
	now := time.Now().UTC()
	entity := UserEntity{}
	err = tx.GetContext(ctx, &entity, `
INSERT INTO user_entities (user_id, name, parent_dir, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(user_id, parent_dir) DO UPDATE SET
	name = excluded.name,
	updated_at = excluded.updated_at
RETURNING *`, userID, name, parentDir, now)
	if err != nil {
		return UserEntity{}, err
	}
	if err := tx.Commit(); err != nil {
		return UserEntity{}, err
	}
	if prevErr != nil || prevName != entity.Name {
		s.markLibraryDownloadsCacheStale()
	}
	return entity, nil
}

func (s *Store) GetUserEntity(ctx context.Context, id int64) (UserEntity, error) {
	entity := UserEntity{}
	err := s.reader().GetContext(ctx, &entity, `SELECT * FROM user_entities WHERE id = ?`, id)
	return entity, err
}

func (s *Store) UpdateUserEntityMediaCount(ctx context.Context, id int64, mediaCount int) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE user_entities SET media_count = ?, updated_at = ? WHERE id = ?`,
		mediaCount, time.Now().UTC(), id)
	return err
}

// UpdateUserEntityLastSeenTweet 记录增量归档（可配置开关）使用的早停游标。
// 无论开关是否开启，manager 在每轮归档后都会写入，保证切换开关后游标可用。
func (s *Store) UpdateUserEntityLastSeenTweet(ctx context.Context, id int64, tweetID string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE user_entities SET last_seen_tweet_id = ?, updated_at = ? WHERE id = ?`,
		tweetID, time.Now().UTC(), id)
	return err
}

// AdvanceUserEntityLastSeenTweet 仅当 tweetID 按数值长度/字典序严格大于当前
// last_seen_tweet_id 时才推进早停游标，避免并发或乱序写入回退游标。
func (s *Store) AdvanceUserEntityLastSeenTweet(ctx context.Context, id int64, tweetID string) error {
	tweetID = strings.TrimSpace(tweetID)
	if tweetID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE user_entities
SET last_seen_tweet_id = ?, updated_at = ?
WHERE id = ?
  AND (
    last_seen_tweet_id = ''
    OR length(last_seen_tweet_id) < length(?)
    OR (length(last_seen_tweet_id) = length(?) AND last_seen_tweet_id < ?)
  )`,
		tweetID, formatSortableTime(time.Now().UTC()), id, tweetID, tweetID, tweetID)
	return err
}

// UpdateUserEntityLastFullScan 记录一次成功完成的全量媒体扫描，供定时任务判断
// 该用户是否已超过 7 天未全量扫描。
func (s *Store) UpdateUserEntityLastFullScan(ctx context.Context, id int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE user_entities SET last_full_scan_at = ?, updated_at = ? WHERE id = ?`,
		at.UTC(), time.Now().UTC(), id)
	return err
}

func (s *Store) UpsertList(ctx context.Context, list List) (List, error) {
	now := time.Now().UTC()
	err := s.db.GetContext(ctx, &list, `
INSERT INTO twitter_lists (id, name, owner_user_id, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	name = excluded.name,
	owner_user_id = excluded.owner_user_id,
	updated_at = excluded.updated_at
RETURNING *`,
		list.ID, list.Name, list.OwnerUserID, now)
	if err != nil {
		return List{}, err
	}
	return list, nil
}

func (s *Store) LocateListEntity(ctx context.Context, listID string, parentDir string) (*ListEntity, error) {
	parentDir, err := normalizeParentDir(parentDir)
	if err != nil {
		return nil, err
	}
	entity := ListEntity{}
	err = s.reader().GetContext(ctx, &entity, `SELECT * FROM list_entities WHERE list_id = ? AND parent_dir = ?`, listID, parentDir)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &entity, nil
}

func (s *Store) EnsureListEntity(ctx context.Context, listID string, parentDir string, name string) (ListEntity, error) {
	parentDir, err := normalizeParentDir(parentDir)
	if err != nil {
		return ListEntity{}, err
	}
	now := time.Now().UTC()
	entity := ListEntity{}
	err = s.db.GetContext(ctx, &entity, `
INSERT INTO list_entities (list_id, name, parent_dir, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(list_id, parent_dir) DO UPDATE SET
	name = excluded.name,
	updated_at = excluded.updated_at
RETURNING *`, listID, name, parentDir, now)
	return entity, err
}

func (s *Store) EnsureUserLink(ctx context.Context, userID string, listEntityID int64, name string) (UserLink, error) {
	now := time.Now().UTC()
	link := UserLink{}
	err := s.db.GetContext(ctx, &link, `
INSERT INTO user_links (user_id, name, list_entity_id, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(user_id, list_entity_id) DO UPDATE SET
	name = excluded.name,
	updated_at = excluded.updated_at
RETURNING *`,
		userID, name, listEntityID, now)
	if err != nil {
		return UserLink{}, err
	}
	return link, nil
}

func (s *Store) GetUserLinkTargets(ctx context.Context, userID string) ([]UserLinkTarget, error) {
	items := []UserLinkTarget{}
	err := s.reader().SelectContext(ctx, &items, `
SELECT
	ul.id, ul.user_id, ul.name, ul.list_entity_id, ul.updated_at,
	le.list_id AS list_id,
	le.name AS list_name,
	le.parent_dir AS list_parent_dir
FROM user_links ul
JOIN list_entities le ON le.id = ul.list_entity_id
WHERE ul.user_id = ?
ORDER BY le.parent_dir, le.name, ul.name`, userID)
	return items, err
}

const (
	hasDownloadByTweetMediaQuery = `SELECT COUNT(*) FROM downloads WHERE tweet_id = ? AND media_url = ? AND tweet_id <> ''`
	hasDownloadByMediaURLQuery   = `SELECT COUNT(*) FROM downloads WHERE tweet_id = '' AND media_url = ? AND media_url <> ''`
)

func (s *Store) HasDownload(ctx context.Context, tweetID string, mediaURL string) (bool, error) {
	tweetID = strings.TrimSpace(tweetID)
	var count int
	// 谓词同 downloadByTweetMediaQuery，避免全表扫描。
	query, args := hasDownloadByTweetMediaQuery, []any{tweetID, mediaURL}
	if tweetID == "" {
		query, args = hasDownloadByMediaURLQuery, []any{mediaURL}
	}
	err := s.reader().GetContext(ctx, &count, query, args...)
	return count > 0, err
}

// EnsureRetryEntity 为没有固定归档用户的时间线保存重试目录，不覆盖已有作者资料或同步进度。
func (s *Store) EnsureRetryEntity(ctx context.Context, userID, screenName, name, dir string) (int64, error) {
	dir, err := normalizeParentDir(dir)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	nowTS := formatSortableTime(time.Now().UTC())
	userRes, err := tx.ExecContext(ctx, `INSERT INTO users(id,screen_name,name,updated_at) VALUES(?,?,?,?) ON CONFLICT(id) DO NOTHING`, userID, screenName, name, nowTS)
	if err != nil {
		return 0, err
	}
	userInserted, _ := userRes.RowsAffected()
	entityRes, err := tx.ExecContext(ctx, `INSERT INTO user_entities(user_id,name,parent_dir,updated_at) VALUES(?,'',?,?) ON CONFLICT(user_id,parent_dir) DO NOTHING`, userID, dir, nowTS)
	if err != nil {
		return 0, err
	}
	entityInserted, _ := entityRes.RowsAffected()
	var id int64
	if err := tx.GetContext(ctx, &id, `SELECT id FROM user_entities WHERE user_id=? AND parent_dir=?`, userID, dir); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if userInserted > 0 || entityInserted > 0 {
		s.markLibraryDownloadsCacheStale()
	}
	return id, nil
}

func (s *Store) CreateFailedTweet(ctx context.Context, failed FailedTweet) (FailedTweet, error) {
	nowTS := formatSortableTime(time.Now().UTC())
	err := s.db.GetContext(ctx, &failed, `
INSERT INTO failed_tweets (job_id, entity_id, tweet_id, payload, error, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(entity_id, tweet_id) DO UPDATE SET
	job_id = excluded.job_id,
	payload = excluded.payload,
	error = excluded.error,
	updated_at = excluded.updated_at
RETURNING *`,
		failed.JobID, failed.EntityID, failed.TweetID, failed.Payload, failed.Error, nowTS, nowTS)
	return failed, err
}

// TouchFailedTweet 记录一次重试失败：刷新 error 与 updated_at，递增 retry_count 并
// 按指数退避设置 next_retry_at（10min * 2^retry_count，上限 24h），让该条目在冷却期内
// 不再被 ListFailedTweets 选中，避免持续失败的条目占住每次重试的名额。
//
// 退避时间在 Go 侧计算后绑定参数（而不是 SQL 里的 datetime(...)）：同一列其它写入是
// 驱动绑定的 time.Time，混用两种文本格式会让任何 SQL 时间函数（julianday 等）对其中
// 一种返回 0，且难以排查。读取 retry_count 与写入放在同一事务里，避免并发重试时
// 两次都按旧计数计算。
func (s *Store) TouchFailedTweet(ctx context.Context, id int64, errMessage string) error {
	now := time.Now().UTC()
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var retryCount int
	if err := tx.GetContext(ctx, &retryCount, `SELECT retry_count FROM failed_tweets WHERE id = ?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // 与旧实现的 UPDATE ... WHERE id = ? 语义一致：不存在视为无需处理
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE failed_tweets SET
	error = ?,
	retry_count = retry_count + 1,
	next_retry_at = ?,
	updated_at = ?
WHERE id = ?`, errMessage, formatSortableTime(now.Add(failedTweetRetryBackoff(retryCount))), formatSortableTime(now), id); err != nil {
		return err
	}
	return tx.Commit()
}

// failedTweetRetryBackoff 返回第 retryCount 次失败后的冷却时长：10min * 2^retryCount，
// 上限 24h（与旧 SQL 公式 10 * (1 << min(retry_count, 8))、cap 1440min 一致）。
func failedTweetRetryBackoff(retryCount int) time.Duration {
	const (
		base    = 10 * time.Minute
		maxWait = 24 * time.Hour
	)
	steps := retryCount
	if steps < 0 {
		steps = 0
	}
	if steps > 8 {
		steps = 8
	}
	wait := base << steps
	if wait > maxWait {
		wait = maxWait
	}
	return wait
}

func (s *Store) ListFailedTweets(ctx context.Context, limit int) ([]FailedTweet, error) {
	return s.ListFailedTweetsForRetry(ctx, limit, false)
}

// ReserveAutomaticRetryJob 复用同一条"自动重试失败推文"任务行，避免每轮重试都 INSERT 新行
// 导致 jobs 表膨胀：
//   - 没有该行：插入一条 pending 任务并返回；
//   - 已有 pending/resolving/downloading 行：返回 (nil, nil)，表示已排队/正在跑；
//   - 已有终态行：把该行重置为 pending（progress=0、清 error、刷新 message/updated_at）
//     并返回。
//
// "读取 + 重置/插入"在同一 BEGIN IMMEDIATE 事务里完成，并发调用只有一个能拿到任务。
func (s *Store) ReserveAutomaticRetryJob(ctx context.Context) (*Job, error) {
	now := time.Now().UTC()
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 先检查全部活跃的失败重试任务（而不仅是 id 最大的那一行），避免历史残留的活跃重试行
	// 与新复用行并发运行。
	var activeRetry int
	if err := tx.GetContext(ctx, &activeRetry, `
SELECT COUNT(*) FROM jobs WHERE kind = ? AND status IN (`+activeJobStatusesSQL+`)`,
		JobKindFailedRetry); err != nil {
		return nil, err
	}
	if activeRetry > 0 {
		return nil, tx.Commit()
	}

	current := Job{}
	err = tx.GetContext(ctx, &current, `
SELECT * FROM jobs WHERE kind = ? AND input = ? AND history_cleared = 0 ORDER BY id DESC LIMIT 1`,
		JobKindFailedRetry, AutomaticFailedRetryInput)
	if errors.Is(err, sql.ErrNoRows) {
		if err := checkJobQueueCapacity(ctx, tx, 1); err != nil {
			return nil, err
		}
		inserted := Job{}
		nowTS := formatSortableTime(now)
		if err := tx.GetContext(ctx, &inserted, `
INSERT INTO jobs(kind, status, input, title, progress, message, error, created_at, updated_at, enqueued_at, enqueue_ns, source)
VALUES (?, ?, ?, '自动重试失败推文', 0, '排队中', '', ?, ?, ?, ?, ?)
RETURNING *`, JobKindFailedRetry, JobPending, AutomaticFailedRetryInput, nowTS, nowTS, nowTS, now.UnixNano(), JobSourceAutoRetry); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		hydrated := hydrateJob(inserted)
		return &hydrated, nil
	}
	if err != nil {
		return nil, err
	}
	if IsActiveJobStatus(current.Status) {
		// 已有排队/运行中的重试任务：调用方直接返回，不重复入队。
		return nil, tx.Commit()
	}
	if err := checkJobQueueCapacity(ctx, tx, 1); err != nil {
		return nil, err
	}
	reset := Job{}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_storage WHERE job_id=?`, current.ID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_checkpoints WHERE job_id=?`, current.ID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_checkpoint_tasks WHERE job_id=?`, current.ID); err != nil {
		return nil, err
	}
	// 复用旧行时必须刷新 enqueued_at：否则本轮重试会凭原始 created_at 反复插到
	// 新建手动任务前面（P0 的核心问题）。
	nowTS := formatSortableTime(now)
	if err := tx.GetContext(ctx, &reset, `
UPDATE jobs SET status = ?, progress = 0, message = ?, error = '', available_at = NULL,
	available_ns = 0, deferred_seconds = 0, sqlite_busy_seconds = 0, enqueued_at = ?, enqueue_ns = ?, source = ?, updated_at = ?
WHERE id = ? AND status NOT IN (`+activeJobStatusesSQL+`)
RETURNING *`, JobPending, "排队中", nowTS, now.UnixNano(), JobSourceAutoRetry, nowTS, current.ID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 事务是 immediate 的，正常不会发生；保守地当成"已被别人领取"。
			return nil, tx.Commit()
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	hydrated := hydrateJob(reset)
	return &hydrated, nil
}

// PruneAutomaticRetryJobs 删除 updated_at 早于 olderThan 的自动重试任务行（只删该 input 的
// 终态且没有下载记录的行，避免级联删除已成功归档的媒体记录）。
func (s *Store) PruneAutomaticRetryJobs(ctx context.Context, olderThan time.Time) (int, error) {
	result, err := s.db.ExecContext(ctx, `
DELETE FROM jobs
WHERE kind = ? AND input = ? AND updated_at < ? AND history_cleared = 0 AND status NOT IN (`+activeJobStatusesSQL+`)
AND NOT EXISTS (SELECT 1 FROM downloads WHERE downloads.job_id = jobs.id)
AND NOT EXISTS (SELECT 1 FROM media_assets WHERE media_assets.job_id = jobs.id)`,
		JobKindFailedRetry, AutomaticFailedRetryInput, formatSortableTime(olderThan.UTC()))
	if err != nil {
		return 0, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(affected), nil
}

func (s *Store) ListFailedTweetsForRetry(ctx context.Context, limit int, force bool) ([]FailedTweet, error) {
	if limit <= 0 || limit > 500 {
		limit = 20
	}
	items := []FailedTweet{}
	if force {
		err := s.reader().SelectContext(ctx, &items, `SELECT * FROM failed_tweets ORDER BY updated_at ASC, id ASC LIMIT ?`, limit)
		return items, err
	}
	now := formatSortableTime(time.Now().UTC())
	err := s.reader().SelectContext(ctx, &items, `SELECT * FROM failed_tweets WHERE (next_retry_at IS NULL OR next_retry_at <= ?) ORDER BY updated_at ASC, id ASC LIMIT ?`, now, limit)
	return items, err
}

func (s *Store) ListFailedTweetsRetryRange(ctx context.Context, limit int, afterID, upperID int64) ([]FailedTweet, int64, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	if upperID == 0 {
		if err := s.reader().GetContext(ctx, &upperID, `SELECT COALESCE(MAX(id), 0) FROM failed_tweets`); err != nil {
			return nil, 0, err
		}
	}
	items := []FailedTweet{}
	err := s.reader().SelectContext(ctx, &items, `SELECT * FROM failed_tweets WHERE id > ? AND id <= ? ORDER BY id LIMIT ?`, afterID, upperID, limit)
	return items, upperID, err
}

func (s *Store) ListFailedTweetViews(ctx context.Context, limit int) ([]FailedTweetView, error) {
	items, _, err := s.ListFailedTweetViewsPage(ctx, limit, 0)
	return items, err
}

func (s *Store) ListFailedTweetViewsPage(ctx context.Context, limit int, offset int) ([]FailedTweetView, int, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	rows := []FailedTweetView{}
	// 先在子查询中完成 failed_tweets 的排序与分页，再对当前页做三表 LEFT JOIN，
	// 避免失败表较大时为非当前页行做多余连接；总数直接取触发器维护的物化计数器。
	err := s.reader().SelectContext(ctx, &rows, `
SELECT
	ft.id, ft.job_id, ft.entity_id, ft.tweet_id, ft.error, ft.created_at, ft.updated_at,
	COALESCE(j.title, '') AS job_title,
	COALESCE(ue.name, '') AS entity_name,
	COALESCE(ue.parent_dir, '') AS entity_parent_dir,
	COALESCE(u.id, '') AS user_id,
	COALESCE(u.screen_name, '') AS user_screen_name,
	COALESCE(u.name, '') AS user_name
FROM (
	SELECT id, job_id, entity_id, tweet_id, error, created_at, updated_at
	FROM failed_tweets
	ORDER BY updated_at ASC, id ASC
	LIMIT ? OFFSET ?
) ft
LEFT JOIN jobs j ON j.id = ft.job_id
LEFT JOIN user_entities ue ON ue.id = ft.entity_id
LEFT JOIN users u ON u.id = ue.user_id
ORDER BY ft.updated_at ASC, ft.id ASC`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	total, err := s.CountFailedTweets(ctx)
	if err != nil {
		return nil, 0, err
	}
	if rows == nil {
		rows = []FailedTweetView{}
	}
	return rows, total, nil
}

func (s *Store) CountFailedTweets(ctx context.Context) (int, error) {
	_, count, err := s.DashboardMeta(ctx)
	return count, err
}

func (s *Store) CountFailedTweetsForJob(ctx context.Context, jobID int64) (int, error) {
	var count int
	err := s.reader().GetContext(ctx, &count, `SELECT COUNT(*) FROM failed_tweets WHERE job_id = ?`, jobID)
	return count, err
}

func (s *Store) DeleteFailedTweet(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM failed_tweets WHERE id = ?`, id)
	return err
}

func (s *Store) DeleteFailedTweetsByTweetID(ctx context.Context, tweetID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM failed_tweets WHERE tweet_id = ?`, tweetID)
	return err
}

// PruneFailedRecords 清理早于 olderThan 的失败推文 / 失败媒体 / 永久不可用媒体记录
// （M7 保留策略）。downloads 历史保留：任务文件列表依赖它，不做自动删除。
//
// unavailable_media 一并老化：命中该表的媒体会被无条件跳过且不再重试，一旦有记录被
// 误判为永久失败写进去，就永远不会自愈。按 updated_at 老化意味着持续失败的媒体每次
// 被记录都会续期，只有确实长时间没再出现的记录才会过期。
func (s *Store) PruneFailedRecords(ctx context.Context, olderThan time.Time) (int, error) {
	olderThanTS := formatSortableTime(olderThan.UTC())
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var pruned int64
	// 分语句执行：多语句 Exec 的 RowsAffected 只反映最后一条语句，要累计删除行数就必须
	// 逐条执行（modernc 驱动本身会执行全部语句，迁移代码依赖这一点）。
	for _, statement := range []string{
		`DELETE FROM failed_tweets WHERE updated_at < ?`,
		`DELETE FROM failed_media WHERE created_at < ?`,
		`DELETE FROM unavailable_media WHERE updated_at < ?`,
	} {
		result, err := tx.ExecContext(ctx, statement, olderThanTS)
		if err != nil {
			return 0, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		pruned += affected
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(pruned), nil
}

func prepareArchiveScheduleForSave(schedule ArchiveSchedule) (ArchiveSchedule, error) {
	schedule.Name = strings.TrimSpace(schedule.Name)
	if schedule.Name == "" {
		schedule.Name = "批量归档计划"
	}
	schedule.CronExpr = strings.TrimSpace(schedule.CronExpr)
	schedule.Timezone = strings.TrimSpace(schedule.Timezone)
	if schedule.CronExpr != "" {
		if err := config.ValidateCron(schedule.CronExpr, schedule.Timezone); err != nil {
			return ArchiveSchedule{}, ErrValidation(err.Error())
		}
		if schedule.IntervalMinutes <= 0 {
			schedule.IntervalMinutes = 60
		}
	} else {
		if schedule.IntervalMinutes < MinArchiveScheduleIntervalMinutes {
			return ArchiveSchedule{}, ErrValidation(fmt.Sprintf("定时任务间隔不能小于 %d 分钟", MinArchiveScheduleIntervalMinutes))
		}
		if schedule.IntervalMinutes > MaxArchiveScheduleIntervalMinutes {
			return ArchiveSchedule{}, ErrValidation(fmt.Sprintf("定时任务间隔不能超过 %d 分钟", MaxArchiveScheduleIntervalMinutes))
		}
	}
	if len(schedule.Items) == 0 {
		return ArchiveSchedule{}, ErrValidation("定时任务目标不能为空")
	}
	if len(schedule.Items) > MaxArchiveScheduleItems {
		return ArchiveSchedule{}, ErrValidation(fmt.Sprintf("定时任务一次最多包含 %d 个目标", MaxArchiveScheduleItems))
	}

	items := make([]ArchiveScheduleItem, 0, len(schedule.Items))
	seen := map[string]struct{}{}
	for _, item := range schedule.Items {
		if !item.ArchiveMode.Valid() {
			return ArchiveSchedule{}, ErrValidation("无效的归档模式")
		}
		if item.BatchSize < 0 || item.BatchSize > MaxArchiveBatchSize {
			return ArchiveSchedule{}, ErrValidation(fmt.Sprintf("每轮用户数必须在 0 到 %d 之间", MaxArchiveBatchSize))
		}
		if item.Filter != nil {
			norm, err := item.Filter.NormalizeAndValidate()
			if err != nil {
				return ArchiveSchedule{}, ErrValidation(err.Error())
			}
			item.Filter = norm
		}
		item.Input = strings.TrimSpace(item.Input)
		item.Title = strings.TrimSpace(item.Title)
		switch item.Kind {
		case JobKindUser, JobKindList, JobKindFollowing, JobKindSearch:
			if item.Input == "" {
				return ArchiveSchedule{}, ErrValidation("定时任务目标不能为空")
			}
		case JobKindBookmarks:
			if item.Input == "" {
				item.Input = "all"
			}
		case JobKindLikes:
			if item.Input == "" {
				item.Input = "self"
			}
		default:
			return ArchiveSchedule{}, ErrValidation(fmt.Sprintf("定时任务不支持的目标类型: %s", item.Kind))
		}
		key := string(item.Kind) + "\x00" + strings.ToLower(item.Input)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if item.Title == "" {
			item.Title = defaultArchiveScheduleItemTitle(item)
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return ArchiveSchedule{}, ErrValidation("定时任务目标不能为空")
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		return ArchiveSchedule{}, err
	}
	schedule.Items = items
	schedule.ItemsJSON = string(itemsJSON)
	return schedule, nil
}

func hydrateArchiveSchedules(items []ArchiveSchedule) ([]ArchiveSchedule, error) {
	healthy := make([]ArchiveSchedule, 0, len(items))
	for _, row := range items {
		item, err := hydrateArchiveSchedule(row)
		if err != nil {
			log.Printf("archive schedule %d: invalid saved data: %v", row.ID, err)
			continue
		}
		healthy = append(healthy, item)
	}
	return healthy, nil
}

func hydrateArchiveSchedule(schedule ArchiveSchedule) (ArchiveSchedule, error) {
	if strings.TrimSpace(schedule.ItemsJSON) != "" {
		if err := json.Unmarshal([]byte(schedule.ItemsJSON), &schedule.Items); err != nil {
			return ArchiveSchedule{}, err
		}
	}
	if strings.TrimSpace(schedule.LastJobIDsJSON) != "" {
		if err := json.Unmarshal([]byte(schedule.LastJobIDsJSON), &schedule.LastJobIDs); err != nil {
			return ArchiveSchedule{}, err
		}
	}
	if schedule.Items == nil {
		schedule.Items = []ArchiveScheduleItem{}
	}
	if schedule.LastJobIDs == nil {
		schedule.LastJobIDs = []int64{}
	}
	return schedule, nil
}

func defaultArchiveScheduleItemTitle(item ArchiveScheduleItem) string {
	switch item.Kind {
	case JobKindUser:
		return fmt.Sprintf("用户 %s", displayArchiveScheduleUserInput(item.Input))
	case JobKindList:
		return fmt.Sprintf("列表 %s", item.Input)
	case JobKindFollowing:
		return fmt.Sprintf("关注 %s", displayArchiveScheduleUserInput(item.Input))
	case JobKindBookmarks:
		if item.Input == "" || item.Input == "all" {
			return "书签归档"
		}
		return fmt.Sprintf("书签文件夹 %s", item.Input)
	case JobKindLikes:
		if item.Input == "" || item.Input == "self" {
			return "点赞归档"
		}
		return fmt.Sprintf("点赞 %s", displayArchiveScheduleUserInput(item.Input))
	case JobKindSearch:
		return fmt.Sprintf("搜索 %s", item.Input)
	default:
		return item.Input
	}
}

func displayArchiveScheduleUserInput(input string) string {
	input = strings.TrimSpace(input)
	if input == "" || strings.HasPrefix(input, "@") {
		return input
	}
	if _, err := strconv.ParseUint(input, 10, 64); err == nil {
		return input
	}
	return "@" + input
}

func nextArchiveScheduleRun(now time.Time, intervalMinutes int) time.Time {
	return now.UTC().Add(time.Duration(intervalMinutes) * time.Minute)
}

func nextArchiveScheduleRunFor(now time.Time, schedule ArchiveSchedule) (time.Time, error) {
	if strings.TrimSpace(schedule.CronExpr) != "" {
		return config.NextCronRun(schedule.CronExpr, schedule.Timezone, now)
	}
	return nextArchiveScheduleRun(now, schedule.IntervalMinutes), nil
}

func normalizeParentDir(parentDir string) (string, error) {
	parentDir = strings.TrimSpace(parentDir)
	if strings.Contains(parentDir, "://") || strings.HasPrefix(strings.ToLower(parentDir), "s3:") {
		return strings.TrimRight(parentDir, "/"), nil
	}
	return filepath.Abs(parentDir)
}
