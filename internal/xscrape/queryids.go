package xscrape

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

const (
	// queryIDTTL 是内置/发现 queryId 的刷新周期。
	queryIDTTL = time.Hour
	// queryIDEmptyTTL 是首页/脚本未发现任何 queryId（例如 X 切换纯客户端分包）后的退避周期，
	// 避免每小时空抓 24 个前端脚本。
	queryIDEmptyTTL = 6 * time.Hour
	// queryIDErrorTTL 是发现失败或超时后的退避周期，避免每个请求重复触发发现。
	queryIDErrorTTL = 30 * time.Minute
	// queryID404RefreshInterval 限制 404 触发的同步重新发现频率，避免故障时每个
	// 请求都抓一遍首页。
	queryID404RefreshInterval = 10 * time.Minute
	// queryDiscoveryTimeout 是单次后台发现的超时。
	queryDiscoveryTimeout = 45 * time.Second
	// discoveryMaxScripts / discoveryMaxBytes 限制发现过程抓取的数据量。新 x-web 把
	// operation 分散在入口脚本引用的路由 chunk 中，需要跟随模块引用抓取更多脚本。
	discoveryMaxScripts  = 96
	discoveryMaxBytes    = 16 << 20
	discoveryConcurrency = 4
	// discoveryPairDistance 是 queryId 与 operationName 在压缩代码里的最大字符距离。
	discoveryPairDistance = 600
)

// discoveryPages 是用于发现 queryId 的公开页面。新 x-web 首页只引用入口脚本，个人页
// HTML 会内嵌该路由所需 chunk 列表（含 UserOriginalsTimeline 所在的 profile chunk），
// 因此除首页外再抓一个稳定公开的个人页。
var discoveryPages = []string{"/", "/x"}

// relayQueryIDOperations 是已按新 x-web（Relay 操作定义 + screenName/Relay 变量契约）
// 迁移、允许用其 queryId 覆盖内置表的 operation。新 x-web 里同名但变量/响应结构不同的
// 操作（如 UserByScreenName、UserTweets）不能覆盖 responsive-web 的 queryId，否则会把
// 旧变量契约的请求发到新 operation 上。
var relayQueryIDOperations = map[string]bool{
	"UserOriginalsTimeline": true,
	"UserPhotoTimeline":     true,
	"UserVideoTimeline":     true,
}

// discoveryRequiredRelayOperations 是首页/个人页初始路由 chunk 中能稳定发现的
// Relay operation。图片/视频时间线 chunk 属于懒加载分包，不在个人页初始 chunk
// 清单里；发现它们不是停止后续脚本抓取的前置条件，否则每次发现都会白抓大量
// 无关路由分包。若在已抓取脚本中遇到它们，scanRelayQueryIDs 仍会记录。
var discoveryRequiredRelayOperations = map[string]bool{
	"UserOriginalsTimeline": true,
}

// builtinQueryIDs 是内置表。环境变量覆盖优先于发现结果，发现结果优先于这里；
// 环境变量只覆盖 TweetResultByRestId 和 UserTweets（由 xapi 的 Path 函数处理）。
var builtinQueryIDs = map[string]string{
	"UserMedia":              xapi.GraphQLQueryIDs.UserMedia,
	"UserPhotoTimeline":      xapi.GraphQLQueryIDs.UserPhotoTimeline,
	"UserVideoTimeline":      xapi.GraphQLQueryIDs.UserVideoTimeline,
	"UserByRestId":           xapi.GraphQLQueryIDs.UserByRestId,
	"UserByScreenName":       xapi.GraphQLQueryIDs.UserByScreenName,
	"ListByRestId":           xapi.GraphQLQueryIDs.ListByRestId,
	"ListMembers":            xapi.GraphQLQueryIDs.ListMembers,
	"Following":              xapi.GraphQLQueryIDs.Following,
	"Bookmarks":              xapi.GraphQLQueryIDs.Bookmarks,
	"BookmarkFolderTimeline": xapi.GraphQLQueryIDs.BookmarkFolderTimeline,
	"Likes":                  xapi.GraphQLQueryIDs.Likes,
	"TweetDetail":            xapi.GraphQLQueryIDs.TweetDetail,
	"SearchTimeline":         xapi.GraphQLQueryIDs.SearchTimeline,
	"UserTweets":             xapi.GraphQLQueryIDs.UserTweets,
	"UserOriginalsTimeline":  xapi.GraphQLQueryIDs.UserOriginalsTimeline,
	"TweetResultByRestId":    xapi.GraphQLQueryIDs.TweetResultByRestId,
}

