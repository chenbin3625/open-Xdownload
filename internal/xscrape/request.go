package xscrape

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

const (
	// requestMaxAttempts 是单个账号上一次"逻辑请求"的瞬时错误重试次数（与 legacy 一致）。
	requestMaxAttempts = 3
	// maxTotalTransientAttempts 限制单次逻辑 GraphQL 请求跨多账号故障转移的总瞬时错误尝试次数，
	// 避免 N 个账号出现 3*N 的 5xx/网络重试放大。
	maxTotalTransientAttempts = 6
	// maxRateLimitedRetriesPerAccount 限制同一账号在单次逻辑请求里因限流等待后重试的次数，
	// 避免解锁后持续 429 时无限循环。
	maxRateLimitedRetriesPerAccount = 2
	// maxTOCTOURetries 限制 PickXAccount 与 EarliestXAccountUnlock 之间锁刚好过期时的重试次数。
	maxTOCTOURetries = 3
	// forbiddenLock 是非 WAF 的 403 与无法确认的 401 的账号冷却。
	forbiddenLock = 5 * time.Minute
	// wafLock 是 WAF/挑战页的账号短退避。
	wafLock = 60 * time.Second
)

var (
	// maxPoolSelectWait 限制"所有账号都被锁"时的等待预算，覆盖 X 常见的 15 分钟窗口。
	maxPoolSelectWait = 15*time.Minute + 10*time.Second
	// maxPoolSelectStep 是单次等待上限，到点后重新评估锁状态。
	maxPoolSelectStep = 60 * time.Second
	// proxyDialLock 是池化账号遇到死代理/建连超时后的短冷却时间，避免后续请求反复撞死代理。
	proxyDialLock = 2 * time.Minute
)

// GraphQL 实现 xapi.Requester：从账号池选号、限流/换号后返回响应体。
func (s *source) GraphQL(ctx context.Context, path string, values url.Values) ([]byte, error) {
	payload, _, err := s.graphQLWithAccount(ctx, path, values, nil)
	return payload, err
}

// graphQLWithAccount 执行一次逻辑 GraphQL 请求，返回实际服务该请求的账号。
// excluded 是调用方已确认拿不到数据的账号（如目标账号受年龄限制）；失败换号时
// 会在它之外再累积本次请求的非限流失败账号。限流账号通过持久化锁与独立计数跟踪，
// 不塞进 failed，以免绕过非调度器上下文的解锁等待。
func (s *source) graphQLWithAccount(ctx context.Context, path string, values url.Values, excluded map[int64]bool) ([]byte, storage.XAccount, error) {
	queue := xapi.RequestQueue(path)
	failed := map[int64]bool{}
	proxyLocked := map[int64]bool{}
	rateLimited := map[int64]int{}
	validAccount401s := 0
	transientBudget := maxTotalTransientAttempts
	var lastErr error
	var lastAccount storage.XAccount
	for {
		if err := ctx.Err(); err != nil {
			return nil, storage.XAccount{}, err
		}
		skip := mergeExclusions(excluded, failed, proxyLocked, rateLimited)
		account, release, err := s.engine.nextAccount(ctx, queue, skip)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, storage.XAccount{}, ctxErr
			}
			if lastErr != nil {
				// 仅当所有未被调用方排除的健康活跃账号确实都在限流中（不含 500/401 等非限流
				// 失败但仍活跃的账号；死代理/不可用代理冷却账号仅在存在至少一个真实限流账号时不阻塞池限流上报）
				// 时，才上报 PoolExhausted=true。
				if block, ok := s.engine.allHealthyAccountsRateLimited(ctx, queue, excluded, failed, proxyLocked); ok {
					return nil, lastAccount, &xapi.RateLimitedError{Path: queue, RetryAt: block.Until, Cause: lastErr, PoolExhausted: true, DailyBudget: block.Daily}
				}
				return nil, lastAccount, lastErr
			}
			return nil, storage.XAccount{}, err
		}
		lastAccount = account
		payload, err := s.executeAccountRequest(ctx, account, release, queue, http.MethodGet, path, values, nil, false, &transientBudget)
		if err == nil {
			return payload, account, nil
		}
		lastErr = err
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, account, ctxErr
		}
		var dialTimeout *proxyDialTimeoutError
		if xapi.IsRateLimitError(err) || xapi.IsAllClientsRateLimited(err) {
			rateLimited[account.ID]++
			// 限流通常已写入账号锁；若写锁失败导致账号未锁定，退回本次请求级排除，避免死循环。
			if locked, lockErr := s.engine.accountLocked(ctx, account.ID, queue); lockErr != nil || !locked {
				failed[account.ID] = true
			}
		} else if errors.As(err, &dialTimeout) || isProxyUnavailableError(err) {
			proxyLocked[account.ID] = true
		} else {
			failed[account.ID] = true
			// 若接口返回 401 但 confirmUnauthorized 已确认该账号 Cookie 有效，
			// 说明大概率是目标/游标级 401；最多允许换 1 个账号确认视角，避免 N 账号池整池风暴。
			if xapi.IsUnauthorized(err) && s.engine.probes.recentFor(account.ID, accountCredentialKey(account), s.engine.now()) {
				validAccount401s++
				if validAccount401s >= 2 {
					return nil, account, err
				}
			}
			if xapi.IsTransientError(err) && transientBudget <= 0 {
				return nil, account, err
			}
		}
		if !shouldSwitchAccount(ctx, err) {
			return nil, account, err
		}
	}
}

