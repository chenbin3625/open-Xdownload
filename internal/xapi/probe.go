package xapi

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// MaxRateLimitWait 限制外部 Retry-After / X-Rate-Limit-Reset 头的最大冷却时长，
// 防止异常大值或毫秒级时间戳把客户端锁死数年。
const MaxRateLimitWait = 24 * time.Hour

// ErrProbeMissingUsers 表示登录校验 HTTP 200 响应缺少 users 列表。
var ErrProbeMissingUsers = errors.New("X 登录校验响应中没有 users 列表")

// HomeProbeResult 是一次账号登录校验的结果。
//
// 名字沿用早期设计里的"/home 校验"。X 现在对失效 Cookie 的 /home 返回 307 跳回
// 首页并清掉 auth_token，而不是 401，无法据此确认失效；account/settings.json 与
// verify_credentials.json 对有效 Cookie 也返回 404。xscrape 的实现改为请求
// /i/api/1.1/account/multi/list.json：有效 Cookie 返回 HTTP 200 和 users 列表（取
// is_auth_valid 为 true、优先与 twid Cookie 一致的条目的 screen_name）；失效 Cookie
// 返回 HTTP 401 + 错误码 32；ct0 与 auth_token 不匹配返回 HTTP 403 + 错误码 353。
//
// 调用方按以下顺序判断：
//   - Unauthorized 为 true：X 明确拒绝这个账号（HTTP 401，错误码 32/64/89/215/326：
//     Cookie 失效、账号被封禁或锁定；错误码 353：ct0 失配；或账号条目标记为封禁），
//     Err 说明原因（可直接写入 error_msg）；
//   - 否则 Err 非 nil：无法判断（网络、WAF、限流、响应格式变化），不能据此停用账号；
//   - 否则校验成功，ScreenName 为当前登录账号。
type HomeProbeResult struct {
	ScreenName   string
	Unauthorized bool
	Err          error
}

// AccountCredentials 是一次探测所需的凭据。Proxy 与 UserAgent 由调用方解析好：
// 账号没有单独配置代理时传入全局代理；UserAgent 为空时实现使用默认 UA。
type AccountCredentials struct {
	AuthToken, CSRFToken string
	ExtraCookies         map[string]string
	UserAgent, Proxy     string
}

// HomeProber 校验一组账号凭据。实现只发起探测请求，不修改账号表或账号池状态；
// 根据结果更新账号状态是调用方的责任。
type HomeProber func(ctx context.Context, creds AccountCredentials) HomeProbeResult

// SameOrigin 检查 scheme、hostname（均忽略大小写）和有效端口是否一致。
func SameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil || !strings.EqualFold(a.Scheme, b.Scheme) || !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		if strings.EqualFold(u.Scheme, "http") {
			return "80"
		}
		return ""
	}
	return port(a) == port(b)
}

// ErrRedirectBlocked 表示重定向违反安全策略（过多跳转、HTTPS 降级或跨源），
// 属于确定性拦截错误，不应作为瞬时网络错误重试。
var ErrRedirectBlocked = errors.New("重定向已被拦截")

// CheckRedirect 在跟随重定向前校验目标：拒绝 HTTPS 降级、跨源与超过 10 次跳转。
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("%w: 重定向次数过多", ErrRedirectBlocked)
	}
	if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http") {
		return fmt.Errorf("%w: 拒绝 HTTPS 降级重定向: %s", ErrRedirectBlocked, req.URL)
	}
	if len(via) > 0 && !SameOrigin(req.URL, via[0].URL) {
		return fmt.Errorf("%w: 拒绝跨域重定向: %s", ErrRedirectBlocked, req.URL.Host)
	}
	return nil
}

// RequestRetryDelay 返回指数退避加抖动的重试等待时长。
func RequestRetryDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	attempt = min(attempt, 3)
	base := 750 * time.Millisecond * time.Duration(1<<attempt)
	return base + time.Duration(rand.Int63n(int64(base/2)+1))
}

// ParseRateLimitResetStrict 严格解析 X-Rate-Limit-Reset（秒级或毫秒级 Unix 时间戳），
// 不回退 Retry-After，也不使用默认 1 分钟兜底。复位时间封顶于 now+MaxRateLimitWait。
func ParseRateLimitResetStrict(header http.Header, now time.Time) (time.Time, bool) {
	return parseRateLimitResetValue(header.Get("X-Rate-Limit-Reset"), now)
}

func parseRateLimitResetValue(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	maxReset := now.Add(MaxRateLimitWait)
	resetUnix, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(raw, "-") {
			return maxReset, true
		}
		return time.Time{}, false
	}
	if resetUnix <= 0 {
		return time.Time{}, false
	}
	var reset time.Time
	if resetUnix > 1_000_000_000_000 {
		reset = time.UnixMilli(resetUnix)
	} else {
		reset = time.Unix(resetUnix, 0)
	}
	if reset.After(maxReset) {
		return maxReset, true
	}
	return reset, true
}