type queryDiscoveryCall struct {
	done      chan struct{}
	succeeded bool
}

// queryIDTable 保存自动发现的 queryId。读路径只加锁查表；发现是后台/单飞任务。
type queryIDTable struct {
	mu            sync.Mutex
	ids           map[string]string
	fetchedAt     time.Time
	nextRefreshAt time.Time
	last404At     time.Time
	inflight      *queryDiscoveryCall
}

func queryIDRefreshCooldown(ids map[string]string, err error) time.Duration {
	if err != nil {
		return queryIDErrorTTL
	}
	if len(ids) == 0 {
		return queryIDEmptyTTL
	}
	return queryIDTTL
}

// rewrite 把 xapi 构造的 GraphQL 路径中的 queryId 换成当前值。环境变量覆盖过的
// 操作保持原样：调用方显式配置的优先级最高。
func (t *queryIDTable) rewrite(path string) string {
	queryID, operation, ok := splitGraphQLPath(path)
	if !ok || envQueryIDOverride(operation) {
		return path
	}
	current := t.operationID(operation)
	if current == "" || current == queryID {
		return path
	}
	return xapi.GraphQLPath(current, operation)
}

func (t *queryIDTable) operationID(operation string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id := t.ids[operation]; id != "" {
		return id
	}
	return builtinQueryIDs[operation]
}

// ensureFresh 在首次使用和冷却到期时后台发现一次 queryId。发现失败不会影响
// 请求：始终回退到内置表。
func (t *queryIDTable) ensureFresh(ctx context.Context, e *Engine, proxy string) {
	if ctx.Err() != nil {
		return
	}
	t.mu.Lock()
	now := e.now()
	if t.inflight != nil {
		t.mu.Unlock()
		return
	}
	if !t.nextRefreshAt.IsZero() && now.Before(t.nextRefreshAt) {
		t.mu.Unlock()
		return
	}
	if t.nextRefreshAt.IsZero() && !t.fetchedAt.IsZero() && now.Sub(t.fetchedAt) < queryIDTTL {
		t.mu.Unlock()
		return
	}
	call := &queryDiscoveryCall{done: make(chan struct{})}
	t.inflight = call
	t.mu.Unlock()

	t.startDiscovery(ctx, e, proxy, call, true)
}

// refreshFor404 在 GraphQL 返回 404 后同步重新发现（单飞、最多每 10 分钟一次）。
// 返回是否真的拿到了新结果。
func (t *queryIDTable) refreshFor404(ctx context.Context, e *Engine, proxy string) bool {
	if ctx.Err() != nil {
		return false
	}
	t.mu.Lock()
	if call := t.inflight; call != nil {
		t.mu.Unlock()
		select {
		case <-call.done:
			return call.succeeded
		case <-ctx.Done():
			return false
		}
	}
	if !t.last404At.IsZero() && e.now().Sub(t.last404At) < queryID404RefreshInterval {
		t.mu.Unlock()
		return false
	}
	t.last404At = e.now()
	call := &queryDiscoveryCall{done: make(chan struct{})}
	t.inflight = call
	t.mu.Unlock()

	e.assets.clear()
	t.startDiscovery(ctx, e, proxy, call, false)

	select {
	case <-call.done:
		return call.succeeded
	case <-ctx.Done():
		return false
	}
}

