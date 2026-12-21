package xscrape

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// probeVerifiedTTL 是"刚探测成功过"的有效期。接口 401 在这个窗口内不再重复探测，
// 直接视为目标/接口级 401。
const probeVerifiedTTL = 2 * time.Minute

// probePath 是账号登录校验端点。settings.json / verify_credentials.json 对有效
// Cookie 也返回 404，不能再作为探测入口。
const probePath = "/i/api/1.1/account/multi/list.json"

type probeVerification struct {
	credential string
	at         time.Time
}

// probeRecords 记录内存中的"最近一次探测成功"与"最近一次停用复检"时间；不落库、不保存 Cookie。
// 探测成功按账号凭据指纹记录，Cookie/代理轮换后旧记录立即失效，避免坏 Cookie 逃避 401 停用。
type probeRecords struct {
	mu          sync.Mutex
	verified    map[int64]probeVerification
	recheckedAt map[int64]time.Time
	lastPrune   time.Time
}

// accountCredentialKey 返回账号凭据指纹，字段与 storage 的凭据未变校验保持一致。
func accountCredentialKey(account storage.XAccount) string {
	h := sha256.New()
	for _, field := range []string{
		account.AuthToken,
		account.CSRFToken,
		account.ExtraCookies,
		account.Proxy,
		account.UserAgent,
	} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(field)))
		_, _ = h.Write(length[:])
		_, _ = h.Write([]byte(field))
	}
	var proxyID [8]byte
	binary.BigEndian.PutUint64(proxyID[:], uint64(account.ProxyID))
	_, _ = h.Write(proxyID[:])
	return hex.EncodeToString(h.Sum(nil))
}

func (p *probeRecords) pruneLocked(now time.Time) {
	if !p.lastPrune.IsZero() {
		elapsed := now.Sub(p.lastPrune)
		if elapsed >= 0 && elapsed < probeVerifiedTTL {
			return
		}
	}
	p.lastPrune = now
	for id, record := range p.verified {
		if now.Sub(record.at) >= probeVerifiedTTL {
			delete(p.verified, id)
		}
	}
	for id, at := range p.recheckedAt {
		if now.Sub(at) >= probeVerifiedTTL {
			delete(p.recheckedAt, id)
		}
	}
}

func (p *probeRecords) markFor(id int64, credential string, at time.Time) {
	p.mu.Lock()
	p.pruneLocked(at)
	if p.verified == nil {
		p.verified = map[int64]probeVerification{}
	}
	p.verified[id] = probeVerification{credential: credential, at: at}
	p.mu.Unlock()
}

func (p *probeRecords) recentFor(id int64, credential string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	record, ok := p.verified[id]
	return ok && record.credential == credential && now.Sub(record.at) < probeVerifiedTTL
}

// mark / recent 保留兼容旧调用（不带凭据指纹）；生产路径使用 markFor / recentFor。
func (p *probeRecords) mark(id int64, at time.Time) {
	p.markFor(id, "", at)
}

func (p *probeRecords) recent(id int64, now time.Time) bool {
	return p.recentFor(id, "", now)
}

func (p *probeRecords) forget(id int64) {
	p.mu.Lock()
	delete(p.verified, id)
	p.mu.Unlock()
}

func (p *probeRecords) markRechecked(id int64, at time.Time) {
	p.mu.Lock()
	p.pruneLocked(at)
	if p.recheckedAt == nil {
		p.recheckedAt = map[int64]time.Time{}
	}
	p.recheckedAt[id] = at
	p.mu.Unlock()
}

func (p *probeRecords) recentRecheck(id int64, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.recheckedAt[id]
	return ok && now.Sub(at) < probeVerifiedTTL
}

// proxyFor 返回账号请求使用的代理：账号级代理优先，否则用最近一次 Source 的全局代理。
func (e *Engine) proxyFor(accountProxy string) string {
	if proxy := strings.TrimSpace(accountProxy); proxy != "" {
		return proxy
	}
	e.globalMu.Lock()
	defer e.globalMu.Unlock()
	return e.globalProxy
}

