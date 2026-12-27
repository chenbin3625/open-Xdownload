package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/metadata"
	"github.com/chenbin3625/open-Xdownload/internal/notify"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
	"github.com/chenbin3625/open-Xdownload/internal/xclient"
)

type Manager struct {
	store      *storage.Store
	parser     *parser.Service
	eventBus   *EventBus
	downloader *downloader.Downloader
	wake       chan struct{}
	once       sync.Once
	mu         sync.Mutex
	active     map[int64]context.CancelFunc
	activeDone map[int64]chan struct{}
	stopCancel context.CancelFunc
	runCtx     context.Context
	stopped    bool
	stopOnce   sync.Once
	stopDone   chan struct{}
	wg         sync.WaitGroup
	bgWG       sync.WaitGroup
	avatarSem  chan struct{}
	retryMu    sync.Mutex
	userMu     sync.Mutex
	userLocks  map[string]*keyLock
	mediaMu    sync.Mutex
	mediaLocks map[string]*keyLock
	metricsMu  sync.Mutex
	metrics    map[int64]jobMetrics
	// progressed 记录任务在本次执行中是否已持久化新进展（完成用户、新增成员或时间线页），
	// 由 metricsMu 保护。重排时据此清零累计推迟，避免持续推进的长任务被推迟上限判死。
	progressed     map[int64]bool
	xSourceMu      sync.Mutex
	xSourceKey     string
	xSourceGen     uint64
	cachedSource   xapi.Source
	xSourceFactory XSourceFactory
	// pendingTerminal / pendingRequeue 由 mu 保护，保存唯一执行槽退出时因 SQLite 锁冲突
	// 未能写入的终态或重排操作，等待锁释放后由 runOnce 优先补写。
	pendingTerminal *storage.Job
	pendingRequeue  *pendingJobRequeue
	// autoRetryMu 串行化自动重试任务的保留/取消，避免 CancelJob 写入 canceled 后
	// 调度器立即 ReserveAutomaticRetryJob 把同一行重置复活。
	autoRetryMu sync.Mutex
	// autoRetryPausedUntil：用户取消自动重试任务后的暂停窗口，避免 rollOnce 每 2s
	// 把它重建出来（尊重"取消"语义，直到下个调度周期/窗口结束）。
	autoRetryPausedUntil time.Time
	// lastAutoRetryCheck 限流自动重试任务的写事务频率（默认每 2s tick 一次
	// INSERT/UPDATE 会持续抢 SQLite 写锁，即使没有到期条目）。
	lastAutoRetryCheck time.Time
	// autoRetryFailedUntil 是自动重试任务本轮失败后的退避截止时间：任务行会被
	// ReserveAutomaticRetryJob 复用重置，没有这个窗口就会每 30s 重试一次失败任务。
	autoRetryFailedUntil time.Time
	// checkpointTasksMu 保护 checkpointTasksCache：任务快照只在任务表重建时变化，
	// 缓存命中时每次进度写入不必重新序列化整张表。
	checkpointTasksMu    sync.Mutex
	checkpointTasksCache checkpointTasksSnapshot
	// checkpointWriteMu 串行化检查点读改写；拆分执行时推文/媒体子任务会并发更新
	// 各自的 replay 状态与全局进度。
	checkpointWriteMu sync.Mutex
	notifier          *notify.Dispatcher
	// proxyPool 是代理池（internal/proxy.Manager）；nil 时回退到 cfg.ProxyURL（测试/未注入）。
	proxyPool ProxyPool
}

// ProxyPool 是任务层需要的代理选路能力（*proxy.Manager 实现）。
type ProxyPool interface {
	Select(purpose proxy.Purpose) (string, error)
	SelectMedia() (string, error)
}

type pendingJobRequeue struct {
	job         storage.Job
	retryAt     time.Time
	message     string
	deferBy     time.Duration
	rateLimited bool
	segment     bool
	// resetDefer 表示任务本次执行已有进展，重排时清零累计推迟。
	resetDefer bool
	// yieldDelay 只用于分段重排：排序键推后的时长，见 Store.RequeueJobSegment。
	yieldDelay time.Duration
}

// checkpointTasksSnapshot 记录已写入检查点的任务快照身份（切片首元素指针 + 长度）。
// 任务表在一个切片生命周期内不会原地修改，指针相同即可认为内容未变。
type checkpointTasksSnapshot struct {
	jobID  int64
	first  *archiveUserTask
	count  int
	loaded bool
}

const (
	// failedRecordRetention 失败推文/失败媒体记录的保留期；超过后由后台维护清理。
	failedRecordRetention = 180 * 24 * time.Hour
	// maintenanceInterval 后台维护执行间隔。
	maintenanceInterval = 12 * time.Hour
	// progressWriteInterval 归档进度写入的最小时隔，避免每个媒体一次 DB 写 + SSE
	// 发布造成写放大（P1）。终态与每用户完成仍即时写入。
	progressWriteInterval = 400 * time.Millisecond
	// staleTempFileAge 超过该年龄的下载临时文件视为崩溃残留，由后台维护清理。
	staleTempFileAge = time.Hour
	// failedScheduleRetryDelay 是到期计划领取失败后推迟重试的时长。
	failedScheduleRetryDelay = 10 * time.Minute
	// managerStopTimeout 关停时等待调度循环与活跃任务退出的最长时间。
	managerStopTimeout = 5 * time.Second
	// automaticRetryJobInput 是自动失败重试任务的固定 input 标记，单一来源在 storage。
	automaticRetryJobInput = storage.AutomaticFailedRetryInput
	// autoRetryJobRetention 是自动重试任务历史行的保留期（复用单行后仍需清理历史脏数据）。
	autoRetryJobRetention = 7 * 24 * time.Hour
	// autoRetryBackoffWindow 是自动重试任务失败后的退避窗口。
	autoRetryBackoffWindow = 10 * time.Minute
	// autoRetryCheckInterval 是自动重试任务的检查间隔：它每次检查都要开一个写事务
	// （INSERT…SELECT），2s tick 全量执行会与任务进度写争抢 SQLite 单写者。
	autoRetryCheckInterval = 30 * time.Second
	// autoRetryCancelPause 是"用户取消自动重试任务"后的暂停时长（一个调度周期量级）。
	autoRetryCancelPause = 10 * time.Minute
	// retryBatchLimit 是单个失败重试任务处理的条目上限。批量小会让每个批次都新建一个
	// 任务行（自动重试任务行随失败条目膨胀），恢复为 200 同时修正手动"全部重试"
	// 每次只处理 20 条的行为。
	retryBatchLimit = 200
	// 单个媒体 URL 自动重试失败达到上限后，后续归档跳过该 URL 的回源请求。
	// 手动"全部重试"（force）不受该上限影响。
	maxFailedTweetRetries = 12
	// persistentSkipReasonPrefix 是写入 unavailable_media 的"重试耗尽"原因前缀；
	// 归档时据此把这类跳过与 X 侧永久失效区分开。
	persistentSkipReasonPrefix = "连续重试"
)

var (
	// archiveSliceBudget 是列表/关注归档单次占用执行槽的时间预算：到达后在用户边界
	// 保存检查点并让出，让排队中的手动任务获得执行机会。这只是“切片”，不是降低
	// 总处理量——任务会以 pending 状态继续，直到全部用户完成。变量而非常量，便于
	// 用 0 预算测试分段恢复。
	archiveSliceBudget = 3 * time.Minute
	// retrySliceBudget 是失败推文重试单次占用执行槽的时间预算。每一项处理完都会
	// 更新/删除 failed_tweets 行，因此让出后可按原语义继续剩余条目。
	retrySliceBudget = 2 * time.Minute
	// maxRateLimitDefer 是单个任务因限流累计被推迟的时长上限。超过后不再无限期
	// 等待，任务明确失败并在错误里写明原因。
	maxRateLimitDefer = 6 * time.Hour
	// sqliteBusyRequeueDelay 是任务运行期间遇到外部 SQLite 锁冲突后的重排等待间隔。
	sqliteBusyRequeueDelay = 15 * time.Second
	// maxSQLiteBusyDefer 是单个任务因 SQLite 锁冲突累计推迟的上限，防止外部永久锁导致死循环。
	maxSQLiteBusyDefer = 10 * time.Minute
	// largeFollowingThreshold 与前端 LARGE_FOLLOWING_THRESHOLD 一致：关注数达到该值的
	// 关注归档每次分段让出后排到其他等待任务之后。
	largeFollowingThreshold = 200
	// largeFollowingYieldDelay 是大关注归档让出时排序键推后的时长，与定时任务的
	// 来源偏移同量级：手动任务和小任务先执行，大任务等够这段时间后仍会被领取。
	largeFollowingYieldDelay = 30 * time.Minute
	// maintenanceStartupDelay 延迟启动后的首次后台维护，避免刚重启恢复长任务时与 PRAGMA optimize / 清理抢 I/O。
	maintenanceStartupDelay = time.Minute
)

// errYieldExecution 表示长任务在安全边界主动归还执行槽（不是失败）。调用方应把
// 任务重新置为 pending，而不是写失败态。
var errYieldExecution = errors.New("task yielded execution slot")

func NewManager(store *storage.Store, parserService *parser.Service, eventBus *EventBus) *Manager {
	m := &Manager{
		store:      store,
		parser:     parserService,
		eventBus:   eventBus,
		downloader: downloader.New(),
		wake:       make(chan struct{}, 1),
		active:     make(map[int64]context.CancelFunc),
		activeDone: make(map[int64]chan struct{}),
		avatarSem:  make(chan struct{}, maxConcurrentAvatarFetches),
		userLocks:  make(map[string]*keyLock),
		mediaLocks: make(map[string]*keyLock),
		metrics:    make(map[int64]jobMetrics),
		progressed: make(map[int64]bool),
	}
	// NewManager 自身只装 legacy 工厂（不依赖 xscrape 包）；生产启动代码在默认
	// xscrape 模式下用 SetXSourceFactory 换成 xscrape 引擎。
	m.xSourceFactory = m.newLegacyXSource
	return m
}

// newLegacyXSource 是默认的 X 数据源工厂：从 x_accounts 读取账号，只保留 active 的，
// 主账号排第一位，构建 legacy 账号池。没有 active 账号时 legacy 退回 guest 推文抓取。
func (m *Manager) newLegacyXSource(ctx context.Context, cfg config.AppConfig) (xapi.Source, error) {
	var stored []storage.XAccount
	if m.store != nil {
		var err error
		if stored, err = m.store.ListXAccounts(ctx); err != nil {
			return nil, err
		}
	}
	return xclient.NewSourceFromAccounts(cfg, legacyXAccounts(stored), xclient.Options{AccountStore: m.store})
}

// legacyXAccounts 把账号表的行转换成 legacy 账号池的输入：只保留 active 账号，active 的
// 主账号排第一位，其余保持原顺序。额外 Cookie 格式损坏时忽略它们，账号照常使用。
func legacyXAccounts(stored []storage.XAccount) []xclient.Account {
	accounts := make([]xclient.Account, 0, len(stored))
	for _, account := range stored {
		if !account.Active {
			continue
		}
		extra, err := account.ExtraCookieMap()
		if err != nil {
			// 不记录 err：JSON 语法错误会带出原文里的字符。
			log.Printf("[jobs] 账号 %d 的额外 Cookie 格式损坏，已忽略", account.ID)
			extra = nil
		}
		converted := xclient.Account{
			ID:           account.ID,
			AuthToken:    account.AuthToken,
			CSRFToken:    account.CSRFToken,
			ExtraCookies: extra,
			UserAgent:    account.UserAgent,
			Proxy:        account.Proxy,
			Primary:      account.IsPrimary,
		}
		if converted.Primary {
			accounts = append([]xclient.Account{converted}, accounts...)
			continue
		}
		accounts = append(accounts, converted)
	}
	return accounts
}

func (m *Manager) Start(ctx context.Context) {
	m.once.Do(func() {
		runCtx, cancel := context.WithCancel(ctx)
		m.mu.Lock()
		if m.stopped {
			m.mu.Unlock()
			cancel()
			return
		}
		m.wg.Add(2)
		m.stopCancel = cancel
		m.runCtx = runCtx
		m.mu.Unlock()
		go func() {
			defer m.wg.Done()
			m.loop(runCtx)
		}()
		go func() {
			defer m.wg.Done()
			if maintenanceStartupDelay > 0 {
				timer := time.NewTimer(maintenanceStartupDelay)
				select {
				case <-runCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			ticker := time.NewTicker(maintenanceInterval)
			defer ticker.Stop()
			for {
				m.maybeMaintain(runCtx)
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	})
}

// Stop 取消调度循环及所有活跃任务，并在有界时间内等待它们退出。
// 返回 false 时仍有任务在退出，调用方不可关闭其数据库。
func (m *Manager) Stop() bool {
	m.mu.Lock()
	m.stopped = true
	stop := m.stopCancel
	m.mu.Unlock()
	if stop != nil {
		stop()
	}
	m.stopOnce.Do(func() {
		done := make(chan struct{})
		m.stopDone = done
		go func() {
			m.wg.Wait()
			m.bgWG.Wait()
			close(done)
		}()
	})
	select {
	case <-m.stopDone:
		m.flushPendingOnStop()
		return true
	case <-time.After(managerStopTimeout):
		m.mu.Lock()
		ids := make([]int64, 0, len(m.active))
		for id := range m.active {
			ids = append(ids, id)
		}
		m.mu.Unlock()
		log.Printf("manager.Stop: %d task(s) did not drain within %s: %v", len(ids), managerStopTimeout, ids)
		return false
	}
}

func (m *Manager) flushPendingOnStop() {
	if m.store == nil {
		return
	}
	m.mu.Lock()
	pending := m.pendingTerminal
	m.pendingTerminal = nil
	requeue := m.pendingRequeue
	m.pendingRequeue = nil
	m.mu.Unlock()
	if pending == nil && requeue == nil {
		return
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if pending != nil {
		if err := m.saveJob(flushCtx, *pending, false); err != nil {
			m.mu.Lock()
			if m.pendingTerminal == nil {
				saved := *pending
				m.pendingTerminal = &saved
			}
			m.mu.Unlock()
			log.Printf("stop flush terminal job %d: %v", pending.ID, err)
		}
	}
	if requeue != nil {
		if err := m.requeueOrDefer(flushCtx, *requeue); err != nil {
			m.mu.Lock()
			if m.pendingRequeue == nil {
				saved := *requeue
				m.pendingRequeue = &saved
			}
			m.mu.Unlock()
			log.Printf("stop flush requeue job %d: %v", requeue.job.ID, err)
		}
	}
}

func (m *Manager) avatarBaseContext(parentCtx context.Context) context.Context {
	m.mu.Lock()
	runCtx := m.runCtx
	m.mu.Unlock()
	if runCtx != nil {
		return runCtx
	}
	return context.WithoutCancel(parentCtx)
}

func (m *Manager) Notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) publish(event Event) {
	if m == nil || m.eventBus == nil {
		return
	}
	m.eventBus.Publish(event)
}

func (m *Manager) attachMeta(ctx context.Context, event *Event) {
	if m.store == nil || event == nil || m.eventBus == nil || !m.eventBus.HasSubscribers() {
		return
	}
	stats, count, err := m.store.DashboardMeta(ctx)
	if err != nil {
		return
	}
	event.Meta = storage.DashboardMetaView{Stats: stats, FailedTweetCount: count}
}

func (m *Manager) publishJob(ctx context.Context, typ string, job storage.Job) {
	if (job.HistoryCleared && job.Source == storage.JobSourceMediaLibrary) || m.eventBus == nil || !m.eventBus.HasSubscribers() {
		return
	}
	event := Event{Type: typ, JobID: job.ID, Payload: job}
	if typ == "job.created" || storage.IsTerminalJobStatus(job.Status) {
		m.attachMeta(ctx, &event)
	}
	m.publish(event)
}

func (m *Manager) publishJobsCreated(ctx context.Context, created []storage.Job) {
	if len(created) == 0 || m.eventBus == nil || !m.eventBus.HasSubscribers() {
		return
	}
	if len(created) == 1 {
		m.publishJob(ctx, "job.created", created[0])
		return
	}
	event := Event{Type: "jobs.created", Payload: created}
	m.attachMeta(ctx, &event)
	m.publish(event)
}

func (m *Manager) CancelJob(ctx context.Context, id int64) (storage.Job, error) {
	// 在 autoRetryMu 内完成取消与暂停判定，避免并发 ReserveAutomaticRetryJob 在
	// 取消提交与暂停窗口之间把自动重试任务行重置复活。
	m.autoRetryMu.Lock()
	defer m.autoRetryMu.Unlock()
	job, err := m.store.CancelJob(ctx, id)
	if err != nil {
		return storage.Job{}, err
	}
	if job.Status != storage.JobCanceled {
		return job, nil
	}
	if job.Kind == storage.JobKindFailedRetry && job.Input == automaticRetryJobInput {
		// 取消后调度器立刻重建会让"取消"形同虚设，并不断新增任务行。
		m.pauseAutomaticRetry()
	}
	m.clearCheckpointTasksCache(id)
	m.mu.Lock()
	cancel := m.active[id]
	m.mu.Unlock()
	if cancel != nil {
		// 立即发布 canceled 状态，避免 worker 卡在不可中断 IO 时前端一直显示旧状态；
		// worker 收尾时的终态保存会清理指标并幂等更新。
		m.publishJob(ctx, "job.updated", job)
		cancel()
		return job, nil
	}
	_ = m.store.DeleteJobCheckpoint(ctx, id)
	m.publishJob(ctx, "job.updated", job)
	m.logJobMetrics(job)
	return job, nil
}

func (m *Manager) DeleteJob(ctx context.Context, id int64) error {
	job, err := m.store.GetJob(ctx, id)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	} else if !storage.IsTerminalJobStatus(job.Status) {
		return storage.ErrJobActive
	}
	m.mu.Lock()
	done := m.activeDone[id]
	m.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(managerStopTimeout):
			return storage.ErrJobActive
		}
	}
	if err := m.store.DeleteJob(ctx, id); err != nil {
		return err
	}
	m.clearCheckpointTasksCache(id)
	return nil
}

func (m *Manager) RetryFailedTweetsNow(ctx context.Context) (storage.Job, error) {
	job, err := m.store.CreateJob(ctx, storage.JobKindFailedRetry, "failed-tweets", "失败推文重试")
	if err != nil {
		return storage.Job{}, err
	}
	m.Notify()
	m.publishJob(ctx, "job.created", job)
	return job, nil
}

func (m *Manager) RunArchiveScheduleNow(ctx context.Context, id int64) ([]storage.Job, error) {
	schedule, err := m.store.GetArchiveSchedule(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(schedule.LastJobIDs) > 0 {
		active, err := m.store.HasActiveJobs(ctx, schedule.LastJobIDs)
		if err != nil {
			return nil, err
		}
		if active {
			return nil, &storage.UserFacingError{Status: http.StatusConflict, Message: "该计划上次创建的任务仍在运行"}
		}
	}
	jobs, err := m.store.CreateJobsForArchiveSchedule(ctx, schedule, time.Now().UTC())
	if err != nil {
		if errors.Is(err, storage.ErrArchiveScheduleAlreadyClaimed) {
			return nil, &storage.UserFacingError{Status: http.StatusConflict, Message: "定时归档计划已被其他运行领取", Cause: err}
		}
		return nil, err
	}
	m.publishJobsCreated(ctx, jobs)
	m.publish(Event{Type: "archive_schedule.ran", Payload: map[string]any{"id": schedule.ID, "jobCount": len(jobs)}})
	m.Notify()
	return jobs, nil
}

func (m *Manager) loop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.runOnce(ctx)
		case <-m.wake:
			m.runOnce(ctx)
		}
	}
}

func (m *Manager) runOnce(ctx context.Context) {
	defer func() {
		if value := recover(); value != nil {
			log.Printf("scheduler panic: %v\n%s", value, debug.Stack())
		}
	}()
	// 先补写上次退出遗留的终态/重排：它们不依赖本轮配置与调度领取，且补写使用
	// 独立超时上下文，即使 runCtx 已因停机取消也必须落库或回填。
	if m.flushPendingOnce(ctx) {
		return
	}
	m.enqueueDueArchiveSchedules(ctx)

	cfg, err := m.store.GetConfig(ctx)
	if err != nil {
		log.Printf("scheduler config: %v", err)
		return
	}
	createdAutoRetry := false
	if cfg.AutoRetryFailed {
		createdAutoRetry = m.reserveAutomaticRetryIfDue(ctx)
	}
	available := m.availableSlots(cfg.MaxConcurrency)
	if available <= 0 {
		return
	}
	if !createdAutoRetry {
		// 隐藏的媒体库任务（history_cleared=1, source=media_library）不计入
		// DashboardMeta.Active，但仍是可领取任务；只看 Active 会让它们永久饥饿。
		if claimable, checkErr := m.store.HasClaimablePendingJobs(ctx); checkErr == nil && !claimable {
			return
		}
	}
	jobs, err := m.store.ClaimPendingJobs(ctx, available)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("claim pending jobs: %v", err)
		}
		return
	}
	for _, job := range jobs {
		m.startJob(ctx, job)
	}
}

// flushPendingOnce 弹出并补写上一次执行槽退出时因锁冲突/取消未能写入的终态或重排。
// 返回 true 表示本轮已处理 pending 项。底层写入使用独立超时上下文，不继承调度循环
// 可被 Stop/取消的 parentCtx；失败时回填原字段，避免优雅停机丢失终态或退避时间。
func (m *Manager) flushPendingOnce(parentCtx context.Context) bool {
	m.mu.Lock()
	pending := m.pendingTerminal
	var requeue *pendingJobRequeue
	if pending != nil {
		m.pendingTerminal = nil
	} else {
		requeue = m.pendingRequeue
		m.pendingRequeue = nil
	}
	m.mu.Unlock()
	if pending == nil && requeue == nil {
		return false
	}
	if pending != nil {
		flushCtx, cancelFlush := context.WithTimeout(context.Background(), 3*time.Second)
		err := m.saveJob(flushCtx, *pending, false)
		cancelFlush()
		if err != nil {
			m.mu.Lock()
			if m.pendingTerminal == nil {
				saved := *pending
				m.pendingTerminal = &saved
			}
			m.mu.Unlock()
			log.Printf("flush pending terminal job %d: %v", pending.ID, err)
			return true
		}
		m.mu.Lock()
		flushed := m.pendingTerminal == nil
		m.mu.Unlock()
		if flushed {
			m.Notify()
		}
		return true
	}
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 3*time.Second)
	err := m.requeueOrDefer(flushCtx, *requeue)
	cancelFlush()
	if err != nil {
		if parentCtx.Err() != nil || storage.IsSQLiteBusyError(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			m.mu.Lock()
			if m.pendingRequeue == nil {
				saved := *requeue
				m.pendingRequeue = &saved
			}
			m.mu.Unlock()
			log.Printf("refill pending requeue job %d: %v", requeue.job.ID, err)
			return true
		}
		if parentCtx.Err() == nil {
			m.fail(parentCtx, requeue.job, "", fmt.Errorf("任务重新入队失败: %w", err))
		}
	}
	m.mu.Lock()
	flushed := m.pendingRequeue == nil
	m.mu.Unlock()
	if flushed {
		m.Notify()
	}
	return true
}

func (m *Manager) enqueueDueArchiveSchedules(ctx context.Context) {
	now := time.Now().UTC()
	schedules, err := m.store.ListDueArchiveSchedules(ctx, now, 10)
	if err != nil {
		log.Printf("list due archive schedules: %v", err)
		return
	}
	createdAny := false
	for _, schedule := range schedules {
		if len(schedule.LastJobIDs) > 0 {
			active, err := m.store.HasActiveJobs(ctx, schedule.LastJobIDs)
			if err != nil {
				continue
			}
			if active {
				next := now.Add(1 * time.Minute)
				if _, err := m.store.RescheduleArchiveSchedule(ctx, schedule.ID, next); err == nil {
					m.publish(Event{Type: "archive_schedule.updated", Payload: map[string]any{"id": schedule.ID, "nextRunAt": next}})
				}
				continue
			}
		}
		jobs, err := m.store.CreateScheduledArchiveJobs(ctx, schedule, now)
		if err != nil {
			if errors.Is(err, storage.ErrArchiveScheduleAlreadyClaimed) || ctx.Err() != nil {
				continue
			}
			// 领取失败（计划数据已不合法、DB 错误等）时必须推后：否则每个 tick 都会重试，
			// 且它的 next_run_at 最早，会一直占住 ListDueArchiveSchedules 的名额。
			log.Printf("archive schedule %d: create jobs: %v", schedule.ID, err)
			next := now.Add(failedScheduleRetryDelay)
			if _, err := m.store.RescheduleArchiveSchedule(ctx, schedule.ID, next); err == nil {
				m.publish(Event{Type: "archive_schedule.updated", Payload: map[string]any{"id": schedule.ID, "nextRunAt": next}})
			}
			continue
		}
		if len(jobs) == 0 {
			continue
		}
		createdAny = true
		m.publishJobsCreated(ctx, jobs)
		m.publish(Event{Type: "archive_schedule.ran", Payload: map[string]any{"id": schedule.ID, "jobCount": len(jobs)}})
		m.emitNotification(notify.Event{
			Type:     "schedule.ran",
			Title:    fmt.Sprintf("定时计划已触发：%s", schedule.Name),
			Message:  fmt.Sprintf("已入队 %d 个归档任务", len(jobs)),
			Severity: "info",
			Data:     map[string]any{"scheduleId": schedule.ID, "jobCount": len(jobs)},
		})
	}
	if createdAny {
		m.Notify()
	}
}

// shouldCheckAutomaticRetry 决定本轮调度是否尝试创建自动重试任务：既做频率限流
// （避免每 2s 一次空写事务），也尊重用户取消（暂停窗口内不再重建）。
func (m *Manager) shouldCheckAutomaticRetry() bool {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	// 补写完成前不能复用原任务行，否则旧终态或待重排状态可能被覆盖。
	if m.pendingTerminal != nil || m.pendingRequeue != nil {
		return false
	}
	if now.Before(m.autoRetryPausedUntil) || now.Before(m.autoRetryFailedUntil) {
		return false
	}
	if now.Sub(m.lastAutoRetryCheck) < autoRetryCheckInterval {
		return false
	}
	m.lastAutoRetryCheck = now
	return true
}

// reserveAutomaticRetryIfDue 在 autoRetryMu 内完成检查与保留，确保与 CancelJob
// 的“取消 + 暂停”互斥：要么取消先生效，要么新保留的任务随后被取消。
func (m *Manager) reserveAutomaticRetryIfDue(ctx context.Context) bool {
	m.autoRetryMu.Lock()
	defer m.autoRetryMu.Unlock()
	if !m.shouldCheckAutomaticRetry() {
		return false
	}
	due, err := m.store.ListFailedTweetsForRetry(ctx, 1, false)
	if err != nil {
		log.Printf("check failed retries: %v", err)
		return false
	}
	if len(due) == 0 {
		return false
	}
	// Reserve 复用同一条自动重试任务行（终态行重置为 pending），避免每批重试都
	// 新建 jobs 行导致任务中心/dashboard 被历史行刷屏。
	job, err := m.store.ReserveAutomaticRetryJob(ctx)
	if err != nil {
		log.Printf("schedule failed retry: %v", err)
		return false
	}
	if job == nil {
		return false
	}
	m.publishJob(ctx, "job.created", *job)
	return true
}

// pauseAutomaticRetry 在用户取消自动重试任务后开启暂停窗口；调用方已确认任务类型。
func (m *Manager) pauseAutomaticRetry() {
	m.mu.Lock()
	m.autoRetryPausedUntil = time.Now().Add(autoRetryCancelPause)
	m.mu.Unlock()
}

// availableSlots 返回当前可领取的任务数。串行（并发=1）是**产品决策**：同一份媒体被
// 并发归档会各自落盘产生 "(1)" 副本，且 SQLite 也只有一个写者。配置项
// MaxConcurrency 仅为 API/DB 兼容而保留，不参与调度计算——修改它不会提升并发。
func (m *Manager) availableSlots(_ int) int {
	const limit = 1
	m.mu.Lock()
	defer m.mu.Unlock()
	return limit - len(m.active)
}

