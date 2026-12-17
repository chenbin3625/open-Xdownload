package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

type fakeProxyPool struct {
	apiURL   string
	mediaURL string
	apiErr   error
	mediaErr error
}

func (f *fakeProxyPool) Select(purpose proxy.Purpose) (string, error) {
	if purpose == proxy.PurposeAPI {
		return f.apiURL, f.apiErr
	}
	return f.mediaURL, f.mediaErr
}

func (f *fakeProxyPool) SelectMedia() (string, error) { return f.mediaURL, f.mediaErr }

func TestDownloadMediaBalancesVideosWhenPostersAlsoUseProxyPool(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	ctx := context.Background()
	root := t.TempDir()
	store, err := storage.Open(filepath.Join(t.TempDir(), "media-proxies.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	useLegacyStorage(t, store)
	job, err := store.CreateJob(ctx, storage.JobKindList, "list-1", "list")
	if err != nil {
		t.Fatal(err)
	}
	var videos, posters [2]atomic.Int32
	for i := range videos {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Host {
			case "video.twimg.com":
				videos[i].Add(1)
				w.Header().Set("Content-Type", "video/mp4")
			case "pbs.twimg.com":
				posters[i].Add(1)
				w.Header().Set("Content-Type", "image/jpeg")
			default:
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprint(w, r.URL.Path)
		}))
		t.Cleanup(server.Close)
		if _, err := store.CreateProxy(ctx, storage.Proxy{URL: server.URL, Enabled: true, Media: true, IsDefault: i == 0}); err != nil {
			t.Fatal(err)
		}
	}
	pool := proxy.NewManager(store)
	if err := pool.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	manager.SetProxyPool(pool)
	cfg := config.AppConfig{DownloadDir: root, MaxFilenameLength: config.DefaultMaxFilenameLength}
	for i := 1; i <= 4; i++ {
		video := fmt.Sprintf("http://video.twimg.com/ext_tw_video/%d/pu/vid/1280x720/video.mp4", i)
		poster := fmt.Sprintf("http://pbs.twimg.com/media/poster-%d.jpg", i)
		if _, err := manager.downloadMedia(ctx, ctx, job, cfg, video, fmt.Sprint(i), root, "video", false, time.Time{}, poster); err != nil {
			t.Fatal(err)
		}
	}
	for i := range videos {
		if videos[i].Load() != 2 || posters[i].Load() != 2 {
			t.Errorf("proxy %d received %d videos and %d posters, want two each", i, videos[i].Load(), posters[i].Load())
		}
	}
}

func TestManagerProxySelectionHelpers(t *testing.T) {
	cfg := config.AppConfig{ProxyURL: "http://cfg-proxy:7890"}

	// 未注入代理池：回退配置里的全局代理。
	m := &Manager{}
	if url, err := m.selectMediaProxy(cfg, true); err != nil || url != cfg.ProxyURL {
		t.Fatalf("fallback media = %q, %v", url, err)
	}
	if resolved, err := m.resolveAPIProxy(cfg); err != nil || resolved.ProxyURL != cfg.ProxyURL {
		t.Fatalf("fallback api = %+v, %v", resolved, err)
	}

	// 注入代理池：媒体与 API 分别按用途选路。
	pool := &fakeProxyPool{apiURL: "http://api-proxy:1", mediaURL: "http://media-proxy:2"}
	m.SetProxyPool(pool)
	if url, err := m.selectMediaProxy(cfg, true); err != nil || url != "http://media-proxy:2" {
		t.Fatalf("pool media = %q, %v", url, err)
	}
	resolved, err := m.resolveAPIProxy(cfg)
	if err != nil || resolved.ProxyURL != "http://api-proxy:1" {
		t.Fatalf("pool api = %+v, %v", resolved, err)
	}
	// 原始 cfg 不被就地修改。
	if cfg.ProxyURL != "http://cfg-proxy:7890" {
		t.Fatalf("cfg mutated: %q", cfg.ProxyURL)
	}

	// 池返回错误：原样上抛（没有可用代理/默认代理超限）。
	noProxy := &proxy.NoAvailableProxyError{Purpose: proxy.PurposeMedia}
	pool.mediaErr = noProxy
	if _, err := m.selectMediaProxy(cfg, true); !errors.Is(err, proxy.ErrNoAvailableProxy) {
		t.Fatalf("media error = %v", err)
	}
	quotaErr := &proxy.UnavailableError{ProxyID: 1, ProxyName: "主代理", Reason: "流量已达上限", Quota: true}
	pool.apiErr = quotaErr
	if _, err := m.resolveAPIProxy(cfg); !errors.Is(err, httpx.ErrProxyQuotaExceeded) {
		t.Fatalf("api error = %v", err)
	}
}