// startDiscovery 启动与发起方取消解耦的单飞发现任务，并在 close(call.done) 前写入结果。
func (t *queryIDTable) startDiscovery(ctx context.Context, e *Engine, proxy string, call *queryDiscoveryCall, logResult bool) {
	discoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), queryDiscoveryTimeout)
	go func() {
		defer cancel()
		var ids map[string]string
		var err error
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
				e.logs.printf("queryids", time.Hour, "xscrape: 自动发现 queryId 异常: %v", r)
			}
			t.merge(ids)
			finishedAt := e.now()
			effectiveErr := err
			if effectiveErr == nil && discoveryCtx.Err() != nil {
				effectiveErr = discoveryCtx.Err()
			}
			cooldown := queryIDRefreshCooldown(ids, effectiveErr)
			succeeded := effectiveErr == nil && len(ids) > 0
			t.mu.Lock()
			t.fetchedAt = finishedAt
			t.nextRefreshAt = finishedAt.Add(cooldown)
			if t.inflight == call {
				t.inflight = nil
			}
			call.succeeded = succeeded
			close(call.done)
			t.mu.Unlock()
		}()
		ids, err = discoverQueryIDs(discoveryCtx, e, proxy)
		if logResult {
			if err != nil {
				if discoveryCtx.Err() == nil {
					e.logs.printf("queryids", time.Hour, "xscrape: 自动发现 queryId 失败，继续使用内置表: %v", err)
				}
			} else if len(ids) == 0 {
				e.logs.printf("queryids", time.Hour, "xscrape: 首页/脚本中未发现 queryId，继续使用内置表")
			}
		}
	}()
}

func (t *queryIDTable) merge(ids map[string]string) {
	if len(ids) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ids == nil {
		t.ids = make(map[string]string, len(ids))
	}
	for operation, id := range ids {
		t.ids[operation] = id
	}
}

