package httpx

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// waitForTraffic 等待收发计数都落账：meteredConn 在读写返回后才累加计数，而
// HTTP/1.1 的写循环与读循环是并发 goroutine，响应读完时 TX 可能尚未加完。
func waitForTraffic(proxyURL string, wantRX int64) (int64, int64) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		rx, tx := PeekTraffic(proxyURL)
		if (tx > 0 && rx >= wantRX) || time.Now().After(deadline) {
			return rx, tx
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTransportMetersProxyTraffic(t *testing.T) {
	const payload = "hello-proxy-traffic-payload"
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, payload)
	}))
	defer proxyServer.Close()

	proxyURL := proxyServer.URL
	// 清掉可能的历史计数。
	TakeTraffic()

	client := Client(proxyURL, 3*time.Second)
	resp, err := client.Get("http://example.invalid/resource")
	if err != nil {
		t.Fatalf("request through proxy: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != payload {
		t.Fatalf("body = %q, err = %v", body, err)
	}
	rx, tx := waitForTraffic(proxyURL, int64(len(payload)))
	if tx <= 0 {
		t.Fatalf("tx bytes = %d, want > 0", tx)
	}
	if rx < int64(len(payload)) {
		t.Fatalf("rx bytes = %d, want >= %d", rx, len(payload))
	}
	taken := TakeTraffic()
	traffic := taken[proxyURL]
	if traffic.RX != rx || traffic.TX != tx {
		t.Fatalf("TakeTraffic = %+v, want rx=%d tx=%d", traffic, rx, tx)
	}
	// 取走后清零；未登记的代理没有流量。
	if rx2, tx2 := PeekTraffic(proxyURL); rx2 != 0 || tx2 != 0 {
		t.Fatalf("after take = (%d, %d), want 0", rx2, tx2)
	}
	if _, ok := taken["http://never-used.invalid:1"]; ok {
		t.Fatalf("unexpected traffic entry")
	}
}

func TestProxyGateBlocksDialAndRequest(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer proxyServer.Close()
	proxyURL := proxyServer.URL

	var blocked atomic.Bool
	gateErr := errors.New("gate says no")
	SetProxyGate(func(url string) error {
		if url == proxyURL && blocked.Load() {
			return gateErr
		}
		return nil
	})
	defer SetProxyGate(nil)

	if err := CheckProxy(proxyURL); err != nil {
		t.Fatalf("gate should allow initially: %v", err)
	}
	if err := CheckProxy(""); err != nil {
		t.Fatalf("empty proxy should always pass: %v", err)
	}

	// 先建立 keep-alive 连接。
	client := Client(proxyURL, 3*time.Second)
	resp, err := client.Get("http://example.invalid/a")
	if err != nil {
		t.Fatalf("initial request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	// 闸门关闭后：CheckProxy 与复用连接的后续请求都必须失败。
	blocked.Store(true)
	if err := CheckProxy(proxyURL); !errors.Is(err, gateErr) {
		t.Fatalf("CheckProxy = %v, want gate error", err)
	}
	if _, err := client.Get("http://example.invalid/b"); !errors.Is(err, gateErr) {
		t.Fatalf("request after block = %v, want gate error", err)
	}
	// 没有空闲连接可复用的新连接池（Clone 保留拨号函数、不复用旧连接）在拨号层被拦截。
	fresh := TransportMust(t, proxyURL).Clone()
	if _, err := (&http.Client{Timeout: 3 * time.Second, Transport: fresh}).Get("http://example.invalid/c"); !errors.Is(err, gateErr) {
		t.Fatalf("dial after block = %v, want gate error", err)
	}
	// GuardProxy 包装任意 RoundTripper 同样拦截。
	wrapped := GuardProxy(proxyURL, http.DefaultTransport)
	if _, err := (&http.Client{Timeout: 3 * time.Second, Transport: wrapped}).Get("http://example.invalid/d"); !errors.Is(err, gateErr) {
		t.Fatalf("GuardProxy request = %v, want gate error", err)
	}
	// 不相关代理不受影响。
	if err := CheckProxy("http://other.invalid:1"); err != nil {
		t.Fatalf("unrelated proxy = %v", err)
	}
}

func TransportMust(t *testing.T, proxyURL string) *http.Transport {
	t.Helper()
	transport, err := Transport(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	return transport
}

func TestCheckProxyWithNoGate(t *testing.T) {
	SetProxyGate(nil)
	if err := CheckProxy("http://127.0.0.1:7890"); err != nil {
		t.Fatalf("CheckProxy without gate = %v", err)
	}
}

func TestClonedTransportMetersTrafficAfterPruneProxies(t *testing.T) {
	const payload = "post-prune-cloned-transport-payload"
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, payload)
	}))
	defer proxyServer.Close()

	proxyURL := proxyServer.URL
	TakeTraffic()
	t.Cleanup(func() { PruneProxies(nil) })

	// Clone a transport (like xscrape/xclient) before PruneProxies clears trafficCounters.
	cloned := TransportMust(t, proxyURL).Clone()
	cloned.DisableKeepAlives = true
	client := &http.Client{Timeout: 3 * time.Second, Transport: cloned}

	resp, err := client.Get("http://example.invalid/before-prune")
	if err != nil {
		t.Fatalf("request before prune: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	waitForTraffic(proxyURL, int64(len(payload)))
	if taken := TakeTraffic()[proxyURL]; taken.RX < int64(len(payload)) || taken.TX <= 0 {
		t.Fatalf("before prune traffic = %+v, want RX>=%d TX>0", taken, len(payload))
	}

	// Prune deletes the counter from trafficCounters. The cloned transport must dynamically
	// look up trafficCounterFor(proxyURL) on the next dial instead of writing to an orphaned counter.
	PruneProxies(nil)

	resp, err = client.Get("http://example.invalid/after-prune")
	if err != nil {
		t.Fatalf("request after prune: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	rx, tx := waitForTraffic(proxyURL, int64(len(payload)))
	if rx < int64(len(payload)) || tx <= 0 {
		t.Fatalf("after prune PeekTraffic = (rx=%d, tx=%d), want rx>=%d tx>0", rx, tx, len(payload))
	}
	taken := TakeTraffic()[proxyURL]
	if taken.RX != rx || taken.TX != tx {
		t.Fatalf("after prune TakeTraffic = %+v, want rx=%d tx=%d", taken, rx, tx)
	}
}
