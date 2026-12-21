package xscrape

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
	"github.com/tidwall/gjson"
)

const (
	// checkAllConcurrency / checkAllAccountTimeout 沿用 legacy 的账号检测上限。
	checkAllConcurrency    = 4
	checkAllAccountTimeout = 20 * time.Second
	// diagnosticsTimeout 限制 Diagnostics 的只读查询耗时。
	diagnosticsTimeout = 5 * time.Second
)

// source 是绑定到一次 Source(ctx, cfg) 调用的 xapi.Source。账号表每次请求时读取，
// 账号变化无需重建；全局代理等配置由 Engine 共享。
type source struct {
	engine *Engine
	proxy  string
}

// accountRequester 把请求固定到某个账号（主账号、viewer 绑定、成员分页）。
type accountRequester struct {
	source  *source
	account storage.XAccount
}

func (r accountRequester) GraphQL(ctx context.Context, path string, values url.Values) ([]byte, error) {
	return r.source.doPinned(ctx, r.account, http.MethodGet, path, values, nil)
}

func (r accountRequester) viewerKey() string {
	return xapi.ViewerKey(r.account.AuthToken)
}

type poolPageRequester struct {
	source  *source
	account storage.XAccount
}

func (r *poolPageRequester) GraphQL(ctx context.Context, path string, values url.Values) ([]byte, error) {
	payload, account, err := r.source.graphQLWithAccount(ctx, path, values, nil)
	if err != nil {
		return nil, err
	}
	r.account = account
	return payload, nil
}

func (r *poolPageRequester) viewerKey() string {
	return xapi.ViewerKey(r.account.AuthToken)
}

type pageViewerRequester interface {
	xapi.Requester
	viewerKey() string
}

func (s *source) doPinned(ctx context.Context, account storage.XAccount, method, path string, query, form url.Values) ([]byte, error) {
	current, err := s.engine.store.GetXAccount(ctx, account.ID)
	if err != nil {
		return nil, err
	}
	if !current.Active {
		return nil, xapi.ErrClientDisabled
	}
	queue := xapi.RequestQueue(path)
	if block, err := s.engine.store.XAccountRequestBlock(ctx, current.ID, queue, s.engine.now()); err != nil {
		return nil, err
	} else if !block.Until.IsZero() {
		return nil, &xapi.RateLimitedError{Path: queue, RetryAt: block.Until, PoolExhausted: true, DailyBudget: block.Daily}
	}
	_, release, waited, err := s.engine.slots.acquire(ctx, current.ID)
	if err != nil {
		return nil, err
	}
	if waited {
		current, err = s.engine.store.GetXAccount(ctx, current.ID)
		if err != nil {
			release()
			return nil, err
		}
		if !current.Active {
			release()
			return nil, xapi.ErrClientDisabled
		}
		if block, err := s.engine.store.XAccountRequestBlock(ctx, current.ID, queue, s.engine.now()); err != nil {
			release()
			return nil, err
		} else if !block.Until.IsZero() {
			release()
			return nil, &xapi.RateLimitedError{Path: queue, RetryAt: block.Until, PoolExhausted: true, DailyBudget: block.Daily}
		}
	}
	return s.executeAccountRequest(ctx, current, release, queue, method, path, query, form, true, nil)
}

func (s *source) GetUserByInput(ctx context.Context, input string) (xapi.User, error) {
	return xapi.GetUserByInput(ctx, s, input, s.lookupFetcher())
}

func (s *source) GetListByID(ctx context.Context, id string) (xapi.List, error) {
	return xapi.GetListByID(ctx, s, id, s.listFetcher())
}

func (s *source) GetUserByIDAsPrimary(ctx context.Context, id string) (xapi.User, error) {
	account, err := s.primaryAccount(ctx)
	if err != nil {
		return xapi.User{}, err
	}
	return xapi.GetUserByID(ctx, accountRequester{source: s, account: account}, id, nil)
}