// maybeMaintain 周期性执行后台维护（M7）：清理超过保留期的失败推文/失败媒体记录，
// 防止 failed_tweets / failed_media 无界增长。downloads 历史保留。
func (m *Manager) maybeMaintain(ctx context.Context) {
	defer func() {
		if value := recover(); value != nil {
			log.Printf("maintenance panic: %v\n%s", value, debug.Stack())
		}
	}()
	now := time.Now()
	if pruned, err := m.store.PruneFailedRecords(ctx, now.Add(-failedRecordRetention)); err != nil {
		log.Printf("prune stale failed records: %v", err)
	} else if pruned > 0 {
		log.Printf("pruned %d stale failed records", pruned)
	}
	// 自动重试任务行已被复用为单行，但历史版本/异常路径可能留下旧行，定期清掉。
	if pruned, err := m.store.PruneAutomaticRetryJobs(ctx, now.Add(-autoRetryJobRetention)); err != nil {
		log.Printf("prune automatic retry jobs: %v", err)
	} else if pruned > 0 {
		log.Printf("pruned %d stale automatic retry job rows", pruned)
	}
	// 定期清理超过 180 天的账号每日统计记录，防止 x_account_stats 表无限累积。
	if pruned, err := m.store.PruneXAccountStats(ctx, now.UTC().AddDate(0, 0, -180).Format("2006-01-02")); err != nil {
		log.Printf("prune x account stats: %v", err)
	} else if pruned > 0 {
		log.Printf("pruned %d stale x account stat rows", pruned)
	}
	// 进程在下载/海报写入中途被杀时 .part 临时文件会永久残留（大视频可达数百 MB）。
	roots := make(map[string]struct{})
	if cfg, err := m.store.GetConfig(ctx); err == nil && strings.TrimSpace(cfg.DownloadDir) != "" {
		roots[filepath.Clean(cfg.DownloadDir)] = struct{}{}
	}
	if doc, err := m.store.GetStorageDocument(ctx); err == nil {
		for _, target := range doc.Targets {
			if target.Type != "s3" && strings.TrimSpace(target.Root) != "" {
				roots[filepath.Clean(target.Root)] = struct{}{}
			}
		}
	}
	for root := range roots {
		if removed, err := downloader.RemoveStaleTempFiles(ctx, root, staleTempFileAge); err != nil && ctx.Err() == nil {
			log.Printf("remove stale temp files in %s: %v", root, err)
		} else if removed > 0 {
			log.Printf("removed %d stale temp files in %s", removed, root)
		}
	}
	if err := m.store.Optimize(ctx); err != nil && ctx.Err() == nil {
		log.Printf("sqlite PRAGMA optimize: %v", err)
	}
}

func (m *Manager) startJob(parent context.Context, job storage.Job) {
	// 账号池全部限流时立即把任务交还调度器（见 xapi.RateLimitedError），
	// 避免唯一执行槽在限流窗口里空等约 15 分钟。
	parent = xapi.WithYieldToScheduler(parent)
	jobCtx, cancel := context.WithCancel(parent)
	m.mu.Lock()
	if m.stopped || parent.Err() != nil {
		m.mu.Unlock()
		cancel()
		return
	}
	if _, exists := m.active[job.ID]; exists {
		m.mu.Unlock()
		cancel()
		return
	}
	done := make(chan struct{})
	m.active[job.ID] = cancel
	m.metricsMu.Lock()
	delete(m.progressed, job.ID)
	m.metricsMu.Unlock()
	m.activeDone[job.ID] = done
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer cancel()
		defer m.finishJob(job.ID)
		// 处理不可信外部数据（推文/远端响应）时第三方库可能 panic；recover 防止
		// 单个坏 payload 崩溃整个进程并把任务留在 resolving/downloading。
		defer func() {
			if r := recover(); r != nil {
				log.Printf("panic in job %d: %v\n%s", job.ID, r, debug.Stack())
				m.fail(context.Background(), job, "", fmt.Errorf("internal panic: %v", r))
			}
		}()
		m.process(jobCtx, context.Background(), job)
	}()
}

func (m *Manager) finishJob(id int64) {
	// 进展标记只在本次执行内有效；重排时已写入 resetDefer。
	m.metricsMu.Lock()
	delete(m.progressed, id)
	m.metricsMu.Unlock()
	m.mu.Lock()
	delete(m.active, id)
	done := m.activeDone[id]
	delete(m.activeDone, id)
	if done != nil {
		close(done)
	}
	m.mu.Unlock()
	m.Notify()
}

// archiveTarget 只解析以单个账户为输入的任务。列表 ID、搜索词和当前登录账号不参与匹配。
func archiveTarget(job storage.Job) (xapi.User, bool) {
	input := strings.TrimSpace(job.Input)
	switch job.Kind {
	case storage.JobKindUser, storage.JobKindFollowing:
	case storage.JobKindLikes:
		if strings.EqualFold(input, "self") {
			return xapi.User{}, false
		}
	default:
		return xapi.User{}, false
	}
	input = strings.TrimSpace(strings.TrimPrefix(input, "@"))
	if _, err := strconv.ParseUint(input, 10, 64); err == nil {
		return xapi.User{ID: input}, true
	}
	return xapi.User{ScreenName: input}, input != ""
}

// 查询前按输入匹配，资料解析后再按完整身份检查，避免换用 ID 或用户名时重复翻页。
func (m *Manager) skipSuspendedTarget(ctx context.Context, job storage.Job, target xapi.User) bool {
	suspended, err := m.store.IsTargetSuspended(ctx, target.ID, target.ScreenName)
	if err != nil {
		m.fail(ctx, job, "", err)
		return true
	}
	if suspended {
		job.TargetStatus = "suspended"
		m.completeArchive(ctx, job, archiveStats{SkippedUsers: 1})
	}
	return suspended
}

func (m *Manager) process(ctx context.Context, saveCtx context.Context, job storage.Job) {
	if m.jobCanceled(ctx, saveCtx, job.ID) {
		m.handleInterrupt(ctx, saveCtx, job)
		return
	}
	m.save(saveCtx, job)
	if target, ok := archiveTarget(job); ok && m.skipSuspendedTarget(saveCtx, job, target) {
		return
	}
	if _, err := m.store.FreezeJobStorage(saveCtx, job.ID); err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}

	switch job.Kind {
	case storage.JobKindTweetLink:
		m.processTweetLink(ctx, saveCtx, job)
	case storage.JobKindMediaURL:
		tweetID := ""
		if job.Source == storage.JobSourceMediaLibrary {
			tweetID = job.TargetStatus
		}
		m.processMediaURL(ctx, saveCtx, job, job.Input, tweetID)
	case storage.JobKindUser:
		m.processUser(ctx, saveCtx, job)
	case storage.JobKindList:
		m.processList(ctx, saveCtx, job)
	case storage.JobKindFollowing:
		m.processFollowing(ctx, saveCtx, job)
	case storage.JobKindBookmarks:
		m.processBookmarks(ctx, saveCtx, job)
	case storage.JobKindLikes:
		m.processLikes(ctx, saveCtx, job)
	case storage.JobKindThread:
		m.processThread(ctx, saveCtx, job)
	case storage.JobKindSearch:
		m.processSearch(ctx, saveCtx, job)
	case storage.JobKindFailedRetry:
		m.processFailedRetry(ctx, saveCtx, job)
	case storage.JobKindAssetMigration:
		m.processAssetMigration(ctx, saveCtx, job)
	default:
		job.Status = storage.JobFailed
		job.Progress = 1
		job.Message = "当前任务类型还在迁移中"
		job.Error = fmt.Sprintf("unsupported job kind: %s", job.Kind)
		m.save(saveCtx, job)
	}
}

