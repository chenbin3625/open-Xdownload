// Package proxy 管理代理列表的选路、流量计量与上限闸门。
//
// 代理列表存于 storage.proxies；本包在内存中维护快照与待落库的流量增量，
// 通过 httpx.SetProxyGate 给所有经代理建立的连接加超限/停用闸门。
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// Purpose 是代理用途。
type Purpose string

const (
	// PurposeAPI 表示 API 获取用途（可用于账号绑定与未绑定账号的全局出口）。
	PurposeAPI Purpose = "api"
	// PurposeMedia 表示头像、海报等辅助媒体的下载用途。
	PurposeMedia Purpose = "media"
	// PurposeMediaDownload 表示正式媒体下载，使用独立的轮询顺序。
	PurposeMediaDownload Purpose = "media-download"
)

// ErrNoAvailableProxy 表示某用途配置了代理但当前全部不可用（停用或达到流量上限）。
var ErrNoAvailableProxy = errors.New("没有可用的代理")

// NoAvailableProxyError 是 ErrNoAvailableProxy 的详细错误，带最早重置时间。
type NoAvailableProxyError struct {
	Purpose      Purpose
	NextResetAt  time.Time // 全部超限时的最早重置时间；零值表示没有可重置的代理
	ExcludedOnly bool      // 为 true 表示候选代理仅因调用方排除集合而被跳过
}

func (e *NoAvailableProxyError) Error() string {
	label := "API 获取"
	if e.Purpose == PurposeMedia || e.Purpose == PurposeMediaDownload {
		label = "媒体下载"
	}
	if !e.NextResetAt.IsZero() {
		return fmt.Sprintf("没有可用的%s代理：所有代理均已停用或达到流量上限（最早将于 %s 重置），请前往「设置 → 代理管理」调整上限或添加代理",
			label, e.NextResetAt.Local().Format("2006-01-02 15:04"))
	}
	if e.ExcludedOnly {
		return fmt.Sprintf("没有可用的%s代理：其余候选代理均已尝试失败，请稍后重试或检查代理状态", label)
	}
	return fmt.Sprintf("没有可用的%s代理：所有代理均已停用，请前往「设置 → 代理管理」启用或添加代理", label)
}

// Unwrap 让 errors.Is(err, ErrNoAvailableProxy) 成立。
func (e *NoAvailableProxyError) Unwrap() error { return ErrNoAvailableProxy }

// UnavailableError 是闸门返回的代理不可用错误。文案只使用代理名称，不包含地址与密码。
type UnavailableError struct {
	ProxyID   int64
	ProxyName string
	Reason    string
	Quota     bool
	ResetAt   time.Time
}

func (e *UnavailableError) Error() string {
	name := e.ProxyName
	if name == "" {
		name = "未命名代理"
	}
	if e.Quota {
		if !e.ResetAt.IsZero() {
			return fmt.Sprintf("代理「%s」流量已达上限（将于 %s 重置），请在「设置 → 代理管理」调整上限或添加代理",
				name, e.ResetAt.Local().Format("2006-01-02 15:04"))
		}
		return fmt.Sprintf("代理「%s」流量已达上限，请在「设置 → 代理管理」调整上限或添加代理", name)
	}
	return fmt.Sprintf("代理「%s」%s", name, e.Reason)
}

// Unwrap 返回 httpx 哨兵错误，调用方可用 errors.Is 区分超限与停用。
func (e *UnavailableError) Unwrap() error {
	if e.Quota {
		return httpx.ErrProxyQuotaExceeded
	}
	return httpx.ErrProxyDisabled
}

// RetryAt 实现 xscrape 用来决定账号锁定时长的可选接口。
func (e *UnavailableError) RetryAt() time.Time { return e.ResetAt }

const defaultFlushInterval = 5 * time.Second

