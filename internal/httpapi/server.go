package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/notify"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
	"github.com/go-chi/chi/v5"
)

type rootCacheKey struct {
	homeDir string
	root    string
}

type cachedRootEntry struct {
	rootAbs      string
	resolvedRoot string
	unsafe       bool
	exists       bool
	expiresAt    time.Time
}

const (
	rootCacheTTL        = 15 * time.Second
	maxRootCacheEntries = 256
)

type Server struct {
	store    *storage.Store
	parser   *parser.Service
	manager  *jobs.Manager
	eventBus *jobs.EventBus
	// authMu 只保护内存中的 authChanged 通道轮换，不跨任何 SQLite I/O 持有。
	authMu      sync.RWMutex
	authChanged chan struct{}
	// authWriteMu 串行化账号/会话的写操作（登录建会话、注销、改密、初始化账号），
	// 读请求不获取该锁，避免写 I/O 期间冻结全站鉴权。
	authWriteMu sync.Mutex
	// accountCache 缓存单例账号（仅缓存非 nil 账号），由 accountCacheGen 防止并发修改回填陈旧值。
	accountCacheMu  sync.RWMutex
	cachedAccount   *storage.Account
	accountCacheGen uint64
	// sessionCache 短 TTL（30s）缓存已校验通过的会话 token 哈希，避免高频请求反复查库。
	// sessionCacheGen 单调递增，注销/改密清缓存后，并发复检完成的旧结果不得回填。
	sessionCacheMu  sync.RWMutex
	sessionCacheGen uint64
	sessionCache    map[[sha256.Size]byte]time.Time
	// 登录限速按来源地址分桶，检查时即预留额度，成功后清零。
	loginMu          sync.Mutex
	loginAttempts    map[string][]time.Time
	loginLastCleanup time.Time
	// bcryptSem 限制并发 bcrypt 操作，避免 CPU DoS。
	bcryptSem chan struct{}
	// homeProber 是账号检测用的探测函数，由 cmd/server 注入；nil 表示未初始化。
	homeProber xapi.HomeProber
	// xAccountMu 串行化账号代理还原更新与探测结果写回，避免并发 TOCTOU 覆写。
	xAccountMu sync.Mutex
	// xAccountCheckAllMu 防止多个 /api/x-accounts/check-all 请求并发放大探测风暴。
	xAccountCheckAllMu sync.Mutex
	notifier           *notify.Dispatcher
	// proxyPool 是代理池（internal/proxy.Manager）；nil 表示未注入（测试），回退配置全局代理。
	proxyPool *proxy.Manager

	// storageVersions 缓存不可变的 storage_versions 快照（按 PolicyVersion 索引）。
	storageVerMu    sync.RWMutex
	storageVersions map[int64]config.StorageDocument

	// rootCache 缓存下载根校验与符号链接解析结果，减少媒体请求的重复 syscall。
	rootCacheMu sync.RWMutex
	rootCache   map[rootCacheKey]cachedRootEntry

	// 缩略图生成按 ID single-flight 与有界并发控制。
	thumbGroup   *posterFetchSingleFlight
	thumbLimiter countingSemaphore

	// maintenanceMu 串行化在线 SQLite 备份与存储清理/压缩的互斥状态。
	maintenanceMu  sync.Mutex
	backupRunning  bool
	cleanupRunning bool
	vacuumRunning  bool
}

func (s *Server) tryBeginBackup() (release func(), conflictMsg string) {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	if s.backupRunning {
		return nil, "数据库备份正在进行中，请稍后再试"
	}
	if s.vacuumRunning {
		return nil, "存储清理（数据库压缩）正在进行中，请稍后再试"
	}
	s.backupRunning = true
	return func() {
		s.maintenanceMu.Lock()
		s.backupRunning = false
		s.maintenanceMu.Unlock()
	}, ""
}

func (s *Server) tryBeginCleanup(isVacuum bool) (release func(), conflictMsg string) {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	if s.cleanupRunning {
		return nil, "已有存储清理任务正在执行，请稍后再试"
	}
	if isVacuum && s.backupRunning {
		return nil, "数据库备份正在进行中，请稍后再试"
	}
	s.cleanupRunning = true
	if isVacuum {
		s.vacuumRunning = true
	}
	return func() {
		s.maintenanceMu.Lock()
		s.cleanupRunning = false
		if isVacuum {
			s.vacuumRunning = false
		}
		s.maintenanceMu.Unlock()
	}, ""
}

const maxLoginAttempts = 10             // 窗口内最大尝试次数
const maxLoginClients = 4096            // 限制匿名来源地址桶的内存占用
const loginRateWindow = 5 * time.Minute // 滑动窗口时长
const maxConcurrentBcrypt = 2           // 并发 bcrypt 上限

func NewServer(store *storage.Store, parserService *parser.Service, manager *jobs.Manager, eventBus *jobs.EventBus) *Server {
	thumbConcurrency := min(max(4, runtime.GOMAXPROCS(0)), 8)
	return &Server{
		store: store, parser: parserService, manager: manager, eventBus: eventBus,
		authChanged:     make(chan struct{}),
		bcryptSem:       make(chan struct{}, maxConcurrentBcrypt),
		sessionCache:    make(map[[sha256.Size]byte]time.Time),
		loginAttempts:   make(map[string][]time.Time),
		storageVersions: make(map[int64]config.StorageDocument),
		rootCache:       make(map[rootCacheKey]cachedRootEntry),
		thumbGroup:      &posterFetchSingleFlight{},
		thumbLimiter:    make(countingSemaphore, thumbConcurrency),
	}
}

// SetHomeProber 注入账号检测用的探测函数（见 xapi.HomeProber）。须在开始处理请求前调用。
func (s *Server) SetHomeProber(prober xapi.HomeProber) {
	s.homeProber = prober
}

// isHiddenMediaLibraryJob 判断任务是否为不应出现在任务中心的隐藏补下载任务。
func isHiddenMediaLibraryJob(job storage.Job) bool {
	return job.HistoryCleared && job.Source == storage.JobSourceMediaLibrary
}

func visibleJobsForEvent(items []storage.Job) []storage.Job {
	visible := make([]storage.Job, 0, len(items))
	for _, job := range items {
		if !isHiddenMediaLibraryJob(job) {
			visible = append(visible, job)
		}
	}
	return visible
}

func (s *Server) publish(event jobs.Event) {
	if s == nil || s.eventBus == nil {
		return
	}
	// 隐藏的 media_library 任务不应广播到前端（HistoryCleared 不参与 JSON 序列化，
	// 前端无法识别时会渲染出点开即 404 的幽灵任务）。
	switch event.Type {
	case "job.created":
		if job, ok := event.Payload.(storage.Job); ok && isHiddenMediaLibraryJob(job) {
			return
		}
	case "jobs.created":
		if list, ok := event.Payload.([]storage.Job); ok {
			visible := visibleJobsForEvent(list)
			if len(visible) == 0 {
				return
			}
			event.Payload = visible
		}
	}
	s.eventBus.Publish(event)
}

// publishJobsCreated 广播可见的新建任务事件；全部为隐藏任务时不查询 meta 也不广播。
func (s *Server) publishJobsCreated(ctx context.Context, created []storage.Job) {
	if s == nil || s.eventBus == nil || !s.eventBus.HasSubscribers() {
		return
	}
	visible := visibleJobsForEvent(created)
	if len(visible) == 0 {
		return
	}
	s.publish(s.withMeta(ctx, jobs.Event{Type: "jobs.created", Payload: visible}))
}

func (s *Server) withMeta(ctx context.Context, event jobs.Event) jobs.Event {
	if s == nil || s.store == nil || s.eventBus == nil || !s.eventBus.HasSubscribers() {
		return event
	}
	stats, count, err := s.store.DashboardMeta(ctx)
	if err != nil {
		return event
	}
	event.Meta = storage.DashboardMetaView{Stats: stats, FailedTweetCount: count}
	return event
}