func isDeactivatingAPICode(code int) bool {
	return xapi.IsFatalAPIErrorCode(code) || code == 353
}

// isProxyUnavailableError 报告 err 是否为代理停用/流量超限（不是账号自身或目标的问题）。
func isProxyUnavailableError(err error) bool {
	return errors.Is(err, httpx.ErrProxyQuotaExceeded) || errors.Is(err, httpx.ErrProxyDisabled)
}

// isProxyBlockReason 报告账号锁原因是否由代理不可用（流量超限/停用）写入。
func isProxyBlockReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case storage.ProxyQuotaLockReason, storage.ProxyDisabledLockReason:
		return true
	default:
		return false
	}
}

// proxyLockError 把账号上的代理超限/停用锁还原成可分类的代理错误，
// 避免被当成全池限流或进入长达 15 分钟的限流等待。
type proxyLockError struct {
	reason string
	until  time.Time
}

func (e *proxyLockError) Error() string {
	reason := strings.TrimSpace(e.reason)
	if reason == "" {
		reason = "代理不可用"
	}
	if !e.until.IsZero() {
		return fmt.Sprintf("没有可用 X 账号：%s（账号锁最早将于 %s 解除）", reason, e.until.Local().Format("2006-01-02 15:04"))
	}
	return fmt.Sprintf("没有可用 X 账号：%s", reason)
}

func (e *proxyLockError) Unwrap() error {
	if strings.TrimSpace(e.reason) == storage.ProxyQuotaLockReason {
		return httpx.ErrProxyQuotaExceeded
	}
	return httpx.ErrProxyDisabled
}

func (e *proxyLockError) RetryAt() time.Time { return e.until }

// blockLockedError 把 XAccountRequestBlock 转换成对应语义的错误：代理锁还原为代理错误，
// 其余（限流/日预算）仍为结构化限流错误。
func blockLockedError(queue string, block storage.XAccountRequestBlock, poolExhausted bool) error {
	if isProxyBlockReason(block.Reason) {
		return &proxyLockError{reason: block.Reason, until: block.Until}
	}
	return &xapi.RateLimitedError{
		Path:          queue,
		RetryAt:       block.Until,
		PoolExhausted: poolExhausted,
		DailyBudget:   block.Daily,
	}
}

// mapAccountUnavailable 把账号已停用/删除/更换凭据的错误统一映射为 ErrClientDisabled。
func mapAccountUnavailable(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, storage.ErrXAccountUnavailable) || errors.Is(err, sql.ErrNoRows) {
		return xapi.ErrClientDisabled
	}
	return err
}

// isProxyTransportError 报告请求错误是否为传输/代理层失败（而非 HTTP 状态或调用方取消），
// 用于决定是否清退指向该代理的粘性 xtid 生成器。
func isProxyTransportError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if isProxyUnavailableError(err) {
		return true
	}
	var dialTimeout *proxyDialTimeoutError
	if errors.As(err, &dialTimeout) {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, httpx.ErrBodyTooLarge) ||
		errors.Is(err, xapi.ErrRedirectBlocked) || httpx.IsBlockedTargetError(err) {
		return false
	}
	return true
}

// pauseAccountForProxy 在账号所用代理停用或流量超限时锁定该账号，避免后续请求反复撞同一个
// 不可用代理。流量超限锁到该代理的重置时间；停用给短冷却（重新启用时由代理更新清除锁）。
func (e *Engine) pauseAccountForProxy(ctx context.Context, account storage.XAccount, err error, pinned bool) {
	if pinned {
		return
	}
	reason := storage.ProxyDisabledLockReason
	until := e.now().Add(proxyDialLock)
	if errors.Is(err, httpx.ErrProxyQuotaExceeded) {
		reason = storage.ProxyQuotaLockReason
		var retry interface{ RetryAt() time.Time }
		if errors.As(err, &retry) && retry.RetryAt().After(e.now()) {
			until = retry.RetryAt()
		}
	}
	_ = e.store.LockXAccount(ctx, account.ID, "*", until, reason)
	_ = e.store.SetXAccountError(ctx, account.ID, err.Error())
}

func shouldSwitchAccount(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if isProxyUnavailableError(err) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// 调用方 ctx 未超时但单次请求超时（例如坏代理挂起），允许切换其他账号。
		return true
	}
	if errors.Is(err, httpx.ErrBodyTooLarge) {
		return false
	}
	var apiErr *xapi.APIError
	if errors.As(err, &apiErr) && apiErr.Code == 353 {
		return true
	}
	return xapi.IsPermanentClientError(err) || xapi.IsYieldableError(err) || xapi.IsTransientError(err)
}

