package xclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

const requestMaxAttempts = 3

var errRequestBudgetExhausted = errors.New("请求重试预算耗尽")

// requestTotalBudget 是一次“逻辑请求”跨 Cookie 重试的总耗时上限（对齐 maxPoolSelectWait，
// 且 Pool.Select 的冷却等待不计入此预算）。次数预算见 newRequestBudget：仅在实际网络
// 瞬时失败时扣减。
const requestTotalBudget = 16 * time.Minute

type requestBudget struct {
	mu        sync.Mutex
	remaining int
	deadline  time.Time
	perClient int
}

func newRequestBudget(attempts int, timeout time.Duration) *requestBudget {
	if attempts < 1 {
		attempts = 1
	}
	return &requestBudget{remaining: attempts, deadline: time.Now().Add(timeout), perClient: requestMaxAttempts}
}

func (b *requestBudget) allow() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remaining > 0 && !time.Now().After(b.deadline)
}

func (b *requestBudget) consume() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.remaining > 0 {
		b.remaining--
	}
}

func (b *requestBudget) extend(d time.Duration) {
	if b == nil || d <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deadline = b.deadline.Add(d)
}

type requestBudgetKey struct{}

func withRequestBudget(ctx context.Context, budget *requestBudget) context.Context {
	return context.WithValue(ctx, requestBudgetKey{}, budget)
}

func requestBudgetFrom(ctx context.Context) *requestBudget {
	budget, _ := ctx.Value(requestBudgetKey{}).(*requestBudget)
	return budget
}

func (c *Client) rateLimitedError(path string, poolExhausted bool, cause error) *RateLimitedError {
	retryAt := time.Now().Add(time.Minute)
	if c != nil && c.limiter != nil {
		if reset, ok := c.limiter.blockedReset(path); ok && reset.After(time.Now()) {
			retryAt = reset
		}
	}
	return &RateLimitedError{Path: path, RetryAt: retryAt, PoolExhausted: poolExhausted, Cause: cause}
}

// clientDisableCooldown 是认证失败（登录校验确认 401、账号锁定）后客户端被禁用的时长。
// 冷却到期后下一次请求会重新探测，真正失效的 Cookie 会再次被禁用，因此不需要锁太久。
var clientDisableCooldown = 10 * time.Minute

// homeVerifiedTTL 内登录校验通过过，接口 401 直接视为接口/目标级问题，不重复探测。
const homeVerifiedTTL = 2 * time.Minute

// clientForbiddenDisableCooldown 是非 WAF 的 403 被禁用时的较短冷却，避免一次误封把
// 唯一 Cookie 锁 30 分钟。
var clientForbiddenDisableCooldown = 5 * time.Minute

// wafBackoffDuration 是 WAF 挑战页命中后的账号级短退避，不 disable。
const wafBackoffDuration = 60 * time.Second

// homeCheckPath 是登录自检端点及其本地限流器 path key，与 xapi/probe.go 及 xscrape 对齐。
const homeCheckPath = "/i/api/1.1/account/multi/list.json"

type Client struct {
	http          *http.Client
	baseURL       string
	parsedBaseURL *url.URL
	proxyURL      string
	retryBackoff  func(attempt int) time.Duration
	authToken     string
	csrfToken     string
	viewerKey     string

	accountID    int64
	accountStore *storage.Store
	// accountUserAgent 是账号级 User-Agent，空值使用默认 UA。
	accountUserAgent string
	// extraCookies 是账号的额外 Cookie，已按名字排序，附加在 auth_token/ct0 之后。
	extraCookies []*http.Cookie
	limiter      *rateLimiter
	requests     *accountRequestLimit
	screen       string
	selfUserID   string
	mu           sync.Mutex
	// disabledUntil 非零且晚于当前时间时客户端不可用。禁用带冷却期而不是永久：403 也可能
	// 来自 WAF 等瞬时拦截，Pool 按配置长期缓存，永久禁用会让主 Cookie 直到重启都不可用。
	disabledUntil time.Time
	lastError     string
	// homeVerifiedAt 是最近一次登录校验成功的时间。
	homeVerifiedAt time.Time
	requestCount   atomic.Int64
}

type Pool struct {
	clients      []*Client
	accountStore *storage.Store
	// hasPrimary 表示 clients[0] 是主账号。主账号停用或不存在时为 false：主账号专用操作
	// 返回错误，不会把备用账号当主账号用。
	hasPrimary bool
	next       int
	mu         sync.Mutex
}

// sameOrigin checks the scheme, hostname and effective port before forwarding credentials.
func sameOrigin(a, b *url.URL) bool {
	return xapi.SameOrigin(a, b)
}

// checkRedirect 在跟随重定向前校验目标：拒绝 HTTPS 降级、跨源与超过 10 次跳转。
func checkRedirect(req *http.Request, via []*http.Request) error {
	return xapi.CheckRedirect(req, via)
}

// newHTTPClient 构造 X API 使用的 http.Client（90s 总超时 + 重定向防护）。
func newHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport:     transport,
		Timeout:       90 * time.Second,
		CheckRedirect: checkRedirect,
	}
}

// Primary 返回主账号客户端；池里没有主账号（主账号停用或不存在）时返回 nil。
func (p *Pool) Primary() *Client {
	if p == nil || len(p.clients) == 0 || !p.hasPrimary {
		return nil
	}
	return p.clients[0]
}

// HasPrimary 实现 xapi.Source。
func (p *Pool) HasPrimary() bool { return p.Primary() != nil }

// GetUserByIDAsPrimary 用主账号查询用户，保持受保护账号关系字段的读取视角。
func (p *Pool) GetUserByIDAsPrimary(ctx context.Context, id string) (User, error) {
	client := p.Primary()
	if client == nil {
		return User{}, errors.New("没有可用 X 客户端")
	}
	return client.GetUserByID(ctx, id)
}

// FollowUserAsPrimary 用主账号关注用户，不经过 Pool 轮换。
func (p *Pool) FollowUserAsPrimary(ctx context.Context, user User) error {
	client := p.Primary()
	if client == nil {
		return errors.New("没有可用 X 客户端")
	}
	return client.FollowUser(ctx, user)
}