func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	// 防止浏览器对下载目录内文件做 MIME 嗅探（媒体库端点可能输出任意扩展名文件）及点击劫持。
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			next.ServeHTTP(w, req)
		})
	})
	r.Use(s.requireLogin)
	// read 同时注册 GET 与 HEAD：chi 的 Get 只匹配 GET，此前所有 HEAD 请求都在
	// 路由层拿到 405（压缩中间件里的 HEAD 分支因此是死代码）。HEAD 与 GET 共用
	// handler，由 net/http 负责丢弃 body 并按实际写入量生成 Content-Length。
	// /api/events 是长连接 SSE，不注册 HEAD。
	read := func(pattern string, handler http.HandlerFunc) {
		r.Get(pattern, handler)
		if pattern != "/api/events" {
			r.Head(pattern, handler)
		}
	}
	read("/api/health", s.health)
	read("/api/auth/session", s.sessionStatus)
	r.Post("/api/auth/setup", s.setupAccount)
	r.Post("/api/auth/login", s.login)
	r.Post("/api/auth/logout", s.logout)
	r.Put("/api/auth/password", s.changePassword)
	read("/api/config", s.getConfig)
	read("/api/storage", s.getStorage)
	r.Put("/api/storage", s.updateStorage)
	r.Post("/api/storage/preview", s.previewStoragePath)
	r.Post("/api/storage/migrate", s.migrateStorage)
	read("/api/assets/{assetID}", s.serveAsset)
	r.Put("/api/config", s.updateConfig)
	read("/api/local-directories", s.listLocalDirectories)
	r.Post("/api/local-directories", s.createLocalDirectory)
	r.Post("/api/auth/check", s.checkAuth)
	// 代理列表：用途（API 获取 / 媒体下载）、全局默认与流量上限。
	read("/api/proxies", s.listProxies)
	r.Post("/api/proxies", s.createProxy)
	r.Patch("/api/proxies/{id}", s.updateProxy)
	r.Delete("/api/proxies/{id}", s.deleteProxy)
	// 账号池：Cookie 的唯一录入入口（/api/config 的旧 Cookie 字段已拒绝写入）。
	read("/api/x-accounts", s.listXAccounts)
	r.Patch("/api/x-accounts/daily-limits", s.updateXAccountDailyLimits)
	r.Post("/api/x-accounts", s.createXAccount)
	r.Post("/api/x-accounts/import", s.importXAccounts)
	r.Post("/api/x-accounts/check-all", s.checkAllXAccounts)
	r.Patch("/api/x-accounts/{id}", s.updateXAccount)
	r.Delete("/api/x-accounts/{id}", s.deleteXAccount)
	r.Post("/api/x-accounts/{id}/check", s.checkXAccount)
	r.Post("/api/x-accounts/{id}/unlock", s.unlockXAccount)
	r.Post("/api/parse/tweet-link", s.parseTweetLink)
	r.Post("/api/jobs", s.createJob)
	r.Post("/api/jobs/batch", s.createJobsBatch)
	read("/api/following/preview", s.previewFollowing)
	read("/api/archive-schedules", s.listArchiveSchedules)
	r.Post("/api/archive-schedules", s.createArchiveSchedule)
	r.Put("/api/archive-schedules/{id}", s.updateArchiveSchedule)
	r.Delete("/api/archive-schedules/{id}", s.deleteArchiveSchedule)
	r.Post("/api/archive-schedules/{id}/run", s.runArchiveSchedule)
	read("/api/archive-schedules/{id}/runs", s.listArchiveScheduleRuns)
	read("/api/jobs", s.listJobs)
	read("/api/jobs/{id}", s.getJob)
	read("/api/jobs/{id}/files", s.getJobFiles)
	read("/api/jobs/{id}/archive-runs", s.listJobArchiveRuns)
	read("/api/jobs/{id}/archive-runs/{userID}", s.listJobArchiveUserHistory)
	r.Post("/api/jobs/{id}/cancel", s.cancelJob)
	r.Post("/api/jobs/{id}/retry", s.retryJob)
	r.Delete("/api/jobs/{id}", s.deleteJob)
	read("/api/events", s.events)
	read("/api/library/downloads", s.listDownloads)
	read("/api/library/users", s.listLibraryUsers)
	read("/api/archive/tweets", s.listTweets)
	read("/api/archive/media", s.listArchivedMedia)
	r.Post("/api/archive/media/download", s.downloadArchivedMedia)
	read("/api/archive/tweets/months", s.listTweetMonths)
	read("/api/archive/authors", s.listTweetAuthors)
	read("/api/archive/tweets/{tweetID}", s.getTweet)
	read("/api/archive/progress", s.tweetProgress)
	r.Post("/api/archive/tweets/{tweetID}/retry-media", s.retryTweetMedia)
	read("/api/library/downloads/{id}/file", s.serveDownloadFile)
	read("/api/library/downloads/{id}/preview", s.serveDownloadPreview)
	read("/api/library/file", s.serveLibraryFile)
	read("/api/logs", s.listFailedMedia)
	read("/api/failed-tweets", s.listFailedTweets)
	r.Post("/api/failed-tweets/retry", s.retryFailedTweets)
	r.Delete("/api/failed-tweets/{id}", s.deleteFailedTweet)
	read("/api/dashboard", s.dashboard)
	read("/api/dashboard/meta", s.dashboardMeta)

	// Webhooks & Notifications
	read("/api/webhooks", s.listWebhooks)
	r.Post("/api/webhooks", s.createWebhook)
	r.Put("/api/webhooks/{id}", s.updateWebhook)
	r.Delete("/api/webhooks/{id}", s.deleteWebhook)
	r.Post("/api/webhooks/{id}/test", s.testWebhook)

	// Archive Tweets: Thread, Star, Delete
	read("/api/archive/tweets/{tweetID}/thread", s.getTweetThread)
	r.Delete("/api/archive/tweets/{tweetID}", s.deleteTweet)
	r.Post("/api/archive/tweets/batch-delete", s.batchDeleteTweets)
	r.Post("/api/archive/tweets/{tweetID}/star", s.setTweetStar)

	r.Delete("/api/library/downloads/{id}", s.deleteDownload)
	r.Post("/api/library/downloads/batch-delete", s.batchDeleteDownloads)
	r.Post("/api/library/downloads/{id}/star", s.setDownloadStar)
	read("/api/library/downloads/{id}/thumbnail", s.serveDownloadThumbnail)

	// Export, RSS, Avatars & Maintenance
	r.Post("/api/export/media-zip", s.exportMediaZIP)
	r.Get("/api/export/tweets", s.exportTweets)
	read("/api/rss/tweets", s.serveTweetRSS)
	read("/api/avatars/{screenName}", s.serveAvatar)

	read("/api/maintenance/stats", s.getMaintenanceStats)
	r.Get("/api/maintenance/backup", s.downloadBackup)
	read("/api/maintenance/export-config", s.exportConfigBundle)
	r.Post("/api/maintenance/import-config", s.importConfigBundle)
	read("/api/maintenance/cleanup/options", s.getCleanupOptions)
	r.Post("/api/maintenance/cleanup/preview", s.previewStorageCleanup)
	r.Post("/api/maintenance/cleanup/execute", s.executeStorageCleanup)

	// JSON 按 Accept-Encoding 协商 br/gzip；SSE 与过小 payload 保持 identity。
	return compressJSON(r)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "open-Xdownload"})
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg.Redacted())
}

func (s *Server) updateConfig(w http.ResponseWriter, r *http.Request) {
	stored, err := s.store.GetStoredConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// PATCH 语义：只处理请求里出现的字段。JSON `null` 会解成 nil map（不报错），
	// 若直接透传给 storage，nil fields 会被当成"全量替换为零值配置"，
	// 一次 null 请求就把 downloadDir/备用 Cookie/代理重置成默认值。这里明确拒绝。
	fields, err := decodeJSONObject(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := rejectDuplicateCaseInsensitiveKeys(fields); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := dropLegacyCookieFields(fields); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	hasDownloadDir := canonicalizeFieldKey(fields, "downloadDir")
	hasProxyURL := canonicalizeFieldKey(fields, "proxyUrl")
	// 环境变量接管的字段：请求里回显的值不能参与校验（见下方 ProxyURL/DownloadDir），
	// 落库值由 storage 的 ResolveSubmission 保证保留库内值，这里直接透传原始 patch。
	if hasProxyURL && !config.IsEnvOverridden("ProxyURL") {
		var submitted *string
		if err := json.Unmarshal(fields["proxyUrl"], &submitted); err != nil {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("配置字段类型无效"))
			return
		}
		candidate := ""
		if submitted != nil {
			trimmed := strings.TrimSpace(*submitted)
			switch trimmed {
			case "", config.ClearSentinel:
				candidate = ""
			case config.SecretPlaceholder:
				candidate = stored.ProxyURL
			default:
				candidate = config.RestoreURLUserinfo(trimmed, stored.ProxyURL)
			}
		}
		if err := httpx.ValidateProxyURL(candidate); err != nil {
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				writeError(w, http.StatusBadRequest, storage.ErrValidation("代理地址无效"))
				return
			}
			writeError(w, http.StatusBadRequest, storage.ErrValidation(err.Error()))
			return
		}
	}
	// 下载目录同时充当媒体库的沙箱根：若允许改成 "/"，任意媒体文件都会变成
	// "下载目录内"从而可被读取。允许根必须取自已存储的配置与环境变量生效值，
	// 用请求里的新值会让攻击者自证合法（"/" 的允许根就包含 "/"）。
	if hasDownloadDir {
		var submitted *string
		if err := json.Unmarshal(fields["downloadDir"], &submitted); err != nil {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("配置字段类型无效"))
			return
		}
		submittedDir := ""
		if submitted != nil {
			submittedDir = strings.TrimSpace(*submitted)
		}
		effectiveDir := config.EffectiveDownloadDir(stored)
		envDirActive := config.IsEnvOverridden("DownloadDir")
		switch {
		case submittedDir == "":
			writeError(w, http.StatusBadRequest, storage.ErrValidation("下载目录不能为空"))
			return
		case envDirActive && pathsEqual(submittedDir, effectiveDir):
			// env 生效值的回显：运行时不会变、也不会落库，跳过校验。
		case envDirActive && !pathsEqual(submittedDir, stored.DownloadDir):
			writeError(w, http.StatusBadRequest, storage.ErrValidation(
				"下载目录由 OPEN_XDOWNLOAD_DOWNLOAD_DIR 环境变量接管，保存不会写入库；如需修改请调整该环境变量"))
			return
		default:
			if err := validateDownloadDir(submittedDir, localDirectoryAllowedRoots(stored)); err != nil {
				writeError(w, http.StatusBadRequest, storage.ErrValidation(err.Error()))
				return
			}
		}
	}
	updated, err := s.store.UpdateConfigPatch(r.Context(), fields)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if hasProxyURL {
		s.afterProxyChange(r.Context())
	}
	s.invalidateRootCache()
	// 响应也要套一层 env 覆盖：GET 返回的是 env 生效值，若 PUT 响应回库内值，
	// 前端"保存后比对"会永远不相等（这正是"env 覆盖部署下刷新配置被吞"的根因）。
	writeJSON(w, http.StatusOK, config.ApplyEnvOverrides(updated).Redacted())
}

// legacyCookieConfigFields 是 /api/config 已移除的旧 Cookie 字段（JSON 名）。
var legacyCookieConfigFields = []string{"authToken", "csrfToken", "ct0", "additionalCookies"}

// errLegacyCookieConfig 提示调用方 Cookie 已改到账号池管理。
var errLegacyCookieConfig = storage.ErrValidation("Cookie 已改为在「设置 → X 账号池」中导入")

// rejectDuplicateCaseInsensitiveKeys 拒绝同一 JSON 对象里仅大小写不同的重复字段，
// 避免 map 按精确键检查与 encoding/json 大小写无关解包出现语义分歧。
func foldCanonicalKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range key {
		if r < 0x80 {
			if r >= 'a' && r <= 'z' {
				r -= 'a' - 'A'
			}
			b.WriteRune(r)
			continue
		}
		minRune := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < minRune {
				minRune = f
			}
		}
		b.WriteRune(minRune)
	}
	return b.String()
}

func rejectDuplicateCaseInsensitiveKeys(fields map[string]json.RawMessage) error {
	seen := make(map[string]struct{}, len(fields))
	for key := range fields {
		canonical := foldCanonicalKey(key)
		if _, dup := seen[canonical]; dup {
			return storage.ErrValidation("配置包含重复字段")
		}
		seen[canonical] = struct{}{}
	}
	return nil
}

// canonicalizeFieldKey 按大小写无关方式查找 canonical 字段，并将其键规范为 canonical，
// 保证校验与后续 UpdateConfigPatch 看到的是同一个键。
func canonicalizeFieldKey(fields map[string]json.RawMessage, canonical string) bool {
	found := false
	var matched json.RawMessage
	for key, raw := range fields {
		if strings.EqualFold(key, canonical) {
			found = true
			matched = raw
			if key != canonical {
				delete(fields, key)
			}
		}
	}
	if found {
		fields[canonical] = matched
	}
	return found
}

func isLegacyCookieConfigField(key string) bool {
	for _, legacy := range legacyCookieConfigFields {
		if strings.EqualFold(key, legacy) {
			return true
		}
	}
	return false
}

// dropLegacyCookieFields 从配置 patch 里删掉旧 Cookie 字段（大小写无关匹配），
// app_config 的旧列因此不会再经 /api/config 写入。空值和打码占位符（旧前端原样回传的
// 读取结果）静默忽略；真实 Cookie 返回 400，提示到账号池导入。
func dropLegacyCookieFields(fields map[string]json.RawMessage) error {
	for key, raw := range fields {
		if !isLegacyCookieConfigField(key) {
			continue
		}
		delete(fields, key)
		if !isLegacyCookiePlaceholder(raw) {
			return errLegacyCookieConfig
		}
	}
	return nil
}

// isLegacyCookiePlaceholder 报告提交值是否不含真实 Cookie：null、空串、SecretPlaceholder
// 或 ClearSentinel。
func isLegacyCookiePlaceholder(raw json.RawMessage) bool {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	if value == nil {
		return true
	}
	switch strings.TrimSpace(*value) {
	case "", config.SecretPlaceholder, config.ClearSentinel:
		return true
	}
	return false
}