func mergeExclusions(base, failed, dialLocked map[int64]bool, rateLimited map[int64]int) map[int64]bool {
	exhaustedRL := 0
	for _, count := range rateLimited {
		if count >= maxRateLimitedRetriesPerAccount {
			exhaustedRL++
		}
	}
	if len(failed) == 0 && len(dialLocked) == 0 && exhaustedRL == 0 {
		return base
	}
	merged := make(map[int64]bool, len(base)+len(failed)+len(dialLocked)+exhaustedRL)
	for id := range base {
		merged[id] = true
	}
	for id := range failed {
		merged[id] = true
	}
	for id := range dialLocked {
		merged[id] = true
	}
	for id, count := range rateLimited {
		if count >= maxRateLimitedRetriesPerAccount {
			merged[id] = true
		}
	}
	return merged
}

// allHealthyAccountsRateLimited 仅在所有未被调用方排除的健康活跃账号都没有非限流失败
// 且当前全部处于有效限流锁状态时，返回最早解锁时间和 true。
// 遇到坏代理冷却（dialLocked）的账号如果池里还有其他被限流的健康账号，则视为已锁账号不阻断池限流判断；
// 若所有账号都是坏代理冷却而没有真实限流账号，返回 false 以直接上抛代理错误。
func (e *Engine) allHealthyAccountsRateLimited(ctx context.Context, queue string, excluded, failed, dialLocked map[int64]bool) (storage.XAccountRequestBlock, bool) {
	accounts, err := e.store.ListXAccounts(ctx)
	if err != nil {
		return storage.XAccountRequestBlock{}, false
	}
	blocks, err := e.store.XAccountRequestBlocks(ctx, queue, e.now())
	if err != nil {
		return storage.XAccountRequestBlock{}, false
	}
	var earliest storage.XAccountRequestBlock
	hasEarliest := false
	rateLimitedHealthy := 0
	for _, acc := range accounts {
		if !acc.Active || excluded[acc.ID] {
			continue
		}
		if failed[acc.ID] {
			return storage.XAccountRequestBlock{}, false
		}
		block, locked := blocks[acc.ID]
		if !locked {
			return storage.XAccountRequestBlock{}, false
		}
		if dialLocked[acc.ID] || isProxyBlockReason(block.Reason) {
			continue
		}
		rateLimitedHealthy++
		if !hasEarliest || block.Until.Before(earliest.Until) || (block.Until.Equal(earliest.Until) && block.Daily) {
			earliest = block
			hasEarliest = true
		}
	}
	if rateLimitedHealthy == 0 {
		return storage.XAccountRequestBlock{}, false
	}
	return earliest, true
}