// FetchTweet 实现 xapi.Source：经 Pool.GraphQL 请求，支持账号限流/失败轮换与临时禁用。
// 池内客户端必然带 Cookie，因此 loggedIn 为 true。
func (p *Pool) FetchTweet(ctx context.Context, id string, options parser.ParseOptions) (parser.TweetData, error) {
	return xapi.FetchTweet(ctx, p, id, true, options)
}

// maxPoolSelectWait 限制 Select 因"所有客户端限流"而阻塞等待的总时长。X GraphQL
// 常见窗口接近 15 分钟，等待预算必须覆盖这个窗口，否则任务会在复位前批量失败。
var maxPoolSelectWait = 15*time.Minute + 10*time.Second

// maxPoolSelectWaitStep 单次等待上限：若最早复位时间很远，只等待一个上限时长后重新评估。
var maxPoolSelectWaitStep = 60 * time.Second

// maxPacingWait 是调度器模式下为"配额内主动匀速"原地等待的上限。匀速不是限流：
// 短等待直接吸收，避免每个分页请求都把任务重新入队；超过上限才交还调度器，
// 此时错误带 Pacing 标记，不按限流累计推迟。
const maxPacingWait = 3 * time.Second

func (p *Pool) Select(ctx context.Context, path string) (*Client, error) {
	if p == nil || len(p.clients) == 0 {
		return nil, errors.New("没有可用 X 客户端")
	}
	var waited time.Duration
	excluded := excludedClients(ctx)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var blocked int
		var pacingBlocked int
		var disabled int
		var skipped int
		now := time.Now()
		var blocks map[int64]storage.XAccountRequestBlock
		if p.accountStore != nil {
			var err error
			blocks, err = p.accountStore.XAccountRequestBlocks(ctx, xapi.RequestQueue(path), now)
			if err != nil {
				return nil, err
			}
		}
		var earliest storage.XAccountRequestBlock
		p.mu.Lock()
		start := p.next
		for offset := 0; offset < len(p.clients); offset++ {
			index := (start + offset) % len(p.clients)
			client := p.clients[index]
			if excluded[client] {
				// 本次查询已确认该 Cookie 拿不到数据（如目标账号受年龄限制），
				// 换下一个账号，而不是原样重试同一个。
				skipped++
				continue
			}
			if client.isDisabled() {
				disabled++
				continue
			}
			block := blocks[client.accountID]
			pacing := false
			if path != "" && client.limiter != nil {
				if reset, ok, isPacing := client.limiter.blockState(path); ok && reset.After(block.Until) {
					block.Until = reset
					pacing = blocks[client.accountID].Until.IsZero() && isPacing
				}
			}
			if !block.Until.IsZero() {
				if pacing {
					pacingBlocked++
				}
				if earliest.Until.IsZero() || block.Until.Before(earliest.Until) || (block.Until.Equal(earliest.Until) && block.Daily) {
					earliest = block
				}
				blocked++
				continue
			}
			p.next = index + 1
			p.mu.Unlock()
			return client, nil
		}
		p.mu.Unlock()
		if skipped+disabled == len(p.clients) {
			if disabled == len(p.clients) {
				return nil, errors.New("所有 X Cookie 都不可用")
			}
			return nil, errors.New("没有可用于本次请求的 X Cookie")
		}
		if blocked == 0 {
			return nil, errors.New("没有可用 X 客户端")
		}
		// 全部候选被限流：保留未截断的 earliest 复位时刻用于 RetryAt；
		// 单步睡眠才按 maxPoolSelectWaitStep 截断以便定期重评。
		var wait time.Duration
		var retryAt time.Time
		if earliest.Until.After(now) {
			retryAt = earliest.Until
			wait = retryAt.Sub(now)
		} else {
			wait = 200 * time.Millisecond
			retryAt = now.Add(wait)
		}
		if earliest.Daily {
			return nil, &RateLimitedError{Path: path, RetryAt: retryAt, PoolExhausted: true, DailyBudget: true}
		}
		if yieldsToScheduler(ctx) {
			// 至少有一个账号只是需要按配额匀速发送：短间隔直接在这里等，避免把
			// 正常分页当成"账号池全部限流"重新入队。等待较长时交还调度器，但错误
			// 必须保留 Pacing 标记，不能计入限流累计推迟。
			if pacingBlocked > 0 {
				if wait > maxPacingWait {
					return nil, &RateLimitedError{Path: path, RetryAt: retryAt, Cause: errRateLimitBusyWait, Pacing: true}
				}
			} else {
				// 调度器模式下不在这里等：把最早的恢复时间交回去，让任务释放执行槽。
				// 直接媒体下载、其他接口或下一个任务可以先运行。
				return nil, &RateLimitedError{Path: path, RetryAt: retryAt, Cause: ErrAllClientsRateLimited, PoolExhausted: true}
			}
		}
		stepWait := wait
		if stepWait > maxPoolSelectWaitStep {
			stepWait = maxPoolSelectWaitStep
		}
		if waited+stepWait > maxPoolSelectWait {
			if pacingBlocked > 0 {
				return nil, &RateLimitedError{Path: path, RetryAt: retryAt, Cause: errRateLimitBusyWait, Pacing: true}
			}
			return nil, &RateLimitedError{Path: path, RetryAt: retryAt, Cause: ErrAllClientsRateLimited, PoolExhausted: true}
		}
		waited += stepWait
		waitStart := time.Now()
		timer := time.NewTimer(stepWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
			if budget := requestBudgetFrom(ctx); budget != nil {
				budget.extend(time.Since(waitStart))
			}
		}
	}
}

func (p *Pool) Diagnostics() PoolDiagnostics {
	if p == nil {
		return PoolDiagnostics{}
	}
	items := make([]ClientStatus, 0, len(p.clients))
	available := 0
	for index, client := range p.clients {
		status := client.status(index, index == 0 && p.hasPrimary)
		if status.OK {
			available++
		}
		items = append(items, status)
	}
	return PoolDiagnostics{Total: len(items), Available: available, Clients: items}
}