func (s *source) FollowUserAsPrimary(ctx context.Context, user xapi.User) error {
	account, err := s.primaryAccount(ctx)
	if err != nil {
		return err
	}
	form := url.Values{}
	form.Set("user_id", user.ID)
	_, err = s.doPinned(ctx, account, http.MethodPost, "/i/api/1.1/friendships/create.json", nil, form)
	return err
}

func (s *source) FetchTweet(ctx context.Context, id string, options parser.ParseOptions) (parser.TweetData, error) {
	active, err := s.engine.activeAccountCount(ctx)
	if err != nil {
		return parser.TweetData{}, err
	}
	if active == 0 {
		return xapi.FetchTweet(ctx, guestRequester{source: s}, id, false, options)
	}
	return xapi.FetchTweet(ctx, s, id, true, options)
}

func (s *source) WalkUserMedia(ctx context.Context, user xapi.User, options xapi.UserMediaTimelineOptions, save func(xapi.UserMediaTimelinePage) error) (xapi.MediaFetchStats, error) {
	var requester xapi.Requester = s
	if xapi.UserMediaNeedsPrimaryClient(user) {
		account, err := s.primaryAccount(ctx)
		if err != nil {
			return xapi.MediaFetchStats{}, err
		}
		requester = accountRequester{source: s, account: account}
	}
	return xapi.WalkUserMediaPages(ctx, requester, user, options, save)
}

func (s *source) WalkUserTweets(ctx context.Context, user xapi.User, options xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
	var requester xapi.Requester = s
	if xapi.UserMediaNeedsPrimaryClient(user) {
		account, err := s.primaryAccount(ctx)
		if err != nil {
			return err
		}
		requester = accountRequester{source: s, account: account}
	}
	return xapi.WalkUserTweets(ctx, requester, user, options, save)
}

func (s *source) GetListMembersPage(ctx context.Context, list xapi.List, cursor, viewerKey string) (xapi.UserPage, error) {
	viewer := viewerKey
	if viewer == "" {
		viewer = list.ViewerKey
	}
	return s.userPage(ctx, viewer, xapi.ListMembersPath, "data.list.members_timeline.timeline.instructions",
		map[string]any{"listId": list.ID, "count": 200, "withSafetyModeUserFields": true}, cursor)
}

func (s *source) GetFollowingPage(ctx context.Context, user xapi.User, cursor, viewerKey string) (xapi.UserPage, error) {
	var preferred storage.XAccount
	if user.Protected && viewerKey == "" {
		account, err := s.primaryAccount(ctx)
		if err != nil {
			return xapi.UserPage{}, err
		}
		preferred = account
	}
	requester, err := s.pageRequester(ctx, viewerKey, preferred)
	if err != nil {
		return xapi.UserPage{}, err
	}
	page, err := xapi.FetchUserPage(ctx, requester, xapi.FollowingPath, "data.user.result.timeline.timeline.instructions",
		map[string]any{"userId": user.ID, "count": 200, "includePromotedContent": false}, cursor)
	if err != nil {
		return xapi.UserPage{}, err
	}
	page.ViewerKey = requester.viewerKey()
	return page, nil
}

func (s *source) userPage(ctx context.Context, viewerKey, path, instructions string, variables map[string]any, cursor string) (xapi.UserPage, error) {
	requester, err := s.pageRequester(ctx, viewerKey, storage.XAccount{})
	if err != nil {
		return xapi.UserPage{}, err
	}
	page, err := xapi.FetchUserPage(ctx, requester, path, instructions, variables, cursor)
	if err != nil {
		return xapi.UserPage{}, err
	}
	page.ViewerKey = requester.viewerKey()
	return page, nil
}