func (m *Manager) processTweetLink(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, err := m.store.GetConfig(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	job.ArchiveMode = job.ArchiveMode.Normalized()
	parseOpts := parserOptionsFromConfig(cfg)
	var tweet parser.TweetData
	_, tweetID, extractErr := parser.ExtractTweetURL(job.Input)
	if extractErr != nil {
		m.fail(saveCtx, job, "", extractErr)
		return
	}
	var archived storage.ArchivedTweet
	archiveErr := sql.ErrNoRows
	if job.ArchiveMode == storage.ArchiveMedia {
		archived, archiveErr = m.store.GetTweet(saveCtx, tweetID)
		// Signed video URLs expire. Refresh the payload for every media retry;
		// fall back to public FxTwitter and then authenticated GraphQL when public
		// syndication fails or returns no downloadable media (e.g. protected/NSFW
		// tweets), and retain the archived copy only when all refresh paths fail.
		syndicationCfg, proxyErr := m.resolveAPIProxy(cfg)
		if proxyErr != nil {
			err = proxyErr
		} else {
			tweet, err = m.parser.ParseTweetLinkWithClient(ctx, job.Input, httpx.Client(syndicationCfg.ProxyURL, 20*time.Second), parseOpts)
		}
		if isCancellation(ctx, err) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		if (err != nil || downloadableMediaCount(tweet) == 0) && tweetID != "" {
			if fallback, fxErr := m.FetchTweetWithFxTwitter(ctx, cfg, tweetID, parseOpts); fxErr == nil && downloadableMediaCount(fallback) > 0 {
				if err != nil || downloadableMediaCount(fallback) > downloadableMediaCount(tweet) {
					tweet, err = fallback, nil
				}
			} else if isCancellation(ctx, fxErr) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
		}
		if (err != nil || downloadableMediaCount(tweet) == 0) && tweetID != "" {
			if fallback, fbErr := m.FetchTweetWithAuth(ctx, cfg, tweetID, parseOpts); fbErr == nil {
				if err != nil || downloadableMediaCount(fallback) > downloadableMediaCount(tweet) {
					tweet, err = fallback, nil
				}
			} else if isCancellation(ctx, fbErr) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			} else if _, limited := xapi.RateLimitRetryAt(fbErr); limited {
				err = fbErr
			}
		}
		if archiveErr == nil {
			if err == nil && downloadableMediaCount(tweet) > 0 {
				archived.Media = mergeRefreshedMedia(archived.Media, tweet.Media)
			}
			tweet, err = archived.TweetData, nil
		}
	} else {
		options := parseOpts
		options.RequireRelated = true
		if source, sourceErr := m.XSource(ctx, cfg); sourceErr != nil {
			err = sourceErr
		} else {
			tweet, err = source.FetchTweet(ctx, tweetID, options)
		}
		if err != nil && !isCancellation(ctx, err) {
			if fallback, fxErr := m.FetchTweetWithFxTwitter(ctx, cfg, tweetID, options); fxErr == nil {
				tweet, err = fallback, nil
			}
		}
	}
	if err != nil {
		if isCancellation(ctx, err) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		m.fail(saveCtx, job, "", err)
		return
	}
	if job.ArchiveMode.IncludesTweets() {
		status := "pending"
		if job.ArchiveMode == storage.ArchiveTweets || len(tweet.Media) == 0 {
			status = "not_requested"
		}
		if err := m.store.ArchiveTweet(saveCtx, job.ID, tweet, status); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
		if job.ArchiveMode == storage.ArchiveTweets || len(tweet.Media) == 0 {
			job.Status = storage.JobCompleted
			job.Progress = 1
			job.Message = "推文正文已归档"
			job.Error = ""
			m.save(saveCtx, job)
			return
		}
	} else {
		mediaStatus := "pending"
		if len(tweet.Media) == 0 {
			mediaStatus = "not_requested"
		}
		if err := m.store.ArchiveTweetMediaOnly(saveCtx, job.ID, tweet, mediaStatus); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
	}
	if err := m.store.RememberMediaContext(saveCtx, tweet); err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	if downloadableMediaCount(tweet) == 0 {
		// 包括"只有缩略图、没有 mp4 变体的视频"：不能报下载完成，否则用户以为已存档。
		job.Status = storage.JobFailed
		job.Progress = 1
		job.Message = "链接已识别，但还没有解析到媒体 URL"
		job.Error = "这条推文没有可下载媒体"
		if err := m.store.SetTweetMediaResult(saveCtx, job.ID, tweet.ID, "failed", job.Error); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
		m.save(saveCtx, job)
		return
	}
	downloaded, unavailable, unresolved, filtered := 0, 0, 0, 0
	manualRetry := archiveErr == nil && isManualMediaRetry(job)
	var retryErrors []error
	lastProgressSave := time.Time{}
	for index, media := range tweet.Media {
		if ctx.Err() != nil {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		mediaURL := bestMediaURL(media)
		if mediaURL == "" {
			unresolved++
			continue
		}
		job.Status = storage.JobDownloading
		job.Progress = 0.2 + 0.7*float64(index)/float64(len(tweet.Media))
		job.Message = fmt.Sprintf("正在下载 %d/%d", index+1, len(tweet.Media))
		job.Error = ""
		if lastProgressSave.IsZero() || time.Since(lastProgressSave) >= progressWriteInterval {
			lastProgressSave = time.Now()
			m.save(saveCtx, job)
		}
		result, err := m.downloadMedia(ctx, saveCtx, job, cfg, mediaURL, tweet.ID, "", tweetFilename(cfg, tweet, index), media.Type == parser.MediaPhoto, tweet.CreatedAt, media.PreviewURL)
		if err != nil {
			if isCancellation(ctx, err) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			var databaseError interface{ Code() int }
			if manualRetry && !isFatalMediaError(err) && !errors.As(err, &databaseError) {
				if _, recordErr := m.store.CreateFailedMedia(saveCtx, storage.FailedMedia{JobID: job.ID, MediaURL: mediaURL, Error: err.Error()}); recordErr != nil {
					m.fail(saveCtx, job, "", recordErr)
					return
				}
				retryErrors = append(retryErrors, fmt.Errorf("媒体 %d: %w", index+1, err))
				continue
			}
			failStatus := "failed"
			if downloaded > 0 {
				failStatus = "partial"
			}
			_ = m.store.SetTweetMediaResult(saveCtx, job.ID, tweet.ID, failStatus, err.Error())
			m.fail(saveCtx, job, mediaURL, err)
			return
		}
		if result.filtered {
			filtered++
		} else if result.unavailable {
			unavailable++
		} else {
			downloaded++
		}
		if err := m.store.LinkRelatedTweetMedia(saveCtx, job.ID, tweet, media); err != nil {
			m.fail(saveCtx, job, mediaURL, err)
			return
		}
	}
	if ctx.Err() != nil {
		m.handleInterrupt(ctx, saveCtx, job)
		return
	}
	job.Status = storage.JobCompleted
	job.Progress = 1
	job.Message = "下载完成"
	if unavailable > 0 {
		job.Message = fmt.Sprintf("下载完成：永久不可用 %d 个，已跳过", unavailable)
	}
	if filtered > 0 {
		if downloaded == 0 && unavailable == 0 {
			job.Message = fmt.Sprintf("媒体均小于最小大小限制，已跳过 %d 个", filtered)
		} else {
			job.Message = fmt.Sprintf("下载完成：已按大小过滤 %d 个", filtered)
		}
	}
	job.Error = ""
	failedDownloads := len(retryErrors)
	if unresolved > 0 {
		retryErrors = append(retryErrors, fmt.Errorf("%d 个媒体未解析到下载地址", unresolved))
	}
	mediaErr := errors.Join(retryErrors...)
	if mediaErr != nil {
		job.Status = storage.JobCompletedWithErrors
		job.Error = mediaErr.Error()
		job.Message = "下载部分完成：" + job.Error
	}
	mediaStatus := "completed"
	if filtered > 0 && downloaded == 0 && unavailable == 0 && mediaErr == nil {
		mediaStatus = "not_requested"
	} else if mediaErr != nil || unavailable > 0 || filtered > 0 {
		mediaStatus = "partial"
		if downloaded == 0 {
			mediaStatus = "failed"
		}
	}
	if err := m.store.SetTweetMediaResult(saveCtx, job.ID, tweet.ID, mediaStatus, job.Error); err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	if failedDownloads > 0 && downloaded == 0 {
		m.fail(saveCtx, job, "", mediaErr)
		return
	}
	if mediaStatus == "completed" {
		if err := m.store.DeleteFailedTweetsByTweetID(saveCtx, tweet.ID); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
	}
	m.save(saveCtx, job)
}

// singleURLFilenameHint derives a filename hint from the media URL's last path
// segment so distinct single-URL downloads get distinct filenames instead of
// all colliding on "media" (which silently dropped the second distinct media
// as a "duplicate"). Falls back to "media" when the URL has no usable basename.
func singleURLFilenameHint(mediaURL string) string {
	if u, err := url.Parse(mediaURL); err == nil && u.Path != "" {
		if base := path.Base(u.Path); base != "" && base != "/" && base != "." {
			return base
		}
	}
	return "media"
}

func (m *Manager) processMediaURL(ctx context.Context, saveCtx context.Context, job storage.Job, mediaURL string, tweetID string) {
	job.Status = storage.JobDownloading
	job.Progress = 0.25
	job.Message = "正在下载媒体"
	job.Error = ""
	m.save(saveCtx, job)
	result, err := m.download(ctx, saveCtx, job, mediaURL, tweetID, singleURLFilenameHint(mediaURL))
	if err != nil {
		if isCancellation(ctx, err) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		m.fail(saveCtx, job, mediaURL, err)
		return
	}
	if ctx.Err() != nil {
		m.handleInterrupt(ctx, saveCtx, job)
		return
	}
	job.Status = storage.JobCompleted
	job.Progress = 1
	job.Message = "下载完成"
	if result.unavailable {
		job.Message = "媒体永久不可用，已跳过"
	}
	job.Error = ""
	m.save(saveCtx, job)
}

func (m *Manager) processUser(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, pool, err := m.xPool(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	var user xapi.User
	if cp, ok, cpErr := m.loadArchiveCheckpointProgress(saveCtx, job.ID); cpErr != nil {
		m.fail(saveCtx, job, "", cpErr)
		return
	} else if ok && cp.TargetUser != nil && cp.TargetUser.ID != "" {
		user = *cp.TargetUser
	} else {
		user, err = pool.GetUserByInput(ctx, job.Input)
		if err != nil {
			if isCancellation(ctx, err) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			m.failTarget(saveCtx, job, xapi.User{}, err)
			return
		}
		resolved := user
		_ = m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(target *archiveCheckpoint) {
			target.TargetUser = &resolved
		})
	}
	job.TargetStatus = "available"
	stats, err := m.archiveUsers(ctx, saveCtx, job, cfg, pool, []xapi.User{user}, nil, 0.12, 0.94)
	if err != nil {
		if errors.Is(err, errYieldExecution) {
			m.yieldJob(saveCtx, job, singleArchiveCount(job.ArchiveMode, stats)+"，稍后继续")
			return
		}
		if isCancellation(ctx, err) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		m.fail(saveCtx, job, "", err)
		return
	}
	if ctx.Err() != nil {
		m.handleInterrupt(ctx, saveCtx, job)
		return
	}
	m.completeArchive(saveCtx, job, stats)
}

// failRetryJob 处理失败重试任务的失败：自动重试任务额外开启退避窗口（任务行会被
// Reserve 复用到下一次，没有窗口会每 30s 重试一次必然失败的任务）。
func (m *Manager) failRetryJob(ctx context.Context, job storage.Job, err error) {
	// 限流有明确的恢复时间，交给 fail() 重新入队即可，不应再叠加 10 分钟的
	// “自动重试失败”暂停窗口（那会让已经可恢复的任务多等一轮）。
	if retryAt, ok := xapi.RateLimitRetryAt(err); ok {
		pacing := xapi.IsPacingRateLimit(err)
		daily := xapi.IsDailyBudgetRateLimit(err)
		if (pacing || daily || !m.rateLimitDeferExceeded(job, retryAt)) && m.requeueForRateLimit(ctx, job, retryAt, pacing, daily) {
			return
		}
	}
	if job.Kind == storage.JobKindFailedRetry && job.Input == automaticRetryJobInput {
		m.mu.Lock()
		m.autoRetryFailedUntil = time.Now().Add(autoRetryBackoffWindow)
		m.mu.Unlock()
	}
	m.fail(ctx, job, "", err)
}

func (m *Manager) processFailedRetry(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, err := m.store.GetConfig(saveCtx)
	if err != nil {
		m.failRetryJob(saveCtx, job, err)
		return
	}
	job.Status = storage.JobDownloading
	job.Progress = 0.2
	job.Message = "正在重试失败推文"
	job.Error = ""
	m.save(saveCtx, job)
	retried, err := m.retryFailedTweets(ctx, saveCtx, job, cfg, job.Input != automaticRetryJobInput)
	if ctx.Err() != nil {
		m.handleInterrupt(ctx, saveCtx, job)
		return
	}
	if errors.Is(err, errYieldExecution) {
		m.yieldJob(saveCtx, job, fmt.Sprintf("已重试 %d 条，分段继续处理剩余失败推文", retried))
		return
	}
	if err != nil {
		m.failRetryJob(saveCtx, job, err)
		return
	}
	remaining, err := m.store.CountFailedTweets(saveCtx)
	if err != nil {
		m.failRetryJob(saveCtx, job, err)
		return
	}
	// 自动重试是后台维护行为：remaining 里包含仍在退避期/其它任务的条目，把每一批都
	// 记成 completed_with_errors 会让 dashboard 的 failed 计数单调增长。因此自动重试
	// 任务始终 completed；手动触发的重试任务仍保留 completed_with_errors 语义。
	if remaining > 0 && job.Input != automaticRetryJobInput {
		job.Status = storage.JobCompletedWithErrors
	} else {
		job.Status = storage.JobCompleted
	}
	job.Progress = 1
	job.Message = fmt.Sprintf("失败推文重试完成：成功 %d，剩余 %d", retried, remaining)
	job.Error = ""
	m.save(saveCtx, job)
}

func (m *Manager) processList(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, pool, err := m.xPool(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	cp, cpOK, checkpointErr := m.loadArchiveCheckpoint(saveCtx, job.ID)
	if checkpointErr != nil {
		m.fail(saveCtx, job, "", checkpointErr)
		return
	}
	var list xapi.List
	if cpOK && cp.TargetList != nil && cp.TargetList.ID != "" {
		list = *cp.TargetList
		if list.ViewerKey == "" {
			list.ViewerKey = cp.TargetListViewerKey
		}
	} else {
		list, err = pool.GetListByID(ctx, strings.TrimSpace(job.Input))
		if err != nil {
			if isCancellation(ctx, err) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			m.fail(saveCtx, job, "", err)
			return
		}
		if _, err := m.store.UpsertList(saveCtx, storage.List{ID: list.ID, Name: list.Name, OwnerUserID: list.Creator.ID}); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
		resolved := list
		viewerKey := list.ViewerKey
		_ = m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(target *archiveCheckpoint) {
			target.TargetList = &resolved
			target.TargetListViewerKey = viewerKey
		})
	}
	listEntity, err := m.ensureListEntity(saveCtx, cfg, "lists", list.ID, fmt.Sprintf("%s(%s)", list.Name, list.ID))
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	var members []xapi.User
	if cpOK && len(cp.Tasks) > 0 {
		// 上次切片已把成员快照写入检查点：不要重新拉取成员列表（大列表可能翻很多页）。
		job.Message = "从检查点继续归档"
		job.Progress = 0.18
		m.save(saveCtx, job)
	} else {
		job.Message = "正在获取列表成员"
		job.Progress = 0.12
		m.save(saveCtx, job)
		members, err = m.collectArchiveMembersWithRecheck(ctx, saveCtx, job, pool.RecheckDisabledClients, func(cursor, viewer string) (xapi.UserPage, error) {
			return pool.GetListMembersPage(ctx, list, cursor, viewer)
		})
		if err != nil {
			if errors.Is(err, errYieldExecution) {
				m.yieldJob(saveCtx, job, "成员列表分段获取中，稍后继续")
				return
			}
			if isCancellation(ctx, err) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			m.fail(saveCtx, job, "", err)
			return
		}
	}
	stats, err := m.archiveUsers(ctx, saveCtx, job, cfg, pool, members, &listEntity, 0.18, 0.94)
	if err != nil {
		if errors.Is(err, errYieldExecution) {
			m.yieldJob(saveCtx, job, "分段执行中，稍后继续剩余用户")
			return
		}
		if isCancellation(ctx, err) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		m.fail(saveCtx, job, "", err)
		return
	}
	if ctx.Err() != nil {
		m.handleInterrupt(ctx, saveCtx, job)
		return
	}
	m.completeArchive(saveCtx, job, stats)
}

func (m *Manager) processFollowing(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, pool, err := m.xPool(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	cp, cpOK, checkpointErr := m.loadArchiveCheckpoint(saveCtx, job.ID)
	if checkpointErr != nil {
		m.fail(saveCtx, job, "", checkpointErr)
		return
	}
	var owner xapi.User
	if cpOK && cp.TargetUser != nil && cp.TargetUser.ID != "" {
		owner = *cp.TargetUser
	} else {
		owner, err = pool.GetUserByInput(ctx, job.Input)
		if err != nil {
			if isCancellation(ctx, err) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			m.failTarget(saveCtx, job, xapi.User{}, err)
			return
		}
		if m.skipSuspendedTarget(saveCtx, job, owner) {
			return
		}
		if _, err := m.store.UpsertUser(saveCtx, storageUser(owner)); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
		resolved := owner
		_ = m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(target *archiveCheckpoint) {
			target.TargetUser = &resolved
		})
	}
	job.TargetStatus = "available"
	// 大关注列表首轮要跑很久：每次分段让出后排到其他等待任务之后，避免长期占住唯一执行槽。
	yield := m.yieldJob
	if owner.FriendsCount >= largeFollowingThreshold {
		yield = m.yieldLargeJob
	}
	// 旧版 following: 记录不再刷新链接，新集合单独标识并随用户改名维护。
	followingEntity, err := m.ensureListEntity(saveCtx, cfg, "following", "following-owner:"+owner.ID, fmt.Sprintf("%s 的关注(%s)", fallbackUserName(owner), owner.ID))
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	var members []xapi.User
	if !cpOK || len(cp.Tasks) == 0 {
		// 已有任务快照时由 archiveUsers 直接恢复，避免重复拉取关注列表。
		job.Message = "正在获取关注用户"
		if cp.Members != nil {
			job.Message = fmt.Sprintf("%s已获取 %d 个关注用户，继续获取中", followingProgressPrefix(job), len(cp.Members.Users))
		}
		job.Progress = 0
		m.save(saveCtx, job)
		members, err = m.collectArchiveMembersWithRecheck(ctx, saveCtx, job, pool.RecheckDisabledClients, func(cursor, viewer string) (xapi.UserPage, error) {
			return pool.GetFollowingPage(ctx, owner, cursor, viewer)
		})
		if err != nil {
			if errors.Is(err, errYieldExecution) {
				yield(saveCtx, job, fmt.Sprintf("%s已获取 %d 个关注用户，稍后继续", followingProgressPrefix(job), len(members)))
				return
			}
			if isCancellation(ctx, err) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			m.failTarget(saveCtx, job, owner, err)
			return
		}
	}
	if len(members) > 0 {
		job.Message = fmt.Sprintf("关注 @%s：已获取 %d 个关注用户，准备归档", fallbackUserName(owner), len(members))
		m.save(saveCtx, job)
	}
	stats, err := m.archiveUsers(ctx, saveCtx, job, cfg, pool, members, &followingEntity, 0, 1)
	if err != nil {
		if errors.Is(err, errYieldExecution) {
			yield(saveCtx, job, followingProgressPrefix(job)+stats.followingProgress(stats.Users)+"，稍后继续")
			return
		}
		if isCancellation(ctx, err) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		m.fail(saveCtx, job, "", err)
		return
	}
	if ctx.Err() != nil {
		m.handleInterrupt(ctx, saveCtx, job)
		return
	}
	m.completeArchive(saveCtx, job, stats)
}

func (m *Manager) download(ctx context.Context, saveCtx context.Context, job storage.Job, mediaURL string, tweetID string, filenameHint string) (mediaDownloadResult, error) {
	cfg, err := m.store.GetConfig(saveCtx)
	if err != nil {
		return mediaDownloadResult{}, err
	}
	// 与推文归档路径保持一致的去重键：去掉 ?tag= 这类易变参数，使直接媒体 URL 任务与
	// 推文归档对同一媒体使用同一个 (tweet_id, media_url) 记录，重复执行时能直接跳过。
	mediaURL = downloader.NormalizeMediaURL(mediaURL)
	return m.downloadMedia(ctx, saveCtx, job, cfg, mediaURL, tweetID, "", filenameHint, isPhotoURL(mediaURL), time.Time{})
}

type mediaDownloadResult struct {
	skipped     bool
	unavailable bool
	// filtered 表示因最小文件大小限制（MinBytes）被过滤删除。
	filtered bool
	// skipReason 是 unavailable_media 中记录的原因，用于区分永久失效和自动重试
	// 耗尽的持续失败。为空表示未知原因，按永久不可用统计。
	skipReason string
}

// FetchTweetWithAuth 在账号池存在可用 X 账号时通过已认证 GraphQL 拉取单条推文，
// 用作公开 syndication 与 FxTwitter 接口失败（私密推文/年龄限制/视频签名过期）时的回退路径。
func (m *Manager) FetchTweetWithAuth(ctx context.Context, cfg config.AppConfig, tweetID string, options parser.ParseOptions) (parser.TweetData, error) {
	if strings.TrimSpace(tweetID) == "" {
		return parser.TweetData{}, errors.New("推文 ID 不能为空")
	}
	source, err := m.XSource(ctx, cfg)
	if err != nil {
		return parser.TweetData{}, err
	}
	if source == nil || source.Diagnostics().Available <= 0 {
		return parser.TweetData{}, errors.New("没有可用 X Cookie")
	}
	return source.FetchTweet(ctx, tweetID, options)
}

// FetchTweetWithFxTwitter 通过 FxTwitter API 拉取单条推文，用作公开 syndication 与
// 已登录 GraphQL 之间的回退，不消耗账号池配额。未启用或请求失败时返回错误，由调用方
// 继续回退到已登录通道。
func (m *Manager) FetchTweetWithFxTwitter(ctx context.Context, cfg config.AppConfig, tweetID string, options parser.ParseOptions) (parser.TweetData, error) {
	if m.parser == nil {
		return parser.TweetData{}, errors.New("推文解析服务不可用")
	}
	if strings.TrimSpace(tweetID) == "" {
		return parser.TweetData{}, errors.New("推文 ID 不能为空")
	}
	resolved, err := m.resolveAPIProxy(cfg)
	if err != nil {
		return parser.TweetData{}, err
	}
	return m.parser.ParseFxTwitterByIDWithClient(ctx, tweetID, httpx.Client(resolved.ProxyURL, 20*time.Second), options)
}

func (m *Manager) downloadMedia(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, mediaURL string, tweetID string, dir string, filenameHint string, largePhoto bool, modTime time.Time, previewURLs ...string) (mediaDownloadResult, error) {
	return m.downloadMediaWithContext(ctx, saveCtx, job, cfg, mediaDownloadOptions{}, mediaURL, tweetID, dir, filenameHint, largePhoto, modTime, previewURLs...)
}

type mediaDownloadOptions struct {
	document   *config.StorageDocument
	tweet      *parser.TweetData
	store      filestore.Store
	forceRetry bool
	// skipForbiddenRefresh skips re-calling FetchTweetWithAuth on 403 when the caller already refreshed.
	skipForbiddenRefresh bool
	// 非零时核对该条目入队以来、当前 URL 的实际自动重试记录。
	checkRetriesSince time.Time
}

func isManualMediaRetry(job storage.Job) bool {
	return job.Kind == storage.JobKindTweetLink && job.ArchiveMode == storage.ArchiveMedia && job.Source.Normalized() == storage.JobSourceManual
}

func (m *Manager) downloadMediaWithContext(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, opts mediaDownloadOptions, mediaURL string, tweetID string, dir string, filenameHint string, largePhoto bool, modTime time.Time, previewURLs ...string) (mediaDownloadResult, error) {
	var document config.StorageDocument
	if opts.document != nil {
		document = *opts.document
	} else {
		var err error
		document, err = m.store.FreezeJobStorage(saveCtx, job.ID)
		if err != nil {
			return mediaDownloadResult{}, err
		}
	}
	// 媒体锁按媒体身份（而不是 URL 字符串）串行化：同一份媒体的不同 URL 写法、以及
	// tweet_id 为空的直接媒体 URL 任务都落到同一把锁上，避免并发各自下载同一媒体、
	// 或在已有媒体记录判定完成前同时落盘出 photo.jpg / photo(1).jpg 两份副本。
	mediaKey := downloader.MediaIdentity(mediaURL)
	release, err := m.lockMedia(ctx, mediaKey)
	if err != nil {
		return mediaDownloadResult{}, err
	}
	if release != nil {
		defer release()
	}
	existing, unavailable, err := m.store.GetMediaDownloadState(saveCtx, tweetID, mediaURL)
	if err != nil {
		return mediaDownloadResult{}, err
	}
	var retryMarker *storage.UnavailableMedia
	var skipRemoteReason string
	if unavailable {
		retryMarker, err = m.store.GetUnavailableMedia(saveCtx, mediaURL)
		if err != nil {
			return mediaDownloadResult{}, err
		}
		if retryMarker != nil {
			if !isPersistentMediaSkipReason(retryMarker.Error) {
				return mediaDownloadResult{skipped: true, unavailable: true, skipReason: retryMarker.Error}, nil
			}
			if !opts.forceRetry && !isManualMediaRetry(job) {
				skipRemoteReason = retryMarker.Error
			}
		}
	}
	if retryMarker == nil && !opts.checkRetriesSince.IsZero() {
		skipRemoteReason, err = m.exhaustedMediaRetryReason(saveCtx, mediaURL, opts.checkRetriesSince)
		if err != nil {
			return mediaDownloadResult{}, err
		}
	}
	// 两条存储路径都先验证已有文件或资产，再决定是否跳过回源。仅有下载记录
	// 不能证明文件仍在，转推或引用也可能已经保存了可复用的副本。
	var skipRemote mediaDownloadResult
	if skipRemoteReason != "" {
		skipRemote = mediaDownloadResult{skipped: true, unavailable: true, skipReason: skipRemoteReason}
	}
	var result mediaDownloadResult
	if document.Enabled {
		result, err = m.downloadAssetMediaWithTweet(ctx, saveCtx, job, cfg, document, opts.tweet, existing, skipRemote, opts.skipForbiddenRefresh, mediaKey, mediaURL, tweetID, largePhoto, modTime, previewURLs...)
	} else {
		previewURL := ""
		if len(previewURLs) > 0 {
			previewURL = previewURLs[0]
		}
		result, err = m.downloadLegacyMedia(ctx, saveCtx, job, cfg, opts.store, opts.tweet, existing, skipRemote, opts.skipForbiddenRefresh, mediaKey, mediaURL, tweetID, dir, filenameHint, largePhoto, modTime, previewURL)
	}
	if err != nil {
		return result, err
	}
	if retryMarker == nil && skipRemote.unavailable && result.unavailable {
		err = m.store.UpsertUnavailableMedia(saveCtx, storage.UnavailableMedia{MediaURL: mediaURL, TweetID: tweetID, Error: skipRemoteReason})
	} else if retryMarker != nil && !result.unavailable {
		err = m.store.DeleteUnavailableMediaIfReason(saveCtx, mediaURL, retryMarker.Error)
	}
	return result, err
}

// recordPermanentUnavailableIfConfirmed enforces the 2-observation rule before
// blacklisting a URL in unavailable_media so transient CDN 404s do not stick.
func (m *Manager) recordPermanentUnavailableIfConfirmed(saveCtx context.Context, jobID int64, mediaURL, tweetID string, downloadErr error) (mediaDownloadResult, bool, error) {
	if !isPermanentlyUnavailableMediaError(downloadErr) {
		return mediaDownloadResult{}, false, nil
	}
	previouslyFailed, checkErr := m.store.HasPermanentFailedMediaForURL(saveCtx, mediaURL)
	if checkErr != nil {
		log.Printf("check permanent failed media for %s: %v", mediaURL, checkErr)
		return mediaDownloadResult{}, false, nil
	}
	if !previouslyFailed {
		return mediaDownloadResult{}, false, nil
	}
	if markErr := m.store.UpsertUnavailableMedia(saveCtx, storage.UnavailableMedia{
		MediaURL: mediaURL,
		TweetID:  tweetID,
		Error:    downloadErr.Error(),
	}); markErr != nil {
		return mediaDownloadResult{}, true, fmt.Errorf("记录永久不可用媒体失败: %v: %w", markErr, downloadErr)
	}
	_, _ = m.store.CreateFailedMedia(saveCtx, storage.FailedMedia{JobID: jobID, MediaURL: mediaURL, Error: downloadErr.Error()})
	return mediaDownloadResult{skipped: true, unavailable: true, skipReason: downloadErr.Error()}, true, nil
}

func (m *Manager) downloadLegacyMedia(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, target filestore.Store, tweetHint *parser.TweetData, existing *storage.DownloadRecord, skipRemote mediaDownloadResult, skipForbiddenRefresh bool, mediaKey, mediaURL, tweetID, dir, filenameHint string, largePhoto bool, modTime time.Time, previewURL string) (mediaDownloadResult, error) {
	if target == nil {
		var err error
		target, err = filestore.New(cfg)
		if err != nil {
			return mediaDownloadResult{}, err
		}
	}
	if dir == "" {
		dir = target.Root()
	}
	// 磁盘上已经有同一份媒体时直接跳过，不再下载（既不创建硬链接也不复制副本）。
	skipped, err := m.skipArchivedMedia(ctx, saveCtx, job, cfg, target, existing, mediaKey, mediaURL, tweetID, previewURL)
	if err != nil {
		return mediaDownloadResult{}, err
	}
	if skipped {
		return mediaDownloadResult{skipped: true}, nil
	}
	if skipRemote.unavailable {
		return skipRemote, nil
	}
	options := downloader.Options{
		ModTime:           modTime,
		LargePhoto:        largePhoto,
		MaxFilenameLength: cfg.MaxFilenameLength,
	}
	if existing != nil {
		// 已有下载记录时把 content_hash 传给下载器：跳过已存在文件时无需为算哈希重读
		// 整个大文件（历史行为是 Skipped 路径写入空 hash）。
		options.ExistingContentHash = strings.TrimSpace(existing.ContentHash)
	}
	if target.Type() == config.StorageLocal {
		// 磁盘上的同名文件可能来自另一条推文（相同文本命名导致路径冲突）。只有 downloads 表
		// 中已存在本推文+本媒体且 file_path 与该路径一致的记录，才认定该文件属于本次下载，
		// 允许跳过/覆盖；否则视为他推文的文件，下载器会写入带编号后缀的路径，绝不复用。
		options.ExistingFileOwner = func(path string) bool {
			if existing == nil {
				return false
			}
			if strings.TrimSpace(existing.FilePath) == "" || filepath.Clean(existing.FilePath) != filepath.Clean(path) {
				return false
			}
			valid, _, _ := archivedFileExists(*existing)
			return valid
		}
	}
	result, err := m.downloadMediaFromCDNWithOptions(ctx, cfg, mediaURL, tweetID, tweetHint, options, skipForbiddenRefresh, func(requestURL string, options downloader.Options) (downloader.Result, error) {
		return target.SaveMedia(ctx, m.downloader, requestURL, dir, filenameHint, options)
	})
	if err != nil {
		if unavail, handled, unavailErr := m.recordPermanentUnavailableIfConfirmed(saveCtx, job.ID, mediaURL, tweetID, err); handled {
			return unavail, unavailErr
		}
		return mediaDownloadResult{}, err
	}
	if result.Skipped {
		record, err := m.store.CreateDownload(saveCtx, storage.DownloadRecord{
			JobID:       job.ID,
			TweetID:     tweetID,
			MediaURL:    mediaURL,
			ContentHash: result.ContentHash,
			PreviewURL:  previewURL,
			FilePath:    result.Path,
			Bytes:       result.Bytes,
		})
		if err != nil {
			return mediaDownloadResult{}, err
		}
		if !largePhoto {
			m.ensureVideoPoster(ctx, cfg, target, &record, previewURL)
		}
		return mediaDownloadResult{skipped: true}, nil
	}
	if filter := effectiveFilter(cfg, job); filter != nil && filter.MinBytes > 0 && result.Bytes > 0 && result.Bytes < filter.MinBytes {
		if result.Path != "" {
			_ = os.Remove(result.Path)
		}
		return mediaDownloadResult{skipped: true, filtered: true}, nil
	}
	var releaseContent func()
	releaseContentLock := func() {
		if releaseContent != nil {
			releaseContent()
			releaseContent = nil
		}
	}
	defer releaseContentLock()
	if result.ContentHash != "" {
		// 不同 URL 的媒体锁互不相干，内容判重与记录写入必须按哈希串行化，
		// 避免两个任务同时查不到已有内容后各自保留一份文件。下载已完成，
		// 使用 saveCtx 保证任务取消后仍能完成去重和入库。
		releaseContent, err = m.lockMedia(saveCtx, "sha256:"+result.ContentHash)
		if err != nil {
			if result.Path != "" {
				_ = os.Remove(result.Path)
			}
			return mediaDownloadResult{}, err
		}
	}
	if skipped, err := m.skipSameContentMedia(ctx, saveCtx, job, cfg, target, result, mediaURL, tweetID, previewURL); err != nil {
		return mediaDownloadResult{}, err
	} else if skipped {
		return mediaDownloadResult{skipped: true}, nil
	}
	sidecarWritten := false
	if target.Type() == config.StorageLocal && cfg.WriteMetadataSidecar && result.Path != "" {
		var metaTweet parser.TweetData
		if tweetHint != nil && (tweetHint.ID == tweetID || tweetID == "") {
			metaTweet = *tweetHint
		} else if tweetID != "" {
			if archived, loadErr := m.store.GetTweet(saveCtx, tweetID); loadErr == nil {
				metaTweet = archived.TweetData
			}
		}
		if metaTweet.ID != "" {
			media := parser.Media{ID: mediaKey, BestURL: mediaURL, PreviewURL: previewURL}
			if largePhoto {
				media.Type = parser.MediaPhoto
			} else {
				media.Type = parser.MediaVideo
			}
			for _, item := range metaTweet.Media {
				itemURL := parser.MediaDownloadURL(item)
				if itemURL == mediaURL || (mediaKey != "" && downloader.MediaIdentity(itemURL) == mediaKey) {
					media = item
					break
				}
			}
			updatedHash, updatedSize, modified, metaErr := metadata.WriteSidecarAndEmbedWithHash(result.Path, metaTweet, media)
			if metaErr != nil {
				log.Printf("write metadata sidecar for %s: %v", result.Path, metaErr)
				_ = os.Remove(result.Path + ".json")
			} else {
				sidecarWritten = true
				if modified {
					result.ContentHash = updatedHash
					result.Bytes = updatedSize
				}
			}
		}
	}
	record, err := m.store.CreateDownload(saveCtx, storage.DownloadRecord{
		JobID:       job.ID,
		TweetID:     tweetID,
		MediaURL:    mediaURL,
		ContentHash: result.ContentHash,
		PreviewURL:  previewURL,
		FilePath:    result.Path,
		Bytes:       result.Bytes,
	})
	if err != nil {
		if result.Path != "" {
			if sidecarWritten {
				_ = os.Remove(result.Path + ".json")
			}
			_ = os.Remove(result.Path)
		}
		return mediaDownloadResult{}, err
	}
	releaseContentLock()
	if !largePhoto {
		m.ensureVideoPoster(ctx, cfg, target, &record, previewURL)
	}
	return mediaDownloadResult{}, nil
}

// skipArchivedMedia 判断本次要归档的媒体是否已经存在，命中时直接跳过：
// 不下载、不创建硬链接、也不复制副本。
//
//  1. 本推文+本媒体已有记录且文件仍在 → 已归档，跳过（沿用既有行为）；
//  2. 同一份媒体的其他副本（转推、引用推文与卡片媒体会复用同一条媒体 URL）中存在
//     仍在磁盘上的文件时 → 视为已归档，跳过。
//
// 第 2 步按媒体身份键复用既有下载记录的 file_path：同一媒体内容只保留一份本地文件，
// 新记录指向已有文件路径。返回 true 表示本次已跳过。
func (m *Manager) skipArchivedMedia(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, target filestore.Store, existing *storage.DownloadRecord, mediaKey string, mediaURL string, tweetID string, previewURL string) (bool, error) {
	if existing != nil {
		if path := strings.TrimSpace(existing.FilePath); path != "" {
			valid, _, err := archivedFileExists(*existing)
			if err != nil {
				return false, err
			}
			if valid {
				// 已下载过的媒体也要补预览：历史记录的 preview_url 与本地海报可能缺失，
				// 用本次解析重新读到的预览图地址回填（失败只记日志，不影响任务）。
				m.ensureVideoPoster(ctx, cfg, target, existing, previewURL)
				return true, nil
			}
		}
	}
	for offset := 0; ; offset += storage.MaxMediaCopyLookup {
		copies, err := m.store.FindDownloadsByMediaKeyPage(saveCtx, mediaKey, storage.MaxMediaCopyLookup, offset)
		if err != nil {
			return false, err
		}
		for _, copy := range copies {
			path := strings.TrimSpace(copy.FilePath)
			archived, size, err := archivedFileExists(copy)
			if err != nil {
				return false, err
			}
			if !archived {
				continue
			}
			record, err := m.store.CreateDownload(saveCtx, storage.DownloadRecord{
				JobID:       job.ID,
				TweetID:     tweetID,
				MediaURL:    mediaURL,
				ContentHash: copy.ContentHash,
				PreviewURL:  previewURL,
				FilePath:    filepath.Clean(path),
				Bytes:       size,
			})
			if err != nil {
				return false, err
			}
			m.ensureVideoPoster(ctx, cfg, target, &record, previewURL)
			return true, nil
		}
		if len(copies) < storage.MaxMediaCopyLookup {
			return false, nil
		}
	}
}

func (m *Manager) skipSameContentMedia(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, target filestore.Store, result downloader.Result, mediaURL string, tweetID string, previewURL string) (bool, error) {
	contentHash := strings.TrimSpace(result.ContentHash)
	if contentHash == "" || strings.TrimSpace(result.Path) == "" {
		return false, nil
	}
	resultPath := filepath.Clean(result.Path)
	resultInfo, err := os.Stat(resultPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	for offset := 0; ; offset += storage.MaxMediaCopyLookup {
		copies, err := m.store.FindDownloadsByContentHashPage(saveCtx, contentHash, storage.MaxMediaCopyLookup, offset)
		if err != nil {
			return false, err
		}
		for _, copy := range copies {
			path := strings.TrimSpace(copy.FilePath)
			if path == "" || filepath.Clean(path) == resultPath {
				continue
			}
			copyInfo, err := os.Stat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return false, err
			}
			if !copyInfo.Mode().IsRegular() || copyInfo.Size() != resultInfo.Size() {
				continue
			}
			// 大小写不敏感文件系统或符号链接/同一 inode 不能当作两个独立副本，
			// 否则 os.Remove 会把磁盘上唯一一份文件删掉。
			if os.SameFile(resultInfo, copyInfo) {
				continue
			}
			hashCtx := saveCtx
			if hashCtx == nil {
				hashCtx = ctx
			}
			actual, _, err := filestore.AssetHash(hashCtx, path)
			if err != nil || actual != contentHash {
				continue
			}
			if err := os.Remove(resultPath); err != nil && !os.IsNotExist(err) {
				return false, err
			}
			record, err := m.store.CreateDownload(saveCtx, storage.DownloadRecord{
				JobID:       job.ID,
				TweetID:     tweetID,
				MediaURL:    mediaURL,
				ContentHash: contentHash,
				PreviewURL:  previewURL,
				FilePath:    filepath.Clean(path),
				Bytes:       copyInfo.Size(),
			})
			if err != nil {
				return false, err
			}
			m.ensureVideoPoster(ctx, cfg, target, &record, previewURL)
			return true, nil
		}
		if len(copies) < storage.MaxMediaCopyLookup {
			return false, nil
		}
	}
}

// archivedFileExists performs a lightweight existence and size check for
// hot-path archived-media skips without hashing full file bytes.
func archivedFileExists(record storage.DownloadRecord) (bool, int64, error) {
	path := strings.TrimSpace(record.FilePath)
	if path == "" || assetIDFromPath(path) != "" {
		return false, 0, nil
	}
	size, available, err := filestore.RegularFileSize(path, record.Bytes)
	if err != nil || !available {
		return false, 0, err
	}
	return true, size, nil
}

// archivedFileMatchesHash verifies that a legacy file still exists and matches
// its recorded SHA-256 digest. Used for content-hash deduplication.
func archivedFileMatchesHash(ctx context.Context, record storage.DownloadRecord) (bool, int64, error) {
	exists, size, err := archivedFileExists(record)
	if err != nil || !exists {
		return false, 0, err
	}
	if len(record.ContentHash) == 64 {
		path := strings.TrimSpace(record.FilePath)
		hash, hashedSize, hashErr := filestore.AssetHash(ctx, path)
		return hash == record.ContentHash && hashErr == nil, hashedSize, hashErr
	}
	return true, size, nil
}

// keyLock 是按 key 串行化的令牌锁，带 waiter 计数（持有者 + 等待者）。在无人持有时从
// map 中淘汰，避免 mediaLocks/userLocks 随处理过的媒体/用户数无界增长。计数在父 mutex
// 下增减，确保淘汰时不会有等待者滞留在旧 channel 上。
type keyLock struct {
	ch      chan struct{}
	waiters int
}

func (m *Manager) lockMedia(ctx context.Context, mediaKey string) (func(), error) {
	if mediaKey == "" {
		return nil, nil
	}
	key := mediaKey
	m.mediaMu.Lock()
	lk, ok := m.mediaLocks[key]
	if !ok {
		lk = &keyLock{ch: make(chan struct{}, 1)}
		lk.ch <- struct{}{}
		m.mediaLocks[key] = lk
	}
	lk.waiters++
	m.mediaMu.Unlock()

	select {
	case <-lk.ch:
		return func() { m.releaseKeyLock(&m.mediaMu, m.mediaLocks, key, lk) }, nil
	case <-ctx.Done():
		m.abortKeyLock(&m.mediaMu, m.mediaLocks, key, lk)
		return nil, ctx.Err()
	}
}

// releaseKeyLock 归还令牌；若已无等待者则从 map 淘汰该 key，否则把令牌交给下一个等待者。
func (m *Manager) releaseKeyLock(mu *sync.Mutex, table map[string]*keyLock, key string, lk *keyLock) {
	mu.Lock()
	lk.waiters--
	if lk.waiters <= 0 {
		delete(table, key)
	} else {
		lk.ch <- struct{}{}
	}
	mu.Unlock()
}

// abortKeyLock 在等待者因 ctx 取消而放弃时递减计数，并在无人持有/等待时淘汰。
func (m *Manager) abortKeyLock(mu *sync.Mutex, table map[string]*keyLock, key string, lk *keyLock) {
	mu.Lock()
	lk.waiters--
	if lk.waiters <= 0 {
		delete(table, key)
	}
	mu.Unlock()
}

type archiveStats struct {
	Users      int
	Tweets     int
	Downloaded int
	// SkippedUsers / SkippedMedia 分开统计：前者是"没有被归档的用户"（重复、blocked/muted、
	// 等待中的 list 成员），后者是"没有重新下载的媒体"（本地已有）。对外文案仍只展示合计，
	// 保持 Job.Message 的 "跳过 N" 形状不变，避免破坏前端展示契约。
	SkippedUsers   int
	SkippedMedia   int
	SuspendedUsers int      `json:"suspendedUsers,omitempty"`
	SuspendedNames []string `json:"suspendedNames,omitempty"`
	// 关注归档的正常统计，预览只保留前五个重叠用户，避免检查点过大。
	FollowingCount   int      `json:"followingCount,omitempty"`
	FollowingTotal   int      `json:"-"` // 由当前批次的任务快照确定。
	OverlapCount     int      `json:"overlapCount,omitempty"`
	OverlapNames     []string `json:"overlapNames,omitempty"`
	IncrementalUsers int      `json:"incrementalUsers,omitempty"`
	// 以下三类是"已知不可下载"的媒体：永久不可用（404/410/DMCA）、超过大小上限、
	// 以及自动重试达到上限的持续失败。它们不计入 Failed，避免任务永久停留在
	// completed_with_errors；对外文案单独展示数量。
	SkippedUnavailable int
	SkippedOversized   int
	SkippedPersistent  int
	Failed             int
	Issues             []string
	DroppedIssues      int `json:"droppedIssues,omitempty"`
	// 以下字段只描述单个用户本分段的结果，用于写入 archive_user_runs；未导出，
	// 不进检查点，merge 也不会累加。
	runIncremental bool
	// runPrior 表示本次开始前该用户已有成功水位线（首次归档早已完成）。首次采集为 0
	// 的用户不会产生水位线，后续运行仍按首次归档统计。
	runPrior  bool
	runStatus storage.ArchiveRunStatus
	runNote   string
	// mediaWork 表示该用户在拆分执行中已进入过媒体阶段/重放（全部媒体被过滤时
	// 仍应记为 not_requested 而不是漏记媒体运行）。
	mediaWork bool
}

// maxArchiveStatsIssues 限制持久化到检查点的 Issue 条数上限，避免超大批量任务中
// Issues 切片随用户/推文数线性膨胀导致检查点序列化退化为 O(U²)。
const maxArchiveStatsIssues = 100

func (s *archiveStats) addIssue(issue string) {
	if issue == "" {
		return
	}
	if len(s.Issues) < maxArchiveStatsIssues {
		s.Issues = append(s.Issues, issue)
		return
	}
	s.DroppedIssues++
}

func (s *archiveStats) mergeIssues(issues []string, dropped int) {
	s.DroppedIssues += dropped
	if len(issues) == 0 {
		return
	}
	if remaining := maxArchiveStatsIssues - len(s.Issues); remaining > 0 {
		take := min(remaining, len(issues))
		s.Issues = append(s.Issues, issues[:take]...)
		if take < len(issues) {
			s.DroppedIssues += len(issues) - take
		}
		return
	}
	s.DroppedIssues += len(issues)
}

// jobMetrics 汇总单个任务从入队到终态的接口/翻页/让出与耗时指标。任务分段或限流
// 重排后会跨多次执行累计；进程重启时丢弃，终态日志只用于调参，不参与业务判断。
type jobMetrics struct {
	APIRequests     int
	Pages           int
	RateLimitYields int
	Segments        int
	APITime         time.Duration
	DownloadTime    time.Duration
}

func (m *Manager) addJobMetrics(jobID int64, delta jobMetrics) {
	if jobID == 0 {
		return
	}
	m.metricsMu.Lock()
	current := m.metrics[jobID]
	current.APIRequests += delta.APIRequests
	current.Pages += delta.Pages
	current.RateLimitYields += delta.RateLimitYields
	current.Segments += delta.Segments
	current.APITime += delta.APITime
	current.DownloadTime += delta.DownloadTime
	m.metrics[jobID] = current
	m.metricsMu.Unlock()
}

// markProgress 记录任务本次执行已有可恢复的进展（已落盘的检查点/游标）。
func (m *Manager) markProgress(jobID int64) {
	if jobID == 0 {
		return
	}
	m.metricsMu.Lock()
	if m.progressed == nil {
		m.progressed = make(map[int64]bool)
	}
	m.progressed[jobID] = true
	m.metricsMu.Unlock()
}

func (m *Manager) logJobMetrics(job storage.Job) {
	m.metricsMu.Lock()
	metrics, ok := m.metrics[job.ID]
	if ok {
		delete(m.metrics, job.ID)
	}
	m.metricsMu.Unlock()
	if !ok {
		return
	}
	log.Printf("job %d metrics: kind=%s status=%s api_requests=%d pages=%d rate_limit_yields=%d segments=%d api_time=%s download_time=%s",
		job.ID, job.Kind, job.Status, metrics.APIRequests, metrics.Pages,
		metrics.RateLimitYields, metrics.Segments,
		metrics.APITime.Round(time.Millisecond), metrics.DownloadTime.Round(time.Millisecond))
}

// skipped 是跳过总数的对外口径（Job.Message 用）。
func (s archiveStats) skipped() int { return s.SkippedUsers + s.SkippedMedia }

// merge 把一批（一页或一个用户）的统计累加进来。
func (s *archiveStats) merge(delta archiveStats) {
	s.Users += delta.Users
	s.mergeNoUsers(delta)
}

// mergeNoUsers 累加除 Users 外的全部统计（用于单用户子阶段或拆分执行汇总）。
func (s *archiveStats) mergeNoUsers(delta archiveStats) {
	s.IncrementalUsers += delta.IncrementalUsers
	s.Tweets += delta.Tweets
	s.Downloaded += delta.Downloaded
	s.SkippedUsers += delta.SkippedUsers
	s.SkippedMedia += delta.SkippedMedia
	s.SkippedUnavailable += delta.SkippedUnavailable
	s.SkippedOversized += delta.SkippedOversized
	s.SkippedPersistent += delta.SkippedPersistent
	s.Failed += delta.Failed
	s.mergeIssues(delta.Issues, delta.DroppedIssues)
	if s.runStatus == "" {
		s.runStatus, s.runNote = delta.runStatus, delta.runNote
	}
	if delta.mediaWork {
		s.mediaWork = true
	}
}

// mergeMediaOnly 仅累加媒体阶段结果（不含 Users/Tweets），用于重放本地已落库推文的媒体。
func (s *archiveStats) mergeMediaOnly(delta archiveStats) {
	delta.Users = 0
	delta.Tweets = 0
	s.mergeNoUsers(delta)
}

type archiveUserTask struct {
	index        int
	order        int
	missingMedia int
	primaryOnly  bool
	overlap      bool
	user         xapi.User
}

func (m *Manager) xPool(ctx context.Context) (config.AppConfig, xapi.Source, error) {
	cfg, err := m.store.GetConfig(ctx)
	if err != nil {
		return config.AppConfig{}, nil, err
	}
	source, err := m.XSource(ctx, cfg)
	return cfg, source, err
}

// FollowingPreview 是创建关注归档前对目标账号的预估信息。
type FollowingPreview struct {
	Input          string `json:"input"`
	ID             string `json:"id"`
	ScreenName     string `json:"screenName"`
	Name           string `json:"name"`
	Protected      bool   `json:"protected"`
	FollowingCount int    `json:"followingCount"`
}

// PreviewFollowing 只查询一次用户资料（不翻关注列表），用关注数预估首次归档的规模。
func (m *Manager) PreviewFollowing(ctx context.Context, input string) (FollowingPreview, error) {
	_, pool, err := m.xPool(ctx)
	if err != nil {
		return FollowingPreview{}, err
	}
	user, err := pool.GetUserByInput(ctx, input)
	if err != nil {
		return FollowingPreview{}, err
	}
	return FollowingPreview{
		Input:          input,
		ID:             user.ID,
		ScreenName:     user.ScreenName,
		Name:           user.Name,
		Protected:      user.Protected,
		FollowingCount: user.FriendsCount,
	}, nil
}

// XSourceFactory 构建 X 数据源。cfg 是当前生效配置（已套用环境变量覆盖）。
type XSourceFactory func(ctx context.Context, cfg config.AppConfig) (xapi.Source, error)

// SetXSourceFactory 替换 X 数据源实现。启动代码按 OPEN_XDOWNLOAD_SCRAPER 注入：
// 默认（xscrape）注入 xscrape 引擎，显式 legacy 时保留 NewManager 预置的 xclient
// 工厂。替换工厂会丢弃旧缓存。
func (m *Manager) SetXSourceFactory(factory XSourceFactory) {
	m.xSourceMu.Lock()
	defer m.xSourceMu.Unlock()
	m.xSourceFactory = factory
	m.cachedSource = nil
	m.xSourceKey = ""
	m.xSourceGen++
}

// InvalidateXSource 清除缓存的 X 数据源，使下一次 XSource(cfg) 用当前工厂重建。
// 账号池（x_accounts）变更后由账号管理 HTTP 层调用；缓存键只含全局代理，账号变化
// 只能通过这里触发重建。
func (m *Manager) InvalidateXSource() {
	m.xSourceMu.Lock()
	defer m.xSourceMu.Unlock()
	m.cachedSource = nil
	m.xSourceKey = ""
	m.xSourceGen++
}

// SetProxyPool 注入代理池。须在任务开始执行前调用；nil 表示回退到配置里的全局代理。
func (m *Manager) SetProxyPool(pool ProxyPool) {
	m.mu.Lock()
	m.proxyPool = pool
	m.mu.Unlock()
}

func (m *Manager) getProxyPool() ProxyPool {
	m.mu.Lock()
	pool := m.proxyPool
	m.mu.Unlock()
	return pool
}

// selectMediaProxy 为原始媒体或辅助媒体选择代理；未注入代理池时使用配置地址。
func (m *Manager) selectMediaProxy(cfg config.AppConfig, original bool) (string, error) {
	if pool := m.getProxyPool(); pool != nil {
		if original {
			return pool.Select(proxy.PurposeMediaDownload)
		}
		return pool.SelectMedia()
	}
	return cfg.ProxyURL, nil
}

// mediaProxyExcluder 是代理池对"排除已失败代理后重新选路"的可选能力。
// *proxy.Manager 已实现；未实现的测试替身回退到 Select + 调用方去重。
type mediaProxyExcluder interface {
	SelectExcluding(purpose proxy.Purpose, exclude map[string]struct{}) (string, error)
}

// selectMediaProxyExcluding 为正式媒体下载选路，并尽量跳过 exclude 中已失败的代理 URL。
func (m *Manager) selectMediaProxyExcluding(cfg config.AppConfig, exclude map[string]struct{}) (string, error) {
	pool := m.getProxyPool()
	if pool == nil {
		return cfg.ProxyURL, nil
	}
	if selector, ok := pool.(mediaProxyExcluder); ok {
		return selector.SelectExcluding(proxy.PurposeMediaDownload, exclude)
	}
	return pool.Select(proxy.PurposeMediaDownload)
}

// isSingleProxyUnavailableError 报告错误是否表示本次选中的单个代理刚变得不可用
// （流量超限或刚被停用），此时应尝试向代理池切换其他可用代理。
func isSingleProxyUnavailableError(err error) bool {
	return errors.Is(err, httpx.ErrProxyQuotaExceeded) || errors.Is(err, httpx.ErrProxyDisabled)
}

// shouldSwitchMediaProxy 报告媒体下载失败后是否应改用其他可用代理重试。
// 除代理超限/停用外，超时、网络抖动、CDN 5xx/408/425/429 等非封禁类异常也切换代理；
// 403 封禁（交由 X API 刷新媒体地址）、404/410/DMCA 等永久失效，以及内容类型/大小/
// 本地磁盘等确定性错误不切换，避免无意义地耗尽代理池。
func shouldSwitchMediaProxy(err error) bool {
	if err == nil {
		return false
	}
	if isSingleProxyUnavailableError(err) {
		return true
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, downloader.ErrUnknownMediaType) ||
		errors.Is(err, httpx.ErrBodyTooLarge) ||
		httpx.IsBlockedTargetError(err) ||
		isPermanentlyUnavailableMediaError(err) ||
		isDiskFatalError(err) {
		return false
	}
	var statusErr *downloader.HTTPStatusError
	if errors.As(err, &statusErr) {
		if statusErr.StatusCode == http.StatusForbidden {
			return false
		}
		return isRetryableMediaStatus(statusErr.StatusCode)
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return false
	}
	// 下载器主动拒绝的 URL/重定向策略与无法解析的 URL 不是代理故障；注意不要误伤 "连接被拒绝"。
	message := err.Error()
	if strings.Contains(message, "拒绝非 HTTP") || strings.Contains(message, "拒绝非 twimg.com") || strings.Contains(message, "重定向超过") || strings.Contains(message, "媒体 URL 无效") {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Op == "parse" {
		return false
	}
	return true
}

// isRetryableMediaStatus 与下载器内部对媒体 CDN 瞬时状态码的判定保持一致。
func isRetryableMediaStatus(code int) bool {
	return code == http.StatusRequestTimeout ||
		code == http.StatusTooEarly ||
		code == http.StatusTooManyRequests ||
		(code >= 500 && code <= 599)
}

// downloadMediaFromCDN keeps the original URL as the archive key and only uses the
// refreshed URL for a single additional CDN download through the existing proxy pool.
func (m *Manager) downloadMediaFromCDN(ctx context.Context, cfg config.AppConfig, mediaURL, tweetID string, tweetHint *parser.TweetData, options downloader.Options, download func(string, downloader.Options) (downloader.Result, error)) (downloader.Result, error) {
	return m.downloadMediaFromCDNWithOptions(ctx, cfg, mediaURL, tweetID, tweetHint, options, false, download)
}

func (m *Manager) downloadMediaFromCDNWithOptions(ctx context.Context, cfg config.AppConfig, mediaURL, tweetID string, tweetHint *parser.TweetData, options downloader.Options, skipForbiddenRefresh bool, download func(string, downloader.Options) (downloader.Result, error)) (downloader.Result, error) {
	attempt := func(requestURL string, options downloader.Options) (downloader.Result, error) {
		return m.runWithMediaProxyFailoverContext(ctx, cfg, func(proxyURL string) (downloader.Result, error) {
			options.ProxyURL = proxyURL
			return download(requestURL, options)
		})
	}
	result, err := attempt(mediaURL, options)
	var statusErr *downloader.HTTPStatusError
	if skipForbiddenRefresh || !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusForbidden ||
		isPermanentlyUnavailableMediaError(err) || tweetID == "" || ctx.Err() != nil {
		return result, err
	}
	refreshedURL := m.refreshForbiddenMediaURL(ctx, cfg, mediaURL, statusErr.RequestURL, tweetID, tweetHint)
	if ctx.Err() != nil {
		return downloader.Result{}, ctx.Err()
	}
	if refreshedURL == "" {
		return result, err
	}
	// Preserve the authenticated response's URL, including any signed image sizing parameters.
	options.LargePhoto = false
	return attempt(refreshedURL, options)
}

func (m *Manager) refreshForbiddenMediaURL(ctx context.Context, cfg config.AppConfig, mediaURL string, failedURL *url.URL, tweetID string, tweetHint *parser.TweetData) string {
	parseOpts := parserOptionsFromConfig(cfg)
	fresh, err := m.FetchTweetWithFxTwitter(ctx, cfg, tweetID, parseOpts)
	if err != nil || fresh.ID != tweetID || downloadableMediaCount(fresh) == 0 {
		fresh, err = m.FetchTweetWithAuth(ctx, cfg, tweetID, parseOpts)
	}
	if err != nil || fresh.ID != tweetID {
		return ""
	}
	previousURL, err := url.Parse(strings.TrimSpace(mediaURL))
	if err != nil {
		return ""
	}
	if failedURL == nil {
		failedURL = previousURL
	}
	previousKey := downloader.MediaIdentity(mediaURL)
	if tweetHint == nil || tweetHint.ID != tweetID {
		if archived, err := m.store.GetTweet(ctx, tweetID); err == nil {
			tweetHint = &archived.TweetData
		}
	}
	var previousID string
	if tweetHint != nil && tweetHint.ID == tweetID {
		for _, media := range tweetHint.Media {
			if downloader.MediaIdentity(parser.MediaDownloadURL(media)) == previousKey {
				previousID = media.ID
				break
			}
		}
	}
	for _, media := range fresh.Media {
		candidate := strings.TrimSpace(parser.MediaDownloadURL(media))
		if candidate == "" || candidate == mediaURL || ((previousID == "" || media.ID != previousID) && downloader.MediaIdentity(candidate) != previousKey) {
			continue
		}
		parsed, err := url.Parse(candidate)
		if err != nil || parsed.User != nil || !httpx.IsTwimgHost(parsed.Hostname()) ||
			(parsed.Scheme != "https" && (parsed.Scheme != "http" || previousURL.Scheme == "https" || failedURL.Scheme == "https")) {
			continue
		}
		if parsed.Scheme == failedURL.Scheme && strings.EqualFold(parsed.Host, failedURL.Host) && parsed.RequestURI() == failedURL.RequestURI() {
			continue
		}
		return candidate
	}
	return ""
}

// runWithMediaProxyFailoverContext 为单次媒体下载选择代理；若选中的代理在并发请求期间刚触达上限、
// 被停用，或下载遭遇超时等非封禁类异常，自动向代理池重新选路切换其他未失败的代理重试，
// 直到成功或代理池无其他可用代理。
func (m *Manager) runWithMediaProxyFailoverContext(ctx context.Context, cfg config.AppConfig, fn func(proxyURL string) (downloader.Result, error)) (downloader.Result, error) {
	const maxProxyAttempts = 8
	var tried map[string]struct{}
	var lastErr error
	for attempt := 0; attempt < maxProxyAttempts; attempt++ {
		proxyURL, err := m.selectMediaProxyExcluding(cfg, tried)
		if err != nil {
			// 排除已失败代理后池中没有其他可用代理：返回最后一次下载错误，
			// 避免把单次下载失败升级为中止整个任务的"没有可用代理"致命错误。
			if lastErr != nil && errors.Is(err, proxy.ErrNoAvailableProxy) {
				return downloader.Result{}, lastErr
			}
			return downloader.Result{}, err
		}
		if tried != nil {
			if _, seen := tried[proxyURL]; seen {
				return downloader.Result{}, lastErr
			}
		}
		result, err := fn(proxyURL)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if m.getProxyPool() == nil || proxyURL == "" || ctx.Err() != nil ||
			attempt+1 >= maxProxyAttempts || !shouldSwitchMediaProxy(err) {
			return downloader.Result{}, err
		}
		if tried == nil {
			tried = make(map[string]struct{}, maxProxyAttempts)
		}
		tried[proxyURL] = struct{}{}
	}
	return downloader.Result{}, lastErr
}

// resolveAPIProxy 为未绑定账号的全局 API 出口选路，并写回 cfg.ProxyURL 供数据源使用。
func (m *Manager) resolveAPIProxy(cfg config.AppConfig) (config.AppConfig, error) {
	pool := m.getProxyPool()
	if pool == nil {
		return cfg, nil
	}
	proxyURL, err := pool.Select(proxy.PurposeAPI)
	if err != nil {
		return cfg, err
	}
	cfg.ProxyURL = proxyURL
	return cfg, nil
}

// XSource shares credential cooldowns and successful checks with running jobs.
func (m *Manager) XSource(ctx context.Context, cfg config.AppConfig) (xapi.Source, error) {
	resolved, err := m.resolveAPIProxy(cfg)
	if err != nil {
		return nil, err
	}
	cfg = resolved
	key := xPoolConfigKey(cfg)
	m.xSourceMu.Lock()
	if m.cachedSource != nil && m.xSourceKey == key {
		src := m.cachedSource
		m.xSourceMu.Unlock()
		return src, nil
	}
	factory := m.xSourceFactory
	gen := m.xSourceGen
	m.xSourceMu.Unlock()
	if factory == nil {
		return nil, errors.New("X 数据源还没有初始化")
	}
	source, err := factory(ctx, cfg)
	if err != nil {
		return nil, err
	}
	m.xSourceMu.Lock()
	if m.xSourceGen == gen {
		m.cachedSource = source
		m.xSourceKey = key
	}
	m.xSourceMu.Unlock()
	return source, nil
}

// xPoolConfigKey 是缓存 Source 的键：只含全局代理。账号变化由 InvalidateXSource 处理，
// 运行时不再读取已废弃的 Cookie 配置字段。
func xPoolConfigKey(cfg config.AppConfig) string {
	return cfg.ProxyURL
}

// archiveCheckpointTask 是 archiveUserTask 的可序列化形式（检查点需要跨进程恢复）。
type archiveCheckpointTask struct {
	Index        int       `json:"index"`
	Order        int       `json:"order"`
	MissingMedia int       `json:"missingMedia"`
	PrimaryOnly  bool      `json:"primaryOnly"`
	Overlap      bool      `json:"overlap,omitempty"`
	User         xapi.User `json:"user"`
}

// stagedUserStats persists per-user incremental stats across split-execution
// yields, rate limits, and shutdowns so archive_user_runs stays accurate.
type stagedUserStats struct {
	Tweets             int      `json:"tweets,omitempty"`
	Downloaded         int      `json:"downloaded,omitempty"`
	SkippedMedia       int      `json:"skippedMedia,omitempty"`
	SkippedUnavailable int      `json:"skippedUnavailable,omitempty"`
	SkippedOversized   int      `json:"skippedOversized,omitempty"`
	SkippedPersistent  int      `json:"skippedPersistent,omitempty"`
	Failed             int      `json:"failed,omitempty"`
	SkippedUsers       int      `json:"skippedUsers,omitempty"`
	IncrementalUsers   int      `json:"incrementalUsers,omitempty"`
	Issues             []string `json:"issues,omitempty"`
	DroppedIssues      int      `json:"droppedIssues,omitempty"`
	RunPrior           bool     `json:"runPrior,omitempty"`
	RunIncremental     bool     `json:"runIncremental,omitempty"`
	// 以下记录已经合并进 archiveCheckpoint.Stats 的计数，用于跨切片只合并
	// 尚未合并的增量，避免任务总计随片段重复累加。
	MergedTweets             int `json:"mergedTweets,omitempty"`
	MergedDownloaded         int `json:"mergedDownloaded,omitempty"`
	MergedSkippedMedia       int `json:"mergedSkippedMedia,omitempty"`
	MergedSkippedUnavailable int `json:"mergedSkippedUnavailable,omitempty"`
	MergedSkippedOversized   int `json:"mergedSkippedOversized,omitempty"`
	MergedSkippedPersistent  int `json:"mergedSkippedPersistent,omitempty"`
	MergedFailed             int `json:"mergedFailed,omitempty"`
	MergedSkippedUsers       int `json:"mergedSkippedUsers,omitempty"`
	MergedIncrementalUsers   int `json:"mergedIncrementalUsers,omitempty"`
	MergedIssues             int `json:"mergedIssues,omitempty"`
	MergedDroppedIssues      int `json:"mergedDroppedIssues,omitempty"`
	// RunStatus/RunNote 记录推文阶段最终结果，供媒体阶段完成时写回 archive_user_runs。
	RunStatus storage.ArchiveRunStatus `json:"runStatus,omitempty"`
	RunNote   string                   `json:"runNote,omitempty"`
	// MediaWork 表示该用户已进入媒体下载/重放阶段。
	MediaWork bool `json:"mediaWork,omitempty"`
}

func (s *stagedUserStats) toArchiveStats() archiveStats {
	if s == nil {
		return archiveStats{}
	}
	return archiveStats{
		Tweets:             s.Tweets,
		Downloaded:         s.Downloaded,
		SkippedMedia:       s.SkippedMedia,
		SkippedUnavailable: s.SkippedUnavailable,
		SkippedOversized:   s.SkippedOversized,
		SkippedPersistent:  s.SkippedPersistent,
		Failed:             s.Failed,
		SkippedUsers:       s.SkippedUsers,
		IncrementalUsers:   s.IncrementalUsers,
		Issues:             append([]string(nil), s.Issues...),
		DroppedIssues:      s.DroppedIssues,
		runPrior:           s.RunPrior,
		runIncremental:     s.RunIncremental,
		runStatus:          s.RunStatus,
		runNote:            s.RunNote,
		mediaWork:          s.MediaWork,
	}
}

// unmergedCounters 返回尚未合并进任务总计的计数增量。
func (s *stagedUserStats) unmergedCounters() archiveStats {
	if s == nil {
		return archiveStats{}
	}
	return archiveStats{
		Tweets:             max(0, s.Tweets-s.MergedTweets),
		Downloaded:         max(0, s.Downloaded-s.MergedDownloaded),
		SkippedMedia:       max(0, s.SkippedMedia-s.MergedSkippedMedia),
		SkippedUnavailable: max(0, s.SkippedUnavailable-s.MergedSkippedUnavailable),
		SkippedOversized:   max(0, s.SkippedOversized-s.MergedSkippedOversized),
		SkippedPersistent:  max(0, s.SkippedPersistent-s.MergedSkippedPersistent),
		Failed:             max(0, s.Failed-s.MergedFailed),
		SkippedUsers:       max(0, s.SkippedUsers-s.MergedSkippedUsers),
		IncrementalUsers:   max(0, s.IncrementalUsers-s.MergedIncrementalUsers),
	}
}

// unmergedIssues 返回尚未合并进任务总计的 Issues 增量。
func (s *stagedUserStats) unmergedIssues() ([]string, int) {
	if s == nil {
		return nil, 0
	}
	start := s.MergedIssues
	if start < 0 {
		start = 0
	}
	if start > len(s.Issues) {
		start = len(s.Issues)
	}
	dropped := max(0, s.DroppedIssues-s.MergedDroppedIssues)
	return s.Issues[start:], dropped
}

func (s *stagedUserStats) markIssuesMerged() {
	if s == nil {
		return
	}
	s.MergedIssues = len(s.Issues)
	s.MergedDroppedIssues = s.DroppedIssues
}

// markCountersMerged 记录当前计数已全部进入任务总计。
func (s *stagedUserStats) markCountersMerged() {
	if s == nil {
		return
	}
	s.MergedTweets = s.Tweets
	s.MergedDownloaded = s.Downloaded
	s.MergedSkippedMedia = s.SkippedMedia
	s.MergedSkippedUnavailable = s.SkippedUnavailable
	s.MergedSkippedOversized = s.SkippedOversized
	s.MergedSkippedPersistent = s.SkippedPersistent
	s.MergedFailed = s.Failed
	s.MergedSkippedUsers = s.SkippedUsers
	s.MergedIncrementalUsers = s.IncrementalUsers
}

func (cp *archiveCheckpoint) addUserStats(userID string, delta archiveStats, runPrior, runIncremental, setMeta bool) {
	if userID == "" {
		return
	}
	if cp.UserStats == nil {
		cp.UserStats = make(map[string]*stagedUserStats)
	}
	cur := cp.UserStats[userID]
	if cur == nil {
		cur = &stagedUserStats{}
		cp.UserStats[userID] = cur
	}
	cur.Tweets += delta.Tweets
	cur.Downloaded += delta.Downloaded
	cur.SkippedMedia += delta.SkippedMedia
	cur.SkippedUnavailable += delta.SkippedUnavailable
	cur.SkippedOversized += delta.SkippedOversized
	cur.SkippedPersistent += delta.SkippedPersistent
	cur.Failed += delta.Failed
	cur.SkippedUsers += delta.SkippedUsers
	cur.IncrementalUsers += delta.IncrementalUsers
	merged := archiveStats{Issues: cur.Issues, DroppedIssues: cur.DroppedIssues}
	merged.mergeIssues(delta.Issues, delta.DroppedIssues)
	cur.Issues = merged.Issues
	cur.DroppedIssues = merged.DroppedIssues
	if setMeta {
		cur.RunPrior = runPrior
		cur.RunIncremental = runIncremental
	}
}

func (cp *archiveCheckpoint) setUserRunMeta(userID string, status storage.ArchiveRunStatus, note string) {
	if userID == "" || (status == "" && note == "") {
		return
	}
	if cp.UserStats == nil {
		cp.UserStats = make(map[string]*stagedUserStats)
	}
	cur := cp.UserStats[userID]
	if cur == nil {
		cur = &stagedUserStats{}
		cp.UserStats[userID] = cur
	}
	cur.RunStatus, cur.RunNote = status, note
}

func (cp *archiveCheckpoint) markUserMediaWork(userID string) {
	if userID == "" {
		return
	}
	if cp.UserStats == nil {
		cp.UserStats = make(map[string]*stagedUserStats)
	}
	cur := cp.UserStats[userID]
	if cur == nil {
		cur = &stagedUserStats{}
		cp.UserStats[userID] = cur
	}
	cur.MediaWork = true
}

// archiveCheckpoint 保存列表/关注归档的分段进度。Tasks 只在首次建立时排序一次，
// 后续切片按同一顺序继续，避免每次重新排序导致已处理用户被重排/重复。
type archiveCheckpoint struct {
	// Tasks 只用于兼容旧检查点（任务表与进度同 payload）。新写入走
	// archiveCheckpointProgress，任务快照单独存 job_checkpoint_tasks。
	Tasks      []archiveCheckpointTask `json:"tasks,omitempty"`
	Next       int                     `json:"next"`
	Stats      archiveStats            `json:"stats"`
	Members    *memberCheckpoint       `json:"members,omitempty"`
	Replay     *tweetMediaReplay       `json:"replay,omitempty"`
	TargetUser *xapi.User              `json:"targetUser,omitempty"`
	TargetList *xapi.List              `json:"targetList,omitempty"`
	// TargetListViewerKey 单独持久化 xapi.List.ViewerKey（该字段 json:"-"，随
	// TargetList 序列化会丢失，导致私有列表恢复后成员游标失效）。
	TargetListViewerKey string `json:"targetListViewerKey,omitempty"`
	// Replays 是按用户保留的重放状态；拆分执行允许不同目标的媒体子任务并发更新。
	// 旧字段 Replay 保留为最近一个状态的兼容镜像。
	Replays   map[string]*tweetMediaReplay `json:"replays,omitempty"`
	UserStats map[string]*stagedUserStats  `json:"userStats,omitempty"`
}

// archiveCheckpointProgress 是每个用户边界写入的进度部分（完整检查点状态的全部
// 可变字段，不含任务表）。
type archiveCheckpointProgress struct {
	Next                int                          `json:"next"`
	Stats               archiveStats                 `json:"stats"`
	Members             *memberCheckpoint            `json:"members,omitempty"`
	Replay              *tweetMediaReplay            `json:"replay,omitempty"`
	TargetUser          *xapi.User                   `json:"targetUser,omitempty"`
	TargetList          *xapi.List                   `json:"targetList,omitempty"`
	TargetListViewerKey string                       `json:"targetListViewerKey,omitempty"`
	Replays             map[string]*tweetMediaReplay `json:"replays,omitempty"`
	UserStats           map[string]*stagedUserStats  `json:"userStats,omitempty"`
}

func (cp archiveCheckpoint) progress() archiveCheckpointProgress {
	return archiveCheckpointProgress{
		Next:                cp.Next,
		Stats:               cp.Stats,
		Members:             cp.Members,
		Replay:              cp.Replay,
		TargetUser:          cp.TargetUser,
		TargetList:          cp.TargetList,
		TargetListViewerKey: cp.TargetListViewerKey,
		Replays:             cp.Replays,
		UserStats:           cp.UserStats,
	}
}

// replayFor 返回指定用户的媒体重放状态，兼容旧检查点只写 Replay 的格式。
func (cp archiveCheckpoint) replayFor(userID string) *tweetMediaReplay {
	if state := cp.Replays[userID]; state != nil {
		return state
	}
	if cp.Replay != nil && cp.Replay.UserID == userID {
		return cp.Replay
	}
	return nil
}

// setReplay 记录或清除指定用户的重放状态，同时维护 Replay 兼容镜像。
func (cp *archiveCheckpoint) setReplay(userID string, state *tweetMediaReplay) {
	if userID == "" {
		return
	}
	if state == nil {
		delete(cp.Replays, userID)
		if cp.Replay != nil && cp.Replay.UserID == userID {
			cp.Replay = nil
		}
		return
	}
	if cp.Replays == nil {
		cp.Replays = make(map[string]*tweetMediaReplay)
	}
	cp.Replays[userID] = state
	cp.Replay = state
}

func checkpointTasks(tasks []archiveUserTask) []archiveCheckpointTask {
	items := make([]archiveCheckpointTask, len(tasks))
	for i, task := range tasks {
		items[i] = archiveCheckpointTask{
			Index:        task.index,
			Order:        task.order,
			MissingMedia: task.missingMedia,
			PrimaryOnly:  task.primaryOnly,
			Overlap:      task.overlap,
			User:         task.user,
		}
	}
	return items
}

func (cp archiveCheckpoint) userTasks() []archiveUserTask {
	tasks := make([]archiveUserTask, len(cp.Tasks))
	for i, item := range cp.Tasks {
		tasks[i] = archiveUserTask{
			index:        item.Index,
			order:        item.Order,
			missingMedia: item.MissingMedia,
			primaryOnly:  item.PrimaryOnly,
			overlap:      item.Overlap,
			user:         item.User,
		}
	}
	return tasks
}

// loadArchiveCheckpointProgress 仅加载检查点进度（Next/Stats/Members/Replay），
// 不读取 job_checkpoint_tasks 表，避免在 saveArchiveCheckpoint 等高频路径
// 产生 O(用户数²) 的整表反序列化与读放大。
func (m *Manager) loadArchiveCheckpointProgress(ctx context.Context, jobID int64) (archiveCheckpoint, bool, error) {
	payload, ok, err := m.store.LoadJobCheckpoint(ctx, jobID)
	if err != nil {
		return archiveCheckpoint{}, false, err
	}
	if !ok {
		return archiveCheckpoint{}, false, nil
	}
	var cp archiveCheckpoint
	if err := json.Unmarshal(payload, &cp); err != nil {
		return m.discardCorruptCheckpoint(ctx, jobID, err)
	}
	return cp, true, nil
}

func (m *Manager) loadArchiveCheckpoint(ctx context.Context, jobID int64) (archiveCheckpoint, bool, error) {
	payload, ok, err := m.store.LoadJobCheckpoint(ctx, jobID)
	if err != nil {
		return archiveCheckpoint{}, false, err
	}
	tasksPayload, tasksOK, err := m.store.LoadJobCheckpointTasks(ctx, jobID)
	if err != nil {
		return archiveCheckpoint{}, false, err
	}
	if !ok && !tasksOK {
		return archiveCheckpoint{}, false, nil
	}
	var cp archiveCheckpoint
	if ok {
		if err := json.Unmarshal(payload, &cp); err != nil {
			return m.discardCorruptCheckpoint(ctx, jobID, err)
		}
	}
	if tasksOK {
		// 任务表单独存储；进度 payload 里不再带 tasks（旧检查点仍可能带，作为回退）。
		var tasks []archiveCheckpointTask
		if err := json.Unmarshal(tasksPayload, &tasks); err != nil {
			return m.discardCorruptCheckpoint(ctx, jobID, err)
		}
		cp.Tasks = tasks
	}
	return cp, true, nil
}

// discardCorruptCheckpoint 丢弃损坏的检查点后从头开始（媒体去重保证不会产生重复文件）。
func (m *Manager) discardCorruptCheckpoint(ctx context.Context, jobID int64, cause error) (archiveCheckpoint, bool, error) {
	log.Printf("job %d: discard corrupt archive checkpoint: %v", jobID, cause)
	_ = m.store.DeleteJobCheckpoint(ctx, jobID)
	m.clearCheckpointTasksCache(jobID)
	return archiveCheckpoint{}, false, nil
}

func (m *Manager) clearCheckpointTasksCache(jobID int64) {
	m.checkpointTasksMu.Lock()
	if m.checkpointTasksCache.loaded && (jobID == 0 || m.checkpointTasksCache.jobID == jobID) {
		m.checkpointTasksCache = checkpointTasksSnapshot{}
	}
	m.checkpointTasksMu.Unlock()
}

type stagedMerge struct {
	syncAll      bool
	userID       string
	extraFailed  int
	extraIssue   string
	includeIssue bool
}

func (m *Manager) saveArchiveCheckpoint(ctx context.Context, jobID int64, tasks []archiveUserTask, next int, stats archiveStats) error {
	_, err := m.saveArchiveCheckpointMerged(ctx, jobID, tasks, next, stats, stagedMerge{})
	return err
}

// saveArchiveCheckpointMerged 在同一检查点写事务内合并尚未计入任务总计的
// stagedUserStats 计数（syncAll 或指定已定稿用户），并更新 Next/Stats。
func (m *Manager) saveArchiveCheckpointMerged(ctx context.Context, jobID int64, tasks []archiveUserTask, next int, stats archiveStats, merge stagedMerge) (archiveStats, error) {
	if next < 0 {
		next = 0
	}
	if next > len(tasks) {
		next = len(tasks)
	}
	m.checkpointWriteMu.Lock()
	defer m.checkpointWriteMu.Unlock()
	cp, _, err := m.loadArchiveCheckpointProgress(ctx, jobID)
	if err != nil {
		return stats, err
	}
	if merge.syncAll {
		for _, staged := range cp.UserStats {
			if staged == nil {
				continue
			}
			delta := staged.unmergedCounters()
			stats.mergeNoUsers(delta)
			staged.markCountersMerged()
			issues, dropped := staged.unmergedIssues()
			stats.mergeIssues(issues, dropped)
			staged.markIssuesMerged()
		}
	}
	if merge.userID != "" {
		if staged := cp.UserStats[merge.userID]; staged != nil {
			delta := staged.unmergedCounters()
			stats.mergeNoUsers(delta)
			staged.markCountersMerged()
			if merge.includeIssue {
				issues, dropped := staged.unmergedIssues()
				stats.mergeIssues(issues, dropped)
				staged.markIssuesMerged()
			}
		}
	}
	if merge.extraFailed != 0 {
		stats.Failed += merge.extraFailed
	}
	if merge.extraIssue != "" {
		stats.addIssue(merge.extraIssue)
	}
	cp.Next, cp.Stats = next, stats
	cp.Members = nil
	cp.Tasks = nil
	if len(cp.Replays) > 0 || len(cp.UserStats) > 0 || cp.Replay != nil {
		completed := make(map[string]bool, next)
		for i := 0; i < next && i < len(tasks); i++ {
			completed[tasks[i].user.ID] = true
		}
		for userID := range cp.Replays {
			if completed[userID] {
				delete(cp.Replays, userID)
			}
		}
		for userID := range cp.UserStats {
			if completed[userID] {
				delete(cp.UserStats, userID)
			}
		}
		if cp.Replay != nil && completed[cp.Replay.UserID] {
			cp.Replay = nil
		}
		if cp.Replay != nil && next < len(tasks) && cp.Replay.UserID != tasks[next].user.ID {
			cp.Replay = nil
		}
	}
	if err := m.persistCheckpointTasks(ctx, jobID, tasks); err != nil {
		return stats, err
	}
	payload, err := json.Marshal(cp.progress())
	if err != nil {
		return stats, err
	}
	if err := m.store.SaveJobCheckpoint(ctx, jobID, payload); err != nil {
		return stats, err
	}
	return stats, nil
}

// updateArchiveCheckpointProgress 在写锁内读改写检查点进度部分，供拆分执行中
// 多个媒体子任务串行更新各自的 replay 状态。
func (m *Manager) updateArchiveCheckpointProgress(ctx context.Context, jobID int64, mutate func(*archiveCheckpoint)) error {
	m.checkpointWriteMu.Lock()
	defer m.checkpointWriteMu.Unlock()
	cp, _, err := m.loadArchiveCheckpointProgress(ctx, jobID)
	if err != nil {
		return err
	}
	mutate(&cp)
	cp.Tasks = nil
	payload, err := json.Marshal(cp.progress())
	if err != nil {
		return err
	}
	return m.store.SaveJobCheckpoint(ctx, jobID, payload)
}

// persistCheckpointTasks 写入任务表快照；同一任务切片只序列化/写入一次。
// 列表/关注归档每完成一个用户都会调用 saveArchiveCheckpoint，而任务切片在整轮
// 归档中不变——重复重写整张表是 O(用户数²) 的写放大。
func (m *Manager) persistCheckpointTasks(ctx context.Context, jobID int64, tasks []archiveUserTask) error {
	m.checkpointTasksMu.Lock()
	cached := m.checkpointTasksCache
	m.checkpointTasksMu.Unlock()
	if cached.loaded && cached.jobID == jobID && cached.count == len(tasks) &&
		(len(tasks) == 0 || &tasks[0] == cached.first) {
		return nil
	}
	payload, err := json.Marshal(checkpointTasks(tasks))
	if err != nil {
		return err
	}
	if err := m.store.SaveJobCheckpointTasks(ctx, jobID, payload); err != nil {
		return err
	}
	var first *archiveUserTask
	if len(tasks) > 0 {
		first = &tasks[0]
	}
	m.checkpointTasksMu.Lock()
	m.checkpointTasksCache = checkpointTasksSnapshot{jobID: jobID, first: first, count: len(tasks), loaded: true}
	m.checkpointTasksMu.Unlock()
	return nil
}

// yieldJob 在安全边界把任务放回队列并立即允许再次领取。刷新 enqueued_at 让其他
// 排队任务先获得执行槽；与本任务自身的检查点配合，恢复时不会重做已提交的用户。
func (m *Manager) yieldJob(ctx context.Context, job storage.Job, message string) {
	m.yieldJobAfter(ctx, job, message, 0)
}

// yieldLargeJob 与 yieldJob 相同，但下一轮排在其他等待任务之后（见 largeFollowingYieldDelay）。
func (m *Manager) yieldLargeJob(ctx context.Context, job storage.Job, message string) {
	m.yieldJobAfter(ctx, job, message, largeFollowingYieldDelay)
}

func (m *Manager) yieldJobAfter(ctx context.Context, job storage.Job, message string, yieldDelay time.Duration) {
	// 本段已有进展时清零限流/锁冲突的累计推迟：上限只约束“连续没有进展”的等待，
	// 否则大关注列表跨多个切片累积的旧推迟会在下一次限流时把任务判死。
	resetDefer := m.hasProgress(job.ID)
	var updated *storage.Job
	var err error
retryLoop:
	for attempt := 0; attempt < 3; attempt++ {
		updated, err = m.store.RequeueJobSegment(ctx, job.ID, time.Now().UTC(), message, resetDefer, yieldDelay)
		if err == nil {
			break
		}
		if attempt == 0 && storage.IsSQLiteBusyError(err) {
			break
		}
		if ctx.Err() != nil {
			break
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			break retryLoop
		case <-timer.C:
		}
	}
	if err != nil {
		if storage.IsSQLiteBusyError(err) {
			m.mu.Lock()
			m.pendingRequeue = &pendingJobRequeue{
				job:        job,
				retryAt:    time.Now().UTC(),
				message:    message,
				segment:    true,
				resetDefer: resetDefer,
				yieldDelay: yieldDelay,
			}
			m.mu.Unlock()
			log.Printf("defer yield requeue for job %d: %v", job.ID, err)
			return
		}
		log.Printf("yield job %d: %v", job.ID, err)
		job.Status = storage.JobFailed
		job.Error = fmt.Sprintf("任务重新入队失败: %v", err)
		job.Message = "任务无法重新入队，已终止"
		m.save(ctx, job)
		return
	}
	if updated != nil {
		m.addJobMetrics(job.ID, jobMetrics{Segments: 1})
		m.publishJob(ctx, "job.updated", *updated)
		return
	}
	// 任务在让出前已被取消/终态：清理缓存并发布当前终态，不能静默丢掉 canceled 事件。
	m.reconcileTerminalJob(ctx, job.ID)
}

type archiveProgress struct {
	downloading func(string)
	archived    func(archiveStats)
	// mediaBatchSink 非空时，推文阶段只落库推文与媒体清单并把批次交给回调推迟下载，
	// 由媒体子任务队列统一执行媒体下载。
	mediaBatchSink func(*preparedTweetMediaBatch) error
}

func (m *Manager) archiveUsers(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, pool xapi.Source, users []xapi.User, listEntity *storage.ListEntity, start float64, end float64) (archiveStats, error) {
	stats := archiveStats{}
	var tasks []archiveUserTask
	completed := 0
	resumed := false

	// 优先从检查点恢复：上一轮切片已完成的数据/失败队列都已提交，直接续跑。
	if cp, ok, err := m.loadArchiveCheckpoint(saveCtx, job.ID); err != nil {
		return stats, err
	} else if ok && len(cp.Tasks) > 0 {
		tasks = cp.userTasks()
		stats = cp.Stats
		completed = cp.Next
		if completed > len(tasks) {
			completed = len(tasks)
		}
		resumed = true
	}

	// 新批次先过滤，避免封禁用户占满批次名额。恢复快照时保留原下标，逐项跳过。
	suspendedIDs, suspendedNames, err := m.store.SuspendedMembers(saveCtx)
	if err != nil {
		return stats, err
	}
	isSuspended := func(user xapi.User) bool {
		return suspendedIDs[user.ID] || suspendedNames[strings.ToLower(user.ScreenName)]
	}
	recordSuspended := func(user xapi.User) {
		stats.SkippedUsers++
		stats.SuspendedUsers++
		if len(stats.SuspendedNames) < 5 {
			stats.SuspendedNames = append(stats.SuspendedNames, "@"+fallbackUserName(user))
		}
	}
	hasPrimary := pool != nil && pool.HasPrimary()
	if !resumed {
		if len(users) == 0 {
			return stats, nil
		}
		var overlapIDs map[string]bool
		if job.Kind == storage.JobKindFollowing {
			stats.FollowingCount = len(users)
			inputs, err := m.store.UserArchiveInputs(saveCtx)
			if err != nil {
				return stats, err
			}
			targets := make(map[string]bool, len(inputs))
			for _, input := range inputs {
				key := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(input)), "@")
				if key != "" {
					targets[key] = true
				}
			}
			// 先排除重叠目标，否则未同步的重叠用户会在每一轮占用批次名额。
			overlapIDs = make(map[string]bool)
			skipOverlap := followingSkipOverlap(cfg, job)
			eligible := make([]xapi.User, 0, len(users))
			for _, user := range users {
				if targets[user.ID] || targets[strings.ToLower(user.ScreenName)] {
					if !overlapIDs[user.ID] {
						overlapIDs[user.ID] = true
						stats.OverlapCount++
						if len(stats.OverlapNames) < 5 {
							stats.OverlapNames = append(stats.OverlapNames, "@"+fallbackUserName(user))
						}
					}
					if skipOverlap {
						stats.SkippedUsers++
						continue
					}
				}
				eligible = append(eligible, user)
			}
			users = eligible
		}
		if len(suspendedIDs)+len(suspendedNames) > 0 {
			eligible := make([]xapi.User, 0, len(users))
			for _, user := range users {
				if isSuspended(user) {
					recordSuspended(user)
					continue
				}
				eligible = append(eligible, user)
			}
			users = eligible
		}
		// BatchSize controls timeline archive rotation. Media-only jobs have their
		// own media cursor and continue to process every selected user.
		if job.BatchSize > 0 && job.ArchiveMode.IncludesTweets() {
			// 全文模式按最近全文归档时间轮转。
			var syncedAt map[string]time.Time
			var err error
			syncedAt, err = m.store.ListTweetSyncUpdatedAt(saveCtx)
			if err != nil {
				return stats, err
			}
			seenBatch := make(map[string]struct{}, len(users))
			for _, user := range users {
				if user.ID == "" {
					continue
				}
				if _, ok := seenBatch[user.ID]; ok {
					stats.SkippedUsers++
					continue
				}
				seenBatch[user.ID] = struct{}{}
				if shouldSkipArchiveUser(user, hasPrimary) {
					stats.SkippedUsers++
					stats.addIssue(fmt.Sprintf("跳过 @%s 的归档: 用户屏蔽或静音了本账号", fallbackUserName(user)))
					if touchErr := m.store.TouchTweetSync(saveCtx, user.ID); touchErr != nil {
						log.Printf("touch tweet sync for @%s: %v", fallbackUserName(user), touchErr)
					}
				}
			}
			users = selectArchiveBatchWithPrimary(users, syncedAt, job.BatchSize, hasPrimary)
			if len(users) == 0 {
				return stats, nil
			}
		} else if job.ArchiveMode.IncludesTweets() {
			seenSkipped := make(map[string]struct{}, len(users))
			for _, user := range users {
				if user.ID == "" || !shouldSkipArchiveUser(user, hasPrimary) {
					continue
				}
				if _, ok := seenSkipped[user.ID]; ok {
					continue
				}
				seenSkipped[user.ID] = struct{}{}
				if touchErr := m.store.TouchTweetSync(saveCtx, user.ID); touchErr != nil {
					log.Printf("touch tweet sync for @%s: %v", fallbackUserName(user), touchErr)
				}
			}
		}
		var skippedUsers int
		var skippedIssues []string
		var err error
		tasks, skippedUsers, skippedIssues, err = m.archiveUserTasksWithPrimary(ctx, users, hasPrimary)
		if err != nil {
			return stats, err
		}
		stats.SkippedUsers += skippedUsers
		stats.mergeIssues(skippedIssues, 0)
		if len(overlapIDs) > 0 {
			for i := range tasks {
				tasks[i].overlap = overlapIDs[tasks[i].user.ID]
			}
		}
		if len(tasks) == 0 {
			return stats, nil
		}
		if err := m.saveArchiveCheckpoint(saveCtx, job.ID, tasks, 0, stats); err != nil {
			return stats, err
		}
	}

	progressJob := job
	prefix := followingProgressPrefix(job)
	if job.Kind == storage.JobKindFollowing {
		stats.FollowingTotal = len(tasks)
		stats.Users = completed
	}

	addStats := func(delta archiveStats) {
		stats.mergeNoUsers(delta)
	}

	// 切换用户时立即发布，避免上个用户的更新节流掩盖当前用户。
	saveProgress := func(status storage.JobStatus, message string) {
		progressJob.Status = status
		progressJob.Progress = start + (end-start)*float64(completed)/float64(len(tasks))
		progressJob.Message = prefix + message
		progressJob.Error = ""
		m.save(saveCtx, progressJob)
	}
	lastProgressWrite := time.Time{}
	progress := &archiveProgress{}
	progress.downloading = func(activity string) {
		if job.Kind != storage.JobKindList {
			// 开始下载媒体时，保留当前用户或已归档数量。
			if progressJob.Status != storage.JobDownloading {
				progressJob.Status = storage.JobDownloading
				m.save(saveCtx, progressJob)
			}
			return
		}
		if time.Since(lastProgressWrite) >= progressWriteInterval {
			lastProgressWrite = time.Now()
			saveProgress(storage.JobDownloading, activity)
		}
	}
	if job.Kind == storage.JobKindUser {
		progress.archived = func(part archiveStats) {
			// 这里的 part 只包含本次切片已提交的内容。
			part.Tweets += stats.Tweets
			part.Downloaded += stats.Downloaded
			message := singleArchiveCount(job.ArchiveMode, part)
			if progressJob.Message != message && time.Since(lastProgressWrite) >= progressWriteInterval {
				lastProgressWrite = time.Now()
				saveProgress(storage.JobDownloading, message)
			}
		}
	}
	// finishTask 每完成一个用户即时写入：写放大主要来自"每个媒体"的进度保存；
	// 每用户的完成事件频率低，即时写入可让进度条保持准确。
	finishTask := func(done int) error {
		completed = done
		stats.Users++
		message := fmt.Sprintf("已同步用户 %d/%d", completed, len(tasks))
		if job.Kind == storage.JobKindUser {
			message = singleArchiveCount(job.ArchiveMode, stats)
		} else if job.Kind == storage.JobKindFollowing {
			message = stats.followingProgress(completed)
		}
		if stats.IncrementalUsers > 0 {
			message += fmt.Sprintf("，增量同步 %d", stats.IncrementalUsers)
		}
		saveProgress(storage.JobResolving, message)
		if err := m.saveArchiveCheckpoint(saveCtx, job.ID, tasks, done, stats); err != nil {
			return err
		}
		m.markProgress(job.ID)
		return nil
	}

	// 用户/关注归档逐个目标记录首次与增量采集量，供任务详情展示；写入失败只记日志，
	// 不影响归档本身。
	trackRuns := job.Kind == storage.JobKindUser || job.Kind == storage.JobKindFollowing
	runPipeline := archiveRunPipeline(job.ArchiveMode)
	recordRun := func(user xapi.User, delta archiveStats, status storage.ArchiveRunStatus, note string) {
		if !trackRuns || user.ID == "" {
			return
		}
		if status == "" {
			status = delta.runStatus
			note = delta.runNote
		}
		if status == "" {
			status = storage.ArchiveRunCompleted
			if delta.Failed > 0 {
				status = storage.ArchiveRunPartial
			}
		}
		if note == "" && len(delta.Issues) > 0 {
			note = delta.Issues[0]
		}
		if err := m.store.RecordArchiveRun(saveCtx, storage.ArchiveRunUpdate{
			JobID:       job.ID,
			UserID:      user.ID,
			ScreenName:  user.ScreenName,
			Name:        user.Name,
			Pipeline:    runPipeline,
			Incremental: delta.runIncremental,
			Prior:       delta.runPrior,
			Status:      status,
			Tweets:      delta.Tweets,
			Media:       delta.Downloaded,
			Existing:    delta.SkippedMedia,
			Failed:      delta.Failed,
			Error:       note,
		}); err != nil {
			log.Printf("record archive run for @%s (job=%d): %v", fallbackUserName(user), job.ID, err)
		}
	}

	finishSuspended := func(index int, user xapi.User) error {
		recordRun(user, archiveStats{}, storage.ArchiveRunSuspended, "目标账号已封禁")
		if !isSuspended(user) {
			if err := m.store.MarkTargetSuspended(saveCtx, user.ID, user.ScreenName); err != nil {
				return err
			}
		}
		recordSuspended(user)
		return finishTask(index + 1)
	}
	deferredPrimary := map[string]bool{}
	canDeferPrimaryRateLimit := func(idx int, task archiveUserTask) bool {
		if (!task.primaryOnly && !task.user.Protected) || deferredPrimary[task.user.ID] || pool == nil {
			return false
		}
		hasPublicRemaining := false
		for j := idx + 1; j < len(tasks); j++ {
			if !tasks[j].primaryOnly && !tasks[j].user.Protected {
				hasPublicRemaining = true
				break
			}
		}
		if !hasPublicRemaining {
			return false
		}
		return pool.Diagnostics().Available > 1
	}
	deferPrimaryTask := func(idx int) error {
		moved := tasks[idx]
		deferredPrimary[moved.user.ID] = true
		copy(tasks[idx:], tasks[idx+1:])
		tasks[len(tasks)-1] = moved
		for i := idx; i < len(tasks); i++ {
			tasks[i].order = i
		}
		m.clearCheckpointTasksCache(job.ID)
		return m.saveArchiveCheckpoint(saveCtx, job.ID, tasks, idx, stats)
	}

	if job.ArchiveMode == storage.ArchiveBoth && len(tasks) > 0 && completed < len(tasks) {
		return m.archiveUsersBoth(ctx, saveCtx, job, cfg, pool, tasks, listEntity, completed, stats, start, end)
	}
	sliceStart := time.Now()
	sliceStartIndex := completed
	for index := completed; index < len(tasks); index++ {
		task := tasks[index]
		// 只在用户边界让出：本用户的数据与失败队列已提交，下一个切片从这里继续。
		// 至少处理一个用户，避免预算为 0 时在同一位置反复让出。
		if index > sliceStartIndex && time.Since(sliceStart) >= archiveSliceBudget {
			if err := m.saveArchiveCheckpoint(saveCtx, job.ID, tasks, index, stats); err != nil {
				return stats, err
			}
			return stats, errYieldExecution
		}
		if err := ctx.Err(); err != nil {
			// 关停/取消：尽力保存边界进度，恢复时不必从头开始。
			_ = m.saveArchiveCheckpoint(saveCtx, job.ID, tasks, index, stats)
			return stats, err
		}
		if resumed && isSuspended(task.user) {
			if err := finishSuspended(index, task.user); err != nil {
				return stats, err
			}
			continue
		}
		message := fmt.Sprintf("同步用户 %d/%d @%s", task.order+1, len(tasks), fallbackUserName(task.user))
		switch job.Kind {
		case storage.JobKindFollowing:
			message = stats.followingProgress(completed) + "，正在采集 @" + fallbackUserName(task.user)
		case storage.JobKindUser:
			message = singleArchiveCount(job.ArchiveMode, stats)
		}
		if task.overlap {
			message += "（与单用户归档重叠）"
		}
		if job.Kind != storage.JobKindList || time.Since(lastProgressWrite) >= progressWriteInterval {
			saveProgress(storage.JobResolving, message)
			if job.Kind == storage.JobKindList {
				lastProgressWrite = time.Now()
			}
		}
		if task.user.Protected && task.user.ID != "" && pool != nil && pool.HasPrimary() {
			// 私密时间线固定使用主账号；在主循环内按用户惰性刷新关系，支持检查点断点续跑。
			refreshed, err := pool.GetUserByIDAsPrimary(ctx, task.user.ID)
			if err != nil {
				if errors.Is(err, xapi.ErrTargetSuspended) {
					if err := finishSuspended(index, task.user); err != nil {
						return stats, err
					}
					continue
				}
				_, limited := xapi.RateLimitRetryAt(err)
				if limited && canDeferPrimaryRateLimit(index, task) {
					if cpErr := deferPrimaryTask(index); cpErr != nil {
						return stats, cpErr
					}
					index--
					continue
				}
				if limited || isCancellation(ctx, err) || shouldAbortArchiveUsers(err) {
					if cpErr := m.saveArchiveCheckpoint(saveCtx, job.ID, tasks, index, stats); cpErr != nil && errors.Is(err, errYieldExecution) {
						return stats, cpErr
					}
					return stats, err
				}
				stats.Failed++
				stats.addIssue(fmt.Sprintf("读取 @%s 的主账号关系失败: %v", fallbackUserName(task.user), err))
				recordRun(task.user, archiveStats{}, storage.ArchiveRunFailed, fmt.Sprintf("读取主账号关系失败: %v", err))
				if job.ArchiveMode.IncludesTweets() {
					if touchErr := m.store.TouchTweetSync(saveCtx, task.user.ID); touchErr != nil {
						log.Printf("touch tweet sync for @%s: %v", fallbackUserName(task.user), touchErr)
					}
				}
				if err := finishTask(index + 1); err != nil {
					return stats, err
				}
				continue
			}
			task.user = refreshed
			if task.user.Blocking || task.user.Muting {
				recordRun(task.user, archiveStats{}, storage.ArchiveRunSkipped, "用户屏蔽或静音了本账号")
				stats.SkippedUsers++
				stats.addIssue(fmt.Sprintf("跳过 @%s 的归档: 用户屏蔽或静音了本账号", fallbackUserName(task.user)))
				if job.ArchiveMode.IncludesTweets() && task.user.ID != "" {
					if touchErr := m.store.TouchTweetSync(saveCtx, task.user.ID); touchErr != nil {
						log.Printf("touch tweet sync for @%s: %v", fallbackUserName(task.user), touchErr)
					}
				}
				if job.Kind == storage.JobKindFollowing {
					if err := finishTask(index + 1); err != nil {
						return stats, err
					}
					continue
				}
				completed = index + 1
				if err := m.saveArchiveCheckpoint(saveCtx, job.ID, tasks, index+1, stats); err != nil {
					return stats, err
				}
				continue
			}
		}
		delta, err := m.archiveUserWithBudget(ctx, saveCtx, job, cfg, pool, task.user, listEntity, progress, func() bool { return time.Since(sliceStart) >= archiveSliceBudget })
		addStats(delta)
		if err != nil {
			if errors.Is(err, xapi.ErrTargetSuspended) {
				if err := finishSuspended(index, task.user); err != nil {
					return stats, err
				}
				continue
			}
			if _, limited := xapi.RateLimitRetryAt(err); limited && canDeferPrimaryRateLimit(index, task) {
				recordRun(task.user, delta, storage.ArchiveRunRunning, "")
				if cpErr := deferPrimaryTask(index); cpErr != nil {
					return stats, cpErr
				}
				index--
				continue
			}
			var pathError *os.PathError
			var linkError *os.LinkError
			// 单个用户的时间线 401（私密/深翻页）而 Cookie 仍通过 /home 校验：只算该用户失败。
			userUnauthorized := !isCancellation(ctx, err) && xapi.IsUnauthorized(err) &&
				pool.RecheckDisabledClients(ctx)
			if !userUnauthorized && (isCancellation(ctx, err) || shouldAbortArchiveUsers(err) ||
				(!errors.Is(err, errUserDirectoryConflict) && !errors.As(err, &pathError) && !errors.As(err, &linkError))) {
				// 限流中止等：保存已完成用户，任务重新入队后从下一个用户继续。
				recordRun(task.user, delta, storage.ArchiveRunRunning, "")
				if cpErr := m.saveArchiveCheckpoint(saveCtx, job.ID, tasks, index, stats); cpErr != nil && errors.Is(err, errYieldExecution) {
					return stats, cpErr
				}
				return stats, err
			}
			// 单用户文件系统错误记录后继续；存储等基础设施错误必须上抛。
			stats.Failed++
			stats.addIssue(fmt.Sprintf("归档 @%s 失败: %v", fallbackUserName(task.user), err))
			log.Printf("archiveUser @%s: %v", fallbackUserName(task.user), err)
			recordRun(task.user, delta, storage.ArchiveRunFailed, err.Error())
			if job.ArchiveMode.IncludesTweets() && task.user.ID != "" {
				if touchErr := m.store.TouchTweetSync(saveCtx, task.user.ID); touchErr != nil {
					log.Printf("touch tweet sync for @%s: %v", fallbackUserName(task.user), touchErr)
				}
			}
			if err := finishTask(index + 1); err != nil {
				return stats, err
			}
			continue
		}
		recordRun(task.user, delta, "", "")
		if delta.Failed > 0 && job.ArchiveMode.IncludesTweets() && task.user.ID != "" {
			if touchErr := m.store.TouchTweetSync(saveCtx, task.user.ID); touchErr != nil {
				log.Printf("touch tweet sync for @%s: %v", fallbackUserName(task.user), touchErr)
			}
		}
		if err := finishTask(index + 1); err != nil {
			return stats, err
		}
	}
	// 持久化检查点留到写入任务终态时一起删除。
	m.clearCheckpointTasksCache(job.ID)
	return stats, nil
}