func TestXSourceResolvesAPIProxyThroughPool(t *testing.T) {
	pool := &fakeProxyPool{apiURL: "http://api-from-pool:3128"}
	m := NewManager(nil, nil, nil)
	m.SetProxyPool(pool)
	var captured config.AppConfig
	m.SetXSourceFactory(func(ctx context.Context, cfg config.AppConfig) (xapi.Source, error) {
		captured = cfg
		return nil, errors.New("factory-stop")
	})
	if _, err := m.XSource(context.Background(), config.AppConfig{ProxyURL: "http://stale:1"}); err == nil || !strings.Contains(err.Error(), "factory-stop") {
		t.Fatalf("XSource err = %v", err)
	}
	if captured.ProxyURL != "http://api-from-pool:3128" {
		t.Fatalf("factory cfg proxy = %q, want pool api proxy", captured.ProxyURL)
	}

	// 池报错（默认代理超限）时不调用工厂，直接返回明确错误。
	pool.apiErr = &proxy.UnavailableError{ProxyID: 1, ProxyName: "主代理", Reason: "流量已达上限", Quota: true}
	m.InvalidateXSource()
	if _, err := m.XSource(context.Background(), config.AppConfig{}); !errors.Is(err, httpx.ErrProxyQuotaExceeded) {
		t.Fatalf("XSource pool error = %v", err)
	}
	if _, err := m.NewXSource(context.Background(), config.AppConfig{}); !errors.Is(err, httpx.ErrProxyQuotaExceeded) {
		t.Fatalf("NewXSource pool error = %v", err)
	}
}

func TestIsProxyFatalError(t *testing.T) {
	if isFatalMediaError(errors.New("ordinary failure")) {
		t.Fatal("ordinary error should not be fatal")
	}
	if !isProxyFatalError(&proxy.NoAvailableProxyError{Purpose: proxy.PurposeMedia}) {
		t.Fatal("NoAvailableProxyError should be proxy fatal")
	}
	if !isProxyFatalError(&proxy.UnavailableError{ProxyID: 1, Quota: true}) {
		t.Fatal("quota error should be proxy fatal")
	}
	if !isProxyFatalError(&proxy.UnavailableError{ProxyID: 1, Reason: "已停用"}) {
		t.Fatal("disabled proxy error should be proxy fatal")
	}
	if !isFatalMediaError(&proxy.NoAvailableProxyError{Purpose: proxy.PurposeMedia}) {
		t.Fatal("NoAvailableProxyError should be media fatal")
	}
	// 包装后仍可识别（fmt.Errorf %w）。
	wrapped := &proxy.NoAvailableProxyError{Purpose: proxy.PurposeMedia}
	if !isProxyFatalError(errors.Join(errors.New("outer"), wrapped)) {
		t.Fatal("joined error should be recognized")
	}
}

type roundRobinFakeProxyPool struct {
	urls []string
	idx  atomic.Uint64
}

func (f *roundRobinFakeProxyPool) Select(purpose proxy.Purpose) (string, error) {
	return f.SelectMedia()
}

func (f *roundRobinFakeProxyPool) SelectMedia() (string, error) {
	if len(f.urls) == 0 {
		return "", &proxy.NoAvailableProxyError{Purpose: proxy.PurposeMedia}
	}
	i := (f.idx.Add(1) - 1) % uint64(len(f.urls))
	return f.urls[i], nil
}

func TestRunWithMediaProxyFailoverSwitchesOnQuotaExceeded(t *testing.T) {
	pool := &roundRobinFakeProxyPool{urls: []string{"http://proxy-a:1", "http://proxy-b:2"}}
	m := &Manager{}
	m.SetProxyPool(pool)

	var seen []string
	res, err := m.runWithMediaProxyFailover(config.AppConfig{}, func(proxyURL string) (downloader.Result, error) {
		seen = append(seen, proxyURL)
		if proxyURL == "http://proxy-a:1" {
			return downloader.Result{}, &proxy.UnavailableError{ProxyID: 1, ProxyName: "A", Quota: true}
		}
		return downloader.Result{Path: "/tmp/ok.jpg", Bytes: 42}, nil
	})
	if err != nil {
		t.Fatalf("expected failover to succeed, got err=%v", err)
	}
	if res.Path != "/tmp/ok.jpg" || res.Bytes != 42 {
		t.Fatalf("unexpected result = %+v", res)
	}
	if len(seen) != 2 || seen[0] != "http://proxy-a:1" || seen[1] != "http://proxy-b:2" {
		t.Fatalf("seen proxies = %v, want [proxy-a proxy-b]", seen)
	}

	// 所有代理都超限时，返回明确错误且不无限循环。
	seen = nil
	_, err = m.runWithMediaProxyFailover(config.AppConfig{}, func(proxyURL string) (downloader.Result, error) {
		seen = append(seen, proxyURL)
		return downloader.Result{}, &proxy.UnavailableError{ProxyID: 1, ProxyName: proxyURL, Quota: true}
	})
	if !errors.Is(err, httpx.ErrProxyQuotaExceeded) {
		t.Fatalf("expected quota exceeded error when all proxies fail, got %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("expected each proxy tried once, seen = %v", seen)
	}
}

type testTimeoutError struct{}

func (testTimeoutError) Error() string   { return "i/o timeout" }
func (testTimeoutError) Timeout() bool   { return true }
func (testTimeoutError) Temporary() bool { return true }

func newProxyRotationTestManager(t *testing.T, urls ...string) *Manager {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "proxy-rotation.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, rawURL := range urls {
		if _, err := store.CreateProxy(ctx, storage.Proxy{URL: rawURL, Enabled: true, Media: true}); err != nil {
			t.Fatal(err)
		}
	}
	pool := proxy.NewManager(store)
	if err := pool.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	manager.SetProxyPool(pool)
	return manager
}