// pathsEqual 比较两个目录是否指向同一位置，比较前统一 Abs + Clean，
// 避免 "./downloads" 与 "/abs/downloads" 这类写法差异。
func pathsEqual(left, right string) bool {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if left == "" || right == "" {
		return false
	}
	leftAbs, err := filepath.Abs(left)
	if err != nil {
		return false
	}
	rightAbs, err := filepath.Abs(right)
	if err != nil {
		return false
	}
	return filepath.Clean(leftAbs) == filepath.Clean(rightAbs)
}

func (s *Server) listLocalDirectories(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	targetPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if targetPath == "" {
		targetPath = cfg.DownloadDir
	}
	dir, err := localDirectoryPath(targetPath, localDirectoryAllowedRoots(cfg))
	if err != nil {
		log.Printf("listLocalDirectories: path=%q err=%v", targetPath, err)
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无法读取目录"))
		return
	}
	listing, err := localDirectoryListingForPath(dir)
	if err != nil {
		log.Printf("listLocalDirectories: dir=%q err=%v", dir, err)
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无法读取目录"))
		return
	}
	if _, err := localDirectoryPath(listing.Parent, localDirectoryAllowedRoots(cfg)); err != nil {
		listing.Parent = ""
	}
	writeJSON(w, http.StatusOK, listing)
}

func localDirectoryListingForPath(dir string) (localDirectoryListing, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return localDirectoryListing{}, err
	}
	items := make([]localDirectoryEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		child := filepath.Join(dir, entry.Name())
		items = append(items, localDirectoryEntry{
			Name: entry.Name(),
			Path: child,
			// 子目录是否还有孙目录放到展开时再读，避免每个子项一次 ReadDir。
			HasChildren: true,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})
	parent := filepath.Dir(dir)
	if parent == dir {
		parent = ""
	}
	return localDirectoryListing{
		Path:    dir,
		Parent:  parent,
		Entries: items,
	}, nil
}

func (s *Server) createLocalDirectory(w http.ResponseWriter, r *http.Request) {
	var req localDirectoryRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	dir, err := createLocalDirectoryPath(req.Path, localDirectoryAllowedRoots(cfg))
	if err != nil {
		log.Printf("createLocalDirectory: %v", err)
		writeError(w, http.StatusBadRequest, storage.ErrValidation("不允许创建此目录，请检查路径和访问权限"))
		return
	}
	s.invalidateRootCache()
	listing, err := localDirectoryListingForPath(dir)
	if err != nil {
		log.Printf("createLocalDirectory listing: %v", err)
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无法读取目录"))
		return
	}
	if _, err := localDirectoryPath(listing.Parent, localDirectoryAllowedRoots(cfg)); err != nil {
		listing.Parent = ""
	}
	writeJSON(w, http.StatusCreated, listing)
}

// checkAuth 是旧的"校验登录"兼容接口（契约见 docs/xscrape-design.md）：
// configured 表示账号池里还有 active 账号；探测只打主账号（主账号不可用时取第一个
// active 账号）一次，结果不写库——写库的检测走 POST /api/x-accounts/{id}/check。
func (s *Server) checkAuth(w http.ResponseWriter, r *http.Request) {
	// 旧前端会把整份配置 POST 过来。Cookie 已迁到账号池，请求体只做形状校验：
	// 真实 Cookie 值按 /api/config 的规则拒绝，空值/打码占位符静默忽略。
	hasBody := r.ContentLength > 0 || (r.ContentLength < 0 && r.Header.Get("Content-Type") != "")
	if hasBody {
		fields, err := decodeJSONObject(w, r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := dropLegacyCookieFields(fields); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	accounts, err := s.store.ListXAccounts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	target, configured := xAccountCheckTarget(accounts)
	if !configured {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": false,
			"ok":         false,
			"message":    "请先在「设置 → X 账号池」导入至少一个可用账号",
		})
		return
	}
	if s.homeProber == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": configured,
			"ok":         false,
			"message":    "账号检测功能还没有初始化",
		})
		return
	}
	globalProxy, err := s.effectiveProxyURL(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	check := s.probeXAccount(r.Context(), target, globalProxy)
	if r.Context().Err() != nil {
		return
	}
	if check.Err != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": configured,
			"ok":         false,
			"message":    "X 登录校验失败：" + check.Err,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured": configured,
		"ok":         check.ScreenName != "",
		"screenName": check.ScreenName,
		"message":    "X 登录校验通过",
		// 检测只证明"Cookie 能登录"，不代表该账号能访问受保护或受年龄限制的内容。
		// 明确写出来，避免用户把检测通过当成"所有归档都能成功"。
		"note": "仅验证登录状态，不代表可访问受保护或受年龄限制的内容",
	})
}

// xAccountCheckTarget 选兼容接口要探测的账号：active 主账号优先，否则第一个 active
// 账号。没有 active 账号时第二个返回值为 false。
func xAccountCheckTarget(accounts []storage.XAccount) (storage.XAccount, bool) {
	var fallback storage.XAccount
	found := false
	for _, account := range accounts {
		if !account.Active {
			continue
		}
		if account.IsPrimary {
			return account, true
		}
		if !found {
			fallback = account
			found = true
		}
	}
	return fallback, found
}

func (s *Server) parseTweetLink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if s.parser == nil {
		writeError(w, http.StatusServiceUnavailable, &storage.UserFacingError{
			Status:  http.StatusServiceUnavailable,
			Message: "推文解析服务不可用",
		})
		return
	}
	// 单推解析请求把配置的代理注入本次请求用客户端（M1），使解析链路与 timeline/下载
	// 一致地走代理（httpx.Client 空代理时尊重环境变量）。
	parseOpts := parserOptionsFromConfig(cfg)
	tweet, err := s.parser.ParseTweetLinkWithClient(r.Context(), req.URL, httpx.Client(cfg.ProxyURL, 20*time.Second), parseOpts)
	if err != nil && r.Context().Err() == nil {
		if fallback, fxErr := s.parser.ParseFxTwitterWithClient(r.Context(), req.URL, httpx.Client(cfg.ProxyURL, 20*time.Second), parseOpts); fxErr == nil {
			tweet, err = fallback, nil
		}
	}
	if err != nil && r.Context().Err() == nil && s.manager != nil {
		if _, tweetID, idErr := parser.ExtractTweetURL(req.URL); idErr == nil && tweetID != "" {
			if fallback, fbErr := s.manager.FetchTweetWithAuth(r.Context(), cfg, tweetID, parseOpts); fbErr == nil {
				tweet, err = fallback, nil
			}
		}
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, tweet)
}

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var req jobRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	kind, input, title, err := s.prepareJob(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	job, err := s.store.CreateArchiveJob(r.Context(), storage.JobDraft{Kind: kind, Input: input, Title: title, ArchiveMode: req.ArchiveMode, Backfill: req.Backfill, BatchSize: req.BatchSize, Filter: req.Filter})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if s.manager != nil {
		s.manager.Notify()
	}
	if s.eventBus != nil && s.eventBus.HasSubscribers() {
		s.publish(s.withMeta(r.Context(), jobs.Event{Type: "job.created", JobID: job.ID, Payload: job}))
	}
	writeJSON(w, http.StatusCreated, job)
}

func (s *Server) createJobsBatch(w http.ResponseWriter, r *http.Request) {
	var req batchJobRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(req.Items) == 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("任务列表不能为空"))
		return
	}
	if len(req.Items) > 200 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("一次最多创建 200 个任务"))
		return
	}

	prepared := make([]storage.JobDraft, 0, len(req.Items))
	seen := map[string]struct{}{}
	for _, item := range req.Items {
		kind, input, title, err := s.prepareJob(item)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		dedupeInput := input
		if kind != storage.JobKindMediaURL {
			// 媒体 URL 的路径/查询可能大小写敏感，不能折叠去重。
			dedupeInput = strings.ToLower(input)
		}
		key := string(kind) + "\x00" + dedupeInput
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		prepared = append(prepared, storage.JobDraft{Kind: kind, Input: input, Title: title, ArchiveMode: item.ArchiveMode, Backfill: item.Backfill, BatchSize: item.BatchSize, Filter: item.Filter})
	}
	if len(prepared) == 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("没有可创建的任务"))
		return
	}

	created, err := s.store.CreateJobs(r.Context(), prepared)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if s.manager != nil {
		s.manager.Notify()
	}
	s.publishJobsCreated(r.Context(), created)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) listArchiveSchedules(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListArchiveSchedules(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) createArchiveSchedule(w http.ResponseWriter, r *http.Request) {
	var req archiveScheduleRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	schedule, err := s.store.CreateArchiveSchedule(r.Context(), archiveScheduleFromRequest(req))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.publish(jobs.Event{Type: "archive_schedule.created", Payload: schedule})
	writeJSON(w, http.StatusCreated, schedule)
}

func (s *Server) updateArchiveSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var req archiveScheduleRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	schedule := archiveScheduleFromRequest(req)
	schedule.ID = id
	updated, err := s.store.UpdateArchiveSchedule(r.Context(), schedule)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("计划不存在", err))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.publish(jobs.Event{Type: "archive_schedule.updated", Payload: updated})
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) deleteArchiveSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.store.DeleteArchiveSchedule(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.publish(jobs.Event{Type: "archive_schedule.deleted", Payload: map[string]any{"id": id}})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) runArchiveSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if s.manager == nil {
		writeError(w, http.StatusServiceUnavailable, &storage.UserFacingError{Status: http.StatusServiceUnavailable, Message: "任务管理器不可用"})
		return
	}
	created, err := s.manager.RunArchiveScheduleNow(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, created)
}