// archiveRunPipeline 区分全文与媒体两条增量水位线：两者的“首次归档”互相独立。
func archiveRunPipeline(mode storage.ArchiveMode) string {
	if mode.IncludesTweets() {
		return "tweets"
	}
	return "media"
}

func followingProgressPrefix(job storage.Job) string {
	if job.Kind != storage.JobKindFollowing {
		return ""
	}
	return fmt.Sprintf("关注 @%s：", strings.TrimPrefix(strings.TrimSpace(job.Input), "@"))
}

func (s archiveStats) followingProgress(completed int) string {
	if s.FollowingTotal == 0 {
		return fmt.Sprintf("已获取 %d 个关注用户，待处理用户 0", s.FollowingCount)
	}
	message := fmt.Sprintf("已处理用户 %d/%d", completed, s.FollowingTotal)
	// 旧检查点没有过滤前的关注人数，不能用本批任务数代替。
	if s.FollowingCount > 0 {
		message = fmt.Sprintf("已获取 %d 个关注用户，", s.FollowingCount) + message
	}
	return message
}

func singleArchiveCount(mode storage.ArchiveMode, stats archiveStats) string {
	switch mode {
	case storage.ArchiveTweets:
		return fmt.Sprintf("已归档 %d 条推文", stats.Tweets)
	case storage.ArchiveBoth:
		return fmt.Sprintf("已归档 %d 条推文，已下载 %d 个媒体文件", stats.Tweets, stats.Downloaded)
	default:
		return fmt.Sprintf("已归档 %d 个媒体文件", stats.Downloaded)
	}
}