// Manager 持有代理快照、待落库流量增量与闸门逻辑。所有方法可并发调用。
type Manager struct {
	store         *storage.Store
	now           func() time.Time
	flushInterval time.Duration

	mu                  sync.RWMutex
	flushMu             sync.Mutex      // 串行化 SQLite Flush，不阻塞读锁与选路
	proxies             []storage.Proxy // 按 id 升序
	byURL               map[string]int  // URL -> proxies 下标
	byID                map[int64]int   // id -> proxies 下标
	pending             map[int64]int64 // 已从 httpx 取走但尚未落库的字节数
	blocked             map[int64]bool  // 上次评估时代理不可用（停用/超限），恢复时解锁账号
	mediaLastID         int64           // 辅助媒体最近选中的代理
	mediaDownloadLastID int64           // 正式媒体最近选中的代理

	startOnce sync.Once
	closeOnce sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
	started   bool
	closed    bool
}

// NewManager 创建管理器；不读取数据库，调用 Start 或 Refresh 才加载代理列表。
func NewManager(store *storage.Store) *Manager {
	return &Manager{
		store:         store,
		now:           time.Now,
		flushInterval: defaultFlushInterval,
		byURL:         map[string]int{},
		byID:          map[int64]int{},
		pending:       map[int64]int64{},
		blocked:       map[int64]bool{},
	}
}

// Start 加载代理列表、安装拨号闸门并启动周期落库协程。重复调用无副作用。
func (m *Manager) Start(ctx context.Context) {
	m.startOnce.Do(func() {
		m.mu.RLock()
		closed := m.closed
		m.mu.RUnlock()
		if closed {
			return
		}
		if err := m.Refresh(ctx); err != nil {
			log.Printf("[proxy] 加载代理列表失败: %v", err)
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return
		}
		m.stopCh = make(chan struct{})
		m.doneCh = make(chan struct{})
		m.started = true
		interval := m.flushInterval
		stopCh := m.stopCh
		doneCh := m.doneCh
		m.mu.Unlock()
		httpx.SetProxyGate(m.checkProxy)
		if interval <= 0 {
			interval = defaultFlushInterval
		}
		go func() {
			defer close(doneCh)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-ticker.C:
					flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					if err := m.Flush(flushCtx); err != nil {
						log.Printf("[proxy] 流量统计落库失败: %v", err)
					}
					cancel()
				}
			}
		}()
	})
}

// Close 停止落库协程、移除闸门并做最后一次落库。
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		started := m.started
		stopCh := m.stopCh
		doneCh := m.doneCh
		m.mu.Unlock()
		if !started {
			return
		}
		close(stopCh)
		<-doneCh
		httpx.SetProxyGate(nil)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := m.Flush(ctx); err != nil {
			log.Printf("[proxy] 关闭时流量统计落库失败: %v", err)
		}
	})
}

// Refresh 从数据库重新加载代理列表（增删改后调用）。
// 与 Flush 共用 flushMu：避免 Flush 已把增量写入数据库但尚未回写内存快照时，
// Refresh 读到新用量后被随后回写覆盖/重复累加。
func (m *Manager) Refresh(ctx context.Context) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()

	proxies, err := m.store.ListProxies(ctx)
	if err != nil {
		return err
	}
	now := m.now()
	activeURLs := make([]string, 0, len(proxies))
	m.mu.Lock()
	oldByID := make(map[int64]storage.Proxy, len(m.proxies))
	for _, prev := range m.proxies {
		oldByID[prev.ID] = prev
	}
	m.proxies = proxies
	m.byURL = make(map[string]int, len(proxies))
	m.byID = make(map[int64]int, len(proxies))
	live := make(map[int64]struct{}, len(proxies))
	for i := range m.proxies {
		p := &m.proxies[i]
		if prev, ok := oldByID[p.ID]; ok && prev.PeriodStart == p.PeriodStart && prev.UsedBytes > p.UsedBytes {
			p.UsedBytes = prev.UsedBytes
		}
		trimmedURL := strings.TrimSpace(p.URL)
		m.byURL[trimmedURL] = i
		m.byID[p.ID] = i
		live[p.ID] = struct{}{}
		activeURLs = append(activeURLs, trimmedURL)
	}
	for id := range m.pending {
		if _, ok := live[id]; !ok {
			delete(m.pending, id)
		}
	}
	for id := range m.blocked {
		if _, ok := live[id]; !ok {
			delete(m.blocked, id)
		}
	}
	for _, p := range m.proxies {
		// 首次见到该代理时记录当前可用性，便于之后恢复（周期重置/调高上限）时解锁账号；
		// 已记录的保持不动，避免刷新与周期滚动交错时漏掉解锁。
		if _, seen := m.blocked[p.ID]; !seen {
			m.blocked[p.ID] = !p.Enabled || m.overLimitLocked(p, now)
		}
	}
	m.mu.Unlock()
	httpx.PruneProxies(activeURLs)
	return nil
}