// nextAccount 选一个可执行请求的账号并占用它的内存执行槽。返回的 release 必须调用。
// 全部账号被锁时按预算等待；调度器上下文立即返回结构化限流错误。
func (e *Engine) nextAccount(ctx context.Context, queue string, excluded map[int64]bool) (storage.XAccount, func(), error) {
	if excluded == nil {
		excluded = map[int64]bool{}
	} else {
		excluded = maps.Clone(excluded)
	}
	excludeIDs := make([]int64, 0, len(excluded))
	for id := range excluded {
		excludeIDs = append(excludeIDs, id)
	}
	var waited time.Duration
	toctouRetries := 0
	for {
		if err := ctx.Err(); err != nil {
			return storage.XAccount{}, nil, err
		}
		now := e.now()
		blocks, err := e.store.XAccountRequestBlocks(ctx, queue, now)
		if err != nil {
			return storage.XAccount{}, nil, err
		}
		pickExclusions := append([]int64(nil), excludeIDs...)
		var earliest storage.XAccountRequestBlock
		hasRateBlock := false
		var proxyBlock storage.XAccountRequestBlock
		hasProxyBlock := false
		for id, block := range blocks {
			if excluded[id] {
				continue
			}
			pickExclusions = append(pickExclusions, id)
			if isProxyBlockReason(block.Reason) {
				if !hasProxyBlock || block.Until.Before(proxyBlock.Until) {
					proxyBlock = block
					hasProxyBlock = true
				}
				continue
			}
			if !hasRateBlock || block.Until.Before(earliest.Until) || (block.Until.Equal(earliest.Until) && block.Daily) {
				earliest = block
				hasRateBlock = true
			}
		}
		accounts, accountsErr := e.store.ListXAccounts(ctx)
		account, release, ok, err := e.reserveAccount(ctx, queue, pickExclusions, excluded, accounts, accountsErr == nil)
		if err != nil {
			return storage.XAccount{}, nil, err
		}
		if ok {
			if release != nil {
				return account, release, nil
			}
			_, release, _, err := e.slots.acquire(ctx, account.ID)
			if err != nil {
				return storage.XAccount{}, nil, err
			}
			// 等待期间账号可能已被停用、删除或加锁，拿到执行槽后重新确认。
			current, err := e.store.GetXAccount(ctx, account.ID)
			if err != nil {
				release()
				if errors.Is(err, sql.ErrNoRows) {
					excluded[account.ID] = true
					excludeIDs = appendUnique(excludeIDs, account.ID)
					continue
				}
				return storage.XAccount{}, nil, err
			}
			if !current.Active {
				release()
				excluded[account.ID] = true
				excludeIDs = appendUnique(excludeIDs, account.ID)
				continue
			}
			locked, err := e.accountLocked(ctx, account.ID, queue)
			if err != nil {
				release()
				if errors.Is(err, storage.ErrXAccountUnavailable) {
					continue
				}
				return storage.XAccount{}, nil, err
			}
			if locked {
				release()
				continue
			}
			return current, release, nil
		}

		if accountsErr != nil {
			return storage.XAccount{}, nil, accountsErr
		}
		active := 0
		available := 0
		for _, candidate := range accounts {
			if !candidate.Active {
				continue
			}
			active++
			if !excluded[candidate.ID] {
				available++
			}
		}
		if active == 0 {
			return storage.XAccount{}, nil, errors.New("没有可用 X Cookie")
		}
		if available == 0 {
			return storage.XAccount{}, nil, errors.New("没有可用于本次请求的 X Cookie")
		}
		until := earliest.Until
		if !hasRateBlock || until.IsZero() {
			if !hasRateBlock && hasProxyBlock {
				return storage.XAccount{}, nil, &proxyLockError{reason: proxyBlock.Reason, until: proxyBlock.Until}
			}
			// 读取限制与选号之间可能刚加锁，重新读取限制后再选。
			if toctouRetries < maxTOCTOURetries {
				toctouRetries++
				continue
			}
			return storage.XAccount{}, nil, errors.New("没有可用于本次请求的 X Cookie")
		}
		toctouRetries = 0
		wait := until.Sub(e.now())
		if wait <= 0 {
			wait = 200 * time.Millisecond
		}
		if earliest.Daily || xapi.YieldsToScheduler(ctx) {
			return storage.XAccount{}, nil, &xapi.RateLimitedError{Path: queue, RetryAt: until, PoolExhausted: true, DailyBudget: earliest.Daily}
		}
		if wait > maxPoolSelectStep {
			wait = maxPoolSelectStep
		}
		if waited+wait > maxPoolSelectWait {
			return storage.XAccount{}, nil, &xapi.RateLimitedError{Path: queue, RetryAt: until, PoolExhausted: true}
		}
		waited += wait
		if err := e.sleep(ctx, wait); err != nil {
			return storage.XAccount{}, nil, err
		}
	}
}

func appendUnique(ids []int64, id int64) []int64 {
	for _, existing := range ids {
		if existing == id {
			return ids
		}
	}
	return append(ids, id)
}

// reserveAccount 让并发的池化请求依次选号和尝试占槽。忙碌时由调用方在锁外等待。
func (e *Engine) reserveAccount(ctx context.Context, queue string, excludeIDs []int64, excluded map[int64]bool, accounts []storage.XAccount, hasAccounts bool) (storage.XAccount, func(), bool, error) {
	e.accountPickMu.Lock()
	defer e.accountPickMu.Unlock()
	account, ok, err := e.pickAccountWithPrimaryReserve(ctx, queue, excludeIDs, excluded, accounts, hasAccounts, e.now())
	if err != nil || !ok {
		return account, nil, ok, err
	}
	return account, e.slots.slot(account.ID).tryAcquire(), true, nil
}

// pickAccountWithPrimaryReserve 在主账号当前 queue 剩余配额偏低时，优先从非主账号中选取，
// 为私密用户和关注请求保留主账号配额；若所有非主账号均不可用，再回退到包含主账号的完整池。
func (e *Engine) pickAccountWithPrimaryReserve(ctx context.Context, queue string, excludeIDs []int64, excluded map[int64]bool, accounts []storage.XAccount, hasAccounts bool, now time.Time) (storage.XAccount, bool, error) {
	opts := storage.XAccountPickOptions{BusyIDs: e.slots.busyIDs()}
	if hasAccounts {
		var primaryID int64
		active := 0
		for _, acc := range accounts {
			if !acc.Active || excluded[acc.ID] {
				continue
			}
			active++
			if acc.IsPrimary {
				primaryID = acc.ID
			}
		}
		if primaryID != 0 && active > 1 && !slices.Contains(excludeIDs, primaryID) && e.rateLimits.isLowQuota(primaryID, queue, now) {
			withPrimaryExcluded := append(append([]int64(nil), excludeIDs...), primaryID)
			opts.RotationWindow = accountRequestInterval * time.Duration(active-1)
			account, ok, err := e.store.PickXAccount(ctx, queue, withPrimaryExcluded, now, opts)
			if err != nil || ok {
				return account, ok, err
			}
		}
		opts.RotationWindow = accountRequestInterval * time.Duration(active)
	}
	return e.store.PickXAccount(ctx, queue, excludeIDs, now, opts)
}