// ParseRetryAfter 解析 Retry-After 响应头（秒数或 HTTP-date），无法解析返回 0，
// 并封顶于 MaxRateLimitWait。
func ParseRetryAfter(header http.Header) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.ParseUint(raw, 10, 64); err == nil {
		if secs > uint64(MaxRateLimitWait/time.Second) {
			return MaxRateLimitWait
		}
		return time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) {
		return MaxRateLimitWait
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			if d > MaxRateLimitWait {
				return MaxRateLimitWait
			}
			return d
		}
	}
	return 0
}

// ParseRateLimitReset 依次尝试 X-Rate-Limit-Reset、Retry-After，最后回退到 now+fallback。
func ParseRateLimitReset(header http.Header, now time.Time, fallback time.Duration) time.Time {
	if reset, ok := ParseRateLimitResetStrict(header, now); ok {
		return reset
	}
	if ra := ParseRetryAfter(header); ra > 0 {
		return now.Add(ra)
	}
	if fallback > 0 {
		return now.Add(fallback)
	}
	return time.Time{}
}

// ParseTwidValue 从 twid Cookie 值（形如 u%3D<id> 或 u=<id>）解析纯数字用户 ID。
func ParseTwidValue(raw string) string {
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	if raw == "" {
		return ""
	}
	if decoded, err := url.QueryUnescape(raw); err == nil {
		raw = decoded
	}
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	if index := strings.Index(raw, "u="); index >= 0 {
		raw = raw[index+2:]
	}
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	if raw == "" {
		return ""
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return raw
}

// TwidUserID 从 extraCookies map 中的 twid 条目解析用户 ID。
func TwidUserID(extraCookies map[string]string) string {
	if len(extraCookies) == 0 {
		return ""
	}
	return ParseTwidValue(extraCookies["twid"])
}

// ProbeErrorCode 从响应体提取第一个 API 错误码，兼容 errors 数组和 403 顶层 {"code":353,...}。
func ProbeErrorCode(payload []byte) (int, string) {
	if len(payload) == 0 {
		return 0, ""
	}
	root := gjson.ParseBytes(payload)
	if value := root.Get("code"); value.Exists() {
		return int(value.Int()), strings.TrimSpace(root.Get("message").String())
	}
	errs := root.Get("errors")
	if errs.IsArray() {
		for _, entry := range errs.Array() {
			if value := entry.Get("code"); value.Exists() {
				return int(value.Int()), strings.TrimSpace(entry.Get("message").String())
			}
		}
		return 0, ""
	}
	if value := errs.Get("code"); value.Exists() {
		return int(value.Int()), strings.TrimSpace(errs.Get("message").String())
	}
	return 0, ""
}

// ProbeRejection 将登录校验失败的 API 错误码和 HTTP 状态翻译为可读错误。
func ProbeRejection(code int, message string, status int) error {
	switch code {
	case APIErrAccountLocked:
		return fmt.Errorf("账号已锁定（code %d）", code)
	case 64:
		return errors.New("账号已被封禁")
	case 89:
		return fmt.Errorf("Cookie 已失效（code %d）", code)
	case 215:
		return fmt.Errorf("Cookie 无效（code %d）", code)
	}
	if code > 0 {
		if message != "" {
			return fmt.Errorf("X 拒绝了该账号（code %d: %s）", code, message)
		}
		return fmt.Errorf("X 拒绝了该账号（code %d）", code)
	}
	return fmt.Errorf("X 登录校验失败: HTTP %d", status)
}

// InterpretProbeUsers 解析 multi/list.json 的 users 列表，返回选中账号的 userID 与校验结果。
func InterpretProbeUsers(payload []byte, twid string) (string, HomeProbeResult) {
	users := gjson.GetBytes(payload, "users")
	if !users.IsArray() {
		return "", HomeProbeResult{Err: ErrProbeMissingUsers}
	}
	var chosen gjson.Result
	found := false
	for _, user := range users.Array() {
		if !user.Get("is_auth_valid").Bool() {
			continue
		}
		if !found {
			chosen = user
			found = true
		}
		if twid != "" && user.Get("user_id").String() == twid {
			chosen = user
			break
		}
	}
	if !found {
		return "", HomeProbeResult{Err: errors.New("X 登录校验响应中没有 is_auth_valid 为 true 的账号")}
	}
	if chosen.Get("is_suspended").Bool() {
		return "", HomeProbeResult{Unauthorized: true, Err: errors.New("账号已被封禁")}
	}
	screenName := strings.TrimSpace(chosen.Get("screen_name").String())
	if screenName == "" {
		return "", HomeProbeResult{Err: errors.New("X 登录校验响应中没有 screen_name")}
	}
	return strings.TrimSpace(chosen.Get("user_id").String()), HomeProbeResult{ScreenName: screenName}
}