// RecheckDisabledClients 立即对被禁用的 Cookie 做一次登录校验，通过即解除禁用，
// 返回此后是否至少有一个 Cookie 可用。用于区分"某个目标/游标返回 401"与"Cookie 真失效"：
// X 对深翻页的私密时间线也会回 401，不能因此把唯一 Cookie 锁 30 分钟。
func (p *Pool) RecheckDisabledClients(ctx context.Context) bool {
	if p == nil {
		return false
	}
	available := false
	for _, client := range p.clients {
		if ctx.Err() != nil {
			break
		}
		if client.isDisabled() {
			if _, err := client.GetSelfScreenName(ctx); err != nil {
				client.recordError(err)
			}
		}
		if !client.isDisabled() {
			available = true
		}
	}
	return available
}

func (p *Pool) CheckAll(ctx context.Context) PoolDiagnostics {
	if p == nil {
		return PoolDiagnostics{}
	}
	var wg sync.WaitGroup
	for _, client := range p.clients {
		wg.Add(1)
		go func(client *Client) {
			defer wg.Done()
			if _, err := client.GetSelfScreenName(ctx); err != nil {
				// GetSelfScreenName 内部已在认证失败时 disable；这里只记录瞬时错误用于诊断，
				// 不再对 429/5xx/网络错误 disable（否则有效 cookie 会被误判不可用）。
				client.recordError(err)
			}
		}(client)
	}
	wg.Wait()
	return p.Diagnostics()
}

func (c *Client) GetSelfScreenName(ctx context.Context) (string, error) {
	// 冷却中直接返回，不再继续撞校验端点；区分 WAF 挑战与 429 限流冷却。
	// 正常 3s 主动匀速（pacing）不当成限流失败，交给 beginRequest 原地等待。
	if c.limiter != nil {
		if _, blocked, pacing := c.limiter.blockState(homeCheckPath); blocked && !pacing {
			if c.limiter.isWAFBlocked() {
				return "", fmt.Errorf("%w: 登录校验短退避冷却中", ErrWAFChallenge)
			}
			return "", c.rateLimitedError(homeCheckPath, true, errors.New("X 登录校验被限流冷却中"))
		}
	}
	endpoint := c.requestBaseURL() + homeCheckPath
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	c.setCookieHeaders(request)
	request.Header.Set("Authorization", "Bearer "+xapi.GuestBearer())
	if c.csrfToken != "" {
		request.Header.Set("X-Csrf-Token", c.csrfToken)
	}
	request.Header.Set("User-Agent", c.requestUserAgent())
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Twitter-Auth-Type", "OAuth2Session")
	request.Header.Set("X-Twitter-Active-User", "yes")
	request.Header.Set("X-Twitter-Client-Language", "en")
	release, err := c.beginRequest(ctx, homeCheckPath)
	if err != nil {
		return "", err
	}
	defer release()
	c.requestCount.Add(1)
	response, err := c.http.Do(request)
	if err != nil {
		if c.limiter != nil {
			c.limiter.refund(homeCheckPath)
		}
		return "", err
	}
	defer response.Body.Close()
	if c.limiter != nil {
		c.limiter.after(homeCheckPath, response.Header)
	}
	// 先读 body 再判断状态：需解析 API 错误码并区分 WAF 挑战页与真正凭证失效。
	const maxProbeBodyBytes = 4 << 20
	payload, readErr := io.ReadAll(io.LimitReader(response.Body, maxProbeBodyBytes+1))
	if readErr == nil && len(payload) > maxProbeBodyBytes {
		readErr = httpx.ErrBodyTooLarge
		payload = payload[:maxProbeBodyBytes]
	}
	code, message := probeErrorCode(payload)

	if response.StatusCode == http.StatusUnauthorized {
		err := probeRejection(code, message, response.StatusCode)
		c.disable(err)
		return "", err
	}
	if response.StatusCode == http.StatusTooManyRequests || code == apiErrRateLimit {
		var cause error
		if code == apiErrRateLimit {
			cause = fmt.Errorf("X 登录校验被限流（code %d）", code)
		} else {
			cause = fmt.Errorf("X 登录校验失败: HTTP %d", response.StatusCode)
		}
		if c.limiter != nil {
			c.limiter.markRateLimited(homeCheckPath, response.Header)
		}
		httpx.SlowXRequestsForScope(c.proxyURL)
		return "", c.rateLimitedError(homeCheckPath, true, cause)
	}
	if code == 353 {
		err := errors.New("ct0 与 auth_token 不匹配（code 353）")
		c.disable(err)
		return "", err
	}
	if xapi.IsFatalAPIErrorCode(code) {
		err := probeRejection(code, message, response.StatusCode)
		c.disable(err)
		return "", err
	}
	if response.StatusCode >= 400 {
		if response.StatusCode == http.StatusForbidden {
			if looksLikeWAFChallenge(response.Header.Get("Content-Type"), payload) {
				// 挑战页 ≠ 凭证失效：短退避即可，不能把唯一 Cookie 锁死。
				if c.limiter != nil {
					c.limiter.markWAFCooldown(homeCheckPath, wafBackoffDuration)
				}
				httpx.SlowXRequestsForScope(c.proxyURL)
				return "", fmt.Errorf("%w: HTTP 403", ErrWAFChallenge)
			}
			if readErr != nil {
				return "", readErr
			}
			err := fmt.Errorf("X 登录校验失败: HTTP %d", response.StatusCode)
			c.disableFor(err, clientForbiddenDisableCooldown)
			return "", err
		}
		if looksLikeWAFChallenge(response.Header.Get("Content-Type"), payload) {
			if c.limiter != nil {
				c.limiter.markWAFCooldown(homeCheckPath, wafBackoffDuration)
			}
			httpx.SlowXRequestsForScope(c.proxyURL)
			return "", fmt.Errorf("%w: HTTP %d", ErrWAFChallenge, response.StatusCode)
		}
		if readErr != nil {
			return "", readErr
		}
		return "", fmt.Errorf("X 登录校验失败: HTTP %d", response.StatusCode)
	}
	if readErr != nil {
		return "", readErr
	}
	if response.StatusCode != http.StatusOK {
		err := fmt.Errorf("X 登录校验失败: HTTP %d", response.StatusCode)
		c.recordError(err)
		return "", err
	}

	userID, result := xapi.InterpretProbeUsers(payload, c.twidUserID())
	if result.Err != nil {
		if errors.Is(result.Err, xapi.ErrProbeMissingUsers) && looksLikeWAFChallenge(response.Header.Get("Content-Type"), payload) {
			if c.limiter != nil {
				c.limiter.markWAFCooldown(homeCheckPath, wafBackoffDuration)
			}
			httpx.SlowXRequestsForScope(c.proxyURL)
			err := fmt.Errorf("%w: 登录校验返回挑战页", ErrWAFChallenge)
			c.recordError(err)
			return "", err
		}
		if result.Unauthorized {
			c.disable(result.Err)
		} else {
			c.recordError(result.Err)
		}
		return "", result.Err
	}
	c.mu.Lock()
	c.screen = result.ScreenName
	if userID != "" {
		c.selfUserID = userID
	}
	c.homeVerifiedAt = time.Now()
	c.mu.Unlock()
	c.enable()
	if c.limiter != nil {
		c.limiter.succeeded(homeCheckPath)
	}
	return result.ScreenName, nil
}