func TestRunWithMediaProxyFailoverSwitchesOnNonBanErrors(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	proxyA := "http://127.0.0.1:19101"
	proxyB := "http://127.0.0.1:19102"
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{name: "timeout", failure: &url.Error{Op: "Get", URL: "https://video.twimg.com/v.mp4", Err: testTimeoutError{}}},
		{name: "context deadline", failure: context.DeadlineExceeded},
		{name: "cdn 503", failure: &downloader.HTTPStatusError{StatusCode: http.StatusServiceUnavailable}},
		{name: "cdn 429", failure: &downloader.HTTPStatusError{StatusCode: http.StatusTooManyRequests}},
		{name: "connection reset", failure: &url.Error{Op: "Get", URL: "https://video.twimg.com/v.mp4", Err: errors.New("read tcp: connection reset by peer")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newProxyRotationTestManager(t, proxyA, proxyB)
			var seen []string
			result, err := m.runWithMediaProxyFailover(config.AppConfig{}, func(proxyURL string) (downloader.Result, error) {
				seen = append(seen, proxyURL)
				if len(seen) == 1 {
					return downloader.Result{}, tc.failure
				}
				return downloader.Result{Path: "/tmp/ok.jpg", Bytes: 42}, nil
			})
			if err != nil {
				t.Fatalf("expected failover to succeed, got err=%v", err)
			}
			if result.Path != "/tmp/ok.jpg" || result.Bytes != 42 {
				t.Fatalf("unexpected result = %+v", result)
			}
			if len(seen) != 2 {
				t.Fatalf("seen proxies = %v, want two attempts", seen)
			}
			if seen[0] != proxyA || seen[1] != proxyB {
				t.Fatalf("seen proxies = %v, want [%s %s]", seen, proxyA, proxyB)
			}
		})
	}
}

func TestRunWithMediaProxyFailoverKeepsBanAndPermanentErrors(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	proxyA := "http://127.0.0.1:19201"
	proxyB := "http://127.0.0.1:19202"
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{name: "forbidden ban", failure: &downloader.HTTPStatusError{StatusCode: http.StatusForbidden, Payload: "expired"}},
		{name: "dmca", failure: &downloader.HTTPStatusError{StatusCode: http.StatusForbidden, Payload: "DMCA"}},
		{name: "not found", failure: &downloader.HTTPStatusError{StatusCode: http.StatusNotFound}},
		{name: "unknown media type", failure: downloader.ErrUnknownMediaType},
		{name: "body too large", failure: httpx.ErrBodyTooLarge},
		{name: "policy rejection", failure: errors.New("拒绝非 twimg.com 媒体 URL: example.com")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newProxyRotationTestManager(t, proxyA, proxyB)
			var seen []string
			_, err := m.runWithMediaProxyFailover(config.AppConfig{}, func(proxyURL string) (downloader.Result, error) {
				seen = append(seen, proxyURL)
				return downloader.Result{}, tc.failure
			})
			if !errors.Is(err, tc.failure) {
				t.Fatalf("err = %v, want %v", err, tc.failure)
			}
			if len(seen) != 1 || seen[0] != proxyA {
				t.Fatalf("seen proxies = %v, want only first proxy %s", seen, proxyA)
			}
		})
	}
}

func TestRunWithMediaProxyFailoverTriesEachProxyOnceOnTimeout(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_PROXY_URL", "")
	proxyA := "http://127.0.0.1:19301"
	proxyB := "http://127.0.0.1:19302"
	m := newProxyRotationTestManager(t, proxyA, proxyB)
	timeoutErr := &url.Error{Op: "Get", URL: "https://video.twimg.com/v.mp4", Err: testTimeoutError{}}
	var seen []string
	_, err := m.runWithMediaProxyFailover(config.AppConfig{}, func(proxyURL string) (downloader.Result, error) {
		seen = append(seen, proxyURL)
		return downloader.Result{}, timeoutErr
	})
	if !errors.Is(err, timeoutErr) {
		t.Fatalf("err = %v, want original timeout error", err)
	}
	if isProxyFatalError(err) {
		t.Fatalf("repeated timeout must not be reported as fatal proxy error: %v", err)
	}
	if len(seen) != 2 || seen[0] == seen[1] {
		t.Fatalf("seen proxies = %v, want each proxy tried once", seen)
	}
}