// probe 实现 xapi.HomeProber。它只发起探测请求，不改账号表；调用方根据结果
// 决定启用/停用/记录错误。响应判定规则见 xapi.HomeProbeResult 的注释。
func (e *Engine) probe(ctx context.Context, creds xapi.AccountCredentials) xapi.HomeProbeResult {
	authToken := strings.TrimSpace(creds.AuthToken)
	csrfToken := strings.TrimSpace(creds.CSRFToken)
	if authToken == "" || csrfToken == "" {
		return xapi.HomeProbeResult{Err: errors.New("缺少 auth_token 或 ct0")}
	}
	proxy := e.proxyFor(creds.Proxy)
	if err := httpx.CheckProxy(proxy); err != nil {
		return xapi.HomeProbeResult{Err: err}
	}
	transport, err := e.transport(proxy)
	if err != nil {
		return xapi.HomeProbeResult{Err: err}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, e.baseURL+probePath, nil)
	if err != nil {
		return xapi.HomeProbeResult{Err: err}
	}
	userAgent := strings.TrimSpace(creds.UserAgent)
	if userAgent == "" {
		userAgent = xapi.UserAgent
	}
	request.Header.Set("Authorization", "Bearer "+xapi.GuestBearer())
	request.Header.Set("X-Csrf-Token", csrfToken)
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Twitter-Auth-Type", "OAuth2Session")
	request.Header.Set("X-Twitter-Active-User", "yes")
	request.Header.Set("X-Twitter-Client-Language", "en")
	request.Header.Set("Referer", "https://x.com/")
	addAccountCookies(request, authToken, csrfToken, creds.ExtraCookies)
	e.applyTransactionID(ctx, request, e.currentGeneratorFor(proxy), http.MethodGet, probePath)

	if err := e.paceProcess(ctx, proxy); err != nil {
		return xapi.HomeProbeResult{Err: err}
	}
	reply := doRequest(newHTTPClient(transport), request)
	if reply.err != nil {
		if isProxyTransportError(ctx, reply.err) {
			e.evictTidProxy(proxy)
		}
		return xapi.HomeProbeResult{Err: reply.err}
	}
	return interpretProbe(reply, creds.ExtraCookies)
}

func interpretProbe(reply *response, extraCookies map[string]string) xapi.HomeProbeResult {
	code, message := xapi.ProbeErrorCode(reply.payload)
	switch reply.status {
	case http.StatusOK:
		// 少数接口会以 HTTP 200 携带错误码；凭证/封禁类错误码必须先于 users 解析。
		if code == xapi.APIErrRateLimit {
			return xapi.HomeProbeResult{Err: fmt.Errorf("X 登录校验被限流（code %d）", code)}
		}
		if xapi.IsFatalAPIErrorCode(code) {
			return xapi.HomeProbeResult{Unauthorized: true, Err: probeRejection(code, message, reply)}
		}
		if code == 353 {
			return xapi.HomeProbeResult{Unauthorized: true, Err: errors.New("ct0 与 auth_token 不匹配（code 353）")}
		}
		_, result := xapi.InterpretProbeUsers(reply.payload, xapi.TwidUserID(extraCookies))
		return result
	case http.StatusUnauthorized:
		if code == 0 {
			return xapi.HomeProbeResult{Unauthorized: true, Err: errors.New("X 拒绝了该账号（HTTP 401）")}
		}
		return xapi.HomeProbeResult{Unauthorized: true, Err: probeRejection(code, message, reply)}
	}
	if code == 353 {
		return xapi.HomeProbeResult{Unauthorized: true, Err: errors.New("ct0 与 auth_token 不匹配（code 353）")}
	}
	if code == xapi.APIErrRateLimit {
		return xapi.HomeProbeResult{Err: fmt.Errorf("X 登录校验被限流（code %d）", code)}
	}
	if xapi.IsFatalAPIErrorCode(code) {
		return xapi.HomeProbeResult{Unauthorized: true, Err: probeRejection(code, message, reply)}
	}
	if xapi.LooksLikeWAFChallenge(reply.contentType(), reply.payload) {
		return xapi.HomeProbeResult{Err: fmt.Errorf("%w: HTTP %d", xapi.ErrWAFChallenge, reply.status)}
	}
	return xapi.HomeProbeResult{Err: fmt.Errorf("X 登录校验失败: HTTP %d", reply.status)}
}

func probeRejection(code int, message string, reply *response) error {
	return xapi.ProbeRejection(code, message, reply.status)
}

func twidUserID(extraCookies map[string]string) string {
	return xapi.TwidUserID(extraCookies)
}

// addAccountCookies 把主 Cookie 与 extra_cookies 追加到请求。cookie 值只出现在
// 请求里，不会写入日志或数据库。extra 中重复的 auth_token/ct0 会被跳过。
func addAccountCookies(request *http.Request, authToken, csrfToken string, extra map[string]string) {
	if authToken != "" && !strings.ContainsAny(authToken, ";\r\n") {
		request.AddCookie(&http.Cookie{Name: "auth_token", Value: authToken})
	}
	if csrfToken != "" && !strings.ContainsAny(csrfToken, ";\r\n") {
		request.AddCookie(&http.Cookie{Name: "ct0", Value: csrfToken})
	}
	names := make([]string, 0, len(extra))
	for name, value := range extra {
		if name == "auth_token" || name == "ct0" || value == "" || !config.IsValidCookieName(name) || strings.ContainsAny(value, ";\r\n") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		request.AddCookie(&http.Cookie{Name: name, Value: extra[name]})
	}
}