// pageRequester 解析分页请求使用的账号：viewerKey 优先，其次 preferred（主账号），
// 否则经账号池（支持故障转移）选号并绑定实际成功账号的 ViewerKey。
func (s *source) pageRequester(ctx context.Context, viewerKey string, preferred storage.XAccount) (pageViewerRequester, error) {
	if viewerKey != "" {
		account, err := s.accountByViewerKey(ctx, viewerKey)
		if err != nil {
			return nil, err
		}
		return accountRequester{source: s, account: account}, nil
	}
	if preferred.ID != 0 {
		return accountRequester{source: s, account: preferred}, nil
	}
	return &poolPageRequester{source: s}, nil
}

func (s *source) accountByViewerKey(ctx context.Context, viewerKey string) (storage.XAccount, error) {
	accounts, err := s.engine.store.ListXAccounts(ctx)
	if err != nil {
		return storage.XAccount{}, err
	}
	for _, account := range accounts {
		if xapi.ViewerKey(account.AuthToken) != viewerKey {
			continue
		}
		if !account.Active {
			return storage.XAccount{}, errors.New("成员分页使用的 X 账号已停用，请重新创建归档任务")
		}
		return account, nil
	}
	return storage.XAccount{}, errors.New("成员分页使用的 X 账号已移除，请重新创建归档任务")
}

func (s *source) primaryAccount(ctx context.Context) (storage.XAccount, error) {
	accounts, err := s.engine.store.ListXAccounts(ctx)
	if err != nil {
		return storage.XAccount{}, err
	}
	for _, account := range accounts {
		if account.IsPrimary && account.Active {
			return account, nil
		}
	}
	return storage.XAccount{}, errors.New("没有可用 X 主账号")
}

// lookupFetcher 在目标账号受年龄限制时累积排除当前账号并换号重试。
func (s *source) lookupFetcher() xapi.LookupFetcher {
	excluded := map[int64]bool{}
	return func(ctx context.Context, path string, values url.Values, last []byte) ([]byte, bool, error) {
		payload, account, err := s.graphQLWithAccount(ctx, path, values, maps.Clone(excluded))
		if err != nil {
			if len(last) > 0 && ctx.Err() == nil && !xapi.IsRateLimitError(err) && !xapi.IsAllClientsRateLimited(err) {
				return last, false, nil
			}
			return nil, false, err
		}
		if !xapi.AgeRestrictedPayload(payload) {
			return payload, false, nil
		}
		excluded[account.ID] = true
		accounts, err := s.engine.store.ListXAccounts(ctx)
		if err != nil {
			return payload, false, nil
		}
		hasCandidate := false
		for _, candidate := range accounts {
			if candidate.Active && !excluded[candidate.ID] {
				hasCandidate = true
				break
			}
		}
		if !hasCandidate {
			return payload, false, nil
		}
		return payload, true, nil
	}
}

// listFetcher 返回读取列表元信息的账号的 viewerKey，供成员分页固定视角。
// 私有列表对无权限账号可能返回空 data.list（HTTP 200）；此时自动排除该账号并换号尝试。
func (s *source) listFetcher() xapi.ListFetcher {
	return func(ctx context.Context, path string, values url.Values) ([]byte, string, error) {
		excluded := map[int64]bool{}
		var lastPayload []byte
		var lastViewer string
		for {
			payload, account, err := s.graphQLWithAccount(ctx, path, values, maps.Clone(excluded))
			if err != nil {
				if len(lastPayload) > 0 && ctx.Err() == nil && !xapi.IsRateLimitError(err) && !xapi.IsAllClientsRateLimited(err) {
					return lastPayload, lastViewer, nil
				}
				return nil, "", err
			}
			viewer := xapi.ViewerKey(account.AuthToken)
			if listPayloadAccessible(payload) {
				return payload, viewer, nil
			}
			lastPayload = payload
			lastViewer = viewer
			excluded[account.ID] = true
			accounts, listErr := s.engine.store.ListXAccounts(ctx)
			if listErr != nil {
				return payload, viewer, nil
			}
			hasCandidate := false
			for _, candidate := range accounts {
				if candidate.Active && !excluded[candidate.ID] {
					hasCandidate = true
					break
				}
			}
			if !hasCandidate {
				return payload, viewer, nil
			}
		}
	}
}