// previewFollowing 返回关注归档目标的关注数，前端据此提示大列表并建议分批或缩短时间范围。
func (s *Server) previewFollowing(w http.ResponseWriter, r *http.Request) {
	input := strings.TrimSpace(r.URL.Query().Get("input"))
	if input == "" || len(input) > 256 {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("请输入关注归档目标"))
		return
	}
	if s.manager == nil {
		writeError(w, http.StatusServiceUnavailable, &storage.UserFacingError{Status: http.StatusServiceUnavailable, Message: "任务管理器不可用"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	preview, err := s.manager.PreviewFollowing(ctx, input)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

type jobRequest struct {
	Kind        storage.JobKind       `json:"kind"`
	Input       string                `json:"input"`
	Title       string                `json:"title"`
	ArchiveMode storage.ArchiveMode   `json:"archiveMode"`
	Backfill    bool                  `json:"backfill"`
	BatchSize   int                   `json:"batchSize"`
	Filter      *config.ArchiveFilter `json:"filter,omitempty"`
}

type batchJobRequest struct {
	Items []jobRequest `json:"items"`
}

type archiveScheduleRequest struct {
	Name            string                        `json:"name"`
	Enabled         bool                          `json:"enabled"`
	IntervalMinutes int                           `json:"intervalMinutes"`
	CronExpr        string                        `json:"cronExpr,omitempty"`
	Timezone        string                        `json:"timezone,omitempty"`
	Items           []storage.ArchiveScheduleItem `json:"items"`
}

type failedTweetPage struct {
	Items      []storage.FailedTweetView `json:"items"`
	Pagination storage.Pagination        `json:"pagination"`
}

type jobFilesResponse struct {
	Downloads []storage.DownloadRecord `json:"downloads"`
	Pending   []storage.PendingMedia   `json:"pending"`
	Failed    []storage.FailedMedia    `json:"failed"`
	Truncated bool                     `json:"truncated"`
}

type dashboardMeta struct {
	Stats            storage.JobStats `json:"stats"`
	FailedTweetCount int              `json:"failedTweetCount"`
}

func archiveScheduleFromRequest(req archiveScheduleRequest) storage.ArchiveSchedule {
	return storage.ArchiveSchedule{
		Name:            strings.TrimSpace(req.Name),
		Enabled:         req.Enabled,
		IntervalMinutes: req.IntervalMinutes,
		CronExpr:        strings.TrimSpace(req.CronExpr),
		Timezone:        strings.TrimSpace(req.Timezone),
		Items:           req.Items,
	}
}

const (
	maxJobInputBytes = 2048
	maxJobTitleRunes = 200
)

func (s *Server) prepareJob(req jobRequest) (storage.JobKind, string, string, error) {
	if !req.ArchiveMode.Valid() {
		return "", "", "", storage.ErrValidation("无效的归档模式")
	}
	if req.BatchSize < 0 || req.BatchSize > storage.MaxArchiveBatchSize {
		return "", "", "", storage.ErrValidation(fmt.Sprintf("每轮用户数必须在 0 到 %d 之间", storage.MaxArchiveBatchSize))
	}
	if req.Kind == "" {
		req.Kind = storage.JobKindTweetLink
	}
	req.Input = strings.TrimSpace(req.Input)
	if len(req.Input) > maxJobInputBytes {
		return "", "", "", storage.ErrValidation("任务输入过长")
	}
	if utf8.RuneCountInString(strings.TrimSpace(req.Title)) > maxJobTitleRunes {
		return "", "", "", storage.ErrValidation("任务标题过长")
	}
	switch req.Kind {
	case storage.JobKindBookmarks:
		if req.Input == "" {
			req.Input = "all"
		}
		if strings.TrimSpace(req.Title) == "" {
			if req.Input == "all" {
				req.Title = "书签归档"
			} else {
				req.Title = fmt.Sprintf("书签文件夹 %s", req.Input)
			}
		}
	case storage.JobKindLikes:
		if req.Input == "" {
			req.Input = "self"
		}
		if strings.TrimSpace(req.Title) == "" {
			if req.Input == "self" {
				req.Title = "点赞归档"
			} else {
				req.Title = fmt.Sprintf("点赞 %s", displayUserInput(req.Input))
			}
		}
	case storage.JobKindThread:
		if req.Input == "" {
			return "", "", "", fmt.Errorf("任务输入不能为空")
		}
		rawTarget := strings.TrimSpace(strings.TrimPrefix(req.Input, "replies:"))
		_, tweetID, err := parser.ExtractTweetURL(rawTarget)
		if err != nil {
			if _, numErr := strconv.ParseUint(rawTarget, 10, 64); numErr == nil && rawTarget != "" {
				tweetID = rawTarget
			} else {
				return "", "", "", err
			}
		}
		if strings.TrimSpace(req.Title) == "" {
			req.Title = fmt.Sprintf("长串 %s", tweetID)
		}
	case storage.JobKindSearch:
		if req.Input == "" {
			return "", "", "", fmt.Errorf("搜索关键词不能为空")
		}
		if strings.TrimSpace(req.Title) == "" {
			req.Title = fmt.Sprintf("搜索 %s", req.Input)
		}
	default:
		if req.Input == "" {
			return "", "", "", fmt.Errorf("任务输入不能为空")
		}
	}
	if req.Kind == storage.JobKindTweetLink {
		_, tweetID, err := parser.ExtractTweetURL(req.Input)
		if err != nil {
			return "", "", "", err
		}
		if strings.TrimSpace(req.Title) == "" {
			req.Title = fmt.Sprintf("Tweet %s", tweetID)
		}
	}
	if req.Kind == storage.JobKindUser && strings.TrimSpace(req.Title) == "" {
		req.Title = fmt.Sprintf("用户 %s", displayUserInput(req.Input))
	}
	if req.Kind == storage.JobKindList && strings.TrimSpace(req.Title) == "" {
		req.Title = fmt.Sprintf("列表 %s", req.Input)
	}
	if req.Kind == storage.JobKindFollowing && strings.TrimSpace(req.Title) == "" {
		req.Title = fmt.Sprintf("关注 %s", displayUserInput(req.Input))
	}
	if req.Kind == storage.JobKindMediaURL {
		parsed, err := url.Parse(req.Input)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return "", "", "", fmt.Errorf("请输入有效的媒体 URL")
		}
		if !httpx.IsTwimgHost(parsed.Hostname()) {
			return "", "", "", fmt.Errorf("媒体 URL 仅支持 twimg.com 域名")
		}
		if strings.TrimSpace(req.Title) == "" {
			req.Title = "媒体 URL"
		}
	}
	if req.Filter != nil {
		if _, err := req.Filter.NormalizeAndValidate(); err != nil {
			return "", "", "", storage.ErrValidation(err.Error())
		}
	}
	switch req.Kind {
	case storage.JobKindTweetLink, storage.JobKindMediaURL, storage.JobKindUser, storage.JobKindList, storage.JobKindFollowing,
		storage.JobKindBookmarks, storage.JobKindLikes, storage.JobKindThread, storage.JobKindSearch:
	default:
		return "", "", "", fmt.Errorf("不支持的任务类型: %s", req.Kind)
	}
	title := strings.TrimSpace(req.Title)
	if utf8.RuneCountInString(title) > maxJobTitleRunes {
		title = truncateRunes(title, maxJobTitleRunes)
	}
	return req.Kind, req.Input, title, nil
}

type localDirectoryListing struct {
	Path    string                `json:"path"`
	Parent  string                `json:"parent"`
	Entries []localDirectoryEntry `json:"entries"`
}

type localDirectoryRequest struct {
	Path string `json:"path"`
}

type localDirectoryEntry struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	HasChildren bool   `json:"hasChildren"`
}

func parserOptionsFromConfig(cfg config.AppConfig) parser.ParseOptions {
	return parser.ParseOptions{IncludeNestedTweets: cfg.IncludeNestedTweetMedia}
}

type jobListPage struct {
	Items    []storage.Job         `json:"items"`
	Page     int                   `json:"page"`
	PageSize int                   `json:"pageSize"`
	Total    int                   `json:"total"`
	Counts   storage.JobListCounts `json:"counts"`
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	page := parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize := parsePositiveInt(r, "pageSize", 10, 1, 100)
	status := r.URL.Query().Get("status")
	if status != "" && status != "all" && status != "active" && status != "completed" && status != "failed" && status != "with_errors" {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的任务状态筛选"))
		return
	}
	kindValue := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kindValue == "all" {
		kindValue = ""
	}
	if kindValue != "" {
		switch storage.JobKind(kindValue) {
		case storage.JobKindTweetLink, storage.JobKindMediaURL, storage.JobKindUser, storage.JobKindList, storage.JobKindFollowing,
			storage.JobKindBookmarks, storage.JobKindLikes, storage.JobKindThread, storage.JobKindSearch,
			storage.JobKindFailedRetry, storage.JobKindAssetMigration:
		default:
			writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的任务类型筛选"))
			return
		}
	}
	keyword := strings.TrimSpace(r.URL.Query().Get("q"))
	if keyword == "" {
		keyword = strings.TrimSpace(r.URL.Query().Get("search"))
	}
	if characters := []rune(keyword); len(characters) > 120 {
		keyword = string(characters[:120])
	}
	result, err := s.store.ListJobsPageFiltered(r.Context(), pageSize, page, storage.JobListFilter{
		Status:  status,
		Kind:    storage.JobKind(kindValue),
		Keyword: keyword,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if result.Items == nil {
		result.Items = []storage.Job{}
	}
	writeJSON(w, http.StatusOK, jobListPage{
		Items:    result.Items,
		Page:     result.Page,
		PageSize: result.PageSize,
		Total:    result.Total,
		Counts:   result.Counts,
	})
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	job, err := s.store.GetVisibleJob(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("任务不存在", err))
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) getJobFiles(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	downloads, failed, truncated, err := s.store.JobFiles(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("任务不存在", err))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	pending, pendingTruncated, err := s.store.JobPendingMedia(r.Context(), id, storage.MaxJobFilesPerKind)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if cfg, cfgErr := s.store.GetConfig(r.Context()); cfgErr == nil {
		for i := range pending {
			pending[i].FileName = jobs.PendingMediaFileName(cfg, pending[i])
		}
	}
	writeJSON(w, http.StatusOK, jobFilesResponse{
		Downloads: downloads,
		Pending:   pending,
		Failed:    failed,
		Truncated: truncated || pendingTruncated,
	})
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if s.manager == nil {
		writeError(w, http.StatusServiceUnavailable, &storage.UserFacingError{Status: http.StatusServiceUnavailable, Message: "任务管理器不可用"})
		return
	}
	job, err := s.manager.CancelJob(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("任务不存在", err))
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// deleteJob 删除一条已结束的任务及其关联记录。活动中的任务返回 409，
// 需要先取消，避免删掉 worker 正在写入的行。
func (s *Server) deleteJob(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if s.manager != nil {
		err = s.manager.DeleteJob(r.Context(), id)
	} else {
		err = s.store.DeleteJob(r.Context(), id)
	}
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, storage.ErrNotFound("任务不存在", err))
		case errors.Is(err, storage.ErrJobActive):
			writeError(w, http.StatusConflict, err)
		default:
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	if s.eventBus != nil && s.eventBus.HasSubscribers() {
		s.publish(s.withMeta(r.Context(), jobs.Event{Type: "job.deleted", Payload: map[string]any{"id": id}}))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) retryJob(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	job, err := s.store.RetryJob(r.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, storage.ErrNotFound("任务不存在", err))
		case errors.Is(err, storage.ErrJobRetryBusy):
			// 业务冲突（原任务仍在运行）：保持 400 + 可读文案，前端直接展示该消息。
			writeError(w, http.StatusBadRequest, storage.ErrValidation(err.Error()))
		default:
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	if s.manager != nil {
		s.manager.Notify()
	}
	if s.eventBus != nil && s.eventBus.HasSubscribers() {
		s.publish(s.withMeta(r.Context(), jobs.Event{Type: "job.created", JobID: job.ID, Payload: job}))
	}
	writeJSON(w, http.StatusOK, job)
}

// sseAuthRecheckInterval 是长连接上重新校验会话的频率；注销/改密由 revoked 通道
// 即时通知，无需每条事件都查库。
const sseAuthRecheckInterval = 30 * time.Second

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	session := r.Context().Value(authContextKey{}).(authenticatedSession)
	if s.eventBus == nil {
		writeError(w, http.StatusServiceUnavailable, &storage.UserFacingError{Status: http.StatusServiceUnavailable, Message: "事件总线不可用"})
		return
	}
	channel, ok := s.eventBus.Subscribe()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, &storage.UserFacingError{Status: http.StatusServiceUnavailable, Message: "事件订阅连接数已达上限"})
		return
	}
	defer s.eventBus.Unsubscribe(channel)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "keep-alive")
	}
	// 提示 nginx 等反向代理不要缓冲事件流，保证前端实时收到消息（M8）。
	w.Header().Set("X-Accel-Buffering", "no")

	// ResponseController 兼容 HTTP/1.1、HTTP/2 与 HTTP/3：不依赖 http.Flusher
	// 类型断言（quic-go / 中间件包装的 ResponseWriter 常常没有该接口）。
	rc := http.NewResponseController(w)
	lastAuthCheck := time.Now()
	write := func(data []byte) bool {
		select {
		case <-session.revoked:
			return false
		default:
		}
		// 每条事件都回查会话意味着每个 SSE 事件 2 次 SQLite 读；注销/改密已经通过
		// session.revoked 即时断开，这里只需低频兜底（会话过期、被清理）。
		if time.Since(lastAuthCheck) >= sseAuthRecheckInterval {
			lastAuthCheck = time.Now()
			if account, err := s.requestAccountReadOnly(r); err != nil || account == nil {
				return false
			}
			select {
			case <-session.revoked:
				return false
			default:
			}
		}
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
		if _, err := w.Write(data); err != nil {
			return false
		}
		if err := rc.Flush(); err != nil {
			return false
		}
		return true
	}
	if !write([]byte(": connected\n\n")) {
		return
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-session.revoked:
			return
		case <-ticker.C:
			if !write([]byte(": ping\n\n")) {
				return
			}
		case event, ok := <-channel:
			if !ok {
				return
			}
			if !write(event.MarshalSSE()) {
				return
			}
		}
	}
}