// archiveUserTasksWithPrimary 过滤/去重待归档用户，返回任务列表、被跳过的用户数以及跳过的原因
// 条目（blocked/muted 以前被静默丢弃，现在计入 SkippedUsers + Issues，便于排障）。
func (m *Manager) archiveUserTasksWithPrimary(ctx context.Context, users []xapi.User, hasPrimary bool) ([]archiveUserTask, int, []string, error) {
	seen := map[string]struct{}{}
	tasks := make([]archiveUserTask, 0, len(users))
	userIDs := make([]string, 0, len(users))
	skipped := 0
	issues := []string{}
	for index, user := range users {
		if err := ctx.Err(); err != nil {
			return nil, skipped, issues, err
		}
		if user.ID == "" {
			continue
		}
		if shouldSkipArchiveUser(user, hasPrimary) {
			skipped++
			issues = append(issues, fmt.Sprintf("跳过 @%s 的归档: 用户屏蔽或静音了本账号", fallbackUserName(user)))
			continue
		}
		if _, ok := seen[user.ID]; ok {
			skipped++
			continue
		}
		seen[user.ID] = struct{}{}
		tasks = append(tasks, archiveUserTask{
			index: index,
			user:  user,
		})
		userIDs = append(userIDs, user.ID)
	}
	mediaCounts, err := m.store.UserEntityMediaCounts(ctx, userIDs)
	if err != nil {
		return nil, skipped, issues, err
	}
	for index := range tasks {
		user := tasks[index].user
		missingMedia := user.MediaCount
		if archived, ok := mediaCounts[user.ID]; ok {
			missingMedia = max(0, user.MediaCount-archived)
		}
		tasks[index].missingMedia = missingMedia
		tasks[index].primaryOnly = user.Protected && user.Following
	}
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].primaryOnly != tasks[j].primaryOnly {
			return tasks[i].primaryOnly
		}
		if tasks[i].missingMedia != tasks[j].missingMedia {
			return tasks[i].missingMedia > tasks[j].missingMedia
		}
		return tasks[i].index < tasks[j].index
	})
	for index := range tasks {
		tasks[index].order = index
	}
	return tasks, skipped, issues, nil
}