func (e *Engine) accountLocked(ctx context.Context, id int64, queue string) (bool, error) {
	block, err := e.store.XAccountRequestBlock(ctx, id, queue, e.now())
	return !block.Until.IsZero(), err
}

func (e *Engine) activeAccountCount(ctx context.Context) (int, error) {
	accounts, err := e.store.ListXAccounts(ctx)
	if err != nil {
		return 0, err
	}
	active := 0
	for _, account := range accounts {
		if account.Active {
			active++
		}
	}
	return active, nil
}

// executeAccountRequest 在已占用的执行槽上执行一次逻辑请求（含瞬时错误重试）。
func (s *source) executeAccountRequest(ctx context.Context, account storage.XAccount, release func(), queue, method, path string, query, form url.Values, pinned bool, transientBudget *int) ([]byte, error) {
	defer func() {
		if release != nil {
			release()
		}
	}()
	e := s.engine
	metaProxy := e.metaProxyForContext(ctx, account.Proxy)
	if !e.opts.DisablePacing {
		if _, _, ok := splitGraphQLPath(path); ok {
			e.queryIDs.ensureFresh(ctx, e, metaProxy)
		}
	}
	if pinned {
		_ = e.store.MarkXAccountUsed(ctx, account.ID, e.now())
	}
	proxy := e.proxyFor(account.Proxy)
	if err := httpx.CheckProxy(proxy); err != nil {
		// 代理停用或流量超限：固定走绑定代理的账号不切换出口，锁定该账号并由池子改选其他账号。
		if strings.TrimSpace(metaProxy) == strings.TrimSpace(proxy) {
			e.evictTidProxy(metaProxy)
		}
		e.pauseAccountForProxy(ctx, account, err, pinned)
		return nil, err
	}
	transport, err := e.transport(proxy)
	if err != nil {
		if strings.TrimSpace(metaProxy) == strings.TrimSpace(proxy) {
			e.evictTidProxy(metaProxy)
		}
		return nil, err
	}
	client := newHTTPClient(transport)
	slot := e.slots.slot(account.ID)
	extra, _ := account.ExtraCookieMap()

	attempt := 0
	retried404 := false
	canRetryTransient := func() bool {
		if transientBudget != nil {
			*transientBudget--
			if *transientBudget <= 0 {
				return false
			}
		}
		return attempt+1 < requestMaxAttempts
	}
	for {
		rewritten := e.queryIDs.rewrite(path)
		request, err := newAccountRequest(ctx, e.baseURL, method, rewritten, query, form, account, extra)
		if err != nil {
			return nil, err
		}
		// xtid 生成器优先绑定全局代理；未配置全局代理时复用已选中的账号代理并保持粘性，
		// 避免多账号不同代理时每次请求重建生成器。
		e.applyTransactionID(ctx, request, e.generatorFor(metaProxy), method, rewritten)
		if err := e.pace(ctx, slot, proxy); err != nil {
			return nil, err
		}
		block, err := e.store.ReserveXAccountRequest(ctx, account.ID, account.AuthToken, queue, e.now())
		if errors.Is(err, storage.ErrXAccountUnavailable) {
			return nil, xapi.ErrClientDisabled
		}
		if err != nil {
			return nil, err
		}
		if !block.Until.IsZero() {
			return nil, blockLockedError(queue, block, pinned)
		}
		raw, err := client.Do(request)
		reply := &response{err: err}
		if err == nil {
			if raw.StatusCode == http.StatusTooManyRequests {
				reply.status, reply.header = raw.StatusCode, raw.Header
				reply.payload, _ = io.ReadAll(io.LimitReader(raw.Body, xapi.MaxErrorPayloadBytes))
				_ = raw.Body.Close()
				return nil, e.rateLimited(ctx, account.ID, queue, proxy, reply, pinned)
			}
			reply = readResponse(raw, maxResponseBytes)
		}

		if reply.err != nil {
			if isProxyTransportError(ctx, reply.err) && strings.TrimSpace(metaProxy) == strings.TrimSpace(proxy) {
				e.evictTidProxy(metaProxy)
			}
			if isProxyUnavailableError(reply.err) {
				e.pauseAccountForProxy(ctx, account, reply.err, pinned)
				return nil, reply.err
			}
			var dialTimeout *proxyDialTimeoutError
			if !pinned && errors.As(reply.err, &dialTimeout) {
				// 池化请求遇到死代理/建连超时：短冷却该账号后立即交还池子换号，
				// 避免后续请求每轮重复撞死代理。
				_ = e.store.LockXAccount(ctx, account.ID, "*", e.now().Add(proxyDialLock), "代理连接超时")
				_ = e.store.SetXAccountError(ctx, account.ID, "代理连接超时")
				return nil, reply.err
			}
			if errors.Is(reply.err, httpx.ErrBodyTooLarge) || !xapi.IsTransientError(reply.err) {
				return nil, reply.err
			}
			if !canRetryTransient() {
				return nil, reply.err
			}
			if err := e.retrySleep(ctx, attempt); err != nil {
				return nil, err
			}
			attempt++
			continue
		}

		httpErr := &xapi.HTTPError{StatusCode: reply.status, Payload: xapi.LimitedErrorPayload(reply.payload)}

		// 非 200/401 的响应也可能带致命 API 错误码（X 有时用 400/403 包装 32/64/89/215/326）。
		// 这些错误码说明账号本身不可用，必须停用而不是只做 403 冷却。
		if reply.status != http.StatusOK && reply.status != http.StatusUnauthorized {
			if code, _ := xapi.ProbeErrorCode(reply.payload); code != 0 {
				if code == xapi.APIErrRateLimit {
					return nil, e.rateLimited(ctx, account.ID, queue, proxy, reply, pinned)
				}
				if isDeactivatingAPICode(code) {
					e.recordRateLimit(ctx, account.ID, queue, reply.header)
					e.deactivateAccount(ctx, account, code)
					return nil, &xapi.APIError{Code: code, Raw: xapi.LimitedErrorPayload(reply.payload)}
				}
			}
		}
		if reply.status != http.StatusOK {
			e.recordRateLimit(ctx, account.ID, queue, reply.header)
		}

		switch {
		case reply.status == http.StatusOK:
			if apiErr := xapi.ParseAPIError(reply.payload); apiErr != nil {
				var parsed *xapi.APIError
				if errors.As(apiErr, &parsed) && parsed.Code == xapi.APIErrRateLimit {
					return nil, e.rateLimited(ctx, account.ID, queue, proxy, reply, pinned)
				}
				e.recordRateLimit(ctx, account.ID, queue, reply.header)
				if errors.As(apiErr, &parsed) && isDeactivatingAPICode(parsed.Code) {
					e.deactivateAccount(ctx, account, parsed.Code)
					return nil, apiErr
				}
				if xapi.IsTransientError(apiErr) {
					if !canRetryTransient() {
						return nil, apiErr
					}
					if err := e.retrySleep(ctx, attempt); err != nil {
						return nil, err
					}
					attempt++
					continue
				}
				return nil, apiErr
			}
			e.recordRateLimit(ctx, account.ID, queue, reply.header)
			_ = e.store.IncrementXAccountStat(ctx, account.ID, queue, e.now())
			return reply.payload, nil

		case reply.status == http.StatusUnauthorized:
			e.confirmUnauthorized(ctx, account, proxy, extra)
			return nil, httpErr

		case reply.status == http.StatusForbidden:
			if xapi.LooksLikeWAFChallenge(reply.contentType(), reply.payload) {
				httpErr.WAFChallenge = true
				_ = e.store.LockXAccount(ctx, account.ID, "*", e.now().Add(wafLock), "WAF/挑战页")
				e.slowXRequestsForProxy(proxy)
				return nil, fmt.Errorf("%w: %w", xapi.ErrWAFChallenge, httpErr)
			}
			_ = e.store.LockXAccount(ctx, account.ID, "*", e.now().Add(forbiddenLock), "HTTP 403")
			return nil, httpErr

		case reply.status == http.StatusNotFound:
			if _, _, ok := splitGraphQLPath(path); !ok {
				return nil, httpErr
			}
			if !retried404 {
				tidInvalidated := e.invalidateTransactionIDs()
				wasHoldingSlot := release != nil
				if release != nil {
					release()
					release = nil
				}
				refreshed := e.queryIDs.refreshFor404(ctx, e, metaProxy)
				retried404 = true
				if tidInvalidated || refreshed || e.queryIDs.rewrite(path) != rewritten {
					if wasHoldingSlot {
						_, reRelease, _, acqErr := e.slots.acquire(ctx, account.ID)
						if acqErr != nil {
							return nil, acqErr
						}
						release = reRelease
					}
					// 释放执行槽期间账号可能已被停用、删除、更换 Cookie/代理或加锁；
					// 无论重新占槽时是否等待过都必须重载最新状态后再重试。
					current, err := e.store.GetXAccount(ctx, account.ID)
					if err != nil {
						return nil, mapAccountUnavailable(err)
					}
					if !current.Active {
						return nil, xapi.ErrClientDisabled
					}
					block, err := e.store.XAccountRequestBlock(ctx, current.ID, queue, e.now())
					if err != nil {
						return nil, mapAccountUnavailable(err)
					}
					if !block.Until.IsZero() {
						return nil, blockLockedError(queue, block, pinned)
					}
					account = current
					extra, _ = account.ExtraCookieMap()
					proxy = e.proxyFor(account.Proxy)
					metaProxy = e.metaProxyForContext(ctx, account.Proxy)
					if err := httpx.CheckProxy(proxy); err != nil {
						if strings.TrimSpace(metaProxy) == strings.TrimSpace(proxy) {
							e.evictTidProxy(metaProxy)
						}
						e.pauseAccountForProxy(ctx, account, err, pinned)
						return nil, err
					}
					transport, err = e.transport(proxy)
					if err != nil {
						if strings.TrimSpace(metaProxy) == strings.TrimSpace(proxy) {
							e.evictTidProxy(metaProxy)
						}
						return nil, err
					}
					client = newHTTPClient(transport)
					continue
				}
			}
			return nil, fmt.Errorf("%w: %w", xapi.ErrQueryIDStale, httpErr)

		case reply.status >= 500 || reply.status == http.StatusRequestTimeout || reply.status == 425:
			if !canRetryTransient() {
				return nil, httpErr
			}
			if err := e.retrySleep(ctx, attempt); err != nil {
				return nil, err
			}
			attempt++
			continue

		default:
			return nil, httpErr
		}
	}
}