func (c *Client) cachedSelfUserID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.selfUserID
}

func probeErrorCode(payload []byte) (int, string) {
	return xapi.ProbeErrorCode(payload)
}

func probeRejection(code int, message string, status int) error {
	return xapi.ProbeRejection(code, message, status)
}

func (c *Client) twidUserID() string {
	for _, cookie := range c.extraCookies {
		if cookie == nil || cookie.Name != "twid" {
			continue
		}
		return xapi.ParseTwidValue(cookie.Value)
	}
	return ""
}

func (c *Client) GetUserByInput(ctx context.Context, input string) (User, error) {
	return getUserByInput(ctx, c, input)
}

func (p *Pool) GetUserByInput(ctx context.Context, input string) (User, error) {
	return getUserByInput(ctx, p, input)
}

func getUserByInput(ctx context.Context, requester timelineRequester, input string) (User, error) {
	return xapi.GetUserByInput(ctx, requesterAdapter{requester}, input, lookupFetcher(requester))
}

func (c *Client) GetUserByID(ctx context.Context, id string) (User, error) {
	return getUserByID(ctx, c, id)
}

func getUserByID(ctx context.Context, requester timelineRequester, id string) (User, error) {
	return xapi.GetUserByID(ctx, requesterAdapter{requester}, id, lookupFetcher(requester))
}

func (c *Client) GetUserByScreenName(ctx context.Context, screenName string) (User, error) {
	return getUserByScreenName(ctx, c, screenName)
}

func getUserByScreenName(ctx context.Context, requester timelineRequester, screenName string) (User, error) {
	return xapi.GetUserByScreenName(ctx, requesterAdapter{requester}, screenName, lookupFetcher(requester))
}

func (c *Client) GetListByID(ctx context.Context, id string) (List, error) {
	return getListByID(ctx, c, id)
}

func (p *Pool) GetListByID(ctx context.Context, id string) (List, error) {
	return getListByID(ctx, p, id)
}

// getListByID 查询列表元信息，并把读取它的账号绑定到 List.ViewerKey。
// Pool 通过 graphQLWithClient 记录实际选中的账号；单 Client 直接使用该账号。
func getListByID(ctx context.Context, requester timelineRequester, id string) (List, error) {
	var fetch xapi.ListFetcher
	switch typed := requester.(type) {
	case *Pool:
		fetch = func(ctx context.Context, path string, values url.Values) ([]byte, string, error) {
			payload, client, err := typed.graphQLWithClient(ctx, path, values)
			if err != nil {
				return nil, "", err
			}
			return payload, viewerKeyForClient(client), nil
		}
	case *Client:
		fetch = func(ctx context.Context, path string, values url.Values) ([]byte, string, error) {
			payload, err := typed.graphQL(ctx, path, values)
			if err != nil {
				return nil, "", err
			}
			return payload, viewerKeyForClient(typed), nil
		}
	}
	return xapi.GetListByID(ctx, requesterAdapter{requester}, id, fetch)
}

// lookupFetcher 为 Pool 提供"目标账号受年龄限制时排除当前 Cookie 换号重试"的
// 策略；单 Client 或测试假实现返回 nil，直接走 Requester.GraphQL。
func lookupFetcher(requester timelineRequester) xapi.LookupFetcher {
	pool, ok := requester.(*Pool)
	if !ok {
		return nil
	}
	// excluded 跨尝试累积，与旧实现的 map 生命周期一致。
	var excluded map[*Client]bool
	return func(ctx context.Context, path string, values url.Values, last []byte) ([]byte, bool, error) {
		payload, client, err := pool.graphQLWithClient(withExcludedClients(ctx, excluded), path, values)
		if err != nil {
			if len(last) > 0 && ctx.Err() == nil && !xapi.IsRateLimitError(err) {
				return last, false, nil
			}
			return nil, false, err
		}
		if !xapi.AgeRestrictedPayload(payload) {
			return payload, false, nil
		}
		if excluded == nil {
			excluded = make(map[*Client]bool, len(pool.clients))
		}
		excluded[client] = true
		hasCandidate := false
		for _, candidate := range pool.clients {
			if !excluded[candidate] && !candidate.isDisabled() {
				hasCandidate = true
				break
			}
		}
		if !hasCandidate {
			// 所有可用 Cookie 都被拒绝或不可用：返回最后一次响应，由 ParseUser 生成带提示的错误。
			return payload, false, nil
		}
		return payload, true, nil
	}
}

func userMediaNeedsPrimaryClient(user User) bool {
	return xapi.UserMediaNeedsPrimaryClient(user)
}

type timelineRequester interface {
	graphQL(ctx context.Context, path string, values url.Values) ([]byte, error)
}

func getUserTimelineWithStats(ctx context.Context, requester timelineRequester, user User, options parser.ParseOptions) ([]parser.TweetData, MediaFetchStats, error) {
	return xapi.GetUserTimelineWithStats(ctx, requesterAdapter{requester}, user, options)
}

func (c *Client) GetListMembers(ctx context.Context, list List) ([]User, error) {
	return getListMembers(ctx, c, list)
}

