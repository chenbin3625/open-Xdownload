package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func openProxyStore(t *testing.T) *storage.Store {
	t.Helper()
	store, err := storage.Open(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func createTestProxy(t *testing.T, store *storage.Store, p storage.Proxy) storage.Proxy {
	t.Helper()
	if p.ResetDay == 0 {
		p.ResetDay = 1
	}
	if !p.Enabled {
		p.Enabled = true
	}
	created, err := store.CreateProxy(context.Background(), p)
	if err != nil {
		t.Fatalf("CreateProxy(%+v): %v", p, err)
	}
	return created
}

func markProxyOverLimit(t *testing.T, store *storage.Store, p storage.Proxy, limit int64, now time.Time) {
	t.Helper()
	if _, err := store.UpdateProxy(context.Background(), p.ID, storage.ProxyPatch{TrafficLimitBytes: &limit}); err != nil {
		t.Fatal(err)
	}
	period := storage.ProxyPeriodStart(p.ResetDay, now)
	if err := store.AddProxyUsage(context.Background(), p.ID, period, limit, now); err != nil {
		t.Fatal(err)
	}
}

func TestSelectMediaOrderingFailoverAndErrors(t *testing.T) {
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }

	// 没有任何代理：直连。
	if url, err := m.SelectMedia(); err != nil || url != "" {
		t.Fatalf("no proxies: url=%q err=%v", url, err)
	}
	apiOnly := createTestProxy(t, store, storage.Proxy{Name: "仅API", URL: "http://127.0.0.1:17890", API: true})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	// 只有 API 用途代理：media 没有候选，直连。
	if url, err := m.SelectMedia(); err != nil || url != "" {
		t.Fatalf("api-only: url=%q err=%v", url, err)
	}
	_ = apiOnly
	other := createTestProxy(t, store, storage.Proxy{Name: "备用媒体", URL: "http://127.0.0.1:17891", Media: true})
	def := createTestProxy(t, store, storage.Proxy{Name: "默认", URL: "http://127.0.0.1:17892", Media: true, IsDefault: true})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{other.URL, def.URL, other.URL, def.URL} {
		if url, err := m.SelectMedia(); err != nil || url != want {
			t.Fatalf("selection %d: url=%q err=%v, want %q", i, url, err, want)
		}
		if url, err := m.Select(PurposeMediaDownload); err != nil || url != want {
			t.Fatalf("original media selection %d: url=%q err=%v, want %q", i, url, err, want)
		}
	}

	// 默认代理超限 → 自动切换到其他 media 代理。
	markProxyOverLimit(t, store, def, 100, now)
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if url, err := m.SelectMedia(); err != nil || url != other.URL {
		t.Fatalf("failover to other: url=%q err=%v", url, err)
	}

	// 全部超限 → 明确错误，带最早重置时间。
	markProxyOverLimit(t, store, other, 100, now)
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	url, err := m.SelectMedia()
	if url != "" || !errors.Is(err, ErrNoAvailableProxy) {
		t.Fatalf("all over limit: url=%q err=%v", url, err)
	}
	var noAvail *NoAvailableProxyError
	if !errors.As(err, &noAvail) || noAvail.Purpose != PurposeMedia {
		t.Fatalf("error type = %#v", err)
	}
	wantReset := storage.NextProxyResetAt(1, now)
	if !noAvail.NextResetAt.Equal(wantReset) {
		t.Fatalf("NextResetAt = %v, want %v", noAvail.NextResetAt, wantReset)
	}
	if !strings.Contains(err.Error(), "媒体下载") {
		t.Fatalf("message = %q", err.Error())
	}

	// 全部停用 → 明确错误（无重置时间）。
	no := false
	for _, id := range []int64{def.ID, other.ID} {
		if _, err := store.UpdateProxy(ctx, id, storage.ProxyPatch{Enabled: &no}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = m.SelectMedia()
	if !errors.Is(err, ErrNoAvailableProxy) {
		t.Fatalf("all disabled: err=%v", err)
	}
	noAvail = nil
	if errors.As(err, &noAvail) && !noAvail.NextResetAt.IsZero() {
		t.Fatalf("disabled-only error should not carry reset time: %+v", noAvail)
	}

	// 删除全部 media 代理 → 直连。
	for _, id := range []int64{def.ID, other.ID} {
		if err := store.DeleteProxy(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if url, err := m.SelectMedia(); err != nil || url != "" {
		t.Fatalf("no media proxies left: url=%q err=%v", url, err)
	}
}

func TestSelectMediaRoundRobinLoadBalancing(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }

	p1 := createTestProxy(t, store, storage.Proxy{Name: "节点1", URL: "http://127.0.0.1:18001", Media: true})
	p2 := createTestProxy(t, store, storage.Proxy{Name: "节点2", URL: "http://127.0.0.1:18002", Media: true, IsDefault: true})
	p3 := createTestProxy(t, store, storage.Proxy{Name: "节点3", URL: "http://127.0.0.1:18003", Media: true})
	_ = createTestProxy(t, store, storage.Proxy{Name: "仅API", URL: "http://127.0.0.1:18004", API: true})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	// 可用媒体代理按 ID 顺序轮询分发。
	wantSeq := []string{p1.URL, p2.URL, p3.URL, p1.URL, p2.URL, p3.URL}
	for i, want := range wantSeq {
		got, err := m.SelectMedia()
		if err != nil || got != want {
			t.Fatalf("call %d: got (%q, %v), want %q", i, got, err, want)
		}
	}

	// 节点2超限后，自动在剩余可用节点（p1、p3）之间继续轮询负载均衡。
	markProxyOverLimit(t, store, p2, 100, now)
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for i := 0; i < 6; i++ {
		got, err := m.SelectMedia()
		if err != nil {
			t.Fatalf("after p2 over limit call %d: err=%v", i, err)
		}
		if got == p2.URL {
			t.Fatalf("over-limit proxy p2 should be skipped")
		}
		counts[got]++
	}
	if counts[p1.URL] != 3 || counts[p3.URL] != 3 {
		t.Fatalf("uneven distribution after p2 over limit: %+v", counts)
	}
}

func TestSelectAPIUsesOnlyDefaultWithAPIPurpose(t *testing.T) {
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }

	if url, err := m.Select(PurposeAPI); err != nil || url != "" {
		t.Fatalf("no proxies: url=%q err=%v", url, err)
	}
	// 非默认的 api 代理只用于账号绑定，不作为未绑定账号出口。
	acct := createTestProxy(t, store, storage.Proxy{Name: "账号代理", URL: "http://u:secret@127.0.0.1:27890", API: true})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if url, err := m.Select(PurposeAPI); err != nil || url != "" {
		t.Fatalf("non-default api proxy should not be global: url=%q err=%v", url, err)
	}
	// 默认代理未勾选 API 用途 → 未绑定账号直连。
	def := createTestProxy(t, store, storage.Proxy{Name: "媒体默认", URL: "http://127.0.0.1:27891", Media: true, IsDefault: true})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if url, err := m.Select(PurposeAPI); err != nil || url != "" {
		t.Fatalf("default without api purpose: url=%q err=%v", url, err)
	}
	yes := true
	if _, err := store.UpdateProxy(ctx, def.ID, storage.ProxyPatch{API: &yes}); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if url, err := m.Select(PurposeAPI); err != nil || url != def.URL {
		t.Fatalf("default api: url=%q err=%v", url, err)
	}

	// 默认代理超限：明确报错（不切换到其他账号的绑定代理），文案不含地址与密码。
	markProxyOverLimit(t, store, def, 50, now)
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	url, err := m.Select(PurposeAPI)
	if url != "" || !errors.Is(err, httpx.ErrProxyQuotaExceeded) {
		t.Fatalf("default over limit: url=%q err=%v", url, err)
	}
	var unavailable *UnavailableError
	if !errors.As(err, &unavailable) || !unavailable.Quota || unavailable.ProxyID != def.ID {
		t.Fatalf("error = %#v", err)
	}
	if !unavailable.RetryAt().Equal(storage.NextProxyResetAt(1, now)) {
		t.Fatalf("RetryAt = %v", unavailable.RetryAt())
	}
	if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaks proxy url: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "媒体默认") {
		t.Fatalf("error should name proxy: %q", err.Error())
	}

	// 停用默认代理。
	no := false
	if _, err := store.UpdateProxy(ctx, def.ID, storage.ProxyPatch{Enabled: &no}); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = m.Select(PurposeAPI)
	if !errors.Is(err, httpx.ErrProxyDisabled) {
		t.Fatalf("disabled default: err=%v", err)
	}

	// 环境变量覆盖所有选路。
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "http://env-proxy:3128")
	if url, err := m.Select(PurposeAPI); err != nil || url != "http://env-proxy:3128" {
		t.Fatalf("env api: url=%q err=%v", url, err)
	}
	if url, err := m.SelectMedia(); err != nil || url != "http://env-proxy:3128" {
		t.Fatalf("env media: url=%q err=%v", url, err)
	}
	_ = acct
}

func TestGateMeteringFlushAndPeriodRollover(t *testing.T) {
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }

	// 本地 HTTP 服务器充当代理：返回固定响应，客户端经它发出的字节计入代理流量。
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello from proxy")
	}))
	defer proxyServer.Close()

	p := createTestProxy(t, store, storage.Proxy{Name: "主代理", URL: proxyServer.URL, API: true, Media: true, IsDefault: true, TrafficLimitBytes: 1 << 20, ResetDay: 20})
	account, err := store.CreateXAccount(ctx, storage.XAccount{AuthToken: "gate-token", CSRFToken: "ct0", ProxyID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	httpx.SetProxyGate(m.checkProxy)
	t.Cleanup(func() { httpx.SetProxyGate(nil) })

	if err := httpx.CheckProxy(p.URL); err != nil {
		t.Fatalf("fresh proxy should pass gate: %v", err)
	}

	// 经代理发一次请求：拨号被闸门放行并计量。
	client := httpx.Client(p.URL, 3*time.Second)
	resp, err := client.Get("http://example.invalid/media")
	if err != nil {
		t.Fatalf("request through proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if used := m.Usage(p); used <= 0 {
		t.Fatalf("usage after request = %d, want > 0", used)
	}
	if err := m.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	stored, err := store.GetProxy(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.UsedBytes <= 0 {
		t.Fatalf("persisted used_bytes = %d, want > 0", stored.UsedBytes)
	}
	if stored.PeriodStart != storage.ProxyPeriodStart(20, now) {
		t.Fatalf("period_start = %q", stored.PeriodStart)
	}

	// 模拟超限：闸门拒绝、CheckProxy 返回带代理名的错误且不泄露地址/密码。
	m.mu.Lock()
	m.pending[p.ID] = p.TrafficLimitBytes
	m.mu.Unlock()
	if !m.OverLimit(p) {
		t.Fatalf("proxy should be over limit")
	}
	gateErr := httpx.CheckProxy(p.URL)
	if !errors.Is(gateErr, httpx.ErrProxyQuotaExceeded) {
		t.Fatalf("gate err = %v", gateErr)
	}
	if strings.Contains(gateErr.Error(), "127.0.0.1") || strings.Contains(gateErr.Error(), "主代理") == false {
		t.Fatalf("gate err text = %q", gateErr.Error())
	}
	_, err = client.Get("http://example.invalid/next")
	if err == nil || !errors.Is(err, httpx.ErrProxyQuotaExceeded) {
		t.Fatalf("request over limit err = %v", err)
	}

	// 账号被锁定后，进入新计费周期：Flush 清零用量并解锁账号。
	nextReset := storage.NextProxyResetAt(20, now)
	if err := store.LockXAccount(ctx, account.ID, "*", nextReset, storage.ProxyQuotaLockReason); err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(ctx); err != nil {
		t.Fatalf("flush over limit: %v", err)
	}
	stored, _ = store.GetProxy(ctx, p.ID)
	if stored.UsedBytes < p.TrafficLimitBytes {
		t.Fatalf("persisted used_bytes = %d, want >= %d", stored.UsedBytes, p.TrafficLimitBytes)
	}
	// 锁仍在（未跨周期）。
	locks, err := store.ListXAccountLocks(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(locks) != 1 {
		t.Fatalf("lock should remain before reset: %+v", locks)
	}

	now = nextReset
	wantPeriod := nextReset.Format("2006-01-02")
	if err := m.Flush(ctx); err != nil {
		t.Fatalf("flush after reset: %v", err)
	}
	stored, _ = store.GetProxy(ctx, p.ID)
	if stored.UsedBytes != 0 || stored.PeriodStart != wantPeriod {
		t.Fatalf("after rollover = used %d period %q, want 0 and %q", stored.UsedBytes, stored.PeriodStart, wantPeriod)
	}
	locks, err = store.ListXAccountLocks(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(locks) != 0 {
		t.Fatalf("quota lock should be cleared after rollover: %+v", locks)
	}
	if err := httpx.CheckProxy(p.URL); err != nil {
		t.Fatalf("gate after rollover: %v", err)
	}

	// 停用 → 闸门返回 ErrProxyDisabled；重新启用后恢复。
	no := false
	if _, err := store.UpdateProxy(ctx, p.ID, storage.ProxyPatch{Enabled: &no}); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := httpx.CheckProxy(p.URL); !errors.Is(err, httpx.ErrProxyDisabled) {
		t.Fatalf("disabled gate err = %v", err)
	}
	yes := true
	if _, err := store.UpdateProxy(ctx, p.ID, storage.ProxyPatch{Enabled: &yes}); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := httpx.CheckProxy(p.URL); err != nil {
		t.Fatalf("re-enabled gate err = %v", err)
	}

	// 未登记的代理地址不拦截（测试 / 环境变量代理）。
	if err := httpx.CheckProxy("http://unregistered.invalid:1234"); err != nil {
		t.Fatalf("unregistered proxy gate err = %v", err)
	}
}

func TestSelectExcludingSkipsFailedProxies(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }

	p1 := createTestProxy(t, store, storage.Proxy{Name: "节点1", URL: "http://127.0.0.1:18101", Media: true})
	p2 := createTestProxy(t, store, storage.Proxy{Name: "节点2", URL: "http://127.0.0.1:18102", Media: true})
	p3 := createTestProxy(t, store, storage.Proxy{Name: "节点3", URL: "http://127.0.0.1:18103", Media: true})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	first, err := m.Select(PurposeMediaDownload)
	if err != nil || first != p1.URL {
		t.Fatalf("first selection = (%q, %v), want %q", first, err, p1.URL)
	}
	tried := map[string]struct{}{first: {}}
	second, err := m.SelectExcluding(PurposeMediaDownload, tried)
	if err != nil || second == first || second != p2.URL {
		t.Fatalf("second selection = (%q, %v), want %q (not failed %q)", second, err, p2.URL, first)
	}
	tried[second] = struct{}{}
	third, err := m.SelectExcluding(PurposeMediaDownload, tried)
	if err != nil || third != p3.URL {
		t.Fatalf("third selection = (%q, %v), want %q", third, err, p3.URL)
	}

	// 排除全部可用代理后返回无可用代理，而不是回退到已失败的代理。
	tried[third] = struct{}{}
	if url, err := m.SelectExcluding(PurposeMediaDownload, tried); url != "" || !errors.Is(err, ErrNoAvailableProxy) {
		t.Fatalf("all excluded = (%q, %v), want ErrNoAvailableProxy", url, err)
	}

	// 未排除时原有轮询负载均衡行为保持不变。
	tried = map[string]struct{}{p1.URL: {}}
	if url, err := m.SelectExcluding(PurposeMediaDownload, tried); err != nil || url == p1.URL {
		t.Fatalf("selection excluding p1 = (%q, %v), must not pick excluded proxy", url, err)
	}
}

func TestAvailableMediaProxyCount(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }
	if got := m.AvailableMediaProxyCount(); got != 0 {
		t.Fatalf("no proxies count = %d, want 0", got)
	}
	createTestProxy(t, store, storage.Proxy{Name: "api-only", URL: "http://127.0.0.1:17901", API: true})
	mediaA := createTestProxy(t, store, storage.Proxy{Name: "media-a", URL: "http://127.0.0.1:17902", Media: true})
	mediaB := createTestProxy(t, store, storage.Proxy{Name: "media-b", URL: "http://127.0.0.1:17903", Media: true})
	disabled := createTestProxy(t, store, storage.Proxy{Name: "disabled", URL: "http://127.0.0.1:17904", Media: true})
	disabled.Enabled = false
	if _, err := store.UpdateProxy(ctx, disabled.ID, storage.ProxyPatch{Enabled: &disabled.Enabled}); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := m.AvailableMediaProxyCount(); got != 2 {
		t.Fatalf("available count = %d, want 2", got)
	}
	markProxyOverLimit(t, store, mediaA, 100, now)
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := m.AvailableMediaProxyCount(); got != 1 {
		t.Fatalf("count after quota = %d, want 1", got)
	}
	_ = mediaB
}

func TestSelectExcludingPurposeAndRolloverDoesNotBillOldPending(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }

	p := createTestProxy(t, store, storage.Proxy{Name: "API默认", URL: "http://127.0.0.1:18201", API: true, Media: true, IsDefault: true, ResetDay: 20})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	// SelectExcluding honors exclude on PurposeAPI.
	_, err := m.SelectExcluding(PurposeAPI, map[string]struct{}{p.URL: {}})
	var noAvail *NoAvailableProxyError
	if !errors.As(err, &noAvail) || noAvail.Purpose != PurposeAPI || !noAvail.ExcludedOnly {
		t.Fatalf("API excluded error = %#v, want PurposeAPI ExcludedOnly", err)
	}
	if !strings.Contains(err.Error(), "已尝试失败") {
		t.Fatalf("API excluded message = %q", err.Error())
	}

	// PurposeMediaDownload keeps its purpose and renders media label.
	_, err = m.SelectExcluding(PurposeMediaDownload, map[string]struct{}{p.URL: {}})
	noAvail = nil
	if !errors.As(err, &noAvail) || noAvail.Purpose != PurposeMediaDownload || !noAvail.ExcludedOnly {
		t.Fatalf("MediaDownload excluded error = %#v, want PurposeMediaDownload ExcludedOnly", err)
	}
	if !strings.Contains(err.Error(), "媒体下载") || !strings.Contains(err.Error(), "已尝试失败") {
		t.Fatalf("MediaDownload excluded message = %q", err.Error())
	}

	// Seed old-period bytes and pending delta, then roll over: pending must NOT be billed into new period.
	oldPeriod := storage.ProxyPeriodStart(20, now)
	if err := store.AddProxyUsage(ctx, p.ID, oldPeriod, 100, now); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.pending[p.ID] = 500
	m.mu.Unlock()

	nextReset := storage.NextProxyResetAt(20, now)
	wantPeriod := nextReset.Format("2006-01-02")
	now = nextReset
	if err := m.Flush(ctx); err != nil {
		t.Fatalf("Flush rollover: %v", err)
	}
	stored, err := store.GetProxy(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.PeriodStart != wantPeriod || stored.UsedBytes != 0 {
		t.Fatalf("rolled proxy = period %q used %d, want %q and 0", stored.PeriodStart, stored.UsedBytes, wantPeriod)
	}
}

func TestRefreshSerializesWithFlushAndDoesNotDoubleCount(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }

	p := createTestProxy(t, store, storage.Proxy{
		Name: "并发计费", URL: "http://127.0.0.1:18301", API: true, Enabled: true,
		ResetDay: 1, TrafficLimitBytes: 1 << 40,
	})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	// Refresh must wait for an in-flight Flush (they share flushMu).
	m.flushMu.Lock()
	refreshDone := make(chan error, 1)
	go func() { refreshDone <- m.Refresh(ctx) }()
	select {
	case err := <-refreshDone:
		m.flushMu.Unlock()
		t.Fatalf("Refresh completed while flushMu was held: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	m.flushMu.Unlock()
	select {
	case err := <-refreshDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Refresh did not finish after flushMu released")
	}

	// Concurrent Refresh + Flush must persist and retain the pending delta exactly once.
	m.mu.Lock()
	m.pending[p.ID] = 500
	m.mu.Unlock()
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := m.Flush(ctx); err != nil {
				t.Errorf("Flush: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := m.Refresh(ctx); err != nil {
				t.Errorf("Refresh: %v", err)
			}
		}()
	}
	wg.Wait()
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := store.GetProxy(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.UsedBytes != 500 {
		t.Fatalf("persisted used_bytes = %d, want 500 (no double count)", stored.UsedBytes)
	}
	if used := m.Usage(p); used != 500 {
		t.Fatalf("in-memory usage = %d, want 500", used)
	}
}

func TestFlushStaleResetDayDoesNotOverwriteNewPeriod(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	store := openProxyStore(t)
	ctx := context.Background()
	m := NewManager(store)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }

	// Pick an old/new reset day pair such that the new period moves backward to the
	// previous date so the old WHERE period_start <= ? condition would match.
	oldResetDay := min(now.Day(), storage.ProxyMaxResetDay)
	newResetDay := 1
	if oldResetDay == 1 {
		newResetDay = 2
	}
	p := createTestProxy(t, store, storage.Proxy{
		Name: "重置日防护", URL: "http://127.0.0.1:18302", API: true, Enabled: true,
		ResetDay: oldResetDay, TrafficLimitBytes: 1 << 40,
	})
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateProxy(ctx, p.ID, storage.ProxyPatch{ResetDay: &newResetDay}); err != nil {
		t.Fatal(err)
	}

	// Simulate an in-flight Flush that still carries the old snapshot (old reset day/period).
	m.mu.Lock()
	m.pending[p.ID] = 4096
	m.mu.Unlock()
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetProxy(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantNewPeriod := storage.ProxyPeriodStart(newResetDay, now)
	if got.ResetDay != newResetDay || got.PeriodStart != wantNewPeriod || got.UsedBytes != 0 {
		t.Fatalf("stale flush corrupted proxy: reset_day=%d period=%q used=%d, want reset_day=%d period=%q used=0",
			got.ResetDay, got.PeriodStart, got.UsedBytes, newResetDay, wantNewPeriod)
	}

	// After Refresh picks up the new reset day, usage is billed normally to the new period.
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.pending[p.ID] = 777
	m.mu.Unlock()
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetProxy(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PeriodStart != wantNewPeriod || got.UsedBytes != 777 {
		t.Fatalf("usage after reset_day change = period %q used %d, want %q and 777", got.PeriodStart, got.UsedBytes, wantNewPeriod)
	}
}