// Select 为指定用途选一个可用代理 URL。
//   - 环境变量 OPEN_XDOWNLOAD_PROXY_URL 存在时直接返回它（不计量、无上限）；
//   - PurposeAPI：只使用勾选了 API 用途的全局默认代理（其他 api 代理仅用于账号绑定，
//     不会成为未绑定账号的出口，避免共用其他账号的出口 IP）。没有默认代理或默认代理
//     未勾选 API 用途时返回空字符串（直连）；默认代理停用/超限时返回 *UnavailableError。
//   - PurposeMedia / PurposeMediaDownload：在启用且未超限的 media 代理中分别按 id 轮询；没有任何代理勾选
//     media 用途时返回空字符串（直连）；
//     全部不可用时返回 *NoAvailableProxyError。
func (m *Manager) Select(purpose Purpose) (string, error) {
	return m.SelectExcluding(purpose, nil)
}

// SelectExcluding 与 Select 选路规则相同，但跳过 exclude 中列出的代理 URL。
// 媒体下载遭遇超时等非封禁类异常后，调用方用上次失败的代理集合排除旧代理，
// 主动切换到其他可用代理；exclude 为 nil 时与 Select 完全等价。
func (m *Manager) SelectExcluding(purpose Purpose, exclude map[string]struct{}) (string, error) {
	if env := config.ProxyURLFromEnv(); env != "" {
		if _, skipped := exclude[strings.TrimSpace(env)]; skipped {
			return "", &NoAvailableProxyError{Purpose: purpose, ExcludedOnly: true}
		}
		return env, nil
	}
	now := m.now()
	if purpose == PurposeAPI {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.selectAPILocked(now, exclude)
	}
	if purpose != PurposeMedia && purpose != PurposeMediaDownload {
		return "", nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lastID := &m.mediaLastID
	if purpose == PurposeMediaDownload {
		lastID = &m.mediaDownloadLastID
	}
	hasPurpose := false
	sawExcluded := false
	sawDisabled := false
	var first *storage.Proxy
	var earliestReset time.Time
	for i := range m.proxies {
		p := &m.proxies[i]
		if !p.Media {
			continue
		}
		hasPurpose = true
		if _, skipped := exclude[strings.TrimSpace(p.URL)]; skipped {
			sawExcluded = true
			continue
		}
		if !p.Enabled {
			sawDisabled = true
			continue
		}
		if m.overLimitLocked(*p, now) {
			if reset := storage.NextProxyResetAt(p.ResetDay, now); earliestReset.IsZero() || reset.Before(earliestReset) {
				earliestReset = reset
			}
			continue
		}
		if p.ID > *lastID {
			*lastID = p.ID
			return p.URL, nil
		}
		if first == nil {
			first = p
		}
	}
	if first != nil {
		*lastID = first.ID
		return first.URL, nil
	}
	if !hasPurpose {
		return "", nil
	}
	return "", &NoAvailableProxyError{
		Purpose:      purpose,
		NextResetAt:  earliestReset,
		ExcludedOnly: sawExcluded && !sawDisabled && earliestReset.IsZero(),
	}
}

// selectAPILocked 返回未绑定账号/通用 API 请求使用的全局出口（见 Select）。
func (m *Manager) selectAPILocked(now time.Time, exclude map[string]struct{}) (string, error) {
	for _, p := range m.proxies {
		if !p.IsDefault {
			continue
		}
		if !p.API {
			return "", nil
		}
		if _, skipped := exclude[strings.TrimSpace(p.URL)]; skipped {
			return "", &NoAvailableProxyError{Purpose: PurposeAPI, ExcludedOnly: true}
		}
		if !p.Enabled {
			return "", &UnavailableError{ProxyID: p.ID, ProxyName: p.Name, Reason: "已停用"}
		}
		if m.overLimitLocked(p, now) {
			return "", &UnavailableError{
				ProxyID:   p.ID,
				ProxyName: p.Name,
				Reason:    "流量已达上限",
				Quota:     true,
				ResetAt:   storage.NextProxyResetAt(p.ResetDay, now),
			}
		}
		return p.URL, nil
	}
	return "", nil
}

// SelectMedia 为媒体下载选一个可用代理 URL，规则见 Select。
func (m *Manager) SelectMedia() (string, error) {
	return m.Select(PurposeMedia)
}

// AvailableMediaProxyCount 返回当前可用的媒体代理数量（启用、勾选 media 且未达流量上限）。
// 环境变量代理按单个可用出口计；没有配置可用媒体代理时返回 0，调用方按默认 1 个并发处理。
func (m *Manager) AvailableMediaProxyCount() int {
	if config.ProxyURLFromEnv() != "" {
		return 1
	}
	now := m.now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for i := range m.proxies {
		p := m.proxies[i]
		if !p.Media || !p.Enabled || m.overLimitLocked(p, now) {
			continue
		}
		count++
	}
	return count
}

// Usage 返回代理当前周期的已用流量（已落库 + 待落库 + 尚未取走的实时增量）。
func (m *Manager) Usage(p storage.Proxy) int64 {
	now := m.now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	if idx, ok := m.byID[p.ID]; ok {
		p = m.proxies[idx]
	}
	return m.usedLocked(p, now)
}

// OverLimit 报告代理当前是否达到流量上限。
func (m *Manager) OverLimit(p storage.Proxy) bool {
	now := m.now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	if idx, ok := m.byID[p.ID]; ok {
		p = m.proxies[idx]
	}
	return m.overLimitLocked(p, now)
}

// Flush 把 httpx 中累计的流量增量归属到对应代理，处理周期滚动，并落库到 proxies 表；
// 代理恢复可用（周期重置或上限调高）时清除绑定账号上的超限锁。
// SQLite 写入在 m.mu 外执行，避免长时间持锁阻塞选路与拨号闸门。
func (m *Manager) Flush(ctx context.Context) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()

	type flushPlan struct {
		id         int64
		resetDay   int
		oldPeriod  string
		period     string
		initPeriod bool
		rollover   bool
		delta      int64
		resetOK    bool
		addOK      bool
	}

	now := m.now()
	m.mu.Lock()
	deltas := httpx.TakeTraffic()
	for rawURL, traffic := range deltas {
		if idx, ok := m.byURL[strings.TrimSpace(rawURL)]; ok {
			m.pending[m.proxies[idx].ID] += traffic.Total()
		}
	}
	plan := make([]flushPlan, len(m.proxies))
	for i := range m.proxies {
		p := &m.proxies[i]
		period := storage.ProxyPeriodStart(p.ResetDay, now)
		plan[i] = flushPlan{
			id:         p.ID,
			resetDay:   p.ResetDay,
			oldPeriod:  p.PeriodStart,
			period:     period,
			initPeriod: p.PeriodStart == "",
			rollover:   p.PeriodStart != "" && p.PeriodStart < period,
			delta:      m.pending[p.ID],
		}
	}
	m.mu.Unlock()

	var firstErr error
	for i := range plan {
		item := &plan[i]
		if item.rollover {
			if err := m.store.ResetProxyUsageForResetDay(ctx, item.id, item.resetDay, item.period, now); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			item.resetOK = true
			// 跨周期时丢弃旧周期残留 pending，不计入新周期。
			continue
		}
		if item.initPeriod {
			if err := m.store.ResetProxyUsageForResetDay(ctx, item.id, item.resetDay, item.period, now); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			item.resetOK = true
		}
		if item.delta > 0 {
			if err := m.store.AddProxyUsageForResetDay(ctx, item.id, item.resetDay, item.period, item.delta, now); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			item.addOK = true
		}
	}

	var toUnlock []int64
	m.mu.Lock()
	for i := range plan {
		item := &plan[i]
		idx, ok := m.byID[item.id]
		if !ok {
			continue
		}
		p := &m.proxies[idx]
		if item.rollover && item.resetOK {
			if p.ResetDay == item.resetDay && p.PeriodStart == item.oldPeriod {
				p.PeriodStart = item.period
				p.UsedBytes = 0
			}
			if rem := m.pending[item.id] - item.delta; rem > 0 {
				m.pending[item.id] = rem
			} else {
				delete(m.pending, item.id)
			}
		} else {
			if item.initPeriod && item.resetOK && p.ResetDay == item.resetDay && p.PeriodStart == "" {
				p.PeriodStart = item.period
				p.UsedBytes = 0
			}
			if item.addOK && item.delta > 0 {
				if rem := m.pending[item.id] - item.delta; rem > 0 {
					m.pending[item.id] = rem
				} else {
					delete(m.pending, item.id)
				}
				if p.ResetDay == item.resetDay && p.PeriodStart == item.period {
					p.UsedBytes += item.delta
				}
			}
		}
		blocked := !p.Enabled || m.overLimitLocked(*p, now)
		if !blocked && m.blocked[p.ID] {
			toUnlock = append(toUnlock, p.ID)
		} else {
			m.blocked[p.ID] = blocked
		}
	}
	m.mu.Unlock()

	if len(toUnlock) > 0 {
		unlocked := make([]int64, 0, len(toUnlock))
		for _, id := range toUnlock {
			if err := m.store.UnlockProxyQuotaAccounts(ctx, id); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			unlocked = append(unlocked, id)
		}
		if len(unlocked) > 0 {
			m.mu.Lock()
			for _, id := range unlocked {
				if idx, ok := m.byID[id]; ok {
					p := &m.proxies[idx]
					m.blocked[id] = !p.Enabled || m.overLimitLocked(*p, now)
				}
			}
			m.mu.Unlock()
		}
	}
	return firstErr
}