// GetListMembers 复用读取列表元信息的客户端，并用同一个客户端拉完所有分页。
// 列表成员对"观看者身份"敏感（私有列表只有成员可见），分页中途换 Cookie 会导致
// 视角不一致/列表截断；因此这里只做一次 select，不在每页重新挑选。
func (p *Pool) GetListMembers(ctx context.Context, list List) ([]User, error) {
	if list.ViewerKey != "" {
		client := p.clientByViewerKey(list.ViewerKey)
		if client == nil {
			return nil, errors.New("成员分页使用的 X 账号已移除，请重新创建归档任务")
		}
		return getListMembers(ctx, client, list)
	}
	client, err := p.Select(ctx, listMembersPath)
	if err != nil {
		return nil, err
	}
	return getListMembers(ctx, client, list)
}

func getListMembers(ctx context.Context, requester timelineRequester, list List) ([]User, error) {
	return xapi.GetListMembers(ctx, requesterAdapter{requester}, list)
}

func (c *Client) GetFollowing(ctx context.Context, user User) ([]User, error) {
	return getFollowing(ctx, c, user)
}

// GetFollowing 与 GetListMembers 相同：一次 select + 同一个客户端拉完所有分页，
// 保证受保护账号的"关注列表"始终以同一账号视角读取。受保护用户的关注列表只有
// 关注者（即 Primary）能看到，与 userMediaNeedsPrimaryClient 的逻辑一致。
func (p *Pool) GetFollowing(ctx context.Context, user User) ([]User, error) {
	var client *Client
	var err error
	if user.Protected {
		client = p.Primary()
		if client == nil {
			return nil, errors.New("没有可用 X 客户端")
		}
	} else {
		client, err = p.Select(ctx, followingPath)
		if err != nil {
			return nil, err
		}
	}
	return getFollowing(ctx, client, user)
}

func getFollowing(ctx context.Context, requester timelineRequester, user User) ([]User, error) {
	return xapi.GetFollowing(ctx, requesterAdapter{requester}, user)
}

// FollowUser 新增的 Pool 版本：优先用 Primary（保持操作身份），Primary 被禁用或遇到
// 限流（429/88）时换用其他 Cookie；非限流类错误（权限/参数等）直接返回。
func (p *Pool) FollowUser(ctx context.Context, user User) error {
	if p == nil || len(p.clients) == 0 {
		return errors.New("没有可用 X 客户端")
	}
	order := make([]*Client, 0, len(p.clients))
	if primary := p.Primary(); primary != nil {
		order = append(order, primary)
	}
	for _, client := range p.clients {
		if len(order) > 0 && client == order[0] {
			continue
		}
		order = append(order, client)
	}
	followCtx := withYieldOnRateLimit(ctx)
	var lastErr error
	for _, client := range order {
		if client.isDisabled() {
			lastErr = ErrClientDisabled
			continue
		}
		err := client.FollowUser(followCtx, user)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.Canceled) {
			return err
		}
		// 凭证失效/账号锁定/限流/WAF/代理不可用/代理拨号超时/瞬时网络错误都交给下一个 client 重试；
		// 只有非此类的确定性业务错误（如用户不存在/参数错误）才直接返回，换 Cookie 也不会改变结果。
		if errors.Is(err, ErrClientDisabled) || isYieldableError(err) || isPermanentClientError(err) || isProxyUnavailableError(err) || isFailoverNetworkError(ctx, err) || isTransientError(err) {
			continue
		}
		return err
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("没有可用 X 客户端")
}

func (c *Client) FollowUser(ctx context.Context, user User) error {
	values := url.Values{}
	values.Set("user_id", user.ID)
	_, err := c.do(ctx, http.MethodPost, "/i/api/1.1/friendships/create.json", nil, values)
	return err
}

// GraphQL 实现 xapi.Requester。
func (c *Client) GraphQL(ctx context.Context, path string, values url.Values) ([]byte, error) {
	return c.graphQL(ctx, path, values)
}

func (c *Client) graphQL(ctx context.Context, path string, values url.Values) ([]byte, error) {
	payload, err := c.do(ctx, http.MethodGet, path, values, nil)
	if err != nil {
		// GraphQL 端点 404 基本只有两种原因：queryId/operation 被 X 轮换，或路径写错。
		// 包一层专用错误，便于 jobs/运维识别并提示升级（而不是当作普通用户级失败）。
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %w", ErrQueryIDStale, err)
		}
		return nil, err
	}
	return payload, nil
}

// yieldOnRateLimitKey 标记请求由 Pool 发起：客户端被限流时应立即把请求交还给 Pool
// 换用别的 Cookie，而不是在本客户端的 before() 里阻塞到限流复位（可达 15 分钟）。
type yieldOnRateLimitKey struct{}

func withYieldOnRateLimit(ctx context.Context) context.Context {
	return context.WithValue(ctx, yieldOnRateLimitKey{}, true)
}

func yieldsOnRateLimit(ctx context.Context) bool {
	yield, _ := ctx.Value(yieldOnRateLimitKey{}).(bool)
	return yield
}

// excludedClientsKey 标记本次查询中已确认拿不到数据的 Cookie，让 Pool.Select 跳过它们。
// 目前用于"目标账号受年龄限制"：X 返回 HTTP 200，Pool 层面看不出失败，必须由调用方
// 识别后重试别的账号（不同账号的年龄验证状态/地区不同）。
type excludedClientsKey struct{}

func withExcludedClients(ctx context.Context, excluded map[*Client]bool) context.Context {
	if len(excluded) == 0 {
		return ctx
	}
	return context.WithValue(ctx, excludedClientsKey{}, excluded)
}

func excludedClients(ctx context.Context) map[*Client]bool {
	excluded, _ := ctx.Value(excludedClientsKey{}).(map[*Client]bool)
	return excluded
}

func isProxyUnavailableError(err error) bool {
	return errors.Is(err, httpx.ErrProxyDisabled) || errors.Is(err, httpx.ErrProxyQuotaExceeded)
}