// listLibraryUsers 返回归档库按账号聚合的统计，用于用户卡片视图。
// 支持可选分页与关键词搜索（page/pageSize/search），未传时保持旧契约返回全量 items。
func (s *Server) listLibraryUsers(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListLibraryUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	q := r.URL.Query()
	if !q.Has("page") && !q.Has("pageSize") && !q.Has("search") {
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	search := strings.ToLower(strings.TrimSpace(q.Get("search")))
	if search != "" {
		filtered := make([]storage.LibraryUserSummary, 0, len(items))
		for _, item := range items {
			if strings.Contains(strings.ToLower(item.ScreenName), search) ||
				strings.Contains(strings.ToLower(item.DisplayName), search) {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	page := parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize := parsePositiveInt(r, "pageSize", 48, 1, 200)
	total := len(items)
	totalPages := max(1, (total+pageSize-1)/pageSize)
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * pageSize
	end := min(start+pageSize, total)
	pageItems := []storage.LibraryUserSummary{}
	if start < total {
		pageItems = items[start:end]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": pageItems,
		"pagination": storage.Pagination{
			Page:       page,
			PageSize:   pageSize,
			Total:      total,
			TotalPages: totalPages,
		},
	})
}

func (s *Server) listDownloads(w http.ResponseWriter, r *http.Request) {
	paged := r.URL.Query().Has("page") || r.URL.Query().Has("pageSize")
	if !paged {
		// 旧数组接口保留兼容，但明确收敛：默认 100、最多 100。它不再承担"取全量"
		// 的职责（前端已改走分页端点），超限通过响应头告知，避免客户端把截断当成
		// 完整结果。
		limit := parseLimit(r, 100, 100)
		items, truncated, err := s.store.ListLibraryDownloadsWithStatus(r.Context(), limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		for index := range items {
			if items[index].ID == 0 {
				items[index].FileURL = "/api/library/file?path=" + url.QueryEscape(items[index].FilePath)
			}
		}
		if truncated {
			w.Header().Set("X-Result-Truncated", "true")
		}
		s.enrichAssetURLs(r, items)
		writeJSON(w, http.StatusOK, items)
		return
	}
	// paged 模式交给 storage 的 SQL 分页（LIMIT/OFFSET + COUNT + 过滤），不再
	// 每次请求把最多 10 万条记录读进来在 Go 里过滤。
	page := parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize := parsePositiveInt(r, "pageSize", storage.DefaultLibraryPageSize, 1, storage.MaxLibraryPageSize)
	q := r.URL.Query()
	order := q.Get("sort")
	switch order {
	case "", "published_desc", "published_asc", "date_desc", "date_asc", "size_desc", "size_asc":
	default:
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的排序方式"))
		return
	}
	filter := storage.LibraryFilter{Kind: strings.TrimSpace(q.Get("kind")), User: strings.TrimSpace(q.Get("user")), Search: strings.TrimSpace(q.Get("search"))}
	filter.Starred = parseOptionalBoolQuery(q.Get("starred"))
	fromDate, toDate, err := parseDateRange(q.Get("from"), q.Get("to"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	filter.From = fromDate
	filter.To = toDate
	for key, target := range map[string]**int64{"minBytes": &filter.MinBytes, "maxBytes": &filter.MaxBytes} {
		if value := q.Get(key); value != "" {
			bytes, err := strconv.ParseInt(value, 10, 64)
			if err != nil || bytes < 0 {
				writeError(w, http.StatusBadRequest, storage.ErrValidation("文件体积必须为非负整数"))
				return
			}
			*target = &bytes
		}
	}
	if filter.MinBytes != nil && filter.MaxBytes != nil && *filter.MinBytes > *filter.MaxBytes {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("最小体积不能大于最大体积"))
		return
	}
	omitUsers := parseBoolQuery(q.Get("omitUsers"))
	result, err := s.store.ListLibraryDownloadsPage(r.Context(), storage.LibraryPageOptions{
		Page:      page,
		PageSize:  pageSize,
		Filter:    filter,
		Sort:      order,
		OmitUsers: omitUsers,
		Initial:   q.Get("initial") == "1",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if result.Items == nil {
		result.Items = []storage.DownloadRecord{}
	}
	for index := range result.Items {
		if result.Items[index].ID == 0 {
			result.Items[index].FileURL = "/api/library/file?path=" + url.QueryEscape(result.Items[index].FilePath)
		}
	}
	s.enrichAssetURLs(r, result.Items)
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) serveDownloadPreview(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	assets, err := s.store.DownloadAssets(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if s.serveDownloadAssetWithMap(w, r, assets, true) {
		return
	}
	record, err := s.store.GetDownload(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if record == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("download not found"))
		return
	}
	s.serveDownloadPreviewResolved(w, r, record)
}

func (s *Server) serveDownloadPreviewWithRecord(w http.ResponseWriter, r *http.Request, record *storage.DownloadRecord, assets map[config.AssetKind]string) {
	if s.serveDownloadAssetWithMap(w, r, assets, true) {
		return
	}
	s.serveDownloadPreviewResolved(w, r, record)
}

func (s *Server) serveDownloadPreviewResolved(w http.ResponseWriter, r *http.Request, record *storage.DownloadRecord) {
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	archive, video, videoInfo, videoName, err := s.openDownloadFileInfo(r.Context(), cfg.DownloadDir, record.FilePath)
	if err != nil {
		writeResolveError(w, err)
		return
	}
	defer archive.Close()
	if storage.IsLibraryMediaPath(videoName) && !isVideoURL(videoName) {
		defer video.Close()
		serveOpenedMediaInfo(w, r, video, videoInfo)
		return
	}
	// Release the video FD before checking/fetching the remote poster (up to 20s).
	_ = video.Close()
	posterName := videoName + ".preview.jpg"
	posterPath := filepath.Join(archive.Name(), posterName)
	if poster, err := archive.Open(posterName); err == nil {
		defer poster.Close()
		serveOpenedMedia(w, r, poster)
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusForbidden, fmt.Errorf("预览图不可访问"))
		return
	}
	if r.Method == http.MethodHead {
		writeError(w, http.StatusNotFound, fmt.Errorf("本地视频预览图不存在"))
		return
	}
	if cfg.OfflineThumbnails {
		writeError(w, http.StatusNotFound, fmt.Errorf("本地视频预览图不存在"))
		return
	}
	posterURL := record.PreviewURL
	if strings.TrimSpace(posterURL) == "" || isVideoURL(posterURL) {
		posterURL = storage.VideoPreviewURL(record.MediaURL)
	}
	posterURL = smallPreviewURL(posterURL)
	parsed, err := url.Parse(posterURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !httpx.IsTwimgHost(parsed.Hostname()) {
		writeError(w, http.StatusNotFound, fmt.Errorf("没有可用的视频预览图"))
		return
	}
	// 缩略图回源必须与媒体下载共用同一套代理解析：浏览器无法直连 twimg 的部署里，
	// 走系统默认 transport 的回源请求会全部失败，这正是历史媒体看不到预览图的
	// 原因之一。重定向同样限定在 twimg.com。
	//
	// 回源前先查失败负缓存：画廊里几十张缺海报的卡片在首屏就会各发一次请求，
	// 上游持续 404/超时时如果不记负缓存，每次刷新都会重复回源（还会穿透到 X CDN）。
	if failure, ok := posterFailures.lookup(posterPath); ok {
		writeError(w, failure.status, &posterStatusError{status: failure.status, message: failure.message})
		return
	}
	posterProxyURL, proxyErr := s.mediaProxyURL(cfg)
	if proxyErr != nil {
		writeError(w, http.StatusServiceUnavailable, &posterStatusError{status: http.StatusServiceUnavailable, message: proxyErr.Error()})
		return
	}
	client := httpx.Client(posterProxyURL, 20*time.Second)
	httpx.RestrictRedirects(client, httpx.IsTwimgHost)
	// 回源用与会话解绑的 ctx：single-flight 的 leader 如果因为浏览器取消而中断，
	// 其它等待同一张海报的请求不应该跟着失败。超时由 client.Timeout 兜底。
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	err = posterFetchGroup.Do(r.Context(), posterPath, func() error {
		return fetchRemotePoster(fetchCtx, client, posterFetchLimiter, posterURL, posterPath, maxPosterBytes, archive)
	})
	if err != nil {
		status, message := posterFailureStatus(err)
		if r.Context().Err() != nil {
			// 客户端自身取消请求：不写入全局负缓存，避免污染仍在回源的 leader 或后续正常请求。
			if status == http.StatusBadGateway {
				status, message = http.StatusServiceUnavailable, "预览图抓取已取消"
			}
			writeError(w, status, &posterStatusError{status: status, message: message})
			return
		}
		log.Printf("poster fetch %s: %v", posterURL, err)
		posterFailures.store(posterPath, status, message)
		writeError(w, status, &posterStatusError{status: status, message: message})
		return
	}
	posterFailures.remove(posterPath)
	poster, err := archive.Open(posterName)
	if err != nil {
		writeResolveError(w, err)
		return
	}
	defer poster.Close()
	serveOpenedMedia(w, r, poster)
}

// posterFailureStatus 把回源错误映射为 HTTP 状态：上游明确的 4xx/格式错误原样
// 透传；超时/网络错误区分 504 与 502，便于前端与运维区分"上游慢"和"上游坏"。
func posterFailureStatus(err error) (int, string) {
	var statusErr *posterStatusError
	if errors.As(err, &statusErr) {
		return statusErr.status, statusErr.message
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return http.StatusGatewayTimeout, "视频预览图回源超时"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, "视频预览图回源超时"
	}
	return http.StatusBadGateway, "下载视频预览图失败"
}

// posterFailureCache 记住短时间内的回源失败，避免同一张缺图在画廊每次刷新时
// 反复回源（无鉴权部署下也是向外网的放大面）。成功写入磁盘后会删除对应条目。
// 限制最大容量并定期清理过期条目，避免长期运行导致内存无界增长。
type posterFailureCache struct {
	mu      sync.Mutex
	entries map[string]posterFailureEntry
}

type posterFailureEntry struct {
	status    int
	message   string
	expiresAt time.Time
}

// posterFailureTTL 是负缓存有效期。上游 4xx/格式错误通常是"这张图就是没有"，
// 缓存久一点；5xx/超时属于瞬时故障，只缓存一小会儿，避免把临时抖动钉成 10 分钟。
const (
	posterFailureTTL          = 10 * time.Minute
	posterTransientFailureTTL = time.Minute
	maxPosterFailureEntries   = 2048
)

func (c *posterFailureCache) store(key string, status int, message string) {
	now := time.Now()
	ttl := posterFailureTTL
	if status >= http.StatusInternalServerError {
		ttl = posterTransientFailureTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]posterFailureEntry)
	}
	if len(c.entries) >= maxPosterFailureEntries {
		for k, entry := range c.entries {
			if now.After(entry.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= maxPosterFailureEntries {
			// 仍满时淘汰最早过期的条目。
			var oldestKey string
			var oldestTime time.Time
			for k, entry := range c.entries {
				if oldestKey == "" || entry.expiresAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = entry.expiresAt
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[key] = posterFailureEntry{status: status, message: message, expiresAt: now.Add(ttl)}
}

func (c *posterFailureCache) lookup(key string) (posterFailureEntry, bool) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return posterFailureEntry{}, false
	}
	if now.After(entry.expiresAt) {
		delete(c.entries, key)
		return posterFailureEntry{}, false
	}
	return entry, true
}

func (c *posterFailureCache) remove(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

var posterFailures = &posterFailureCache{}

// posterFetchSingleFlight 是海报回源的最小 single-flight：同一张海报的并发请求只让
// 一个真正回源，其余等待它的结果，避免首屏几十张卡片各自打一次上游。
type posterFetchSingleFlight struct {
	mu    sync.Mutex
	calls map[string]*posterFetchCall
}

type posterFetchCall struct {
	done chan struct{}
	err  error
}

func (g *posterFetchSingleFlight) Do(ctx context.Context, key string, fn func() error) error {
	_, err := g.do(ctx, key, fn)
	return err
}

// do 与 Do 相同，但额外报告当前调用是否为执行 fn 的 leader。
// 等待者因自身 ctx 取消而返回时，leader=false 且 err=ctx.Err()。
func (g *posterFetchSingleFlight) do(ctx context.Context, key string, fn func() error) (leader bool, err error) {
	g.mu.Lock()
	if call, ok := g.calls[key]; ok {
		g.mu.Unlock()
		select {
		case <-call.done:
			return false, call.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	call := &posterFetchCall{done: make(chan struct{})}
	if g.calls == nil {
		g.calls = map[string]*posterFetchCall{}
	}
	g.calls[key] = call
	g.mu.Unlock()

	completed := false
	defer func() {
		if !completed {
			call.err = fmt.Errorf("poster fetch panicked")
		}
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(call.done)
	}()
	call.err = fn()
	completed = true
	return true, call.err
}

var posterFetchGroup = &posterFetchSingleFlight{}

// maxPosterBytes 限制单张回源海报的大小；name=small 缩略图通常 <100KB。
const maxPosterBytes = 10 << 20

// posterStatusError 表示可以直接映射为 HTTP 状态码的回源失败（上游 4xx/5xx、非图片）。
type posterStatusError struct {
	status  int
	message string
}

func (e *posterStatusError) Error() string { return e.message }

func (e *posterStatusError) Unwrap() error {
	return &storage.UserFacingError{Status: e.status, Message: e.message}
}

// fetchRemotePoster 回源下载海报并原子发布到 posterPath。并发名额覆盖整个下载过程（含
// 读取 body），否则首屏几十张卡片的 body 仍会同时下载。超过 maxBytes 时报错且不发布：
// 截断的图片一旦落盘，之后会被当作有效缓存永久返回。
func fetchRemotePoster(ctx context.Context, client *http.Client, limiter countingSemaphore, posterURL string, posterPath string, maxBytes int64, archives ...*os.Root) error {
	var archive *os.Root
	if len(archives) > 0 {
		archive = archives[0]
	} else {
		var err error
		archive, err = os.OpenRoot(filepath.Dir(posterPath))
		if err != nil {
			return err
		}
		defer archive.Close()
	}
	relative, err := filepath.Rel(archive.Name(), posterPath)
	if err != nil || !filepath.IsLocal(relative) {
		return errFileOutsideDownloadDir
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, posterURL, nil)
	if err != nil {
		return &posterStatusError{status: http.StatusNotFound, message: "预览图地址无效"}
	}
	if err := limiter.acquire(ctx); err != nil {
		return &posterStatusError{status: http.StatusServiceUnavailable, message: "预览图抓取繁忙"}
	}
	defer limiter.release()
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= http.StatusInternalServerError {
			return &posterStatusError{status: http.StatusBadGateway, message: "视频预览图回源暂时失败"}
		}
		return &posterStatusError{status: http.StatusNotFound, message: "视频预览图不可用"}
	}
	// 上游 Content-Type 的大小写与参数都不可信（曾有 CDN 返回 "IMAGE/JPEG"）：
	// 用 mime.ParseMediaType 拆掉参数，再对主类型做大小写无关比较。
	contentType, _, contentTypeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if contentTypeErr != nil || !strings.EqualFold(strings.SplitN(contentType, "/", 2)[0], "image") {
		return &posterStatusError{status: http.StatusUnsupportedMediaType, message: "视频预览图格式无效"}
	}
	temporaryPath := filepath.Join(filepath.Dir(relative), ".preview-"+rand.Text()+".jpg")
	temporary, err := archive.OpenFile(temporaryPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer archive.Remove(temporaryPath)
	if _, err := httpx.CopyLimited(temporary, response.Body, maxBytes); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := archive.Rename(temporaryPath, relative); err != nil {
		return err
	}
	return nil
}

// posterFetchLimiter bounds concurrent remote poster fetches: a gallery grid
// with many missing posters would otherwise open dozens of simultaneous
// proxied requests in one paint. Local disk hits return before acquiring it.
const maxConcurrentPosterFetches = 4

type countingSemaphore chan struct{}

var posterFetchLimiter = make(countingSemaphore, maxConcurrentPosterFetches)

func (s countingSemaphore) acquire(ctx context.Context) error {
	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s countingSemaphore) release() {
	select {
	case <-s:
	default:
	}
}

func isVideoURL(value string) bool {
	path := strings.TrimSpace(value)
	if strings.Contains(path, "://") {
		if parsed, err := url.Parse(path); err == nil && parsed.Path != "" {
			path = parsed.Path
		} else if index := strings.IndexAny(path, "?#"); index >= 0 {
			path = path[:index]
		}
	}
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".mp4" || ext == ".mov" || ext == ".m4v" || ext == ".webm" || ext == ".ogv"
}

// smallPreviewURL 为 pbs.twimg.com 的图片海报请求缩略图变体。视频文件名里可能
// 带 "20% off" 这类字面百分号，必须先由 isVideoURL 判断类型，不能依赖 url.Parse
// 的成功与否；这里只处理确定是图片的 pbs URL。
func smallPreviewURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Hostname(), "pbs.twimg.com") || isVideoURL(raw) {
		return raw
	}
	query := parsed.Query()
	query.Set("name", "small")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

var errFileOutsideDownloadDir = errors.New("文件不在下载目录内")

// writeResolveError maps media path resolution failures to HTTP errors.
// Both missing files and "outside download dir" yield 404 — the latter case
// usually means the download directory was changed and the path rewrite
// did not cover this record (e.g. the old directory was empty).
func writeResolveError(w http.ResponseWriter, err error) {
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, storage.ErrNotFound("文件不存在", err))
		return
	}
	if errors.Is(err, errFileOutsideDownloadDir) {
		writeError(w, http.StatusNotFound, storage.ErrNotFound("文件不在当前下载目录中", err))
		return
	}
	// 其它解析失败（权限、路径异常）只回固定文案，原文进日志。
	log.Printf("resolve media path: %v", err)
	writeError(w, http.StatusForbidden, storage.ErrValidation("文件不可访问"))
}

func resolveLocalLibraryPathWithResolvedRoot(rootAbs, resolvedRoot, requested string) (string, string, error) {
	filePath, err := filepath.Abs(requested)
	if err != nil {
		return "", "", fmt.Errorf("文件路径无效")
	}
	rel, err := filepath.Rel(rootAbs, filePath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", errFileOutsideDownloadDir
	}
	if resolvedRoot == "" {
		return "", "", fmt.Errorf("下载目录不存在: %w", os.ErrNotExist)
	}
	resolvedFile, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return "", "", fmt.Errorf("文件不存在: %w", os.ErrNotExist)
	}
	resolvedRel, err := filepath.Rel(resolvedRoot, resolvedFile)
	if err != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) || filepath.IsAbs(resolvedRel) {
		return "", "", errFileOutsideDownloadDir
	}
	return resolvedFile, resolvedRoot, nil
}

func (s *Server) invalidateRootCache() {
	if s == nil {
		return
	}
	s.rootCacheMu.Lock()
	clear(s.rootCache)
	s.rootCacheMu.Unlock()
}

func (s *Server) lookupValidatedRoot(homeDir, root string) cachedRootEntry {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return cachedRootEntry{unsafe: true}
	}
	rootAbs = filepath.Clean(rootAbs)
	now := time.Now()
	key := rootCacheKey{homeDir: homeDir, root: rootAbs}

	s.rootCacheMu.RLock()
	if entry, ok := s.rootCache[key]; ok && now.Before(entry.expiresAt) {
		s.rootCacheMu.RUnlock()
		return entry
	}
	s.rootCacheMu.RUnlock()

	unsafe := unsafeDownloadRoot(rootAbs)
	entry := cachedRootEntry{
		rootAbs:   rootAbs,
		unsafe:    unsafe,
		expiresAt: now.Add(rootCacheTTL),
	}
	if !unsafe {
		if resolvedRoot, evalErr := filepath.EvalSymlinks(rootAbs); evalErr == nil {
			entry.resolvedRoot = resolvedRoot
			entry.exists = true
		}
	}
	// 仅缓存 unsafe 或已存在的目录，避免目录尚待创建时缓存负结果。
	if entry.unsafe || entry.exists {
		s.rootCacheMu.Lock()
		if s.rootCache == nil {
			s.rootCache = make(map[rootCacheKey]cachedRootEntry)
		}
		if len(s.rootCache) >= maxRootCacheEntries {
			for k, existing := range s.rootCache {
				if !now.Before(existing.expiresAt) {
					delete(s.rootCache, k)
				}
			}
			if len(s.rootCache) >= maxRootCacheEntries {
				clear(s.rootCache)
			}
		}
		s.rootCache[key] = entry
		s.rootCacheMu.Unlock()
	}
	return entry
}

func (s *Server) resolveDownloadPath(ctx context.Context, currentRoot, requested string) (string, string, error) {
	allRoots, err := s.store.DownloadRoots(ctx)
	if err != nil {
		return "", "", err
	}
	homeDir, _ := os.UserHomeDir()
	// 历史根来自 storage 的 download_roots 表，与当前根合并去重后再做沙箱校验，
	// 避免 currentRoot 已在 allRoots 中时重复走两遍 EvalSymlinks。
	seen := make(map[string]struct{}, len(allRoots)+1)
	validated := make([]cachedRootEntry, 0, len(allRoots)+1)
	addRoot := func(raw string, isCurrent bool) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		abs, absErr := filepath.Abs(trimmed)
		if absErr != nil {
			return
		}
		abs = filepath.Clean(abs)
		if _, dup := seen[abs]; dup {
			return
		}
		seen[abs] = struct{}{}
		entry := s.lookupValidatedRoot(homeDir, abs)
		if entry.unsafe {
			if isCurrent {
				logUnsafeCurrentDownloadRoot(trimmed)
			} else {
				logUnsafeHistoricalDownloadRoot(trimmed)
			}
			return
		}
		validated = append(validated, entry)
	}
	for _, root := range allRoots {
		addRoot(root, false)
	}
	addRoot(currentRoot, true)

	lastErr := errFileOutsideDownloadDir
	for _, entry := range validated {
		path, resolvedRoot, err := resolveLocalLibraryPathWithResolvedRoot(entry.rootAbs, entry.resolvedRoot, requested)
		if err == nil {
			return path, resolvedRoot, nil
		}
		if !errors.Is(err, errFileOutsideDownloadDir) {
			lastErr = err
		}
	}
	return "", "", lastErr
}

func (s *Server) openDownloadFileInfo(ctx context.Context, currentRoot, requested string) (*os.Root, *os.File, os.FileInfo, string, error) {
	path, root, err := s.resolveDownloadPath(ctx, currentRoot, requested)
	if err != nil {
		return nil, nil, nil, "", err
	}
	archive, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, nil, "", err
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(relative) {
		archive.Close()
		return nil, nil, nil, "", errFileOutsideDownloadDir
	}
	file, err := archive.Open(relative)
	var info os.FileInfo
	if err == nil {
		info, err = file.Stat()
		if err == nil && !info.Mode().IsRegular() {
			err = os.ErrNotExist
		}
	}
	if err != nil {
		if file != nil {
			file.Close()
		}
		archive.Close()
		return nil, nil, nil, "", err
	}
	return archive, file, info, relative, nil
}

func serveOpenedMedia(w http.ResponseWriter, r *http.Request, file *os.File) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, fmt.Errorf("文件不存在"))
		return
	}
	serveOpenedMediaInfo(w, r, file, info)
}

func serveOpenedMediaInfo(w http.ResponseWriter, r *http.Request, file *os.File, info os.FileInfo) {
	if info == nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, fmt.Errorf("文件不存在"))
		return
	}
	// 媒体文件不可变（下载后不会原地修改）：允许浏览器私有缓存一小时，画廊滚动时
	// 不必为每张图反复回源。与 /api/assets/{id} 的缓存策略一致；Range/304 仍由
	// ServeContent 按 Last-Modified 处理。
	w.Header().Set("Cache-Control", "private, max-age=3600")
	setMediaSecurityHeaders(w)
	http.ServeContent(w, r, filepath.Base(file.Name()), info.ModTime(), file)
}