func listPayloadAccessible(payload []byte) bool {
	raw := gjson.GetBytes(payload, "data.list")
	if !raw.Exists() {
		return false
	}
	if strings.TrimSpace(raw.Get("name").String()) != "" {
		return true
	}
	creator, _ := xapi.ParseUser(raw.Get("user_results"))
	return creator.ID != ""
}

func (s *source) RecheckDisabledClients(ctx context.Context) bool {
	accounts, err := s.engine.store.ListXAccounts(ctx)
	if err != nil {
		return false
	}
	now := s.engine.now()
	active := 0
	candidates := make([]storage.XAccount, 0, len(accounts))
	for _, account := range accounts {
		if account.Active {
			active++
			continue
		}
		// 跳过用户手动停用的账号（active=0 且 error_msg 为空），不为其发探测请求。
		if strings.TrimSpace(account.ErrorMsg) == "" {
			continue
		}
		if s.engine.probes.recentRecheck(account.ID, now) {
			continue
		}
		candidates = append(candidates, account)
	}
	// 池中已有活跃账号（401 路径已由 confirmUnauthorized 校验过）时无需再去重复探测老的失效账号。
	if active > 0 {
		return true
	}
	if len(candidates) > 0 {
		if ctx.Err() != nil {
			return false
		}
		for _, candidate := range candidates {
			s.engine.probes.markRechecked(candidate.ID, now)
		}
		s.checkAccounts(ctx, candidates)
	}
	active, err = s.engine.activeAccountCount(ctx)
	return err == nil && active > 0
}

func (s *source) CheckAll(ctx context.Context) xapi.PoolDiagnostics {
	accounts, err := s.engine.store.ListXAccounts(ctx)
	if err != nil {
		return s.Diagnostics()
	}
	s.checkAccounts(ctx, accounts)
	return s.Diagnostics()
}

// checkAccounts 并发（上限 4、单账号 20 秒）探测账号并把结论写回账号表。
func (s *source) checkAccounts(ctx context.Context, accounts []storage.XAccount) {
	sem := make(chan struct{}, checkAllConcurrency)
	var wait sync.WaitGroup
	for _, account := range accounts {
		wait.Add(1)
		go func(account storage.XAccount) {
			defer wait.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			accountCtx, cancel := context.WithTimeout(ctx, checkAllAccountTimeout)
			defer cancel()
			s.checkAccount(accountCtx, account)
		}(account)
	}
	wait.Wait()
}

func (s *source) checkAccount(ctx context.Context, account storage.XAccount) {
	result := s.engine.probe(ctx, s.accountCredentials(account))
	if ctx.Err() != nil {
		return
	}
	check := storage.XAccountCheck{}
	switch {
	case result.Unauthorized:
		check.Unauthorized = true
		check.Err = "X 拒绝该账号"
		if result.Err != nil {
			check.Err = result.Err.Error()
		}
	case result.Err != nil:
		check.Err = result.Err.Error()
	default:
		check.ScreenName = result.ScreenName
	}
	now := s.engine.now()
	if _, applied, err := s.engine.store.ApplyXAccountCheckIfUnchanged(ctx, account, check, now); err == nil && applied {
		switch {
		case result.Unauthorized:
			s.engine.probes.forget(account.ID)
		case result.Err == nil:
			s.engine.probes.mark(account.ID, now)
		}
	}
}

func (s *source) accountCredentials(account storage.XAccount) xapi.AccountCredentials {
	extra, _ := account.ExtraCookieMap()
	return xapi.AccountCredentials{
		AuthToken:    account.AuthToken,
		CSRFToken:    account.CSRFToken,
		ExtraCookies: extra,
		UserAgent:    account.UserAgent,
		Proxy:        s.engine.proxyFor(account.Proxy),
	}
}