// splitGraphQLPath 拆分 /i/api/graphql/<queryId>/<operation>。
func splitGraphQLPath(path string) (queryID, operation string, ok bool) {
	const prefix = "/i/api/graphql/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(path, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// envQueryIDOverride 报告该 operation 的 queryId 是否由环境变量显式指定。
func envQueryIDOverride(operation string) bool {
	switch operation {
	case "TweetResultByRestId":
		return strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_TWEET_RESULT_QUERY_ID")) != ""
	case "UserTweets", "UserOriginalsTimeline":
		return strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_USER_TWEETS_QUERY_ID")) != ""
	default:
		return false
	}
}

var (
	scriptSrcPattern    = regexp.MustCompile(`(?i)<script[^>]*\bsrc\s*=\s*["']([^"']+)["']`)
	linkTagPattern      = regexp.MustCompile(`(?i)<link\b[^>]*>`)
	hrefAttrPattern     = regexp.MustCompile(`(?i)\bhref\s*=\s*["']([^"']+)["']`)
	rawScriptURLPattern = regexp.MustCompile(`(?i)https?://[^\s"'<>\\]+?\.js(?:\?[^\s"'<>\\]*)?`)
	jsImportPattern     = regexp.MustCompile("(?:from|import)\\s*\\(?\\s*[\"'`](\\.{1,2}/[^\"'`\\s]+?\\.js|/[^\"'`\\s]+?\\.js)[\"'`]")
	queryIDPattern      = regexp.MustCompile(`"?queryId"?\s*:\s*"([A-Za-z0-9_-]{10,40})"`)
	operationPattern    = regexp.MustCompile(`"?operationName"?\s*:\s*"([A-Za-z0-9_]+)"`)
	// 新 x-web Relay 参数：params:{id:`<queryId>`,metadata:{},name:`<operation>`,operationKind:`query`}
	relayQueryPattern = regexp.MustCompile("\\bid\\s*:\\s*[`'\"]([A-Za-z0-9_-]{10,40})[`'\"]\\s*,\\s*metadata\\s*:\\s*\\{\\s*\\}\\s*,\\s*name\\s*:\\s*[`'\"]([A-Za-z0-9_]+)[`'\"]")
)

// discoverQueryIDs 抓取 x.com 首页、公开个人页及其引用的 JS，尽力解析 queryId/operationName。
// 抓到的 HTML/JS 都是不可信数据：只做正则解析，绝不执行。
func discoverQueryIDs(ctx context.Context, e *Engine, proxy string) (map[string]string, error) {
	transport, err := e.transport(proxy)
	if err != nil {
		return nil, err
	}
	client := newHTTPClient(e.assetRoundTripper(proxy, transport))

	ids := map[string]string{}
	seenScripts := map[string]bool{}
	scripts := []string{}
	addScript := func(reference string) {
		if reference == "" || seenScripts[reference] {
			return
		}
		seenScripts[reference] = true
		scripts = append(scripts, reference)
	}

	base := strings.TrimRight(e.baseURL, "/")
	pageLimit := 1
	for index := 0; index < pageLimit && index < len(discoveryPages); index++ {
		pagePath := discoveryPages[index]
		pageURL := base + pagePath
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
		if err != nil {
			if index == 0 {
				return nil, err
			}
			continue
		}
		request.Header.Set("User-Agent", xapi.UserAgent)
		request.Header.Set("Accept", "text/html,application/xhtml+xml")
		reply := doRequestLimited(client, request, discoveryMaxBytes)
		if reply.err != nil {
			if index == 0 {
				return nil, reply.err
			}
			continue
		}
		if reply.status >= 400 {
			if index == 0 {
				return nil, fmt.Errorf("X 首页返回 HTTP %d", reply.status)
			}
			continue
		}
		scanQueryIDs(reply.payload, ids)
		scanRelayQueryIDs(reply.payload, ids)
		for _, script := range scriptURLs(reply.payload, pageURL) {
			addScript(script)
		}
		// 只有首页确实是新 x-web 客户端时才继续抓公开个人页：个人页 HTML 内嵌路由
		// chunk 清单（含 UserOriginalsTimeline）。旧响应式页面/测试桩不会多打一条请求。
		if index == 0 && isXWebPage(reply.payload) {
			pageLimit = len(discoveryPages)
		}
	}
	// 首页内联脚本通常已包含全部 operation；此时跳过后续脚本抓取（每个最多 16MiB）。
	// 新 x-web 页面只需发现已迁移的 Relay operation（如 UserOriginalsTimeline），
	// 找到后也不必把个人页所有路由 chunk 都抓完。
	if allQueryIDsFound(ids) || allRelayQueryIDsFound(ids) {
		return ids, nil
	}
	if len(scripts) == 0 {
		return ids, nil
	}
	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		fetchedOK    int
		lastFetchErr error
		done         bool
	)
	for len(scripts) > 0 && fetchedOK < discoveryMaxScripts && !done {
		batchSize := min(discoveryConcurrency, len(scripts), discoveryMaxScripts-fetchedOK)
		batch := scripts[:batchSize]
		scripts = scripts[batchSize:]
		type fetchResult struct {
			url  string
			body []byte
			err  error
		}
		results := make([]fetchResult, batchSize)
		var wg sync.WaitGroup
		wg.Add(batchSize)
		for i, scriptURL := range batch {
			go func(i int, scriptURL string) {
				defer wg.Done()
				body, err := fetchScript(fetchCtx, client, scriptURL)
				results[i] = fetchResult{url: scriptURL, body: body, err: err}
			}(i, scriptURL)
		}
		wg.Wait()
		if fetchCtx.Err() != nil {
			break
		}
		for _, result := range results {
			if result.err != nil {
				lastFetchErr = result.err
				continue
			}
			fetchedOK++
			scanQueryIDs(result.body, ids)
			scanRelayQueryIDs(result.body, ids)
			if allQueryIDsFound(ids) || allRelayQueryIDsFound(ids) {
				done = true
				break
			}
			for _, reference := range scriptReferences(result.body, result.url) {
				addScript(reference)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return ids, err
	}
	if len(ids) == 0 && fetchedOK == 0 && lastFetchErr != nil {
		return ids, lastFetchErr
	}
	return ids, nil
}

// allQueryIDsFound 报告内置表里的每个 operation 是否都已找到 queryId。
func allQueryIDsFound(ids map[string]string) bool {
	for operation := range builtinQueryIDs {
		if ids[operation] == "" {
			return false
		}
	}
	return true
}

// allRelayQueryIDsFound 报告初始路由 chunk 可稳定发现的 Relay operation 是否全部
// 找到。新 x-web 页面不会提供 responsive-web 旧格式的 queryId/operationName，因此
// 找到这些 operation 后即可结束发现，不必继续下载其余路由 chunk。
func allRelayQueryIDsFound(ids map[string]string) bool {
	if len(discoveryRequiredRelayOperations) == 0 {
		return false
	}
	for operation := range discoveryRequiredRelayOperations {
		if ids[operation] == "" {
			return false
		}
	}
	return true
}

// isXWebPage 判断页面是否属于新 x-web 客户端（Vite 入口与资源都在 /x-web/ 下）。
func isXWebPage(payload []byte) bool {
	return bytes.Contains(payload, []byte("/x-web/")) || bytes.Contains(payload, []byte("x-web/x-web"))
}

// scriptURLs 提取页面引用的脚本（script src、link href 以及内嵌资源清单里的绝对 .js
// URL），只保留 X/Twitter 静态资源主机或同源 .js，并跳过明显的语言包/polyfill/vendor 块。
func scriptURLs(payload []byte, base string) []string {
	baseURL, _ := url.Parse(base)
	seen := map[string]bool{}
	scripts := []string{}
	add := func(reference string) {
		reference = strings.TrimSpace(reference)
		if reference == "" {
			return
		}
		parsed, err := url.Parse(reference)
		if err != nil {
			return
		}
		if baseURL != nil {
			parsed = baseURL.ResolveReference(parsed)
		}
		if !allowedScriptURL(parsed, baseURL) {
			return
		}
		if !strings.HasSuffix(strings.ToLower(parsed.Path), ".js") {
			return
		}
		if isNonGraphQLScriptPath(parsed.Path) {
			return
		}
		value := parsed.String()
		if seen[value] {
			return
		}
		seen[value] = true
		scripts = append(scripts, value)
	}
	for _, match := range scriptSrcPattern.FindAllSubmatch(payload, -1) {
		add(string(match[1]))
	}
	for _, tag := range linkTagPattern.FindAll(payload, -1) {
		if match := hrefAttrPattern.FindSubmatch(tag); len(match) == 2 {
			add(string(match[1]))
		}
	}
	for _, match := range rawScriptURLPattern.FindAll(payload, -1) {
		add(string(match))
	}
	return scripts
}

// scriptReferences 提取脚本内静态/动态 import 的 JS 相对路径，并解析成绝对 URL。
func scriptReferences(payload []byte, scriptURL string) []string {
	baseURL, err := url.Parse(scriptURL)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	references := []string{}
	for _, match := range jsImportPattern.FindAllSubmatch(payload, -1) {
		reference := strings.TrimSpace(string(match[1]))
		parsed, err := url.Parse(reference)
		if err != nil {
			continue
		}
		parsed = baseURL.ResolveReference(parsed)
		if !allowedScriptURL(parsed, baseURL) {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(parsed.Path), ".js") {
			continue
		}
		if isNonGraphQLScriptPath(parsed.Path) {
			continue
		}
		value := parsed.String()
		if seen[value] {
			continue
		}
		seen[value] = true
		references = append(references, value)
	}
	return references
}

func isNonGraphQLScriptPath(scriptPath string) bool {
	lower := strings.ToLower(scriptPath)
	return strings.Contains(lower, "/i18n/") ||
		strings.Contains(lower, "polyfill") ||
		strings.Contains(lower, "emoji") ||
		strings.Contains(lower, "/vendor.") ||
		strings.Contains(lower, "/vendor-") ||
		strings.Contains(lower, "/startup-vendor") ||
		strings.Contains(lower, "/startup-dynamic")
}

func allowedScriptURL(parsed, baseURL *url.URL) bool {
	if parsed == nil || parsed.User != nil {
		return false
	}
	if baseURL != nil && xapi.SameOrigin(parsed, baseURL) {
		return true
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	return host == "x.com" || host == "www.x.com" || host == "twitter.com" || host == "www.twitter.com" || strings.HasSuffix(host, ".twimg.com")
}

func fetchScript(ctx context.Context, client *http.Client, scriptURL string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, scriptURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", xapi.UserAgent)
	reply := doRequestLimited(client, request, discoveryMaxBytes)
	if reply.err != nil {
		return nil, reply.err
	}
	if reply.status >= 400 {
		return nil, fmt.Errorf("脚本返回 HTTP %d", reply.status)
	}
	return reply.payload, nil
}

// isResponsiveQueryIDOperation 报告 operation 是否属于旧 responsive-web 的旧格式
// queryId/operationName 配对扫描范围。新 x-web Relay operation（UserOriginalsTimeline、
// UserPhotoTimeline、UserVideoTimeline）使用不同变量契约，只能由 scanRelayQueryIDs
// 从 Relay 操作定义里识别，不能被旧格式扫描覆盖。
func isResponsiveQueryIDOperation(operation string) bool {
	if relayQueryIDOperations[operation] {
		return false
	}
	_, ok := builtinQueryIDs[operation]
	return ok
}

// scanQueryIDs 在同一段脚本里把 queryId 与最近的 operationName 配对。压缩包中
// 两者相隔几个字段，取距离最近的已知 operation；operations 与 queries 均按偏移升序，
// 用双指针在线性时间内找到每个 queryId 左右最近的候选。
func scanQueryIDs(data []byte, ids map[string]string) {
	if !bytes.Contains(data, []byte("operationName")) || !bytes.Contains(data, []byte("queryId")) {
		return
	}
	operations := operationPattern.FindAllSubmatchIndex(data, -1)
	if len(operations) == 0 {
		return
	}
	opIdx := 0
	for _, query := range queryIDPattern.FindAllSubmatchIndex(data, -1) {
		queryID := string(data[query[2]:query[3]])
		for opIdx < len(operations) && operations[opIdx][1] <= query[0] {
			opIdx++
		}
		// 先找最近的 operationName（不论是否已知）：紧邻的未知 operation 说明这个
		// queryId 属于它，不能拿来覆盖更远的已知 operation。
		bestOperation := ""
		bestDistance := -1
		consider := func(operation []int) {
			distance := spanDistance(query[0], query[1], operation[0], operation[1])
			if bestDistance < 0 || distance < bestDistance {
				bestDistance = distance
				bestOperation = string(data[operation[2]:operation[3]])
			}
		}
		if opIdx > 0 {
			consider(operations[opIdx-1])
		}
		if opIdx < len(operations) {
			consider(operations[opIdx])
		}
		if !isResponsiveQueryIDOperation(bestOperation) {
			continue
		}
		if bestDistance <= discoveryPairDistance {
			ids[bestOperation] = queryID
		}
	}
}

// scanRelayQueryIDs 从新 x-web 的 Relay 操作定义（params:{id:`...`,metadata:{},
// name:`...`,operationKind:`query`}）里提取 queryId。只接受已确认请求契约一致的
// operation 白名单，避免同名新操作覆盖 responsive-web 的 queryId。
func scanRelayQueryIDs(data []byte, ids map[string]string) {
	if !bytes.Contains(data, []byte("metadata:")) {
		return
	}
	for _, match := range relayQueryPattern.FindAllSubmatch(data, -1) {
		queryID := string(match[1])
		operation := string(match[2])
		if !relayQueryIDOperations[operation] {
			continue
		}
		ids[operation] = queryID
	}
}

func spanDistance(aStart, aEnd, bStart, bEnd int) int {
	if aEnd <= bStart {
		return bStart - aEnd
	}
	if bEnd <= aStart {
		return aStart - bEnd
	}
	return 0
}
