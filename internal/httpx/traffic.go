package httpx

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

// 代理不可用的哨兵错误。internal/proxy 通过 ProxyGate 返回包装了这些哨兵错误的错误值，
// 调用方用 errors.Is 判断，不需要反向依赖 internal/proxy。
var (
	// ErrProxyQuotaExceeded 表示代理当前计费周期的流量已达上限。
	ErrProxyQuotaExceeded = errors.New("代理流量已达上限")
	// ErrProxyDisabled 表示代理已被停用。
	ErrProxyDisabled = errors.New("代理已停用")
)

// Traffic 记录某个代理地址在两次 TakeTraffic 之间收发的字节数。
type Traffic struct {
	RX int64
	TX int64
}

// Total 返回收发字节总数。
func (t Traffic) Total() int64 { return t.RX + t.TX }

type trafficCounter struct {
	rx atomic.Int64
	tx atomic.Int64
}

var trafficCounters sync.Map // map[string]*trafficCounter

func trafficCounterFor(proxyURL string) *trafficCounter {
	if counter, ok := trafficCounters.Load(proxyURL); ok {
		return counter.(*trafficCounter)
	}
	counter := &trafficCounter{}
	actual, _ := trafficCounters.LoadOrStore(proxyURL, counter)
	return actual.(*trafficCounter)
}

// PeekTraffic 返回 proxyURL 自上次 TakeTraffic 以来尚未取走的收发字节数（不清零）。
func PeekTraffic(proxyURL string) (rx, tx int64) {
	value, ok := trafficCounters.Load(strings.TrimSpace(proxyURL))
	if !ok {
		return 0, 0
	}
	counter := value.(*trafficCounter)
	return counter.rx.Load(), counter.tx.Load()
}

// TakeTraffic 取走所有代理自上次取走以来累计的收发字节数并清零。
func TakeTraffic() map[string]Traffic {
	result := map[string]Traffic{}
	trafficCounters.Range(func(key, value any) bool {
		counter := value.(*trafficCounter)
		rx := counter.rx.Swap(0)
		tx := counter.tx.Swap(0)
		if rx != 0 || tx != 0 {
			result[key.(string)] = Traffic{RX: rx, TX: tx}
		}
		return true
	})
	return result
}

// PruneProxies 删除不再处于 activeURLs 集合中的代理流量计数器与缓存 Transport（关闭空闲连接）。
func PruneProxies(activeURLs []string) {
	active := make(map[string]struct{}, len(activeURLs))
	for _, raw := range activeURLs {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			active[trimmed] = struct{}{}
		}
	}
	trafficCounters.Range(func(key, _ any) bool {
		raw, ok := key.(string)
		if !ok {
			return true
		}
		if _, keep := active[raw]; !keep {
			trafficCounters.Delete(key)
		}
		return true
	})
	pruneTransports(active)
	runProxyPruneHooks(active)
}

var proxyPruneHooks = struct {
	sync.Mutex
	next  uint64
	hooks map[uint64]func(active map[string]struct{})
}{}

// RegisterProxyPruneHook 注册代理剪枝回调，返回取消注册函数。
// PruneProxies 删除计数器与共享 Transport 后调用回调；active 是仍保留的代理 URL 集合，
// 回调只应读取，不能修改。
func RegisterProxyPruneHook(fn func(active map[string]struct{})) func() {
	if fn == nil {
		return func() {}
	}
	proxyPruneHooks.Lock()
	if proxyPruneHooks.hooks == nil {
		proxyPruneHooks.hooks = map[uint64]func(active map[string]struct{}){}
	}
	proxyPruneHooks.next++
	id := proxyPruneHooks.next
	proxyPruneHooks.hooks[id] = fn
	proxyPruneHooks.Unlock()
	return func() {
		proxyPruneHooks.Lock()
		delete(proxyPruneHooks.hooks, id)
		proxyPruneHooks.Unlock()
	}
}

func runProxyPruneHooks(active map[string]struct{}) {
	proxyPruneHooks.Lock()
	hooks := make([]func(active map[string]struct{}), 0, len(proxyPruneHooks.hooks))
	for _, fn := range proxyPruneHooks.hooks {
		hooks = append(hooks, fn)
	}
	proxyPruneHooks.Unlock()
	for _, fn := range hooks {
		fn(active)
	}
}

// meteredConn 把经代理连接上收发的字节数计入 trafficCounter。计数发生在拨号层：
// http.Transport 的 DialContext 拨的是代理地址，HTTP 代理的 CONNECT 隧道与 SOCKS5
// 流量都经过这条连接，统计到的就是实际经过代理的字节（含 TLS 开销）。
type meteredConn struct {
	net.Conn
	counter *trafficCounter
}

func (c *meteredConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.counter.rx.Add(int64(n))
	}
	return n, err
}

func (c *meteredConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.counter.tx.Add(int64(n))
	}
	return n, err
}

var (
	proxyGateMu sync.RWMutex
	proxyGate   func(proxyURL string) error
)

// SetProxyGate 注册拨号前的代理闸门：返回非 nil 错误时拒绝经该代理建立新连接。
// 传入 nil 取消闸门。由 internal/proxy 在启动时设置，未设置时所有代理均可拨号。
func SetProxyGate(gate func(proxyURL string) error) {
	proxyGateMu.Lock()
	proxyGate = gate
	proxyGateMu.Unlock()
}

// CheckProxy 询问闸门 proxyURL 当前是否可用。空代理（直连）恒为 nil。
func CheckProxy(proxyURL string) error {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return nil
	}
	proxyGateMu.RLock()
	gate := proxyGate
	proxyGateMu.RUnlock()
	if gate == nil {
		return nil
	}
	return gate(proxyURL)
}

// meteredDialContext 返回带代理闸门与流量计数的拨号函数。
func meteredDialContext(proxyURL string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if err := CheckProxy(proxyURL); err != nil {
			return nil, err
		}
		conn, err := guardDialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &meteredConn{Conn: conn, counter: trafficCounterFor(proxyURL)}, nil
	}
}

// GuardProxy 给任意 RoundTripper 套上代理闸门：每次请求前检查代理是否可用。
// 拨号层的闸门只能拦住新建连接，keep-alive 复用连接不会再次拨号，因此在请求入口
// 再检查一次，保证代理停用/超限后后续请求立即明确失败。
func GuardProxy(proxyURL string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return base
	}
	return proxyGatedRoundTripper{base: base, proxyURL: proxyURL}
}

type proxyGatedRoundTripper struct {
	base     http.RoundTripper
	proxyURL string
}

func (t proxyGatedRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := CheckProxy(t.proxyURL); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(request)
}

// Unwrap 返回被包装的 RoundTripper（便于测试或调用方取回底层 Transport）。
func (t proxyGatedRoundTripper) Unwrap() http.RoundTripper { return t.base }