func isFailoverNetworkError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var dialTimeout *proxyDialTimeoutError
	if errors.As(err, &dialTimeout) {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// GraphQL 实现 xapi.Requester（在账号池内自动选号/换号）。
func (p *Pool) GraphQL(ctx context.Context, path string, values url.Values) ([]byte, error) {
	return p.graphQL(ctx, path, values)
}

func (p *Pool) graphQL(ctx context.Context, path string, values url.Values) ([]byte, error) {
	payload, _, err := p.graphQLWithClient(ctx, path, values)
	return payload, err
}

func (p *Pool) graphQLWithClient(ctx context.Context, path string, values url.Values) ([]byte, *Client, error) {
	if p == nil || len(p.clients) == 0 {
		return nil, nil, errors.New("没有可用 X 客户端")
	}
	var lastErr error
	excluded := make(map[*Client]bool)
	for client := range excludedClients(ctx) {
		excluded[client] = true
	}
	failures, handoffs, confirmedAuth401s := 0, 0, 0
	// 为备用账号保留尝试机会，同时限制所有 Cookie 的总瞬时失败重试次数。
	if requestBudgetFrom(ctx) == nil {
		perClient := max(1, requestMaxAttempts-len(p.clients)+1)
		totalAttempts := max(requestMaxAttempts, len(p.clients)*perClient)
		budget := newRequestBudget(totalAttempts, max(requestTotalBudget, maxPoolSelectWait+time.Minute))
		budget.perClient = perClient
		ctx = withRequestBudget(ctx, budget)
	}
	// 限流交还不计入失败次数，也不消耗瞬时失败重试预算，但总数有界。
	maxHandoffs := max(1, len(p.clients)) * requestMaxAttempts
	for failures < max(1, len(p.clients)) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		client, err := p.Select(ctx, path)
		if err != nil {
			// 调用方取消/超时优先级最高，不能被上一轮的 lastErr 吞掉。
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			// "全部限流"必须原样上抛（保留最后一次失败作上下文）：manager 靠这个分类中止
			// 批量归档，被 lastErr（通常是一个 429）覆盖后会继续对后面每个用户撞限流。
			// 主动匀速（Pacing）不能用 %w 包进上一账号的失败，防止污染全池限流/日预算分类。
			if _, limited := RateLimitRetryAt(err); limited {
				if lastErr != nil && !xapi.IsPacingRateLimit(err) {
					return nil, nil, fmt.Errorf("%w: %w", err, lastErr)
				}
				return nil, nil, err
			}
			if lastErr != nil {
				return nil, nil, lastErr
			}
			return nil, nil, err
		}
		payload, err := client.graphQL(withYieldOnRateLimit(ctx), path, values)
		if err == nil {
			return payload, client, nil
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if errors.Is(err, errRequestBudgetExhausted) && lastErr != nil {
			return nil, nil, lastErr
		}
		lastErr = err
		// 客户端在 Select 与 doOnce 之间被并发请求禁用：立即切换下一个账号，
		// 不能要求 client.limiter.wouldBlock(path)（禁用状态不保存在 limiter 中）。
		if errors.Is(err, ErrClientDisabled) {
			failures++
			continue
		}
		// 限流/本地限流忙碌/WAF 挑战：立即交还 Pool，换用其他 Cookie，而不是在原
		// client 上重试等待（Client-only 路径已在 do() 里直接返回，无重试放大）。
		if isYieldableError(err) {
			var limited *RateLimitedError
			if ((client.limiter != nil && client.limiter.wouldBlock(path)) ||
				(client.accountStore != nil && client.accountID > 0 && errors.As(err, &limited))) && handoffs < maxHandoffs {
				handoffs++
				continue
			}
			return nil, nil, err
		}
		if IsUnauthorized(err) {
			if !client.isDisabled() {
				confirmedAuth401s++
				if confirmedAuth401s >= 2 {
					return nil, nil, err
				}
			}
			excluded[client] = true
			ctx = withExcludedClients(ctx, excluded)
		} else if isFailoverNetworkError(ctx, err) || isProxyUnavailableError(err) {
			excluded[client] = true
			ctx = withExcludedClients(ctx, excluded)
		} else if !client.isDisabled() && !isTransientError(err) {
			return nil, nil, err
		}
		failures++
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if lastErr != nil {
		return nil, nil, lastErr
	}
	return nil, nil, errors.New("没有可用 X 客户端")
}

func (c *Client) do(ctx context.Context, method string, path string, query url.Values, form url.Values) ([]byte, error) {
	var lastErr error
	attempts := requestMaxAttempts
	if budget := requestBudgetFrom(ctx); budget != nil {
		attempts = min(attempts, budget.perClient)
	}
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 跨 Cookie 共享的瞬时失败重试预算：耗尽后不再发起请求，把最后一次错误上抛。
		if budget := requestBudgetFrom(ctx); budget != nil && !budget.allow() {
			if lastErr == nil {
				lastErr = errRequestBudgetExhausted
			}
			return nil, lastErr
		}
		payload, err := c.doOnce(ctx, method, path, query, form)
		if err == nil {
			c.clearError()
			return payload, nil
		}
		lastErr = err
		c.recordError(err)
		if isPermanentClientError(err) {
			var httpErr *HTTPError
			switch {
			case errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden:
				// 非 WAF 的 403：可能是凭证失效，也可能是服务端风控；用较短冷却，
				// 避免把唯一有效 Cookie 锁太久。
				c.disableFor(err, clientForbiddenDisableCooldown)
			case errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnauthorized:
				c.handleUnauthorized(ctx, err)
			default:
				c.disable(err)
			}
			return nil, err
		}
		// 限流（429/API-88）、本地限流忙碌、WAF 挑战与代理不可用都不在本客户端重试，
		// 也不消耗瞬时网络失败重试预算。
		if isYieldableError(err) || isProxyUnavailableError(err) {
			return nil, err
		}
		if isTransientError(err) {
			if budget := requestBudgetFrom(ctx); budget != nil {
				budget.consume()
			}
		}
		// 代理拨号超时在 Pool 模式下立即交还换号，避免在黑洞代理上连撞多次超时。
		var dialTimeout *proxyDialTimeoutError
		if yieldsOnRateLimit(ctx) && errors.As(err, &dialTimeout) {
			return nil, err
		}
		if !isTransientError(err) || ctx.Err() != nil || attempt == attempts-1 {
			return nil, err
		}
		timer := time.NewTimer(c.requestRetryDelay(attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, lastErr
}

func (c *Client) persistRateLimitLock(ctx context.Context, queue string, header http.Header, limited *RateLimitedError, record429 bool) {
	if c.accountStore == nil || c.accountID <= 0 {
		return
	}
	now := time.Now()
	reset, _ := parseRateLimitReset(header.Get("X-Rate-Limit-Reset"), now)
	if ra := parseRetryAfter(header); ra > 0 {
		reset = maxTime(reset, now.Add(ra))
	}
	limited.RetryAt = maxTime(limited.RetryAt, reset)
	feedbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var recordErr error
	if record429 {
		recordErr = c.accountStore.RecordXAccount429(feedbackCtx, c.accountID, queue, now, limited.RetryAt)
	} else {
		recordErr = c.accountStore.LockXAccount(feedbackCtx, c.accountID, queue, limited.RetryAt, "rate limit")
	}
	block, blockErr := c.accountStore.XAccountRequestBlock(feedbackCtx, c.accountID, queue, now)
	limited.RetryAt = maxTime(limited.RetryAt, block.Until)
	limited.DailyBudget = block.Daily
	limited.Cause = errors.Join(limited.Cause, recordErr, blockErr)
}

func (c *Client) doOnce(ctx context.Context, method string, path string, query url.Values, form url.Values) ([]byte, error) {
	if c.isDisabled() {
		return nil, ErrClientDisabled
	}
	var endpoint *url.URL
	base := c.requestBaseURL()
	if c.parsedBaseURL != nil && c.parsedBaseURL.String() == base {
		copied := *c.parsedBaseURL
		endpoint = &copied
	} else {
		var err error
		endpoint, err = url.Parse(base)
		if err != nil {
			return nil, err
		}
	}
	endpoint = endpoint.JoinPath(path)
	if query != nil {
		endpoint.RawQuery = query.Encode()
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return nil, err
	}
	c.setCookieHeaders(request)
	request.Header.Set("Authorization", "Bearer "+xapi.GuestBearer())
	if c.csrfToken != "" {
		request.Header.Set("X-Csrf-Token", c.csrfToken)
	}
	request.Header.Set("User-Agent", c.requestUserAgent())
	request.Header.Set("Accept", "application/json")
	// 真实 GraphQL 路径由 graphQLPath 构造为 /i/api/graphql/...，只匹配
	// "/graphql/" 前缀会让这里永远不生效。
	if strings.Contains(path, "/graphql/") {
		request.Header.Set("Content-Type", "application/json")
	}
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	// 先校验代理状态，避免在停用或超额代理上阻塞限流器或消耗账号每日预算。
	if err := httpx.CheckProxy(c.proxyURL); err != nil {
		return nil, err
	}
	queue := xapi.RequestQueue(path)
	if c.accountStore != nil && c.accountID > 0 {
		block, err := c.accountStore.XAccountRequestBlock(ctx, c.accountID, queue, time.Now())
		if errors.Is(err, storage.ErrXAccountUnavailable) {
			c.disable(err)
			return nil, ErrClientDisabled
		}
		if err != nil {
			return nil, err
		}
		if !block.Until.IsZero() {
			var cause error
			if yieldsOnRateLimit(ctx) {
				cause = errRateLimitBusyWait
			}
			return nil, &RateLimitedError{Path: path, RetryAt: block.Until, Cause: cause, PoolExhausted: !yieldsOnRateLimit(ctx), DailyBudget: block.Daily}
		}
	}
	release, err := c.beginRequest(ctx, path)
	if err != nil {
		return nil, err
	}
	defer release()
	if c.accountStore != nil && c.accountID > 0 {
		block, err := c.accountStore.ReserveXAccountRequest(ctx, c.accountID, c.authToken, queue, time.Now())
		if err != nil || !block.Until.IsZero() {
			if c.limiter != nil {
				c.limiter.refund(path)
			}
			if errors.Is(err, storage.ErrXAccountUnavailable) {
				c.disable(err)
				return nil, ErrClientDisabled
			}
			if err != nil {
				return nil, err
			}
			var cause error
			if yieldsOnRateLimit(ctx) {
				cause = errRateLimitBusyWait
			}
			return nil, &RateLimitedError{Path: path, RetryAt: block.Until, Cause: cause, PoolExhausted: !yieldsOnRateLimit(ctx), DailyBudget: block.Daily}
		}
	}
	c.requestCount.Add(1)
	response, err := c.http.Do(request)
	if err != nil {
		// 请求在收到响应头前就失败：after() 不会被调用，归还 before() 预扣的配额，
		// 避免失败请求永久消耗本地速率预算。
		if c.limiter != nil {
			c.limiter.refund(path)
			var dialTimeout *proxyDialTimeoutError
			if errors.As(err, &dialTimeout) {
				c.limiter.markCooldown(30 * time.Second)
			}
		}
		return nil, err
	}
	defer response.Body.Close()
	if c.limiter != nil {
		c.limiter.after(path, response.Header)
	}
	var limited *RateLimitedError
	if response.StatusCode == http.StatusTooManyRequests {
		if c.limiter != nil {
			c.limiter.markRateLimited(path, response.Header)
		}
		httpx.SlowXRequestsForScope(c.proxyURL)
		limited = c.rateLimitedError(path, !yieldsOnRateLimit(ctx), nil)
		c.persistRateLimitLock(ctx, queue, response.Header, limited, true)
	}
	if response.StatusCode >= 400 {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, xapi.MaxErrorPayloadBytes+1))
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		if limited != nil {
			limited.Cause = errors.Join(&HTTPError{StatusCode: response.StatusCode, Payload: limitedErrorPayload(payload)}, limited.Cause)
			return nil, limited
		}
		httpErr := &HTTPError{StatusCode: response.StatusCode, Payload: limitedErrorPayload(payload)}
		if response.StatusCode == http.StatusForbidden {
			// 403 需要读 body 区分 WAF/挑战页与真正的鉴权失败：挑战页不能 disable。
			if looksLikeWAFChallenge(response.Header.Get("Content-Type"), payload) {
				httpErr.WAFChallenge = true
				if c.limiter != nil {
					c.limiter.markWAFCooldown(path, wafBackoffDuration)
				}
				httpx.SlowXRequestsForScope(c.proxyURL)
				return nil, fmt.Errorf("%w: %w", ErrWAFChallenge, httpErr)
			}
		}
		if response.StatusCode != http.StatusUnauthorized {
			code, _ := xapi.ProbeErrorCode(payload)
			switch code {
			case apiErrRateLimit:
				if c.limiter != nil {
					c.limiter.markRateLimited(path, response.Header)
				}
				httpx.SlowXRequestsForScope(c.proxyURL)
				limited = c.rateLimitedError(path, !yieldsOnRateLimit(ctx), &APIError{Code: code, Raw: httpErr.Payload})
				c.persistRateLimitLock(ctx, queue, response.Header, limited, false)
				return nil, limited
			case 32, 64, 89, 215, apiErrAccountLocked, 353:
				return nil, &APIError{Code: code, Raw: httpErr.Payload}
			}
		}
		return nil, httpErr
	}
	const maxResponseBytes = 32 << 20
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > maxResponseBytes {
		return nil, httpx.ErrBodyTooLarge
	}
	if apiErr := apiError(payload); apiErr != nil {
		var parsed *APIError
		if errors.As(apiErr, &parsed) && parsed.Code == apiErrRateLimit {
			if c.limiter != nil {
				c.limiter.markRateLimited(path, response.Header)
			}
			httpx.SlowXRequestsForScope(c.proxyURL)
			limited = c.rateLimitedError(path, !yieldsOnRateLimit(ctx), apiErr)
			c.persistRateLimitLock(ctx, queue, response.Header, limited, false)
			return nil, limited
		}
		return nil, apiErr
	}
	if c.limiter != nil {
		c.limiter.succeeded(path)
	}
	if c.accountStore != nil && c.accountID > 0 && response.StatusCode == http.StatusOK {
		_ = c.accountStore.IncrementXAccountStat(ctx, c.accountID, queue, time.Now())
	}
	return payload, nil
}

func (c *Client) requestBaseURL() string {
	if strings.TrimSpace(c.baseURL) == "" {
		return host
	}
	return strings.TrimRight(c.baseURL, "/")
}

func (c *Client) requestRetryDelay(attempt int) time.Duration {
	if c.retryBackoff != nil {
		return c.retryBackoff(attempt)
	}
	return requestRetryDelay(attempt)
}

func requestRetryDelay(attempt int) time.Duration {
	return xapi.RequestRetryDelay(attempt)
}

func (c *Client) setCookieHeaders(request *http.Request) {
	if c.authToken != "" {
		request.AddCookie(&http.Cookie{Name: "auth_token", Value: c.authToken})
	}
	if c.csrfToken != "" {
		request.AddCookie(&http.Cookie{Name: "ct0", Value: c.csrfToken})
	}
	for _, cookie := range c.extraCookies {
		request.AddCookie(cookie)
	}
}

// requestUserAgent 返回账号级 User-Agent，未设置时用默认 UA。
func (c *Client) requestUserAgent() string {
	if c.accountUserAgent != "" {
		return c.accountUserAgent
	}
	return userAgent
}

func (c *Client) isDisabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.disabledLocked()
}

func (c *Client) disabledLocked() bool {
	return !c.disabledUntil.IsZero() && time.Now().Before(c.disabledUntil)
}

func (c *Client) disable(err error) {
	c.disableFor(err, clientDisableCooldown)
}

// disableFor 按指定冷却期禁用客户端：确认失效/账号锁定用 10 分钟，非 WAF 的 403 与
// 无法确认的 401 用 5 分钟，避免一次误封把唯一 Cookie 锁死。
func (c *Client) disableFor(err error, cooldown time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disabledUntil = time.Now().Add(cooldown)
	if err != nil {
		c.lastError = err.Error()
	}
}

// handleUnauthorized 区分"接口/目标 401"与"Cookie 失效"：X 停用旧接口路径、目标账号
// 不可见等都会返回 401，单凭接口响应禁用 Cookie 会让所有任务误报"Cookie 不可用"。
// 只有登录校验接口也明确拒绝才按失效禁用（GetSelfScreenName 内部完成）。
func (c *Client) handleUnauthorized(ctx context.Context, err error) {
	if c.authToken == "" {
		return
	}
	c.mu.Lock()
	recentlyVerified := !c.homeVerifiedAt.IsZero() && time.Since(c.homeVerifiedAt) < homeVerifiedTTL
	c.mu.Unlock()
	if recentlyVerified || ctx.Err() != nil {
		return
	}
	if _, checkErr := c.GetSelfScreenName(ctx); checkErr == nil || c.isDisabled() || ctx.Err() != nil {
		// 成功：Cookie 有效，不禁用；校验确认失效：已按失效禁用；取消：不做判断。
		return
	}
	// 校验网络错误、限流、WAF 或响应格式异常都不能确认凭证失效；
	// 保留原始接口错误，交给 Pool 选择其他客户端，不要把唯一账号锁死。
	c.recordError(err)
}

// enable 在登录校验成功后解除禁用，让用户在设置页重新检测即可恢复被误禁的 Cookie。
func (c *Client) enable() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disabledUntil = time.Time{}
	c.lastError = ""
}

func (c *Client) recordError(err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrClientDisabled) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastError = err.Error()
}

func (c *Client) clearError() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.disabledLocked() {
		c.lastError = ""
	}
}

func (c *Client) status(index int, primary bool) ClientStatus {
	c.mu.Lock()
	screenName := c.screen
	disabled := c.disabledLocked()
	lastError := c.lastError
	c.mu.Unlock()
	var rateLimits []RateLimitSnapshot
	if c.limiter != nil {
		rateLimits = c.limiter.snapshot()
	}
	return ClientStatus{
		Index:        index,
		Primary:      primary,
		ScreenName:   screenName,
		OK:           !disabled,
		Disabled:     disabled,
		Error:        lastError,
		RequestCount: c.requestCount.Load(),
		RateLimits:   rateLimits,
	}
}