func newAccountRequest(ctx context.Context, baseURL, method, path string, query, form url.Values, account storage.XAccount, extra map[string]string) (*http.Request, error) {
	endpoint, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	endpoint = endpoint.JoinPath(path)
	if query != nil {
		endpoint.RawQuery = query.Encode()
	}
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	var request *http.Request
	if body != nil {
		request, err = http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	} else {
		request, err = http.NewRequestWithContext(ctx, method, endpoint.String(), nil)
	}
	if err != nil {
		return nil, err
	}
	userAgent := strings.TrimSpace(account.UserAgent)
	if userAgent == "" {
		userAgent = xapi.UserAgent
	}
	request.Header.Set("Authorization", "Bearer "+xapi.GuestBearer())
	request.Header.Set("X-Csrf-Token", account.CSRFToken)
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Referer", "https://x.com/")
	if method == http.MethodPost {
		request.Header.Set("Origin", "https://x.com")
	}
	// 与浏览器会话/twscrape 保持一致；legacy 没设这三个头也能工作，但账号请求走
	// OAuth2 session 语义时它们能避免部分接口把请求当成匿名访问。
	request.Header.Set("X-Twitter-Auth-Type", "OAuth2Session")
	request.Header.Set("X-Twitter-Active-User", "yes")
	request.Header.Set("X-Twitter-Client-Language", "en")
	if strings.Contains(path, "/graphql/") {
		request.Header.Set("Content-Type", "application/json")
	}
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	addAccountCookies(request, account.AuthToken, account.CSRFToken, extra)
	return request, nil
}