// archiveUserWithBudget 归档单个用户。shouldYield 非空时，媒体
// 时间线每处理完一页就检查一次；到预算后在页边界保存游标并返回 errYieldExecution，
// 让大账号不必一次占满唯一执行槽。
func (m *Manager) archiveUserWithBudget(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, pool xapi.Source, user xapi.User, listEntity *storage.ListEntity, progress *archiveProgress, shouldYield func() bool) (archiveStats, error) {
	stats := archiveStats{}
	release, waited, err := m.lockUser(ctx, user.ID)
	if err != nil {
		return stats, err
	}
	defer release()

	if _, err := m.store.UpsertUser(saveCtx, storageUser(user)); err != nil {
		return stats, err
	}
	document, err := m.store.FreezeJobStorage(saveCtx, job.ID)
	if err != nil {
		return stats, err
	}
	target, err := filestore.New(cfg)
	if err != nil {
		return stats, err
	}
	entity, dir, plans, err := m.ensureUserEntityWithPlans(saveCtx, target, document, user)
	if err != nil {
		return stats, err
	}
	stats.Users++
	if listEntity != nil && dir == "" && job.Kind == storage.JobKindFollowing {
		// 仅远端存储没有可链接的本地目录，仍保留用户的关注来源。
		if _, err := m.store.EnsureUserLink(saveCtx, user.ID, listEntity.ID, entity.Name); err != nil {
			return stats, err
		}
	}
	if listEntity != nil && dir != "" {
		if err := m.ensureUserLinkWithStore(saveCtx, target, *listEntity, user, dir); err != nil {
			var databaseError interface{ Code() int }
			if errors.As(err, &databaseError) {
				return stats, err
			}
			stats.Failed++
			stats.addIssue(fmt.Sprintf("创建 @%s 的归档链接失败: %v", fallbackUserName(user), err))
		} else if err := m.ensureUserKindLinksWithPlans(target, *listEntity, plans, dir); err != nil {
			var databaseError interface{ Code() int }
			if errors.As(err, &databaseError) {
				return stats, err
			}
			stats.Failed++
			stats.addIssue(fmt.Sprintf("创建 @%s 的归档目录链接失败: %v", fallbackUserName(user), err))
		}
	}
	if waited {
		stats.SkippedUsers++
		stats.runStatus, stats.runNote = storage.ArchiveRunSkipped, "其他任务正在归档该用户"
		return stats, nil
	}
	if user.Protected && !user.Following {
		stats.runStatus, stats.runNote = storage.ArchiveRunSkipped, "私密账号且本账号未关注，无法采集"
		if cfg.AutoFollowProtected && !user.Requested && pool != nil && pool.HasPrimary() {
			_ = pool.FollowUserAsPrimary(ctx, user)
		}
		if job.ArchiveMode.IncludesTweets() {
			if err := m.store.TouchTweetSync(saveCtx, user.ID); err != nil {
				log.Printf("touch tweet sync for @%s: %v", fallbackUserName(user), err)
			}
		}
		return stats, nil
	}
	if pool == nil {
		stats.Failed++
		stats.addIssue(fmt.Sprintf("读取 @%s 的媒体时间线失败: 没有可用 X 客户端", fallbackUserName(user)))
		stats.runStatus = storage.ArchiveRunFailed
		return stats, nil
	}
	if job.ArchiveMode.IncludesTweets() {
		part, err := m.archiveFullTimeline(ctx, saveCtx, job, cfg, pool, user, entity, dir, progress, shouldYield)
		stats.merge(part)
		stats.runIncremental, stats.runPrior = part.runIncremental, part.runPrior
		if err != nil {
			if fxTwitterTimelineEnabled() && !isCancellation(ctx, err) {
				var limited *xapi.RateLimitedError
				if errors.As(err, &limited) && limited.DailyBudget {
					// 每日预算耗尽时只跳过必须走 X 登录态的用户（如受保护账号），继续处理
					// 其余可走 FxTwitter 的公开账号，避免一个用户卡住整批归档。
					stats.Failed++
					stats.addIssue(fmt.Sprintf("读取 @%s 的推文时间线失败（需 X 登录态，等待每日配额恢复）: %v", fallbackUserName(user), err))
					stats.runStatus = storage.ArchiveRunFailed
					return stats, nil
				}
			}
			var databaseError interface{ Code() int }
			if isCancellation(ctx, err) || shouldAbortArchiveUsers(err) || errors.Is(err, xapi.ErrTargetSuspended) || errors.Is(err, errYieldExecution) || errors.As(err, &databaseError) || xapi.IsUnauthorized(err) {
				return stats, err
			}
			if _, limited := xapi.RateLimitRetryAt(err); limited {
				return stats, err
			}
			stats.Failed++
			stats.addIssue(fmt.Sprintf("读取 @%s 的推文时间线失败: %v", fallbackUserName(user), err))
			stats.runStatus = storage.ArchiveRunFailed
			return stats, nil
		}
		return stats, nil
	}

	opts := parserOptionsFromConfig(cfg)
	stats.runPrior = entity.LastSeenTweetID != ""
	scheduled := job.Source.Normalized() == storage.JobSourceSchedule
	fullScan := true
	if scheduled {
		// 定时运行默认增量早停（与全局 IncrementalArchive 开关无关）：媒体数没增长
		// 的用户直接跳过，不发时间线请求；每 7 天仍为该用户安排一次全量扫描，
		// 覆盖"删一条又发一条数量不变"、补预览图等增量检测看不到的变化。
		fullScan = mediaFullScanDue(entity, time.Now())
		if !fullScan {
			stats.runIncremental = entity.LastSeenTweetID != ""
			if user.MediaCount > 0 && entity.MediaCount.Valid && user.MediaCount <= int(entity.MediaCount.Int64) {
				stats.SkippedUsers++
				stats.runStatus, stats.runNote = storage.ArchiveRunUnchanged, "媒体数量未变化，未请求时间线"
				return stats, nil
			}
			opts.StopAtTweetID = entity.LastSeenTweetID
		}
	} else if cfg.IncrementalArchive && !job.Backfill && entity.LastSeenTweetID != "" {
		// 手动运行开启增量归档（且非回溯任务）时使用上次成功水位线早停。
		fullScan = false
		stats.runIncremental = true
		opts.StopAtTweetID = entity.LastSeenTweetID
	}

	downloaded, err := m.archiveMediaTimeline(ctx, saveCtx, job, cfg, pool, user, entity, dir, opts, progress, shouldYield)
	stats.merge(downloaded)
	if err != nil {
		var databaseError interface{ Code() int }
		if isCancellation(ctx, err) || shouldAbortArchiveUsers(err) || errors.Is(err, xapi.ErrTargetSuspended) || errors.Is(err, errYieldExecution) || errors.As(err, &databaseError) || xapi.IsUnauthorized(err) {
			return stats, err
		}
		// 单个用户的时间线错误（解析失败/游标异常等）不拖垮整个批次；分页游标已按
		// 已处理页保存，下一轮从这里继续。
		if _, limited := xapi.RateLimitRetryAt(err); limited {
			return stats, err
		}
		stats.Failed++
		stats.addIssue(fmt.Sprintf("读取 @%s 的媒体时间线失败: %v", fallbackUserName(user), err))
		stats.runStatus = storage.ArchiveRunFailed
		return stats, nil
	}
	if err := m.syncUserMediaCount(saveCtx, entity.ID, user.MediaCount); err != nil {
		return stats, err
	}
	if fullScan && !hasContentFilter(effectiveFilter(cfg, job)) {
		scannedAt := time.Now().UTC()
		if !entity.LastFullScanAt.Valid {
			// 首次全量扫描（升级或新用户）完成后，把基准时间按 user ID 确定性地
			// 提前 0~6 天。这样下一轮 7 天全量会自然分散到一周内，而不是所有用户
			// 在同一天集中触发。
			scannedAt = scannedAt.Add(-mediaFullScanStagger(user.ID))
		}
		if err := m.store.UpdateUserEntityLastFullScan(saveCtx, entity.ID, scannedAt); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

// mediaFullScanInterval 是定时任务对单个用户执行一次全量媒体扫描的周期。各用户的
// 完成时间不同，因此全量扫描自然错开，不会每周集中到同一次运行。
const mediaFullScanInterval = 7 * 24 * time.Hour

// mediaFullScanStaggerWindow 限制首次全量基准最多提前 6 天，给下一轮至少留 1 天，
// 避免刚扫完立刻又到期。
const mediaFullScanStaggerWindow = 6 * 24 * time.Hour

func mediaFullScanDue(entity storage.UserEntity, now time.Time) bool {
	if !entity.LastFullScanAt.Valid {
		return true
	}
	return now.Sub(entity.LastFullScanAt.Time) >= mediaFullScanInterval
}

// mediaFullScanStagger 用 user ID 做稳定散列，保证同一用户每次重启得到相同偏移。
func mediaFullScanStagger(userID string) time.Duration {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(userID))
	return time.Duration(hash.Sum64() % uint64(mediaFullScanStaggerWindow))
}

// archiveMediaTimeline 按页抓取 UserMedia 时间线：每页媒体处理完（可重试失败已写入
// 失败队列）才保存下一页游标；整轮成功结束后才推进 user_entities.last_seen_tweet_id。
// 限流/分段让出最多丢掉尚未处理的那一页，恢复时从保存的页继续。
// mediaSyncKey 按任务隔离媒体时间线游标。media_sync 表只以 user_id 为主键，
// 多个任务（手动/定时/不同过滤规则）交错处理同一用户时若共用 user.ID 会互相覆盖
// 未完成游标，导致大账号反复从头重扫。使用确定性任务前缀实现多任务独立恢复。
func mediaSyncKey(jobID int64, userID string) string {
	if jobID <= 0 {
		return userID
	}
	return fmt.Sprintf("job:%d:%s", jobID, userID)
}

func (m *Manager) archiveMediaTimeline(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, pool xapi.Source, user xapi.User, entity storage.UserEntity, dir string, opts parser.ParseOptions, progress *archiveProgress, shouldYield func() bool) (archiveStats, error) {
	stats := archiveStats{}
	if progress == nil {
		progress = &archiveProgress{}
	}
	filter := effectiveFilter(cfg, job)
	filteredJob := hasContentFilter(filter)
	syncKey := mediaSyncKey(job.ID, user.ID)
	state, err := m.store.GetMediaSync(saveCtx, syncKey)
	if err != nil {
		return stats, err
	}
	state.UserID = syncKey
	incrementalStopID := opts.StopAtTweetID
	// 过滤起始日期之前的推文反正会被丢弃：作为早停边界可省掉更早页面的请求。
	stopID := archiveStopID(incrementalStopID, filter)
	if state.StopID != stopID || state.Status == "completed" {
		// 全量/增量边界变化或上一轮已完成时，新一轮从顶部重新计数并清空待提交水位线。
		state.Cursor = ""
		state.StopID = stopID
		state.LastSeenTweetID = ""
		state.Count = 0
	}
	state.Status = "running"
	state.Error = ""
	if err := m.store.SaveMediaSync(saveCtx, state); err != nil {
		return stats, err
	}
	startCursor := state.Cursor

	for attempt := 0; attempt < 2; attempt++ {
		runStats := archiveStats{}
		var attemptDownloads time.Duration
		pageNewest := ""
		pagesSaved := 0
		walkStats, walkErr := pool.WalkUserMedia(ctx, user, xapi.UserMediaTimelineOptions{
			Cursor: state.Cursor,
			StopID: stopID,
			Parse:  opts,
		}, func(page xapi.UserMediaTimelinePage) error {
			if progress.downloading != nil && job.Kind == storage.JobKindList {
				progress.downloading(fmt.Sprintf("媒体归档 @%s：%d", fallbackUserName(user), state.Count+len(page.Tweets)))
			}
			downloadStarted := time.Now()
			delta, err := m.archiveTweetsBatch(ctx, saveCtx, job, cfg, user, entity, dir, page.Tweets, progress.downloading)
			attemptDownloads += time.Since(downloadStarted)
			if err != nil {
				return err
			}
			runStats.merge(delta)
			state.Count += len(page.Tweets)
			if len(page.Tweets) > 0 {
				if newest := newestTweetID(page.Tweets); newerTweetID(newest, pageNewest) {
					pageNewest = newest
				}
			}
			if page.Complete {
				// 整轮完成后游标清空；增量游标在下一轮成功结束后才前移。
				state.Cursor = ""
				state.Status = "completed"
				state.Error = ""
			} else {
				state.Cursor = page.Cursor
				if shouldYield != nil && shouldYield() {
					state.Status = "interrupted"
					state.Error = errYieldExecution.Error()
				} else {
					state.Status = "running"
					state.Error = ""
				}
			}
			state.StopID = stopID
			if newerTweetID(pageNewest, state.LastSeenTweetID) {
				state.LastSeenTweetID = pageNewest
			}
			if err := m.store.SaveMediaSync(saveCtx, state); err != nil {
				return err
			}
			m.markProgress(job.ID)
			if progress.archived != nil {
				progress.archived(runStats)
			}
			pagesSaved++
			if !page.Complete && state.Status == "interrupted" {
				return errYieldExecution
			}
			return nil
		})
		if walkStats.SkippedTweets > 0 {
			// 单条推文解析失败被 xclient 跳过（毒丸）：只记 Issue，继续翻页；最终游标
			// 会用 walkStats.LastSeenTweetID 越过它们。
			runStats.addIssue(fmt.Sprintf("跳过 @%s 的 %d 条无法解析的推文", fallbackUserName(user), walkStats.SkippedTweets))
		}
		stats.merge(runStats)
		m.addJobMetrics(job.ID, jobMetrics{
			APIRequests:  walkStats.Requests,
			Pages:        walkStats.Pages,
			APITime:      walkStats.APITime,
			DownloadTime: attemptDownloads,
		})
		if walkErr == nil {
			if pagesSaved == 0 && state.Status != "completed" {
				state.Cursor = ""
				state.Status = "completed"
				state.Error = ""
				if err := m.store.SaveMediaSync(saveCtx, state); err != nil {
					return stats, err
				}
			}
			cursor := state.LastSeenTweetID
			if newerTweetID(walkStats.LastSeenTweetID, cursor) {
				cursor = walkStats.LastSeenTweetID
			}
			if newerTweetID(pageNewest, cursor) {
				cursor = pageNewest
			}
			// 带内容过滤的任务只归档部分推文，不能推进共享的全量水位线，
			// 否则后续未过滤任务/定时任务会以该水位线早停并永久漏抓被过滤掉的旧内容。
			if !filteredJob {
				if err := m.advanceUserCursor(saveCtx, entity.ID, cursor); err != nil {
					return stats, err
				}
			}
			if job.Kind == storage.JobKindFollowing && incrementalStopID != "" {
				stats.IncrementalUsers = 1
			}
			return stats, nil
		}

		// 中断/失败时不把失败页的 walkStats.LastSeenTweetID 写入待提交水位线：
		// 只有已经通过 save(page) 落盘的成功页才允许推进 state.LastSeenTweetID，
		// 避免失败页中的推文在后续增量扫描里被永久跳过。
		if errors.Is(walkErr, errYieldExecution) {
			if state.Status != "interrupted" || state.Error != walkErr.Error() {
				state.Status = "interrupted"
				state.Error = walkErr.Error()
				_ = m.store.SaveMediaSync(saveCtx, state)
			}
			return stats, walkErr
		}
		if isCancellation(ctx, walkErr) {
			state.Status = "interrupted"
			state.Error = walkErr.Error()
			_ = m.store.SaveMediaSync(saveCtx, state)
			return stats, walkErr
		}
		if attempt == 0 && startCursor != "" && pagesSaved == 0 {
			staleCursor := xapi.IsInvalidTimelineCursor(walkErr) ||
				(xapi.IsUnauthorized(walkErr) && pool.RecheckDisabledClients(ctx))
			if staleCursor {
				// 保存的游标在首页即失效：清空后从第 0 页重翻。已下载的媒体会被去重跳过。
				state.Cursor = ""
				state.StopID = stopID
				state.LastSeenTweetID = ""
				state.Count = 0
				state.Status = "running"
				state.Error = ""
				if saveErr := m.store.SaveMediaSync(saveCtx, state); saveErr != nil {
					return stats, saveErr
				}
				startCursor = ""
				continue
			}
		}
		state.Status = "interrupted"
		state.Error = walkErr.Error()
		_ = m.store.SaveMediaSync(saveCtx, state)
		return stats, walkErr
	}
	return stats, errors.New("媒体时间线游标连续失效")
}

// archiveTweetsWithSeen 下载一批时间线推文的媒体，并推进该用户的增量游标。
// 相比只处理已解析推文的批次，它额外接收"本轮 timeline 见到的最新推文 ID"
// （含被 xclient 跳过的解析失败推文）。游标取它与成功解析推文 ID 的较大者，保证毒丸不会
// 让增量归档退化为全量重扫。
//
// 游标只要求"本轮的失败都已交给失败队列"：可重试的失败由 retryFailedTweets 补齐，
// 永久失效的媒体再怎么重扫也拿不回来。若要求零失败，一条长期失败的推文会让游标永远
// 停在旧位置，开了增量归档也等于每次全量扫描。只有失败未能入队时才不推进游标，
// 让下次归档重新扫到它。
func (m *Manager) archiveTweetsWithSeen(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, user xapi.User, entity storage.UserEntity, dir string, tweets []parser.TweetData, updateDownloading func(message string), seenLastID string) (archiveStats, error) {
	stats, err := m.archiveTweetsBatch(ctx, saveCtx, job, cfg, user, entity, dir, tweets, updateDownloading)
	if err != nil {
		return stats, err
	}
	if job.ArchiveMode.IncludesTweets() || len(tweets) == 0 {
		return stats, nil
	}
	// 游标取本轮见到的最新推文 ID（数值最大）。timeline 按时间倒序，但首页可能含
	// 置顶推文（ID 较旧却排在最前），若用 tweets[0].ID 作游标，下次增量归档会在首页
	// 对其精确命中而立即早停，漏掉比置顶更新的推文。无论开关是否开启都写入，切换
	// 开关后游标始终可用。写入失败需上抛日志，否则增量归档会因游标缺失而全量重扫。
	//
	// 策略：本函数成功返回时（可重试失败已入队、不可解析媒体只记 Issue）无条件推进
	// 游标——否则一条长期失败的推文会让"增量归档"退化为每次全量扫描。真正需要阻塞
	// 推进的只有"失败未能入队/写入失败"，那些路径直接 return error（本轮不写游标）。
	cursor := newestTweetID(tweets)
	if newerTweetID(seenLastID, cursor) {
		cursor = seenLastID
	}
	return stats, m.advanceUserCursor(saveCtx, entity.ID, cursor)
}

// archiveTweetsWithSeenProgress 是 archiveTweetsWithSeen 的拆分版本：progress 带有
// mediaBatchSink 时只准备并落库推文批次，把媒体下载推迟到媒体子任务队列。
func (m *Manager) archiveTweetsWithSeenProgress(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, user xapi.User, entity storage.UserEntity, dir string, tweets []parser.TweetData, updateDownloading func(message string), progress *archiveProgress, seenLastID string) (archiveStats, error) {
	if progress == nil || progress.mediaBatchSink == nil {
		return m.archiveTweetsWithSeen(ctx, saveCtx, job, cfg, user, entity, dir, tweets, updateDownloading, seenLastID)
	}
	prepared, stats, err := m.prepareTweetMediaBatch(ctx, saveCtx, job, cfg, user, entity, dir, tweets)
	if err != nil {
		return stats, err
	}
	if prepared != nil {
		if err := progress.mediaBatchSink(prepared); err != nil {
			return stats, err
		}
	}
	if job.ArchiveMode.IncludesTweets() || len(tweets) == 0 {
		return stats, nil
	}
	cursor := newestTweetID(tweets)
	if newerTweetID(seenLastID, cursor) {
		cursor = seenLastID
	}
	return stats, m.advanceUserCursor(saveCtx, entity.ID, cursor)
}

// pageMediaDownloadConcurrency 限制单页时间线内媒体 CDN 并发下载数。
// 仅并发 twimg CDN 文件拉取，不改变单任务串行调度与结果按原顺序提交语义。
var pageMediaDownloadConcurrency = 4

// archiveTweetsBatch 处理一批时间线推文的正文/媒体，但不推进增量游标。媒体时间线
// 按页调用它：每页的失败已写入失败队列后再保存分页游标，整轮结束后才统一前移游标。
func (m *Manager) archiveTweetsBatch(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, user xapi.User, entity storage.UserEntity, dir string, tweets []parser.TweetData, updateDownloading func(message string)) (archiveStats, error) {
	prepared, stats, err := m.prepareTweetMediaBatch(ctx, saveCtx, job, cfg, user, entity, dir, tweets)
	if err != nil || prepared == nil {
		return stats, err
	}
	part, err := m.downloadPreparedTweetMediaBatch(ctx, saveCtx, prepared, pageMediaDownloadConcurrency, updateDownloading)
	stats.merge(part)
	return stats, err
}

// advanceUserCursor 只前进不回退：并发/重扫场景下（例如同一用户被两个任务先后处理，
// 或上层传入的 entity 快照较旧）不能让一次旧结果把已推进的游标写回去。
func (m *Manager) advanceUserCursor(ctx context.Context, entityID int64, cursor string) error {
	if cursor == "" {
		return nil
	}
	return m.store.AdvanceUserEntityLastSeenTweet(ctx, entityID, cursor)
}

func (m *Manager) lockUser(ctx context.Context, userID string) (func(), bool, error) {
	if userID == "" {
		return func() {}, false, nil
	}
	m.userMu.Lock()
	lk, ok := m.userLocks[userID]
	if !ok {
		lk = &keyLock{ch: make(chan struct{}, 1)}
		lk.ch <- struct{}{}
		m.userLocks[userID] = lk
	}
	lk.waiters++
	m.userMu.Unlock()

	// 非阻塞尝试：立即拿到说明该用户当前未被归档。
	select {
	case <-lk.ch:
		return func() { m.releaseKeyLock(&m.userMu, m.userLocks, userID, lk) }, false, nil
	default:
	}
	// 需要等待：该用户正在被归档（"已在运行"）。
	select {
	case <-lk.ch:
		return func() { m.releaseKeyLock(&m.userMu, m.userLocks, userID, lk) }, true, nil
	case <-ctx.Done():
		m.abortKeyLock(&m.userMu, m.userLocks, userID, lk)
		return nil, true, ctx.Err()
	}
}

func (m *Manager) rememberFailedTweet(ctx context.Context, job storage.Job, entity storage.UserEntity, tweet parser.TweetData, err error) error {
	if entity.ID == 0 {
		cfg, cfgErr := m.store.GetConfig(ctx)
		if cfgErr != nil {
			return cfgErr
		}
		userID := tweet.Author.ID
		if userID == "" {
			userID = "tweet:" + tweet.ID
		}
		id, entityErr := m.store.EnsureRetryEntity(ctx, userID, tweet.Author.ScreenName, tweet.Author.Name, filepath.Clean(cfg.DownloadDir))
		if entityErr != nil {
			return entityErr
		}
		entity.ID = id
	}
	payload, marshalErr := json.Marshal(tweet)
	if marshalErr != nil {
		return marshalErr
	}
	_, createErr := m.store.CreateFailedTweet(ctx, storage.FailedTweet{
		JobID:    job.ID,
		EntityID: entity.ID,
		TweetID:  tweet.ID,
		Payload:  string(payload),
		Error:    err.Error(),
	})
	return createErr
}

type retryCheckpoint struct {
	AfterID int64 `json:"afterId"`
	UpperID int64 `json:"upperId"`
	Retried int   `json:"retried"`
}

func (m *Manager) retryFailedTweets(ctx context.Context, saveCtx context.Context, job storage.Job, cfg config.AppConfig, force bool) (int, error) {
	if !force && !cfg.AutoRetryFailed {
		return 0, nil
	}
	// 全局重试队列：用 TryLock 避免多个并发任务同时重试同一批 failed tweets，
	// 否则会因并发下载同一媒体而产生 (1) 副本。抢不到锁说明已有任务在重试，本次跳过。
	if !m.retryMu.TryLock() {
		return 0, nil
	}
	defer m.retryMu.Unlock()
	var state retryCheckpoint
	var items []storage.FailedTweet
	var err error
	if force {
		payload, ok, loadErr := m.store.LoadJobCheckpoint(saveCtx, job.ID)
		if loadErr != nil {
			return 0, loadErr
		}
		if ok {
			if err := json.Unmarshal(payload, &state); err != nil {
				log.Printf("job %d: discard corrupt retry checkpoint: %v", job.ID, err)
				_ = m.store.DeleteJobCheckpoint(saveCtx, job.ID)
				state = retryCheckpoint{}
			}
		}
		items, state.UpperID, err = m.store.ListFailedTweetsRetryRange(saveCtx, retryBatchLimit, state.AfterID, state.UpperID)
	} else {
		items, err = m.store.ListFailedTweetsForRetry(saveCtx, retryBatchLimit, false)
	}
	if err != nil {
		return 0, err
	}
	retried := state.Retried
	if force && len(items) == 0 {
		return retried, nil
	}
	const retryCheckpointFlushItems = 20
	const retryCheckpointFlushInterval = 2 * time.Second
	unsavedItems := 0
	lastFlush := time.Now()
	saveProgress := func(afterID int64) error {
		state.AfterID, state.Retried = afterID, retried
		payload, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err := m.store.SaveJobCheckpoint(saveCtx, job.ID, payload); err != nil {
			return err
		}
		m.markProgress(job.ID)
		unsavedItems = 0
		lastFlush = time.Now()
		return nil
	}
	flushPending := func(afterID int64) error {
		if !force || unsavedItems == 0 {
			return nil
		}
		return saveProgress(afterID)
	}
	if force {
		if err := saveProgress(state.AfterID); err != nil {
			return retried, err
		}
	}
	entityCache := make(map[int64]storage.UserEntity)
	jobCache := make(map[int64]storage.Job)
	sharedStore, storeErr := filestore.New(cfg)
	sliceStart := time.Now()
	processed := 0
	lastCompletedID := state.AfterID
	defer func() {
		if force && unsavedItems > 0 {
			if saveProgress(lastCompletedID) == nil {
				m.markProgress(job.ID)
			}
		}
	}()
	for index := 0; ; index++ {
		if force && index > 0 {
			lastCompletedID = items[index-1].ID
			unsavedItems++
			if unsavedItems >= retryCheckpointFlushItems || time.Since(lastFlush) >= retryCheckpointFlushInterval {
				if err := saveProgress(lastCompletedID); err != nil {
					return retried, err
				}
			}
		}
		if index == len(items) {
			if !force {
				break
			}
			if err := flushPending(lastCompletedID); err != nil {
				return retried, err
			}
			items, _, err = m.store.ListFailedTweetsRetryRange(saveCtx, retryBatchLimit, state.AfterID, state.UpperID)
			if err != nil {
				return retried, err
			}
			if len(items) == 0 {
				return retried, nil
			}
			index = 0
		}
		item := items[index]
		if ctx.Err() != nil {
			return retried, ctx.Err()
		}
		// 时间预算到点在条目边界让出。每条目的状态在处理结束时已写入/删除，
		// 重新入队后继续剩余条目，"全部重试"的语义不变（只是分成多个切片）。
		if processed > 0 && time.Since(sliceStart) >= retrySliceBudget {
			return retried, errYieldExecution
		}
		processed++
		entity, cachedEntity := entityCache[item.EntityID]
		if !cachedEntity {
			entity, err = m.store.GetUserEntity(saveCtx, item.EntityID)
			if err != nil {
				if touchErr := m.store.TouchFailedTweet(saveCtx, item.ID, err.Error()); touchErr != nil {
					return retried, touchErr
				}
				m.markProgress(job.ID)
				continue
			}
			entityCache[item.EntityID] = entity
		}
		var tweet parser.TweetData
		if err := json.Unmarshal([]byte(item.Payload), &tweet); err != nil {
			if touchErr := m.store.TouchFailedTweet(saveCtx, item.ID, err.Error()); touchErr != nil {
				return retried, touchErr
			}
			m.markProgress(job.ID)
			continue
		}
		original, cachedJob := jobCache[item.JobID]
		if !cachedJob {
			original, err = m.store.GetJob(saveCtx, item.JobID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					// Orphan row whose parent job was removed; delete so it does not spin every 30s forever.
					if delErr := m.store.DeleteFailedTweet(saveCtx, item.ID); delErr != nil {
						return retried, delErr
					}
					m.markProgress(job.ID)
					continue
				}
				return retried, err
			}
			jobCache[item.JobID] = original
		}
		retryJob := job
		retryJob.Filter, retryJob.FilterJSON = original.Filter, original.FilterJSON
		filter := effectiveFilter(cfg, retryJob)
		filterRetryTweet := func(candidate parser.TweetData) (parser.TweetData, bool) {
			if filter == nil || filter.IsEmpty() {
				return candidate, true
			}
			kept, ok := filterTweetByRules(candidate, filter)
			if !ok {
				return candidate, false
			}
			if len(kept.Media) > 0 && !filterAllowsAnyMedia(filter, kept) {
				return kept, false
			}
			return kept, true
		}
		if kept, ok := filterRetryTweet(tweet); !ok {
			if err := m.store.DeleteFailedTweet(saveCtx, item.ID); err != nil {
				return retried, err
			}
			m.markProgress(job.ID)
			continue
		} else {
			tweet = kept
		}
		refreshedMedia := false
		triedAuthRefresh := false
		parseOpts := parserOptionsFromConfig(cfg)
		if m.parser != nil && strings.TrimSpace(tweet.URL) != "" {
			if syndicationCfg, proxyErr := m.resolveAPIProxy(cfg); proxyErr == nil {
				if fresh, refreshErr := m.parser.ParseTweetLinkWithClient(ctx, tweet.URL, httpx.Client(syndicationCfg.ProxyURL, 20*time.Second), parseOpts); refreshErr == nil && downloadableMediaCount(fresh) > 0 {
					tweet.Media = mergeRefreshedMedia(tweet.Media, fresh.Media)
					refreshedMedia = true
				} else if _, limited := xapi.RateLimitRetryAt(refreshErr); limited {
					return retried, refreshErr
				}
			}
		}
		if !refreshedMedia && ctx.Err() == nil && strings.TrimSpace(tweet.ID) != "" {
			if fresh, refreshErr := m.FetchTweetWithFxTwitter(ctx, cfg, tweet.ID, parseOpts); refreshErr == nil && downloadableMediaCount(fresh) > 0 {
				tweet.Media = mergeRefreshedMedia(tweet.Media, fresh.Media)
				refreshedMedia = true
			}
		}
		if !refreshedMedia && ctx.Err() == nil && strings.TrimSpace(tweet.ID) != "" {
			triedAuthRefresh = true
			if fresh, refreshErr := m.FetchTweetWithAuth(ctx, cfg, tweet.ID, parseOpts); refreshErr == nil && downloadableMediaCount(fresh) > 0 {
				tweet.Media = mergeRefreshedMedia(tweet.Media, fresh.Media)
			} else if _, limited := xapi.RateLimitRetryAt(refreshErr); limited {
				return retried, refreshErr
			}
		}
		if ctx.Err() != nil {
			return retried, ctx.Err()
		}
		if kept, ok := filterRetryTweet(tweet); !ok {
			if err := m.store.DeleteFailedTweet(saveCtx, item.ID); err != nil {
				return retried, err
			}
			m.markProgress(job.ID)
			continue
		} else {
			tweet = kept
		}
		if err := m.store.RememberMediaContext(saveCtx, tweet); err != nil {
			return retried, err
		}
		target := sharedStore
		if target == nil || storeErr != nil {
			target, err = filestore.New(cfg)
			if err != nil {
				if touchErr := m.store.TouchFailedTweet(saveCtx, item.ID, err.Error()); touchErr != nil {
					return retried, touchErr
				}
				m.markProgress(job.ID)
				continue
			}
			sharedStore, storeErr = target, nil
		}
		dir := retryEntityDir(target, entity, tweet)
		opts := mediaDownloadOptions{
			store:                target,
			forceRetry:           force,
			skipForbiddenRefresh: triedAuthRefresh,
		}
		if !force && item.RetryCount >= maxFailedTweetRetries {
			opts.checkRetriesSince = item.CreatedAt
		}
		downloadable := false
		succeeded := 0
		var mediaErrors []string
		var lastErr error
		for mediaIndex, media := range tweet.Media {
			if !mediaAllowedByFilter(filter, media) {
				continue
			}
			mediaURL := bestMediaURL(media)
			if mediaURL == "" {
				// 该媒体不可解析，跳过它继续处理同一推文的其它媒体；若整条推文都没有
				// 可下载媒体，重试永远不会成功，直接清理队列条目（见下方 downloadable）。
				mediaErrors = append(mediaErrors, "媒体未解析到下载地址")
				continue
			}
			downloadable = true
			// 跳过已下载的媒体，避免重试时把之前已成功的部分再下一遍。
			result, err := m.downloadMediaWithContext(ctx, saveCtx, retryJob, cfg, opts, mediaURL, tweet.ID, dir, tweetFilename(cfg, tweet, mediaIndex), media.Type == parser.MediaPhoto, tweet.CreatedAt, media.PreviewURL)
			if err != nil {
				var databaseError interface{ Code() int }
				if isCancellation(ctx, err) || errors.As(err, &databaseError) {
					return retried, err
				}
				if isProxyFatalError(err) {
					return retried, err
				}
				if isDiskFatalError(err) {
					return retried, fmt.Errorf("磁盘写入失败，中止重试: %w", err)
				}
				if errors.Is(err, httpx.ErrBodyTooLarge) {
					mediaErrors = append(mediaErrors, "媒体文件过大，已跳过")
					continue
				}
				mediaErrors = append(mediaErrors, err.Error())
				if _, recordErr := m.store.CreateFailedMedia(saveCtx, storage.FailedMedia{JobID: job.ID, MediaURL: mediaURL, Error: err.Error()}); recordErr != nil {
					return retried, recordErr
				}
				lastErr = err
				continue
			}
			if isPersistentMediaSkipReason(result.skipReason) {
				mediaErrors = append(mediaErrors, result.skipReason)
			} else if result.unavailable {
				mediaErrors = append(mediaErrors, "媒体永久不可用")
			} else {
				succeeded++
			}
			if err := m.store.LinkRelatedTweetMedia(saveCtx, item.JobID, tweet, media); err != nil {
				return retried, err
			}
		}
		if len(tweet.Media) == 0 {
			mediaErrors = append(mediaErrors, "媒体未解析到下载地址")
		}
		status := "completed"
		if len(mediaErrors) > 0 {
			status = "failed"
			if succeeded > 0 {
				status = "partial"
			}
		}
		if err := m.store.SetTweetMediaResult(saveCtx, item.JobID, tweet.ID, status, strings.Join(mediaErrors, "; ")); err != nil {
			return retried, err
		}
		m.markProgress(job.ID)
		if !downloadable {
			// 没有任何可下载地址：写一条失败媒体记录留痕后删除队列条目，避免它按
			// 24h 退避被永久重试（历史版本已可能留下这类条目）。
			if _, err := m.store.CreateFailedMedia(saveCtx, storage.FailedMedia{JobID: job.ID, MediaURL: "", Error: "媒体未解析到下载地址"}); err != nil {
				return retried, err
			}
			if err := m.store.DeleteFailedTweet(saveCtx, item.ID); err != nil {
				return retried, err
			}
			m.markProgress(job.ID)
			continue
		}
		if lastErr == nil {
			if err := m.store.DeleteFailedTweet(saveCtx, item.ID); err != nil {
				return retried, err
			}
			m.markProgress(job.ID)
			if len(mediaErrors) == 0 {
				retried++
			}
		} else if ctx.Err() == nil {
			// 重试失败的条目续期排到队尾，避免持续失败的头部条目永远挡住后面的条目。
			if err := m.store.TouchFailedTweet(saveCtx, item.ID, lastErr.Error()); err != nil {
				return retried, err
			}
			m.markProgress(job.ID)
		}
	}
	return retried, nil
}