// serveLibraryFile exposes media files saved under the download directory
// (including unregistered/orphan files referenced by the gallery). The
// extension whitelist keeps the endpoint from turning into an arbitrary file
// reader for anything else that may live in the download directory.
func (s *Server) serveLibraryFile(w http.ResponseWriter, r *http.Request) {
	pathValue := strings.TrimSpace(r.URL.Query().Get("path"))
	if pathValue == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("缺少文件路径"))
		return
	}
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !storage.IsLibraryMediaPath(pathValue) {
		writeError(w, http.StatusForbidden, fmt.Errorf("仅支持媒体文件"))
		return
	}
	// 与 /api/library/downloads/{id}/file 保持同一套多根语义：改过下载目录之后，
	// 旧目录里的孤儿文件（画廊用 ?path= 打开的条目）也应该继续可读，否则同一份
	// 文件"有记录能播、没记录 404"。
	archive, file, info, relative, err := s.openDownloadFileInfo(r.Context(), cfg.DownloadDir, pathValue)
	if err != nil {
		writeResolveError(w, err)
		return
	}
	defer archive.Close()
	defer file.Close()
	if !storage.IsLibraryMediaPath(relative) {
		writeError(w, http.StatusForbidden, fmt.Errorf("不允许读取非媒体文件"))
		return
	}
	serveOpenedMediaInfo(w, r, file, info)
}