// recordRateLimit 解析响应的 X-Rate-Limit-* 头并更新内存配额视图；
// 剩余配额耗尽时提前为该账号写限流锁，且不触发出口级降速。
func (e *Engine) recordRateLimit(ctx context.Context, accountID int64, queue string, header http.Header) {
	now := e.now()
	reset, shouldLock := e.rateLimits.recordHeaders(accountID, queue, header, now)
	if shouldLock && reset.After(now) {
		_ = e.store.LockXAccount(ctx, accountID, queue, reset, "quota exhausted")
	}
}

// rateLimited 记录按 queue 的限流锁并返回可分类的限流错误。
func (e *Engine) rateLimited(ctx context.Context, accountID int64, queue, proxy string, reply *response, poolExhausted bool) error {
	now := e.now()
	reset := rateLimitReset(reply.header, now)
	e.rateLimits.markExhausted(accountID, queue, reply.header, reset, now)
	feedbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var recordErr error
	if reply.status == http.StatusTooManyRequests {
		recordErr = e.store.RecordXAccount429(feedbackCtx, accountID, queue, now, reset)
	} else {
		recordErr = e.store.LockXAccount(feedbackCtx, accountID, queue, reset, "rate limit")
	}
	block, blockErr := e.store.XAccountRequestBlock(feedbackCtx, accountID, queue, now)
	if block.Until.After(reset) {
		reset = block.Until
	}
	// 仅在固定账号请求或同代理下已无其他未锁定可用账号时才对该代理出口降速，
	// 避免多账号池中单个账号用满个人窗口就拖慢同代理上其余健康账号 15 分钟。
	if poolExhausted || !e.hasOtherUnlockedAccountOnProxy(feedbackCtx, accountID, queue, proxy, now) {
		e.slowXRequestsForProxy(proxy)
	}
	return &xapi.RateLimitedError{
		Path:          queue,
		RetryAt:       reset,
		Cause:         errors.Join(&xapi.HTTPError{StatusCode: reply.status, Payload: xapi.LimitedErrorPayload(reply.payload)}, recordErr, blockErr),
		PoolExhausted: poolExhausted,
		DailyBudget:   block.Daily,
	}
}

func (e *Engine) hasOtherUnlockedAccountOnProxy(ctx context.Context, excludeID int64, queue, proxy string, now time.Time) bool {
	accounts, err := e.store.ListXAccounts(ctx)
	if err != nil {
		return false
	}
	blocks, err := e.store.XAccountRequestBlocks(ctx, queue, now)
	if err != nil {
		return false
	}
	targetScope := xRequestScope(proxy)
	for _, acc := range accounts {
		if !acc.Active || acc.ID == excludeID || !blocks[acc.ID].Until.IsZero() {
			continue
		}
		if xRequestScope(e.proxyFor(acc.Proxy)) == targetScope {
			return true
		}
	}
	return false
}