// checkProxy 是注册到 httpx 的拨号闸门：未登记的地址（测试/环境变量代理）直接放行。
func (m *Manager) checkProxy(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	now := m.now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	idx, ok := m.byURL[rawURL]
	if !ok {
		return nil
	}
	p := m.proxies[idx]
	if !p.Enabled {
		return &UnavailableError{ProxyID: p.ID, ProxyName: p.Name, Reason: "已停用"}
	}
	if m.overLimitLocked(p, now) {
		return &UnavailableError{
			ProxyID:   p.ID,
			ProxyName: p.Name,
			Reason:    "流量已达上限",
			Quota:     true,
			ResetAt:   storage.NextProxyResetAt(p.ResetDay, now),
		}
	}
	return nil
}

func periodCurrent(p storage.Proxy, now time.Time) bool {
	return p.PeriodStart == storage.ProxyPeriodStart(p.ResetDay, now)
}

// usedLocked 计算代理当前周期已用流量；跨周期时旧周期已落库用量不计入。
func (m *Manager) usedLocked(p storage.Proxy, now time.Time) int64 {
	rx, tx := httpx.PeekTraffic(p.URL)
	used := m.pending[p.ID] + rx + tx
	if periodCurrent(p, now) {
		used += p.UsedBytes
	}
	return used
}

func (m *Manager) overLimitLocked(p storage.Proxy, now time.Time) bool {
	if p.TrafficLimitBytes <= 0 {
		return false
	}
	return m.usedLocked(p, now) >= p.TrafficLimitBytes
}