// serveDownloadFile exposes only files recorded by the local filestore and
// keeps the resolved path inside the configured download directory.
func (s *Server) serveDownloadFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	assets, err := s.store.DownloadAssets(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if s.serveDownloadAssetWithMap(w, r, assets, false) {
		return
	}
	record, err := s.store.GetDownload(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if record == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("download not found"))
		return
	}
	s.serveDownloadFileResolved(w, r, record)
}

func (s *Server) serveDownloadFileWithRecord(w http.ResponseWriter, r *http.Request, record *storage.DownloadRecord, assets map[config.AssetKind]string) {
	if s.serveDownloadAssetWithMap(w, r, assets, false) {
		return
	}
	s.serveDownloadFileResolved(w, r, record)
}

func (s *Server) serveDownloadFileResolved(w http.ResponseWriter, r *http.Request, record *storage.DownloadRecord) {
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	archive, file, info, _, err := s.openDownloadFileInfo(r.Context(), cfg.DownloadDir, record.FilePath)
	if err != nil {
		writeResolveError(w, err)
		return
	}
	defer archive.Close()
	defer file.Close()
	serveOpenedMediaInfo(w, r, file, info)
}

func (s *Server) listFailedMedia(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListFailedMedia(r.Context(), parseLimit(r, 100, 200))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) listFailedTweets(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("page") || r.URL.Query().Has("pageSize") {
		page := parsePositiveInt(r, "page", 1, 1, 1000000)
		pageSize := parsePositiveInt(r, "pageSize", 20, 1, 100)
		items, total, err := s.store.ListFailedTweetViewsPage(r.Context(), pageSize, (page-1)*pageSize)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		totalPages := 0
		if total > 0 {
			totalPages = (total + pageSize - 1) / pageSize
			if page > totalPages {
				page = totalPages
				items, total, err = s.store.ListFailedTweetViewsPage(r.Context(), pageSize, (page-1)*pageSize)
				if err != nil {
					writeError(w, http.StatusInternalServerError, err)
					return
				}
			}
		} else {
			page = 1
		}
		writeJSON(w, http.StatusOK, failedTweetPage{
			Items: items,
			Pagination: storage.Pagination{
				Page:       page,
				PageSize:   pageSize,
				Total:      total,
				TotalPages: totalPages,
			},
		})
		return
	}
	items, err := s.store.ListFailedTweetViews(r.Context(), parseLimit(r, 200, 500))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) retryFailedTweets(w http.ResponseWriter, r *http.Request) {
	if s.manager == nil {
		writeError(w, http.StatusServiceUnavailable, &storage.UserFacingError{Status: http.StatusServiceUnavailable, Message: "任务管理器不可用"})
		return
	}
	job, err := s.manager.RetryFailedTweetsNow(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) deleteFailedTweet(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.store.DeleteFailedTweet(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if s.eventBus != nil && s.eventBus.HasSubscribers() {
		s.publish(s.withMeta(r.Context(), jobs.Event{Type: "failed_tweet.deleted", Payload: map[string]any{"id": id}}))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	page := parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize := parsePositiveInt(r, "pageSize", 10, 1, 100)
	stats, failedTweetCount, err := s.store.DashboardMeta(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	totalPages := 0
	if stats.Total > 0 {
		totalPages = (stats.Total + pageSize - 1) / pageSize
		if page > totalPages {
			page = totalPages
		}
	} else {
		page = 1
	}
	offset := (page - 1) * pageSize
	jobItems, err := s.store.ListJobsPage(r.Context(), pageSize, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, storage.Dashboard{
		Jobs:             jobItems,
		FailedTweetCount: failedTweetCount,
		Pagination: storage.Pagination{
			Page:       page,
			PageSize:   pageSize,
			Total:      stats.Total,
			TotalPages: totalPages,
		},
		Stats: stats,
	})
}

func (s *Server) dashboardMeta(w http.ResponseWriter, r *http.Request) {
	stats, failedTweetCount, err := s.store.DashboardMeta(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, dashboardMeta{
		Stats:            stats,
		FailedTweetCount: failedTweetCount,
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) error {
	defer r.Body.Close()
	// 限制请求体大小，避免超大 body 占用内存（配合无鉴权的本地服务更稳妥）。
	limitWriter := w
	for {
		wrapper, ok := limitWriter.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		limitWriter = wrapper.Unwrap()
	}
	r.Body = http.MaxBytesReader(limitWriter, r.Body, 2<<20)
	// 要求 Content-Type 为 application/json：浏览器对非简单请求会先发 CORS 预检，
	// 而预检可被 CORS 策略拒绝；若放行 text/plain 等"简单"类型，跨站页面可在无预检的
	// 情况下 POST JSON body（CSRF），命中各状态变更端点。即便本地部署也受此威胁。
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return storage.ErrValidation("Content-Type 必须是 application/json")
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(target); err != nil {
		// 解码错误原文包含 Go 类型/结构体字段名（如
		// "json: cannot unmarshal string into Go struct field
		// archiveScheduleRequest.intervalMinutes of type int"），既是内部实现
		// 细节，对调用方也没有可操作性。这里只把原文写进服务端日志，回给客户端
		// 的是统一文案；具体字段问题由端点自身的业务校验给出可读提示。
		log.Printf("httpapi decode %s %s: %v", r.Method, r.URL.Path, err)
		if errors.Is(err, io.EOF) {
			return storage.ErrValidation("请求体不能为空")
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errRequestBodyTooLarge
		}
		return storage.ErrValidation("请求格式无效")
	}
	// 拒绝尾随 JSON（如 `{"a":1}{"b":2}`）：只接受单个顶层值。
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errRequestBodyTooLarge
		}
		return storage.ErrValidation("请求体包含多余数据")
	}
	return nil
}

var errRequestBodyTooLarge = errors.New("请求体超过大小限制")

// decodeJSONObject 在 decodeJSON 之上要求请求体是一个 JSON 对象（非 null）。
// JSON `null` 解进 map 会得到 nil map 且不报错；若继续走 PATCH 路径，
// storage 会把 nil fields 当成"全量替换为零值配置"，一次 null 请求就能把
// downloadDir/备用 Cookie/代理重置成默认值。这里直接拒绝。
func decodeJSONObject(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if err := decodeJSON(w, r, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, storage.ErrValidation("请求体必须是一个 JSON 对象")
	}
	return fields, nil
}

func parseBoolQuery(raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw == "1" || strings.EqualFold(raw, "true")
}

func parseOptionalBoolQuery(raw string) *bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	v := parseBoolQuery(raw)
	return &v
}

// parseDateRange parses optional YYYY-MM-DD bounds, returning [from, to+1day).
func parseDateRange(fromRaw, toRaw string) (time.Time, time.Time, error) {
	var fromDate, toDate time.Time
	if raw := strings.TrimSpace(fromRaw); raw != "" {
		date, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return time.Time{}, time.Time{}, storage.ErrValidation("无效的日期")
		}
		fromDate = date
	}
	if raw := strings.TrimSpace(toRaw); raw != "" {
		date, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return time.Time{}, time.Time{}, storage.ErrValidation("无效的日期")
		}
		toDate = date
	}
	if !fromDate.IsZero() && !toDate.IsZero() && fromDate.After(toDate) {
		return time.Time{}, time.Time{}, storage.ErrValidation("开始日期不能晚于结束日期")
	}
	if !toDate.IsZero() {
		toDate = toDate.AddDate(0, 0, 1)
	}
	return fromDate, toDate, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, err error) {
	if errors.Is(err, errRequestBodyTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "请求体超过 2 MiB 限制"})
		return
	}
	if errors.Is(err, storage.ErrJobQueueFull) {
		w.Header().Set("Retry-After", "60")
	}
	var uf *storage.UserFacingError
	if errors.As(err, &uf) {
		log.Printf("httpapi %d: %v", uf.Status, err)
		writeJSON(w, uf.Status, map[string]string{"error": uf.Message})
		return
	}
	var pathError *os.PathError
	var urlError *url.Error
	var databaseError interface{ Code() int }
	if errors.As(err, &pathError) || errors.As(err, &urlError) || errors.As(err, &databaseError) {
		status = http.StatusInternalServerError
	}
	if errors.Is(err, sql.ErrNoRows) {
		log.Printf("httpapi 404: %v", err)
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "记录不存在"})
		return
	}
	log.Printf("httpapi %d: %v", status, err)
	if status >= http.StatusInternalServerError {
		writeJSON(w, status, map[string]string{"error": "internal error"})
		return
	}
	// 4xx 多数来自端点内已构造好的面向用户消息（校验/格式/权限），直接返回。
	// 涉及内部错误的端点应先包装为 UserFacingError 或改用 5xx。
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func parseID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		// 不把 strconv 的原文回给客户端（"strconv.ParseInt: parsing ..."），
		// 对调用方来说只是 id 不合法。
		return 0, storage.ErrValidation("无效的 ID")
	}
	return id, nil
}