func parserOptionsFromConfig(cfg config.AppConfig) parser.ParseOptions {
	return parser.ParseOptions{IncludeNestedTweets: cfg.IncludeNestedTweetMedia}
}

func shouldAbortArchiveUsers(err error) bool {
	if isFatalMediaError(err) {
		return true
	}
	// X 轮换 queryId 后，逐个用户重试只会把同一个 404 重复 N 次并刷满 Issues；
	// 这是"需要升级程序"的配置级错误，直接中止整个任务并由 fail() 给出明确文案。
	if errors.Is(err, xapi.ErrQueryIDStale) {
		return true
	}
	return xapi.IsAllClientsRateLimited(err)
}

// queryIDStaleHint 给 ErrQueryIDStale 加上面向运维的明确提示，避免用户看到裸 404。
func queryIDStaleHint(err error) error {
	if !errors.Is(err, xapi.ErrQueryIDStale) {
		return err
	}
	return fmt.Errorf("X 接口 queryId 可能已失效，请升级程序后重试: %w", err)
}

// shouldRetryMediaError 判断下载失败的推文是否进入失败队列等待重试。永久失效
// （404/410/DMCA）、超限和未知媒体类型不重试；X 对过期的 video.twimg.com 签名例行
// 返回裸 403，那是瞬时状态，仍需要入队，否则增量游标会永远停在旧位置。
func shouldRetryMediaError(err error) bool {
	// 无法确定媒体类型（未知 Content-Type 且 URL/hint 都没有允许扩展名）是永久失败：
	// downloader 已改为直接报错而不是产出 .bin，重试同一 URL 结果不变。注意它**不**写入
	// 全局 unavailable_media（那份黑名单用于 X 侧永久失效，误判代价更高）。
	if errors.Is(err, downloader.ErrUnknownMediaType) {
		return false
	}
	// 超过下载器硬上限是确定性失败：重试只会反复拿到同一个 Content-Length。
	// 这类媒体按“超限跳过”统计，不进入失败重试队列。
	if errors.Is(err, httpx.ErrBodyTooLarge) {
		return false
	}
	return !isPermanentlyUnavailableMediaError(err)
}

// isPersistentMediaSkipReason 判断 unavailable_media 里的原因是否来自自动重试耗尽。
// 自动归档跳过这类媒体的回源请求，手动重试可以重新验证。
func isPersistentMediaSkipReason(reason string) bool {
	return strings.HasPrefix(reason, persistentSkipReasonPrefix+" ")
}

// 调用方持有媒体锁。旧失败队列只记录整条推文的重试次数；必须从失败日志核实
// 当前 URL 的次数。缺少历史的附件（包括刚刷新的签名 URL）继续尝试下载。
func (m *Manager) exhaustedMediaRetryReason(ctx context.Context, mediaURL string, since time.Time) (string, error) {
	messages, err := m.store.RecentAutomaticMediaRetryErrors(ctx, mediaURL, since, maxFailedTweetRetries)
	if err != nil || len(messages) < maxFailedTweetRetries {
		return "", err
	}
	for _, message := range messages {
		if isOversizedMediaErrorMessage(message) {
			return "", nil
		}
	}
	return persistentMediaSkipReason(len(messages), messages[0]), nil
}

// 旧版本会记录超限下载的失败日志，这些记录应交给下载器重新检查大小。
func isOversizedMediaErrorMessage(errText string) bool {
	return strings.Contains(errText, "媒体文件过大") || strings.Contains(errText, "响应体超过大小上限")
}

// persistentMediaSkipReason 把可能很长的 503/403 响应体压缩成可读的一行原因。
func persistentMediaSkipReason(retryCount int, errText string) string {
	errText = strings.Join(strings.Fields(strings.TrimSpace(errText)), " ")
	const maxErrTextRunes = 160
	if runes := []rune(errText); len(runes) > maxErrTextRunes {
		errText = string(runes[:maxErrTextRunes]) + "..."
	}
	if errText == "" {
		return fmt.Sprintf("%s %d 次仍失败", persistentSkipReasonPrefix, retryCount)
	}
	return fmt.Sprintf("%s %d 次仍失败: %s", persistentSkipReasonPrefix, retryCount, errText)
}

func isPermanentlyUnavailableMediaError(err error) bool {
	var statusErr *downloader.HTTPStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	if statusErr.StatusCode == http.StatusNotFound || statusErr.StatusCode == http.StatusGone {
		return true
	}
	return statusErr.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(statusErr.Payload), "dmca")
}

// isProxyFatalError 报告 err 是否为代理不可用（没有可用媒体代理、代理流量超限或停用）。
// 这类错误继续逐个媒体重试只会持续失败，应直接中止任务并给出明确文案。
func isProxyFatalError(err error) bool {
	return errors.Is(err, proxy.ErrNoAvailableProxy) ||
		errors.Is(err, httpx.ErrProxyQuotaExceeded) ||
		errors.Is(err, httpx.ErrProxyDisabled)
}

// isFatalMediaError 报告媒体下载错误是否应立即中止当前任务（磁盘致命错误或代理不可用）。
func isFatalMediaError(err error) bool {
	return isDiskFatalError(err) || isProxyFatalError(err)
}

// isDiskFatalError 报告 err 是否为磁盘/文件系统致命错误（空间不足/权限/只读），
// 继续下载只会持续失败。这类错误不写失败队列、不重试，直接中止整个归档任务。
func isDiskFatalError(err error) bool {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return true
	}
	// os.ErrPermission 也覆盖跨平台的权限错误。
	return errors.Is(err, os.ErrPermission)
}

// userEntityPlan 是一个需要登记的用户实体目录：parent 为父目录绝对路径，name 为目录名，
// kind 是该目录对应的媒体类型，primary 标记承载增量游标与统计的那一行，managed 表示
// 目录由媒体存储规则决定（而非归档功能自建的 users 目录）。
type userEntityPlan struct {
	parent  string
	name    string
	kind    config.AssetKind
	primary bool
	managed bool
	remote  bool
}

// userEntityPlansWithDocument 计算归档用户需要登记与创建的目录。媒体存储启用、且目录模板只依赖
// {kind}/{username} 时，实体目录直接与媒体落盘目录一致（默认模板即 <root>/image/<handle>
// 与 <root>/video/<handle>），不再生成额外的 users/ 层级。模板依赖推文级变量、或存储
// 未启用时，退回旧的 <root>/users/<显示名(handle)> 布局。
func (m *Manager) userEntityPlansWithDocument(target filestore.Store, document config.StorageDocument, user xapi.User) ([]userEntityPlan, error) {
	if user.ScreenName != "" && document.Enabled {
		plans := make([]userEntityPlan, 0, len(config.AssetKinds))
		for _, kind := range config.AssetKinds {
			rule, ruleTarget, err := document.Rule(kind)
			if err != nil {
				plans = nil
				break
			}
			rel, ok := filestore.TemplateUserDir(rule, kind, user.ScreenName)
			if !ok {
				plans = nil
				break
			}
			remote := ruleTarget.Type == "s3"
			parent := ""
			if remote {
				parent = path.Join("s3:"+ruleTarget.ID, path.Dir(rel))
			} else {
				baseRoot := strings.TrimSpace(ruleTarget.Root)
				if baseRoot == "" || !filepath.IsAbs(baseRoot) {
					baseRoot = target.Root()
				}
				parent = target.Join(baseRoot, path.Dir(rel))
			}
			plans = append(plans, userEntityPlan{
				parent:  parent,
				name:    path.Base(rel),
				kind:    kind,
				primary: kind == config.AssetImage,
				managed: true,
				remote:  remote,
			})
		}
		if len(plans) > 0 {
			// 模板不含 {kind} 时多个资源类型会渲染到同一目录，只保留一行。
			dedup := plans[:0]
			seen := make(map[string]bool, len(plans))
			for _, plan := range plans {
				key := plan.parent + "\x00" + plan.name
				if seen[key] {
					continue
				}
				seen[key] = true
				dedup = append(dedup, plan)
			}
			plans = dedup
			hasPrimary := false
			for _, plan := range plans {
				hasPrimary = hasPrimary || plan.primary
			}
			if !hasPrimary {
				plans[0].primary = true
			}
			return plans, nil
		}
	}
	return []userEntityPlan{{
		parent:  target.Join(target.Root(), "users"),
		name:    userDirectoryName(user),
		primary: true,
	}}, nil
}

// retryEntityDir 为失败推文重试解析本地落地目录。
// 当分类存储已关闭、实体却记录着 S3 虚拟路径（如 s3:<targetID>/...）或相对路径时，
// 绝不能拼接出相对路径写入进程当前工作目录，而是安全回退到 target.Root()/users/<name>。
func isVirtualRemoteParentDir(parent string) bool {
	if parent == "" || strings.Contains(parent, "://") {
		return true
	}
	for _, seg := range strings.Split(filepath.ToSlash(parent), "/") {
		if strings.HasPrefix(seg, "s3:") {
			return true
		}
	}
	return false
}

func retryEntityDir(target filestore.Store, entity storage.UserEntity, tweet parser.TweetData) string {
	parent := strings.TrimSpace(entity.ParentDir)
	name := strings.TrimSpace(entity.Name)
	if !isVirtualRemoteParentDir(parent) && filepath.IsAbs(parent) {
		if name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\") {
			return target.Join(parent, name)
		}
		return parent
	}
	fallbackName := name
	if fallbackName == "" || fallbackName == "." || fallbackName == ".." || strings.ContainsAny(fallbackName, "/\\") {
		fallbackName = userDirectoryName(xapi.User{
			ID:         entity.UserID,
			ScreenName: tweet.Author.ScreenName,
			Name:       tweet.Author.Name,
		})
	}
	if fallbackName == "" {
		return target.Root()
	}
	return target.Join(target.Root(), "users", fallbackName)
}

var errUserDirectoryConflict = errors.New("归档目录冲突")

// ensureUserEntityWithDocument 复用调用方已创建的 Store 与存储文档：列表归档会为每个成员
// 依次调用，Store 的构造（filepath.Abs + 代理校验）不必重复执行。
// 返回主实体（承载增量游标）与主目录。
func (m *Manager) ensureUserEntityWithDocument(ctx context.Context, target filestore.Store, document config.StorageDocument, user xapi.User) (storage.UserEntity, string, error) {
	entity, dir, _, err := m.ensureUserEntityWithPlans(ctx, target, document, user)
	return entity, dir, err
}

func (m *Manager) ensureUserEntityWithPlans(ctx context.Context, target filestore.Store, document config.StorageDocument, user xapi.User) (storage.UserEntity, string, []userEntityPlan, error) {
	plans, err := m.userEntityPlansWithDocument(target, document, user)
	if err != nil {
		return storage.UserEntity{}, "", nil, err
	}
	var primary storage.UserEntity
	var primaryDir string
	primaryRemote := false
	for _, plan := range plans {
		shared, err := m.store.UserEntityDirectoryShared(ctx, user.ID, plan.parent, plan.name)
		if err != nil {
			return storage.UserEntity{}, "", nil, err
		}
		if shared {
			return storage.UserEntity{}, "", nil, fmt.Errorf("%w: 归档目录 %s 已属于其他账号，需先分离已有文件", errUserDirectoryConflict, target.Join(plan.parent, plan.name))
		}
		existing, err := m.store.LocateUserEntity(ctx, user.ID, plan.parent)
		if err != nil {
			return storage.UserEntity{}, "", nil, err
		}
		name := plan.name
		if existing != nil && existing.Name != "" && existing.Name != name && !plan.managed {
			// 旧 users 布局的目录由归档功能自己创建，改名时可以整目录迁移并重写
			// downloads.file_path。新布局的目录由存储策略管理、文件名同样记录在
			// media_assets.key 里，直接改目录会让既有资产记录 404，因此只更新实体名，
			// 磁盘上的旧目录留给用户自行处理。
			shared, err := m.store.UserEntityDirectoryShared(ctx, user.ID, existing.ParentDir, existing.Name)
			if err != nil {
				return storage.UserEntity{}, "", nil, err
			}
			if shared {
				return storage.UserEntity{}, "", nil, fmt.Errorf("%w: 归档目录 %s 被多个账号共用，需先分离已有文件", errUserDirectoryConflict, target.Join(existing.ParentDir, existing.Name))
			}
			if name, err = m.renameEntityDir(ctx, target, existing.ParentDir, existing.Name, name, true); err != nil {
				return storage.UserEntity{}, "", nil, err
			}
		}
		entity, err := m.store.EnsureUserEntity(ctx, user.ID, plan.parent, name)
		if err != nil {
			return storage.UserEntity{}, "", nil, err
		}
		dir := ""
		if !plan.remote {
			dir = target.Join(entity.ParentDir, entity.Name)
			if err := target.MkdirAll(ctx, dir); err != nil {
				return storage.UserEntity{}, "", nil, err
			}
		}
		if plan.primary {
			primary, primaryDir, primaryRemote = entity, dir, plan.remote
		}
	}
	if !primaryRemote && primaryDir != "" {
		if err := m.refreshUserLinks(ctx, target, user.ID, primary.Name, primaryDir); err != nil {
			return storage.UserEntity{}, "", nil, err
		}
	}
	return primary, primaryDir, plans, nil
}

// renameEntityDir 把实体目录从 oldName 改名为 newName，按需同步改写 downloads.file_path，
// 返回之后应使用的目录名。list/following 仅存放符号链接目录，rewriteDownloads 为 false。
func (m *Manager) renameEntityDir(ctx context.Context, target filestore.Store, parentDir string, oldName string, newName string, rewriteDownloads bool) (string, error) {
	oldPath := target.Join(parentDir, oldName)
	newPath := target.Join(parentDir, newName)
	if err := target.Rename(ctx, oldPath, newPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("rename %s -> %s: source missing (%v); treating rename as already applied", oldPath, newPath, err)
			if rewriteDownloads {
				if _, rewriteErr := m.store.RewriteDownloadPathPrefix(ctx, oldPath, newPath); rewriteErr != nil {
					return "", fmt.Errorf("rewrite paths after missing source: %w", rewriteErr)
				}
			}
			return newName, nil
		}
		log.Printf("rename %s -> %s: %v; keep old directory name", oldPath, newPath, err)
		return oldName, nil
	}
	if rewriteDownloads {
		if _, err := m.store.RewriteDownloadPathPrefix(ctx, oldPath, newPath); err != nil {
			if rollbackErr := target.Rename(context.Background(), newPath, oldPath); rollbackErr != nil {
				return oldName, fmt.Errorf("rewrite paths: %w; rollback directory: %v", err, rollbackErr)
			}
			// 回滚成功后磁盘仍是旧目录，返回旧名让调用方在错误被忽略的场景下也不会
			// 拿空名字拼出父目录。
			return oldName, err
		}
	}
	return newName, nil
}