// confirmUnauthorized 在接口 401 后用登录校验区分"Cookie 失效"与"目标/接口级 401"。
func (e *Engine) confirmUnauthorized(ctx context.Context, account storage.XAccount, proxy string, extra map[string]string) {
	credential := accountCredentialKey(account)
	if e.probes.recentFor(account.ID, credential, e.now()) {
		return
	}
	result := e.probe(ctx, xapi.AccountCredentials{
		AuthToken:    account.AuthToken,
		CSRFToken:    account.CSRFToken,
		ExtraCookies: extra,
		UserAgent:    account.UserAgent,
		Proxy:        proxy,
	})
	if ctx.Err() != nil {
		return
	}
	switch {
	case result.Unauthorized:
		message := "X 拒绝该账号（HTTP 401）"
		if result.Err != nil {
			message = result.Err.Error()
		}
		check := storage.XAccountCheck{Unauthorized: true, Err: message}
		if _, applied, err := e.store.ApplyXAccountCheckIfUnchanged(ctx, account, check, e.now()); err == nil && applied {
			e.probes.forget(account.ID)
			e.notifyAccountDeactivated(account, message)
		}
	case result.Err == nil:
		if current, err := e.store.GetXAccount(ctx, account.ID); err == nil && sameAccountCredentials(account, current) {
			e.probes.markFor(account.ID, credential, e.now())
		}
	default:
		reason := "401 无法确认"
		if message := result.Err.Error(); message != "" {
			reason += ": " + message
		}
		// 探测期间账号凭据可能已被轮换/删除；只有凭据未变时才写入错误并短冷却，
		// 避免陈旧探测把刚换入的新 Cookie 锁死。
		check := storage.XAccountCheck{Err: reason}
		if _, applied, err := e.store.ApplyXAccountCheckIfUnchanged(ctx, account, check, e.now()); err == nil && applied {
			_ = e.store.LockXAccount(ctx, account.ID, "*", e.now().Add(forbiddenLock), reason)
		}
	}
}

func sameAccountCredentials(a, b storage.XAccount) bool {
	return a.AuthToken == b.AuthToken &&
		a.CSRFToken == b.CSRFToken &&
		a.ExtraCookies == b.ExtraCookies &&
		a.Proxy == b.Proxy &&
		a.ProxyID == b.ProxyID &&
		a.UserAgent == b.UserAgent
}

// deactivateAccount 处理非 401 响应里的致命 API 错误码。
func (e *Engine) deactivateAccount(ctx context.Context, account storage.XAccount, code int) {
	msg := fatalAccountMessage(code)
	check := storage.XAccountCheck{Unauthorized: true, Err: msg}
	if _, applied, err := e.store.ApplyXAccountCheckIfUnchanged(ctx, account, check, e.now()); err == nil && applied {
		e.probes.forget(account.ID)
		e.notifyAccountDeactivated(account, msg)
	}
}

// SetOnAccountDeactivated 注册账号被自动停用时的回调（供外部 Webhook 推送告警）。
func (e *Engine) SetOnAccountDeactivated(fn func(accountID int64, screenName, reason string)) {
	e.onDeactivatedMu.Lock()
	e.onDeactivated = fn
	e.onDeactivatedMu.Unlock()
}

func (e *Engine) notifyAccountDeactivated(account storage.XAccount, reason string) {
	e.onDeactivatedMu.RLock()
	fn := e.onDeactivated
	e.onDeactivatedMu.RUnlock()
	if fn != nil {
		fn(account.ID, account.ScreenName, reason)
	}
}

func fatalAccountMessage(code int) string {
	switch code {
	case 32:
		return "X 拒绝该账号（code 32）"
	case 64:
		return "账号已被封禁（code 64）"
	case 89:
		return "Cookie 已失效（code 89）"
	case 215:
		return "Cookie 无效（code 215）"
	case 353:
		return "ct0 与 auth_token 不匹配（code 353）"
	case xapi.APIErrAccountLocked:
		return "账号已锁定（code 326）"
	default:
		return fmt.Sprintf("X 拒绝该账号（code %d）", code)
	}
}

// retrySleep 是瞬时错误重试前的退避；DisablePacing 时直接返回，便于测试。
func (e *Engine) retrySleep(ctx context.Context, attempt int) error {
	if e.opts.DisablePacing {
		return ctx.Err()
	}
	return e.sleep(ctx, xapi.RequestRetryDelay(attempt))
}

// slowXRequestsForProxy 在限流/挑战页后仅让对应代理出口的 X 请求慢下来，
// 不影响使用其他独立代理的账号。
func (e *Engine) slowXRequestsForProxy(proxy string) {
	if !e.opts.DisablePacing {
		httpx.SlowXRequestsForScope(xRequestScope(proxy))
	}
}