// parseLimit 解析 ?limit=，并就地收敛到 [1, max]。上限约束原本只存在于 storage
// 层，边界层把原始值（含负数、含 ?limit=-1 这种会被下游放大成上限的输入）直接
// 透传；由调用方显式声明自己的 max，让"limit 合法"这件事在入口就成立。
func parseLimit(r *http.Request, fallback int, max int) int {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return fallback
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit <= 0 {
		return fallback
	}
	if max > 0 && limit > max {
		return max
	}
	return limit
}

func parsePositiveInt(r *http.Request, key string, fallback int, min int, max int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func displayUserInput(input string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return "用户"
	}
	if strings.HasPrefix(input, "@") {
		return input
	}
	if _, err := strconv.ParseUint(input, 10, 64); err == nil {
		return input
	}
	return "@" + input
}

// localDirectoryAllowedRoots 返回本地目录选择器/配置校验允许的根：
// 家目录 + 库内下载目录 + 环境变量生效的下载目录。刻意不含进程工作目录：
// launchd、未配 WorkingDirectory 的 systemd 下 cwd 就是 "/"，会让沙箱整体失效。
//
// 第三个根是必须的：GET /api/config 返回的是 env 生效目录，前端保存时会把该值
// 原样回传；如果只拿库内目录当允许根，env 覆盖部署下任何保存都会 400，而且报错
// 文案还在建议用户"用 OPEN_XDOWNLOAD_DOWNLOAD_DIR"——用户其实已经照做了。
func localDirectoryAllowedRoots(cfg config.AppConfig) []string {
	roots := []string{}
	seen := map[string]bool{}
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return
		}
		abs = filepath.Clean(abs)
		if seen[abs] {
			return
		}
		seen[abs] = true
		roots = append(roots, abs)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		// 家目录作为"浏览根"始终允许（目录选择器默认就停在家目录）；它不会被当作
		// 下载/媒体沙箱根使用。但 HOME=/ 时不加入，否则全文件系统都可浏览。
		if !isFilesystemRoot(filepath.Clean(home)) {
			add(home)
		}
	}
	// 下载目录只有在能当沙箱用时才是允许根：env 把下载目录设成 `/` 时若也加进
	// 允许根，目录选择器就能浏览/创建任意路径，配置校验也会被"自证合法"绕过。
	addIfSafeDownloadRoot(add, cfg.DownloadDir)
	addIfSafeDownloadRoot(add, config.EffectiveDownloadDir(cfg))
	return roots
}

// addIfSafeDownloadRoot 只把能当沙箱根的目录加入允许根。
func addIfSafeDownloadRoot(add func(string), dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	if unsafeDownloadRoot(dir) {
		return
	}
	add(dir)
}

// unsafeDownloadRoot 报告 dir 是否不能作为下载/媒体沙箱根（文件系统根或家目录本身）。
//
// 比 config.ValidateDownloadRoot 更严格：后者只对候选路径做 EvalSymlinks、不解析
// home，于是当家目录路径本身含符号链接（macOS /tmp→/private/tmp、容器里
// /home→/mnt/home、或 HOME 指向符号链接）时，"家目录本身"会被漏判——那种情况下
// env 把下载目录设成家目录就能通过校验，媒体库沙箱根变成整个家目录。
// 这里调用 httpapi 自己两侧都解析的 isHomeDirectory，再叠加 config 的校验。
func unsafeDownloadRoot(dir string) bool {
	resolved, err := resolvePathForCheck(dir)
	if err != nil {
		return true
	}
	if isFilesystemRoot(resolved) || isResolvedHomeDirectory(resolved) {
		return true
	}
	return config.ValidateDownloadRoot(dir) != nil
}

// unsafeRootWarnings 让"下载目录不安全"的 warning 每个路径只打一次，
// 避免每次媒体请求都刷屏。
var unsafeRootWarnings sync.Map

// logUnsafeHistoricalDownloadRoot 对不安全的**历史**下载根只警告一次。
func logUnsafeHistoricalDownloadRoot(dir string) {
	if _, loaded := unsafeRootWarnings.LoadOrStore("history:"+dir, struct{}{}); loaded {
		return
	}
	log.Printf("[httpapi][WARNING] download_roots 中存在不可用作媒体沙箱的根（文件系统根或家目录本身）：%q；已忽略该根。", dir)
}

func logUnsafeCurrentDownloadRoot(dir string) {
	if _, loaded := unsafeRootWarnings.LoadOrStore(dir, struct{}{}); loaded {
		return
	}
	log.Printf("[httpapi][WARNING] 当前下载目录不可用作媒体库沙箱（文件系统根或家目录本身）：%q；已忽略该根，历史下载根仍然可用。请修正 OPEN_XDOWNLOAD_DOWNLOAD_DIR 或设置页中的下载目录。", dir)
}

// withinAllowedRoot 判断 path 的真实路径是否位于任一允许根之下（或等于该根）。
// 真实路径解析会跟随已有符号链接，避免通过允许目录中的 symlink 逃逸到根目录之外。
func withinAllowedRoot(path string, roots []string) bool {
	cleaned, err := resolvePathForCheck(path)
	if err != nil {
		return false
	}
	return withinAllowedRootResolved(cleaned, roots)
}

func withinAllowedRootResolved(cleaned string, roots []string) bool {
	for _, root := range roots {
		rootAbs, err := resolvePathForCheck(root)
		if err != nil {
			continue
		}
		if cleaned == rootAbs {
			return true
		}
		rel, err := filepath.Rel(rootAbs, cleaned)
		if err != nil {
			continue
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// resolvePathForCheck 解析 path 中已有部分的符号链接，并把尚不存在的尾部拼回去。
// 这样既能校验已有路径，也能在 MkdirAll 前校验待创建路径不会穿过指向允许根之外的 symlink。
func resolvePathForCheck(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	current := abs
	missing := make([]string, 0)
	for {
		if _, err := os.Lstat(current); err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			for index := len(missing) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, missing[index])
			}
			return filepath.Clean(resolved), nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("无法解析路径: %s", path)
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

func localDirectoryPath(value string, allowedRoots []string) (string, error) {
	if strings.TrimSpace(value) == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			value = home
		} else {
			value = "."
		}
	}
	path, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	if !withinAllowedRoot(path, allowedRoots) {
		return "", fmt.Errorf("不允许访问此目录（仅限家目录与下载目录范围）")
	}
	info, err := os.Stat(path)
	if err != nil {
		// 不存在的路径直接返回错误，避免把家目录路径泄露给探测不存在路径的调用方。
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s 不是目录", path)
	}
	return path, nil
}

// validateDownloadDir 校验待保存的下载目录：必须是绝对可解析路径，且位于允许根
// （家目录 / 工作目录 / 当前下载目录）之下。不创建目录——下载流程会按需创建。
func validateDownloadDir(value string, allowedRoots []string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fmt.Errorf("下载目录不能为空")
	}
	path, err := filepath.Abs(trimmed)
	if err != nil {
		return fmt.Errorf("下载目录无效: %w", err)
	}
	// 下载目录同时是媒体库的沙箱根：设成文件系统根或家目录本身，其下所有图片/视频都会
	// 变成可读的"媒体库文件"。当前下载目录保持不变是允许的。
	resolved, resolveErr := resolvePathForCheck(path)
	if isFilesystemRoot(path) || (resolveErr == nil && (isFilesystemRoot(resolved) || isResolvedHomeDirectory(resolved))) {
		return fmt.Errorf("下载目录不能是文件系统根目录或家目录本身，请选择其中的子目录")
	}
	if resolveErr != nil || !withinAllowedRootResolved(resolved, allowedRoots) {
		return fmt.Errorf("下载目录不允许：仅限家目录或当前下载目录范围内；" +
			"如需指向其他位置（例如外置磁盘），请用 OPEN_XDOWNLOAD_DOWNLOAD_DIR 环境变量启动")
	}
	return nil
}

func isFilesystemRoot(path string) bool {
	cleaned := filepath.Clean(path)
	return filepath.Dir(cleaned) == cleaned
}

func isResolvedHomeDirectory(resolved string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	resolvedHome, err := resolvePathForCheck(home)
	return err == nil && resolved == resolvedHome
}

func createLocalDirectoryPath(value string, allowedRoots []string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("目录路径不能为空")
	}
	path, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	// Resolve symlinks on the existing prefix of the path before creating
	// directories, then check the resolved path once. This prevents a symlink
	// inside the allowed root from redirecting MkdirAll to a location outside it.
	resolved, err := resolvePathForCheck(path)
	if err != nil {
		return "", err
	}
	if !withinAllowedRootResolved(resolved, allowedRoots) {
		return "", fmt.Errorf("不允许创建此位置的目录（仅限家目录与下载目录范围）")
	}
	if err := os.MkdirAll(resolved, 0o700); err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s 不是目录", resolved)
	}
	return resolved, nil
}