func (m *Manager) refreshUserLinks(ctx context.Context, target filestore.Store, userID string, name string, targetDir string) error {
	links, err := m.store.GetUserLinkTargets(ctx, userID)
	if err != nil {
		return err
	}
	if len(links) == 0 {
		return nil
	}
	for _, link := range links {
		if strings.HasPrefix(link.ListID, "following:") {
			continue
		}
		if link.Name != name {
			if _, err := m.store.EnsureUserLink(ctx, userID, link.ListEntityID, name); err != nil {
				return err
			}
		}
		listDir := target.Join(link.ListParentDir, link.ListName)
		if link.Name != "" && link.Name != name {
			_ = removeLinkPlaceholder(target.Join(listDir, link.Name))
		}
		if err := syncLink(target.Join(listDir, name), targetDir, target.Root()); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) ensureListEntity(ctx context.Context, cfg config.AppConfig, group string, id string, title string) (storage.ListEntity, error) {
	target, err := filestore.New(cfg)
	if err != nil {
		return storage.ListEntity{}, err
	}
	parent := target.Join(target.Root(), group)
	name := safeName(title)
	existing, err := m.store.LocateListEntity(ctx, id, parent)
	if err != nil {
		return storage.ListEntity{}, err
	}
	if existing != nil && existing.Name != "" && existing.Name != name {
		if name, err = m.renameEntityDir(ctx, target, existing.ParentDir, existing.Name, name, false); err != nil {
			return storage.ListEntity{}, err
		}
	}
	entity, err := m.store.EnsureListEntity(ctx, id, parent, name)
	if err != nil {
		return storage.ListEntity{}, err
	}
	return entity, target.MkdirAll(ctx, target.Join(entity.ParentDir, entity.Name))
}

// ensureUserKindLinks 在列表目录中为同一用户的其它本地媒体目录（如视频）创建带类型后缀
// 的链接（例如 alice.video），主链接保持目录原名指向图片目录，便于在关注/列表目录下
// 同时看到图片与视频。
func (m *Manager) ensureUserKindLinks(_ context.Context, target filestore.Store, listEntity storage.ListEntity, user xapi.User, document config.StorageDocument, primaryDir string) error {
	plans, err := m.userEntityPlansWithDocument(target, document, user)
	if err != nil {
		return err
	}
	return m.ensureUserKindLinksWithPlans(target, listEntity, plans, primaryDir)
}

func (m *Manager) ensureUserKindLinksWithPlans(target filestore.Store, listEntity storage.ListEntity, plans []userEntityPlan, primaryDir string) error {
	listDir := target.Join(listEntity.ParentDir, listEntity.Name)
	for _, plan := range plans {
		if plan.remote || plan.kind == "" || plan.kind == config.AssetImage {
			continue
		}
		targetDir := target.Join(plan.parent, plan.name)
		if filepath.Clean(targetDir) == filepath.Clean(primaryDir) {
			continue
		}
		if err := syncLink(target.Join(listDir, plan.name+"."+string(plan.kind)), targetDir, target.Root()); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) ensureUserLinkWithStore(ctx context.Context, target filestore.Store, listEntity storage.ListEntity, user xapi.User, targetDir string) error {
	name := filepath.Base(filepath.Clean(targetDir))
	if _, err := m.store.EnsureUserLink(ctx, user.ID, listEntity.ID, name); err != nil {
		return err
	}
	linkPath := target.Join(listEntity.ParentDir, listEntity.Name, name)
	return syncLink(linkPath, targetDir, target.Root())
}

// syncUserMediaCount 把用户在 X 上报告的媒体数写入实体。MediaCount 为 0 时通常意味着
// 本次 timeline 结果不可信（受保护/限流/接口降级），写 0 会覆盖掉历史值使"缺多少媒体"
// 的估算失真，因此只在 >0 时更新。
func (m *Manager) syncUserMediaCount(ctx context.Context, entityID int64, mediaCount int) error {
	if mediaCount <= 0 {
		return nil
	}
	return m.store.UpdateUserEntityMediaCount(ctx, entityID, mediaCount)
}

func (m *Manager) completeArchive(ctx context.Context, job storage.Job, stats archiveStats) {
	if job.Kind == storage.JobKindUser && stats.SuspendedUsers > 0 {
		job.TargetStatus = "suspended"
	}
	m.clearCheckpointTasksCache(job.ID)
	remainingFailedTweets, err := m.store.CountFailedTweetsForJob(ctx, job.ID)
	if stats.Failed > 0 || err != nil || remainingFailedTweets > 0 {
		job.Status = storage.JobCompletedWithErrors
	} else {
		job.Status = storage.JobCompleted
	}
	job.Progress = 1
	job.Message = followingProgressPrefix(job) + completionMessage(job, stats)
	job.Error = archiveStatsIssueSummary(stats)
	// 供 storage 在同一个终态事务里把精确采集量快照到调度执行记录。
	job.CollectedTweets = stats.Tweets
	job.CollectedMedia = stats.Downloaded
	job.CollectedStatsKnown = true
	m.save(ctx, job)
	if job.Status == storage.JobCompletedWithErrors {
		m.emitNotification(notify.Event{
			Type:     "job.completed_with_errors",
			Title:    fmt.Sprintf("任务部分失败 #%d · %s", job.ID, job.Title),
			Message:  job.Message,
			Severity: "warning",
			Data:     map[string]any{"jobId": job.ID, "kind": job.Kind, "status": job.Status, "error": job.Error},
		})
	} else {
		m.emitNotification(notify.Event{
			Type:     "job.completed",
			Title:    fmt.Sprintf("任务完成 #%d · %s", job.ID, job.Title),
			Message:  job.Message,
			Severity: "success",
			Data:     map[string]any{"jobId": job.ID, "kind": job.Kind, "status": job.Status},
		})
	}
}

// 仅处理明确指向任务目标的查询错误。资料查询失败时只能使用输入，分页失败则保留已解析的 ID 和用户名。
func (m *Manager) failTarget(ctx context.Context, job storage.Job, target xapi.User, err error) {
	if input, ok := archiveTarget(job); ok && errors.Is(err, xapi.ErrTargetSuspended) {
		if target.ID == "" && target.ScreenName == "" {
			target = input
		}
		job.TargetStatus = "suspended"
		if saveErr := m.store.MarkTargetSuspended(ctx, target.ID, target.ScreenName); saveErr == nil {
			m.completeArchive(ctx, job, archiveStats{SkippedUsers: 1})
			return
		} else {
			err = fmt.Errorf("保存目标账户封禁状态失败: %w", saveErr)
		}
	}
	m.fail(ctx, job, "", err)
}

func (m *Manager) fail(ctx context.Context, job storage.Job, mediaURL string, err error) {
	// 账号池全部限流不是任务失败：把任务放回队列并设置冷却时间，立即释放执行槽。
	// 限额恢复后同一任务会从已提交的进度/检查点继续。
	if retryAt, ok := xapi.RateLimitRetryAt(err); ok {
		pacing := xapi.IsPacingRateLimit(err)
		daily := xapi.IsDailyBudgetRateLimit(err)
		if pacing || daily || !m.rateLimitDeferExceeded(job, retryAt) {
			if m.requeueForRateLimit(ctx, job, retryAt, pacing, daily) {
				if !pacing {
					m.emitNotification(notify.Event{
						Type:     "account.rate_limited",
						Title:    fmt.Sprintf("账号池限流冷却 #%d", job.ID),
						Message:  fmt.Sprintf("任务「%s」已延后至 %s 重试", job.Title, retryAt.UTC().Format(time.RFC3339)),
						Severity: "warning",
						Data:     map[string]any{"jobId": job.ID, "retryAt": retryAt.UTC().Format(time.RFC3339)},
					})
				}
				return
			}
		} else {
			err = fmt.Errorf("限流累计推迟超过 %s，任务不再重试: %w", maxRateLimitDefer, err)
		}
	}
	// SQLite 锁冲突（如外部进程短时锁库）属于可恢复的瞬态错误：保留检查点并短退避重排，
	// 避免大关注列表等长任务因为一次锁超时直接失败并丢失进度。
	if storage.IsSQLiteBusyError(err) {
		wait := max(sqliteBusyRequeueDelay, time.Second)
		progressed := m.hasProgress(job.ID)
		busy := time.Duration(job.SQLiteBusySeconds) * time.Second
		if progressed {
			busy = 0
		}
		if busy+wait <= maxSQLiteBusyDefer {
			if requeueErr := m.requeueOrDefer(ctx, pendingJobRequeue{
				job: job, retryAt: time.Now().Add(wait), deferBy: wait, resetDefer: progressed,
				message: fmt.Sprintf("数据库暂时繁忙，约 %s 后继续", wait.Round(time.Second)),
			}); requeueErr == nil {
				return
			} else {
				err = fmt.Errorf("任务重新入队失败: %w", requeueErr)
			}
		} else {
			err = fmt.Errorf("数据库长时间被锁定，已停止重试: %w", err)
		}
	}
	err = queryIDStaleHint(err)
	m.clearCheckpointTasksCache(job.ID)
	if mediaURL != "" {
		_, _ = m.store.CreateFailedMedia(ctx, storage.FailedMedia{JobID: job.ID, MediaURL: mediaURL, Error: err.Error()})
	}
	job.Status = storage.JobFailed
	job.Progress = 1
	job.Message = failureMessage(job, err)
	job.Error = enhanceErrorContext(job, mediaURL, err)
	m.save(ctx, job)
	m.emitNotification(notify.Event{
		Type:     "job.failed",
		Title:    fmt.Sprintf("任务失败 #%d · %s", job.ID, job.Title),
		Message:  job.Error,
		Severity: "error",
		Data:     map[string]any{"jobId": job.ID, "kind": job.Kind, "error": job.Error},
	})
}

// failureMessage 根据任务类型和错误类型生成用户友好的失败消息
func failureMessage(job storage.Job, err error) string {
	if err == nil {
		return "任务失败"
	}

	// 根据任务类型提供更具体的消息
	switch job.Kind {
	case storage.JobKindTweetLink:
		if job.ArchiveMode == storage.ArchiveMedia {
			return "推文媒体下载失败"
		}
		return "推文归档失败"
	case storage.JobKindMediaURL:
		return "媒体下载失败"
	case storage.JobKindUser:
		return "用户归档失败"
	case storage.JobKindList:
		return "列表归档失败"
	case storage.JobKindBookmarks:
		return "书签归档失败"
	case storage.JobKindLikes:
		return "点赞归档失败"
	case storage.JobKindThread:
		return "长串归档失败"
	case storage.JobKindSearch:
		return "搜索归档失败"
	case storage.JobKindFollowing:
		return "关注归档失败"
	case storage.JobKindFailedRetry:
		return "失败重试任务失败"
	case storage.JobKindAssetMigration:
		return "归档迁移失败"
	default:
		return "任务失败"
	}
}

var (
	httpStatus401Pattern = regexp.MustCompile(`(?i)\b(?:http\s*|status(?:\s+code)?[\s:=]+)?401\b(?:\s+unauthorized)?`)
	httpStatus403Pattern = regexp.MustCompile(`(?i)\b(?:http\s*|status(?:\s+code)?[\s:=]+)?403\b(?:\s+forbidden)?`)
	httpStatus404Pattern = regexp.MustCompile(`(?i)\b(?:http\s*|status(?:\s+code)?[\s:=]+)?404\b(?:\s+not\s+found)?`)
)

func hasHTTPStatusToken(errMsg string, code string, pattern *regexp.Regexp) bool {
	for _, loc := range pattern.FindAllStringIndex(errMsg, -1) {
		before := errMsg[:loc[0]]
		// Avoid matching a 3-digit HTTP status embedded inside a numeric ID or path segment like /status/12340456.
		if strings.HasSuffix(before, "id=") || strings.HasSuffix(before, "id:") {
			continue
		}
		if loc[0] > 0 {
			prev := errMsg[loc[0]-1]
			if prev == '/' || prev == '-' || prev == '_' || (prev >= '0' && prev <= '9') {
				continue
			}
		}
		if loc[1] < len(errMsg) {
			next := errMsg[loc[1]]
			if next == '/' || next == '-' || next == '_' || (next >= '0' && next <= '9') {
				continue
			}
		}
		if strings.Contains(errMsg[loc[0]:loc[1]], code) {
			return true
		}
	}
	return false
}

// enhanceErrorContext 为错误信息添加上下文，使其更易于排查
func enhanceErrorContext(job storage.Job, mediaURL string, err error) string {
	if err == nil {
		return ""
	}

	errMsg := err.Error()
	lower := strings.ToLower(errMsg)
	var contextParts []string

	// 添加媒体 URL 上下文（如果有）；用户/列表任务则显示输入目标，
	// 否则多条任务同时失败时无法判断是哪一条出的问题。
	if mediaURL != "" {
		// 只显示简短的 URL 标识，避免超长 URL 破坏界面（按 rune 截断避免切碎 UTF-8）。
		displayURL := mediaURL
		if runes := []rune(mediaURL); len(runes) > 100 {
			displayURL = string(runes[:97]) + "..."
		}
		contextParts = append(contextParts, fmt.Sprintf("媒体URL: %s", displayURL))
	} else if job.Input != "" && job.Kind != storage.JobKindTweetLink && job.Kind != storage.JobKindMediaURL && !strings.Contains(errMsg, job.Input) {
		contextParts = append(contextParts, fmt.Sprintf("目标: %s", job.Input))
	}

	// 添加常见错误的用户友好提示。底层错误已经带了可操作建议（含"提示:"）时
	// 不再重复追加，避免同一条建议出现两次。
	if !strings.Contains(errMsg, "提示:") {
		switch {
		case strings.Contains(errMsg, "用户不可用") || strings.Contains(errMsg, "UserUnavailable"):
			contextParts = append(contextParts, "提示: 账号可能已冻结/注销/受限；若多个不同账号都报此错误，多半是 X Cookie 已失效，请在「设置 → X 账号池」检测并重新导入 Cookie")
		case strings.Contains(lower, "timeout") || strings.Contains(errMsg, "超时"):
			contextParts = append(contextParts, "提示: 网络超时，请检查网络连接或代理设置")
		case hasHTTPStatusToken(errMsg, "403", httpStatus403Pattern) || strings.Contains(lower, "forbidden"):
			contextParts = append(contextParts, "提示: 访问被拒绝，可能需要刷新 X 账号凭据")
		case hasHTTPStatusToken(errMsg, "404", httpStatus404Pattern) || strings.Contains(lower, "not found"):
			contextParts = append(contextParts, "提示: 资源不存在，可能已被删除")
		case hasHTTPStatusToken(errMsg, "401", httpStatus401Pattern) || strings.Contains(lower, "unauthorized"):
			contextParts = append(contextParts, "提示: 认证失败，请在「设置 → X 账号池」检测账号，必要时重新导入 Cookie")
		case strings.Contains(lower, "proxy") || strings.Contains(errMsg, "代理"):
			contextParts = append(contextParts, "提示: 代理连接问题，请检查代理设置")
		case strings.Contains(lower, "no space") || strings.Contains(errMsg, "ENOSPC"):
			contextParts = append(contextParts, "提示: 磁盘空间不足")
		case strings.Contains(lower, "permission") || strings.Contains(errMsg, "EACCES"):
			contextParts = append(contextParts, "提示: 权限不足，请检查下载目录权限")
		}
	}

	if len(contextParts) > 0 {
		// 单行拼接：任务中心按换行拆分错误做聚合，多行上下文会被当成多条
		// 独立失败，用户看到的是"部分失败 (N 项)"而不是一次失败的原因。
		return fmt.Sprintf("%s；%s", errMsg, strings.Join(contextParts, "；"))
	}

	return errMsg
}

// rateLimitDeferExceeded 判断本次限流等待是否会让任务累计推迟超过上限。
func (m *Manager) rateLimitDeferExceeded(job storage.Job, retryAt time.Time) bool {
	wait := time.Until(retryAt)
	if wait < time.Second {
		wait = time.Second
	}
	deferred := time.Duration(job.DeferredSeconds) * time.Second
	if m.hasProgress(job.ID) {
		// 本次执行已有进展：上限只约束“连续没有进展”的推迟。
		deferred = 0
	}
	return deferred+wait > maxRateLimitDefer
}

func (m *Manager) hasProgress(jobID int64) bool {
	m.metricsMu.Lock()
	defer m.metricsMu.Unlock()
	return m.progressed[jobID]
}

// requeueForRateLimit 把限流任务置为 pending 并推迟到 retryAt。返回 true 表示已经
// 处理（包括任务在此期间被用户取消/进入终态，无需再写失败态）。配额内匀速和
// 等待日预算恢复均不累计上游限流退避时间。
func (m *Manager) requeueForRateLimit(ctx context.Context, job storage.Job, retryAt time.Time, pacing, daily bool) bool {
	wait := time.Until(retryAt)
	if wait < time.Second {
		wait = time.Second
	}
	req := pendingJobRequeue{job: job, retryAt: time.Now().Add(wait), rateLimited: true, resetDefer: m.hasProgress(job.ID)}
	if daily {
		req.message = fmt.Sprintf("X 账号每日请求预算已耗尽，约 %s 后继续", wait.Round(time.Second))
	} else if pacing {
		req.message = fmt.Sprintf("接口配额匀速等待，约 %s 后继续", wait.Round(time.Second))
	} else {
		deferred := time.Duration(job.DeferredSeconds) * time.Second
		if req.resetDefer {
			deferred = 0
		}
		req.message = fmt.Sprintf("账号池限流，累计推迟约 %s，约 %s 后继续",
			(deferred + wait).Round(time.Second), wait.Round(time.Second))
		req.deferBy = wait
	}
	return m.requeueOrDefer(ctx, req) == nil
}

// 重排写入本身也可能被锁住。保留原始恢复时间和推迟原因，解锁后仅在写入成功时计时一次。
func (m *Manager) requeueOrDefer(ctx context.Context, req pendingJobRequeue) error {
	var (
		updated *storage.Job
		err     error
	)
	switch {
	case req.rateLimited:
		updated, err = m.store.RequeueJobAtWithDefer(ctx, req.job.ID, req.retryAt, req.message, req.deferBy, req.resetDefer)
	case req.segment:
		updated, err = m.store.RequeueJobSegment(ctx, req.job.ID, req.retryAt, req.message, req.resetDefer, req.yieldDelay)
	default:
		updated, err = m.store.RequeueJobForSQLiteBusy(ctx, req.job.ID, req.retryAt, req.message, req.deferBy, req.resetDefer)
	}
	if err != nil {
		if storage.IsSQLiteBusyError(err) {
			m.mu.Lock()
			m.pendingRequeue = &req
			m.mu.Unlock()
			log.Printf("defer pending requeue for job %d: %v", req.job.ID, err)
			return nil
		}
		log.Printf("requeue job %d: %v", req.job.ID, err)
		return err
	}
	if updated != nil {
		if req.segment {
			m.addJobMetrics(req.job.ID, jobMetrics{Segments: 1})
		} else if req.rateLimited {
			m.addJobMetrics(req.job.ID, jobMetrics{RateLimitYields: 1})
		}
		m.publishJob(ctx, "job.updated", *updated)
		return nil
	}
	// requeueJobAt 只更新活动状态；updated == nil 表示任务已被取消或完成，不能复活。
	m.reconcileTerminalJob(ctx, req.job.ID)
	return nil
}

// reconcileTerminalJob 在重排/让出被存储层拒绝（updated == nil）后同步当前终态，
// 清理检查点缓存与指标并补发终态事件。
func (m *Manager) reconcileTerminalJob(ctx context.Context, jobID int64) {
	current, err := m.store.GetJob(ctx, jobID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("load terminal job %d after rejected requeue: %v", jobID, err)
		}
		return
	}
	if !storage.IsTerminalJobStatus(current.Status) {
		return
	}
	_ = m.store.DeleteJobCheckpoint(ctx, jobID)
	m.clearCheckpointTasksCache(jobID)
	m.publishJob(ctx, "job.updated", current)
	m.logJobMetrics(current)
}

func (m *Manager) save(ctx context.Context, job storage.Job) {
	_ = m.saveJob(ctx, job, true)
}

// saveJob 保存任务状态并返回最终错误。deferBusy 为 true 时终态写入遇到
// SQLITE_BUSY/上下文取消会登记到 pendingTerminal，等待调度循环用独立上下文补写。
func (m *Manager) saveJob(ctx context.Context, job storage.Job, deferBusy bool) error {
	terminal := storage.IsTerminalJobStatus(job.Status)
	// SQLite 锁冲突已等过 busy_timeout，交还调度器，避免占着执行槽反复等待。
	// 其他终态写入错误短退避重试最多 3 次，进度更新只尝试一次。
	maxAttempts := 1
	if terminal {
		maxAttempts = 3
	}
	deferTerminal := func(err error) {
		if !terminal || !deferBusy {
			return
		}
		if storage.IsSQLiteBusyError(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			m.mu.Lock()
			if m.pendingTerminal == nil {
				saved := job
				m.pendingTerminal = &saved
			}
			m.mu.Unlock()
		}
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				deferTerminal(lastErr)
				log.Printf("save job %d canceled during retry: %v", job.ID, lastErr)
				return lastErr
			case <-timer.C:
			}
		}
		updated, err := m.store.UpdateJobAndGet(ctx, job)
		if err != nil {
			if terminal && storage.IsSQLiteBusyError(err) {
				deferTerminal(err)
				log.Printf("defer terminal update for job %d: %v", job.ID, err)
				return err
			}
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if updated != nil {
			if terminal {
				m.clearCheckpointTasksCache(job.ID)
			}
			m.publishJob(ctx, "job.updated", *updated)
			if terminal {
				m.logJobMetrics(*updated)
			}
		} else if terminal {
			// 任务已被取消/终态抢先写入：清理检查点缓存与指标，避免泄漏；不发布
			// 被拒绝的旧状态（否则会用 completed 覆盖前端的 canceled）。
			m.clearCheckpointTasksCache(job.ID)
			m.logJobMetrics(job)
		}
		return nil
	}
	if lastErr == nil {
		lastErr = ctx.Err()
	}
	deferTerminal(lastErr)
	log.Printf("save job %d (terminal=%v, attempts=%d): %v", job.ID, terminal, maxAttempts, lastErr)
	return lastErr
}

func (m *Manager) cancel(ctx context.Context, job storage.Job) {
	m.clearCheckpointTasksCache(job.ID)
	job.Status = storage.JobCanceled
	job.Progress = 1
	job.Message = "已取消"
	job.Error = ""
	m.save(ctx, job)
}

// handleInterrupt 收尾被取消或因关停中断的任务。仅当 DB 状态为 canceled（用户主动取消）
// 时持久化 canceled；进程关停（ctx 取消但 DB 未取消）时保留 Downloading/Resolving 中间
// 状态，由 RequeueInterruptedJobs 在下次启动恢复——避免优雅关停的任务被标记为已取消而
// 不再重排（反而比硬杀更不可恢复）。
func (m *Manager) handleInterrupt(ctx context.Context, saveCtx context.Context, job storage.Job) {
	current, err := m.store.GetJob(saveCtx, job.ID)
	if err == nil && current.Status == storage.JobCanceled {
		m.cancel(saveCtx, job)
	}
}

func (m *Manager) jobCanceled(ctx context.Context, saveCtx context.Context, id int64) bool {
	if ctx.Err() != nil {
		return true
	}
	job, err := m.store.GetJob(saveCtx, id)
	return err == nil && job.Status == storage.JobCanceled
}

// isCancellation 只以任务自身 ctx 为准判断是否被取消或关停。不能看 err：net/http 的
// Client.Timeout / ResponseHeaderTimeout 错误同样满足 errors.Is(err,
// context.DeadlineExceeded)，把网络超时当成取消会走 handleInterrupt，而任务并未被
// 取消，于是什么都不写，任务永久停在 downloading/resolving。
func isCancellation(ctx context.Context, _ error) bool {
	return ctx.Err() != nil
}

var (
	tweetShortLinkPattern = regexp.MustCompile(`(?i)\bhttps?://t\.co/[A-Za-z0-9_-]+`)
	filenameSpacePattern  = regexp.MustCompile(`\s+`)
)

func tweetFilename(cfg config.AppConfig, tweet parser.TweetData, index int) string {
	text := cleanTweetFilenameText(tweet.Text)
	base := text
	switch cfg.FileNamingMode {
	case config.FileNamingUserTweet:
		base = strings.Join(nonEmptyStrings(tweet.Author.ScreenName, tweet.Author.ID, text), "-")
	default:
		if base == "" {
			base = tweet.ID
		}
	}
	if base == "" {
		base = tweet.ID
	}
	if len(tweet.Media) > 1 {
		base = fmt.Sprintf("%s-%02d", base, index+1)
	}
	return base
}

// PendingMediaFileName 按当前文件命名配置推导待下载媒体将要落盘的文件名。
// 与 tweetFilename + downloader.Filename 使用同一套规则，下载完成前即可在详情中展示。
func PendingMediaFileName(cfg config.AppConfig, item storage.PendingMedia) string {
	cfg = cfg.Normalized()
	tweet := parser.TweetData{
		ID:   item.TweetID,
		Text: item.Body,
		Author: parser.Author{
			ID:         item.AuthorID,
			ScreenName: item.ScreenName,
		},
		Media: make([]parser.Media, max(item.MediaCount, item.Position+1)),
	}
	hint := tweetFilename(cfg, tweet, item.Position)
	if name := downloader.Filename(item.MediaURL, hint, "", cfg.MaxFilenameLength); name != "" {
		return name
	}
	return hint
}

func cleanTweetFilenameText(text string) string {
	text = tweetShortLinkPattern.ReplaceAllString(text, " ")
	text = filenameSpacePattern.ReplaceAllString(text, " ")
	return strings.TrimSpace(text)
}

func nonEmptyStrings(values ...string) []string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			parts = append(parts, value)
		}
	}
	return parts
}

// downloadableMediaCount 统计推文中有可下载地址的媒体数量。
func downloadableMediaCount(tweet parser.TweetData) int {
	count := 0
	for _, media := range tweet.Media {
		if bestMediaURL(media) != "" {
			count++
		}
	}
	return count
}

func bestMediaURL(media parser.Media) string {
	raw := parser.MediaDownloadURL(media)
	if raw == "" {
		return ""
	}
	return downloader.NormalizeMediaURL(raw)
}

// newestTweetID 返回 tweets 中数值最大的推文 ID，作为增量归档的早停游标。timeline 按
// 时间倒序，但首页可能含置顶推文（ID 较旧却排在最前），直接取 tweets[0] 会让下次增量
// 归档在首页对该置顶推文精确命中而立即早停，漏掉比它更新的推文。调用方保证 tweets 非空。
func newestTweetID(tweets []parser.TweetData) string {
	newest := tweets[0].ID
	for _, t := range tweets[1:] {
		if newerTweetID(t.ID, newest) {
			newest = t.ID
		}
	}
	return newest
}

func newerTweetID(candidate, current string) bool {
	value, err := strconv.ParseUint(candidate, 10, 64)
	if err != nil {
		return false
	}
	previous, _ := strconv.ParseUint(current, 10, 64)
	return value > previous
}

func isPhotoURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host != "twimg.com" && !strings.HasSuffix(host, ".twimg.com") {
		return false
	}
	if host == "video.twimg.com" || strings.HasSuffix(host, ".video.twimg.com") {
		return false
	}
	switch strings.ToLower(path.Ext(parsed.Path)) {
	case ".mp4", ".mov", ".m4v", ".webm", ".ogv", ".mkv", ".avi", ".m3u8":
		return false
	}
	switch strings.ToLower(strings.TrimSpace(parsed.Query().Get("format"))) {
	case "mp4", "mov", "m4v", "webm", "ogv", "mkv", "avi", "m3u8":
		return false
	}
	return true
}

func storageUser(user xapi.User) storage.User {
	return storage.User{
		ID:           user.ID,
		ScreenName:   user.ScreenName,
		Name:         user.Name,
		AvatarURL:    user.AvatarURL,
		Protected:    user.Protected,
		FriendsCount: user.FriendsCount,
		MediaCount:   user.MediaCount,
	}
}

func fallbackUserName(user xapi.User) string {
	if user.ScreenName != "" {
		return user.ScreenName
	}
	if user.Name != "" {
		return user.Name
	}
	return user.ID
}

func completionMessage(job storage.Job, stats archiveStats) string {
	if job.TargetStatus == "suspended" {
		return "目标账户已封禁，已跳过"
	}
	parts := []string{
		fmt.Sprintf("用户 %d", stats.Users),
		fmt.Sprintf("推文 %d", stats.Tweets),
		fmt.Sprintf("下载 %d", stats.Downloaded),
	}
	if job.Kind == storage.JobKindUser {
		parts = []string{singleArchiveCount(job.ArchiveMode, stats)}
	} else if job.Kind == storage.JobKindFollowing {
		parts[0] = stats.followingProgress(stats.Users)
	}
	if total := stats.skipped(); total > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d", total))
	}
	if stats.SuspendedUsers > 0 {
		parts = append(parts, fmt.Sprintf("已封禁 %d（%s）", stats.SuspendedUsers, strings.Join(stats.SuspendedNames, "、")))
	}
	if stats.IncrementalUsers > 0 {
		parts = append(parts, fmt.Sprintf("增量同步 %d", stats.IncrementalUsers))
	}
	if stats.OverlapCount > 0 {
		parts = append(parts, fmt.Sprintf("关注列表与单用户归档重叠 %d（%s）", stats.OverlapCount, strings.Join(stats.OverlapNames, "、")))
	}
	if stats.SkippedUnavailable > 0 {
		parts = append(parts, fmt.Sprintf("永久不可用 %d", stats.SkippedUnavailable))
	}
	if stats.SkippedOversized > 0 {
		parts = append(parts, fmt.Sprintf("超限跳过 %d", stats.SkippedOversized))
	}
	if stats.SkippedPersistent > 0 {
		parts = append(parts, fmt.Sprintf("持续失败跳过 %d", stats.SkippedPersistent))
	}
	if stats.Failed > 0 {
		parts = append(parts, fmt.Sprintf("失败 %d", stats.Failed))
	}
	return "归档完成：" + strings.Join(parts, "，")
}

func isUsernameChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// archiveIssueSummary 把 Issue 列表聚合成人可读的中文多行文案，直接写入 Job.Error。
//
// 输出形状是前端契约（apps/web/src/lib/jobErrors.ts 的 parseAggregatedErrors 已对齐）：
//   - "action: reason (共 N 次)"
//   - "action: reason (共 N 个账号: @a、@b)"
//   - "另有 N 种其他异常"
//
// 刻意不在末尾追加结构化 JSON 段：前端当前会把无法识别的行当成一条单条错误，追加
// "---\n{json}" 会凭空多出一条错误条目。若将来需要结构化字段，必须先与前端约定剥离规则。
func archiveStatsIssueSummary(stats archiveStats) string {
	summary := archiveIssueSummary(stats.Issues)
	if stats.DroppedIssues > 0 {
		note := fmt.Sprintf("另有 %d 条异常已省略", stats.DroppedIssues)
		if summary == "" {
			return note
		}
		return summary + "\n" + note
	}
	return summary
}

func archiveIssueSummary(issues []string) string {
	if len(issues) == 0 {
		return ""
	}
	if len(issues) == 1 {
		return issues[0]
	}

	type issueGroup struct {
		action  string
		reason  string
		targets []string
		count   int
	}

	var groups []issueGroup
	groupIndex := make(map[string]int)

	for _, issue := range issues {
		issue = strings.TrimSpace(issue)
		if issue == "" {
			continue
		}

		var action string
		var target string
		reason := issue

		idx := strings.Index(issue, ": ")
		if idx != -1 {
			prefix := strings.TrimSpace(issue[:idx])
			reason = strings.TrimSpace(issue[idx+2:])

			if atIdx := strings.Index(prefix, "@"); atIdx != -1 {
				end := atIdx + 1
				for end < len(prefix) && isUsernameChar(prefix[end]) {
					end++
				}
				target = prefix[atIdx:end]
				before := strings.TrimSpace(prefix[:atIdx])
				after := strings.TrimSpace(prefix[end:])
				after = strings.TrimPrefix(after, "的")
				after = strings.TrimSpace(after)
				action = strings.TrimSpace(before + after)
			} else {
				action = prefix
			}
		}

		key := action + "::: " + reason
		if pos, ok := groupIndex[key]; ok {
			groups[pos].count++
			if target != "" {
				groups[pos].targets = append(groups[pos].targets, target)
			}
		} else {
			groupIndex[key] = len(groups)
			var targets []string
			if target != "" {
				targets = append(targets, target)
			}
			groups = append(groups, issueGroup{
				action:  action,
				reason:  reason,
				targets: targets,
				count:   1,
			})
		}
	}

	if len(groups) == 0 {
		return ""
	}

	const maxVisibleGroups = 5
	limit := min(len(groups), maxVisibleGroups)
	var lines []string

	for i := 0; i < limit; i++ {
		g := groups[i]
		if g.count == 1 {
			if len(g.targets) == 1 && g.action != "" {
				lines = append(lines, fmt.Sprintf("%s (%s): %s", g.action, g.targets[0], g.reason))
			} else if g.action != "" {
				lines = append(lines, fmt.Sprintf("%s: %s", g.action, g.reason))
			} else {
				lines = append(lines, g.reason)
			}
		} else {
			if len(g.targets) > 0 {
				const maxVisibleTargets = 5
				shown := g.targets
				targetList := ""
				if len(shown) > maxVisibleTargets {
					targetList = strings.Join(shown[:maxVisibleTargets], "、") + " 等"
				} else {
					targetList = strings.Join(shown, "、")
				}
				if g.action != "" {
					lines = append(lines, fmt.Sprintf("%s: %s (共 %d 个账号: %s)", g.action, g.reason, g.count, targetList))
				} else {
					lines = append(lines, fmt.Sprintf("%s (共 %d 个账号: %s)", g.reason, g.count, targetList))
				}
			} else {
				if g.action != "" {
					lines = append(lines, fmt.Sprintf("%s: %s (共 %d 次)", g.action, g.reason, g.count))
				} else {
					lines = append(lines, fmt.Sprintf("%s (共 %d 次)", g.reason, g.count))
				}
			}
		}
	}

	if len(groups) > limit {
		lines = append(lines, fmt.Sprintf("另有 %d 种其他异常", len(groups)-limit))
	}

	return strings.Join(lines, "\n")
}

var unsupportedPathChars = regexp.MustCompile(`[/\\:*?"<>\|]`)

func userDirectoryName(user xapi.User) string {
	name := safeName(user.Title())
	if user.Name == "" || user.ScreenName == "" {
		return name
	}
	suffix := "(" + safeName(user.ScreenName) + ")"
	if strings.HasSuffix(name, suffix) {
		return name
	}
	// 截断显示名时保留账号后缀，防止长显示名相同的账号共用目录或列表链接。
	const maxBytes = 180
	var prefix strings.Builder
	for _, ch := range name {
		if prefix.Len()+utf8.RuneLen(ch)+len(suffix) > maxBytes {
			break
		}
		prefix.WriteRune(ch)
	}
	return sanitizePathSegment(strings.TrimSpace(prefix.String()) + suffix)
}

func safeName(name string) string {
	name = strings.TrimSpace(name)
	name = unsupportedPathChars.ReplaceAllString(name, "")
	name = strings.ReplaceAll(name, "\r", " ")
	name = strings.ReplaceAll(name, "\n", " ")
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		name = "unknown"
	}
	const maxBytes = 180
	var builder strings.Builder
	for _, ch := range name {
		if builder.Len()+utf8.RuneLen(ch) > maxBytes {
			break
		}
		builder.WriteRune(ch)
	}
	// 截断之后才做点号与保留名收敛：截断本身可能产出 ".." 或以点结尾的新名字。
	return sanitizePathSegment(strings.TrimSpace(builder.String()))
}

// sanitizePathSegment 收敛单个路径段中会改变路径语义的形态。调用方会把返回值
// 直接 Join 到下载根下，因此这里必须保证结果不会被解释成路径跳转。
func sanitizePathSegment(name string) string {
	// 纯点号段（"." / ".." / "..."）会被 filepath.Join 当作路径跳转：显示名为 ".."
	// 的账号会把媒体写进下载根而不是自己的目录，破坏按用户隔离。
	if strings.Trim(name, ".") == "" {
		return "unknown"
	}
	// Windows 会静默丢弃结尾的点与空格，导致落盘名与库内记录不一致。
	name = strings.TrimRight(name, ". ")
	if strings.Trim(name, ".") == "" {
		return "unknown"
	}
	// Windows 保留设备名：以这些名字建目录会失败。
	base := name
	if dot := strings.IndexByte(base, '.'); dot > 0 {
		base = base[:dot]
	}
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return "_" + name
	}
	return name
}

func syncLink(linkPath string, target string, root string) error {
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	linkDir, err := filepath.Abs(filepath.Dir(linkPath))
	if err != nil {
		return err
	}
	linkTarget := targetAbs
	// 同一归档根目录内用相对链接，让 Docker 卷在容器和 NAS 上都能打开。
	fromRoot, fromErr := filepath.Rel(root, linkDir)
	toRoot, toErr := filepath.Rel(root, targetAbs)
	if fromErr == nil && toErr == nil && filepath.IsLocal(fromRoot) && filepath.IsLocal(toRoot) {
		if relative, relErr := filepath.Rel(linkDir, targetAbs); relErr == nil {
			linkTarget = relative
		}
	}
	// 与媒体目录的 0700/0600 加固一致：列表目录与 sidecar 会暴露私密列表名和成员。
	if err := os.MkdirAll(linkDir, 0o700); err != nil {
		return err
	}
	if current, err := os.Readlink(linkPath); err == nil && current == linkTarget {
		if sidecarErr := os.Remove(linkPath + ".link"); sidecarErr != nil && !os.IsNotExist(sidecarErr) {
			return sidecarErr
		}
		return nil
	}
	if err := removeLinkPlaceholder(linkPath); err != nil {
		return err
	}
	linkErr := os.Symlink(linkTarget, linkPath)
	if os.IsExist(linkErr) {
		current, err := os.Readlink(linkPath)
		if err != nil || current != linkTarget {
			return linkErr
		}
		linkErr = nil
	}
	if linkErr == nil {
		if sidecarErr := os.Remove(linkPath + ".link"); sidecarErr != nil && !os.IsNotExist(sidecarErr) {
			return sidecarErr
		}
		return nil
	}
	return os.WriteFile(linkPath+".link", []byte(targetAbs+"\n"), 0o600)
}

func removeLinkPlaceholder(linkPath string) error {
	info, err := os.Lstat(linkPath)
	if os.IsNotExist(err) {
		err := os.Remove(linkPath + ".link")
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return os.Remove(linkPath)
	}
	return &os.PathError{Op: "symlink", Path: linkPath, Err: os.ErrExist}
}