func (s *source) Diagnostics() xapi.PoolDiagnostics {
	ctx, cancel := context.WithTimeout(context.Background(), diagnosticsTimeout)
	defer cancel()
	e := s.engine
	accounts, err := e.store.ListXAccounts(ctx)
	if err != nil {
		e.logs.printf("diagnostics", time.Minute, "xscrape: 读取账号诊断失败: %v", err)
		return xapi.PoolDiagnostics{}
	}
	now := e.now()
	locks, lockErr := e.store.ListXAccountLocks(ctx, now)
	if lockErr != nil {
		e.logs.printf("diagnostics", time.Minute, "xscrape: 读取账号限流锁失败: %v", lockErr)
	}
	stats, statsErr := e.store.ListXAccountStats(ctx, now.UTC().Format("2006-01-02"))
	if statsErr != nil {
		e.logs.printf("diagnostics", time.Minute, "xscrape: 读取账号统计失败: %v", statsErr)
	}

	locksByAccount := map[int64][]xapi.RateLimitSnapshot{}
	for _, lock := range locks {
		locksByAccount[lock.AccountID] = append(locksByAccount[lock.AccountID], xapi.RateLimitSnapshot{
			Path:    lock.Queue,
			Reset:   lock.Until,
			Blocked: true,
		})
	}
	statsByAccount := map[int64]int64{}
	for _, stat := range stats {
		statsByAccount[stat.AccountID] += stat.Requests
	}

	allRateLimits := e.rateLimits.snapshotAll(now)
	diagnostics := xapi.PoolDiagnostics{Total: len(accounts), Clients: make([]xapi.ClientStatus, 0, len(accounts))}
	for index, account := range accounts {
		rateLimits := mergeAccountRateLimits(locksByAccount[account.ID], allRateLimits[account.ID])
		status := xapi.ClientStatus{
			Index:        index,
			Primary:      account.IsPrimary,
			ScreenName:   account.ScreenName,
			OK:           account.Active,
			Disabled:     !account.Active,
			Error:        account.ErrorMsg,
			RequestCount: statsByAccount[account.ID],
			RateLimits:   rateLimits,
		}
		if status.OK {
			diagnostics.Available++
		}
		diagnostics.Clients = append(diagnostics.Clients, status)
	}
	return diagnostics
}

func mergeAccountRateLimits(locked []xapi.RateLimitSnapshot, observed map[string]xapi.RateLimitSnapshot) []xapi.RateLimitSnapshot {
	if len(observed) == 0 {
		return locked
	}
	merged := make([]xapi.RateLimitSnapshot, 0, len(locked)+len(observed))
	seen := make(map[string]bool, len(locked))
	for _, item := range locked {
		if obs, ok := observed[item.Path]; ok {
			item.Limit = obs.Limit
			item.Remaining = obs.Remaining
		}
		seen[item.Path] = true
		merged = append(merged, item)
	}
	extraQueues := make([]string, 0, len(observed))
	for queue := range observed {
		if !seen[queue] {
			extraQueues = append(extraQueues, queue)
		}
	}
	sort.Strings(extraQueues)
	for _, queue := range extraQueues {
		merged = append(merged, observed[queue])
	}
	return merged
}

func (s *source) HasPrimary() bool {
	ctx, cancel := context.WithTimeout(context.Background(), diagnosticsTimeout)
	defer cancel()
	accounts, err := s.engine.store.ListXAccounts(ctx)
	if err != nil {
		s.engine.logs.printf("diagnostics", time.Minute, "xscrape: 查询主账号失败: %v", err)
		return false
	}
	for _, account := range accounts {
		if account.IsPrimary && account.Active {
			return true
		}
	}
	return false
}

var _ xapi.Source = (*source)(nil)
