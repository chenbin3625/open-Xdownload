package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestDispatcherDeliversSignedGenericAndDiscordWebhooks(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var mu sync.Mutex
	var received []struct {
		path  string
		event string
		sig   string
		body  string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, struct {
			path  string
			event string
			sig   string
			body  string
		}{r.URL.Path, r.Header.Get("X-XDownload-Event"), r.Header.Get("X-XDownload-Signature-256"), string(raw)})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	wh1, err := store.CreateWebhook(ctx, storage.Webhook{
		Name: "Generic", Kind: "generic", URL: srv.URL + "/generic", Secret: "topsecret",
		Events: []string{"account.disabled"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	wh2, err := store.CreateWebhook(ctx, storage.Webhook{
		Name: "Discord", Kind: "discord", URL: srv.URL + "/discord",
		Events: []string{"account.disabled"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	disp := NewDispatcher(store)
	disp.SetHTTPClient(srv.Client())
	if err := disp.SendTest(ctx, wh1); err != nil {
		t.Fatalf("SendTest failed: %v", err)
	}
	disp.Emit(Event{Type: "account.disabled", Title: "Cookie 失效", Message: "@alice 已停用", Severity: "error"})
	disp.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 3 {
		t.Fatalf("received %d requests, want 3", len(received))
	}
	if !strings.HasPrefix(received[0].sig, "sha256=") {
		t.Fatalf("missing generic signature: %+v", received[0])
	}
	var gotGeneric, gotDiscord bool
	for _, item := range received[1:] {
		if item.path == "/generic" {
			gotGeneric = true
			if !strings.HasPrefix(item.sig, "sha256=") {
				t.Fatalf("missing generic signature on emit: %+v", item)
			}
		}
		if item.path == "/discord" {
			gotDiscord = true
			var discordBody map[string]any
			if err := json.Unmarshal([]byte(item.body), &discordBody); err != nil || discordBody["embeds"] == nil {
				t.Fatalf("invalid discord payload: %s", item.body)
			}
		}
	}
	if !gotGeneric || !gotDiscord {
		t.Fatalf("expected both generic and discord deliveries, got %+v", received[1:])
	}
	updated, err := store.GetWebhook(ctx, wh2.ID)
	if err != nil || updated.LastStatus != "ok" {
		t.Fatalf("webhook delivery not recorded: %+v err=%v", updated, err)
	}
}

func TestDispatcherConcurrentDeliveryDoesNotStarveFastWebhooks(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "concurrent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	fastDone := make(chan struct{}, 1)
	slowStart := make(chan struct{}, 1)
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseSlow) })
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case slowStart <- struct{}{}:
			default:
			}
			// 阻塞 slow webhook 直到测试确认 fast webhook 已完成（或请求被取消），
			// 避免用绝对耗时阈值判断并发性（高负载/race 下会假阳性）。
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		fastDone <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer release()

	if _, err := store.CreateWebhook(ctx, storage.Webhook{
		Name: "Slow", Kind: "generic", URL: srv.URL + "/slow",
		Events: []string{"job.failed"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateWebhook(ctx, storage.Webhook{
		Name: "Fast", Kind: "generic", URL: srv.URL + "/fast",
		Events: []string{"job.failed"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	disp := NewDispatcher(store)
	defer disp.Close()
	defer release()
	disp.SetHTTPClient(srv.Client())
	disp.Emit(Event{Type: "job.failed", Title: "Failed", Message: "err", Severity: "error"})

	select {
	case <-slowStart:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow webhook to start")
	}
	select {
	case <-fastDone:
	case <-time.After(2 * time.Second):
		t.Fatal("fast webhook starved while slow webhook is still in flight")
	}
	release()
}

func TestSanitizeWebhookErrorAndRedirectDisabled(t *testing.T) {
	ctx := context.Background()
	disp := NewDispatcher(nil)
	defer disp.Close()

	client := disp.httpClient("")
	if client.CheckRedirect == nil || client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatalf("default notify client must disable redirects with http.ErrUseLastResponse")
	}

	// Trigger a real *url.Error containing Basic Auth, path token, and query secrets.
	wh := storage.Webhook{
		ID:   0,
		Name: "Secret",
		Kind: "dingtalk",
		URL:  "http://user:superpass@127.0.0.1:1/bot123456:SECRET_TOKEN/send?access_token=dingsecret&foo=bar",
	}
	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := disp.deliverOne(shortCtx, wh, Event{Type: "test", Title: "t", Message: "m"}, "")
	if err == nil {
		t.Fatal("expected delivery error")
	}
	msg := err.Error()
	for _, secret := range []string{"user", "superpass", "SECRET_TOKEN", "dingsecret", "access_token"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("sanitized webhook error leaked %q: %s", secret, msg)
		}
	}
	if !strings.Contains(msg, "http://127.0.0.1:1") {
		t.Fatalf("expected scheme://host preserved in error, got %s", msg)
	}
}

func TestDeliverOneDoesNotStoreRaw500BodyInLastError(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "raw500.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	secretBody := "TOPSECRET_INTERNAL_BODY bearer=supersecret999 " + strings.Repeat("X", 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, secretBody)
	}))
	defer srv.Close()

	wh, err := store.CreateWebhook(ctx, storage.Webhook{
		Name: "ErrHook", Kind: "generic", URL: srv.URL + "/hook",
		Events: []string{"job.failed"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	disp := NewDispatcher(store)
	defer disp.Close()
	disp.SetHTTPClient(srv.Client())

	err = disp.SendTest(ctx, wh)
	if err == nil {
		t.Fatal("expected HTTP 500 error")
	}
	if err.Error() != "上游返回 HTTP 500" {
		t.Fatalf("err = %q, want %q", err.Error(), "上游返回 HTTP 500")
	}
	updated, err := store.GetWebhook(ctx, wh.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.LastStatus != "failed" || updated.LastError != "上游返回 HTTP 500" {
		t.Fatalf("stored webhook status=%q last_error=%q, want failed / 上游返回 HTTP 500", updated.LastStatus, updated.LastError)
	}
	if strings.Contains(updated.LastError, "TOPSECRET_INTERNAL_BODY") || strings.Contains(updated.LastError, "supersecret999") {
		t.Fatalf("last_error leaked upstream response body: %q", updated.LastError)
	}
}

func TestDeliverOneChecksHTTP200AppErrorsForCNProviders(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "app_err.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cases := []struct {
		name      string
		kind      string
		body      string
		wantFail  bool
		wantError string
	}{
		{
			name:      "dingtalk_errcode_nonzero",
			kind:      "dingtalk",
			body:      `{"errcode":310000,"errmsg":"keywords not in content secret_token_xyz"}`,
			wantFail:  true,
			wantError: "上游业务错误 (code 310000)",
		},
		{
			name:     "dingtalk_errcode_zero",
			kind:     "dingtalk",
			body:     `{"errcode":0,"errmsg":"ok"}`,
			wantFail: false,
		},
		{
			name:      "wecom_errcode_nonzero",
			kind:      "wecom",
			body:      `{"errcode":93000,"errmsg":"invalid webhook url secret_key_abc"}`,
			wantFail:  true,
			wantError: "上游业务错误 (code 93000)",
		},
		{
			name:     "wecom_errcode_zero",
			kind:     "wecom",
			body:     `{"errcode":0,"errmsg":"ok"}`,
			wantFail: false,
		},
		{
			name:      "feishu_v2_code_nonzero",
			kind:      "feishu",
			body:      `{"code":19024,"msg":"Key Words Not Found leaked_detail"}`,
			wantFail:  true,
			wantError: "上游业务错误 (code 19024)",
		},
		{
			name:      "feishu_v1_statuscode_nonzero",
			kind:      "feishu",
			body:      `{"StatusCode":19021,"StatusMessage":"sign match fail leaked_detail"}`,
			wantFail:  true,
			wantError: "上游业务错误 (code 19021)",
		},
		{
			name:     "feishu_ok",
			kind:     "feishu",
			body:     `{"code":0,"StatusCode":0,"StatusMessage":"success"}`,
			wantFail: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			wh, err := store.CreateWebhook(ctx, storage.Webhook{
				Name: tc.name, Kind: tc.kind, URL: srv.URL + "/send",
				Events: []string{"job.failed"}, Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			disp := NewDispatcher(store)
			defer disp.Close()
			disp.SetHTTPClient(srv.Client())

			err = disp.SendTest(ctx, wh)
			updated, getErr := store.GetWebhook(ctx, wh.ID)
			if getErr != nil {
				t.Fatal(getErr)
			}
			if tc.wantFail {
				if err == nil {
					t.Fatalf("expected failure for %s, got nil", tc.name)
				}
				if err.Error() != tc.wantError {
					t.Fatalf("err = %q, want %q", err.Error(), tc.wantError)
				}
				if updated.LastStatus != "failed" || updated.LastError != tc.wantError {
					t.Fatalf("stored status=%q last_error=%q, want failed / %q", updated.LastStatus, updated.LastError, tc.wantError)
				}
				for _, leaked := range []string{"secret_token_xyz", "secret_key_abc", "leaked_detail"} {
					if strings.Contains(updated.LastError, leaked) {
						t.Fatalf("last_error leaked provider detail %q: %q", leaked, updated.LastError)
					}
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error for %s: %v", tc.name, err)
				}
				if updated.LastStatus != "ok" || updated.LastError != "" {
					t.Fatalf("stored status=%q last_error=%q, want ok / empty", updated.LastStatus, updated.LastError)
				}
			}
		})
	}
}

func TestWebhookProxyQuotaFallbackToDirectDelivery(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "proxy_fallback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const deadProxy = "http://127.0.0.1:1"
	cfg, err := store.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProxyURL = deadProxy
	if _, err := store.UpdateConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	wh, err := store.CreateWebhook(ctx, storage.Webhook{
		Name: "DirectFallback", Kind: "generic", URL: srv.URL + "/alert",
		Events: []string{"account.disabled"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	httpx.SetProxyGate(func(proxyURL string) error {
		if proxyURL == deadProxy {
			return httpx.ErrProxyQuotaExceeded
		}
		return nil
	})
	t.Cleanup(func() { httpx.SetProxyGate(nil) })

	// Intentionally do NOT call SetHTTPClient so Dispatcher uses httpx.Client with resolved proxyURL.
	disp := NewDispatcher(store)
	if err := disp.SendTest(ctx, wh); err != nil {
		disp.Close()
		t.Fatalf("SendTest should fall back to direct delivery when proxy exceeds quota: %v", err)
	}
	disp.Emit(Event{Type: "account.disabled", Title: "Quota", Message: "proxy quota exceeded", Severity: "warning"})
	disp.Close()

	if hits.Load() != 2 {
		t.Fatalf("direct fallback hits = %d, want 2 (SendTest + Emit)", hits.Load())
	}
	updated, err := store.GetWebhook(ctx, wh.ID)
	if err != nil || updated.LastStatus != "ok" {
		t.Fatalf("webhook delivery not ok: %+v err=%v", updated, err)
	}
}

func TestSanitizeWebhookErrorNestedURLErrorsAndIMDSBlock(t *testing.T) {
	innerErr := &url.Error{
		Op:  "CONNECT",
		URL: "http://proxyuser:proxypass@proxy.internal:8080/tunnel?access_token=proxytok",
		Err: errors.New("failed https://bot:secret@api.example/bot123:TOK?key=abc authorization: bearer superjwt"),
	}
	outerErr := &url.Error{
		Op:  "Post",
		URL: "https://whuser:whpass@hooks.example/bot999:SECRET?sign=mysig&token=mytok",
		Err: innerErr,
	}
	got := sanitizeWebhookError(outerErr)
	for _, secret := range []string{"proxyuser", "proxypass", "proxytok", "whuser", "whpass", "SECRET", "mysig", "mytok", "bot123:TOK", "superjwt", "api.example"} {
		if strings.Contains(got, secret) {
			t.Fatalf("sanitizeWebhookError leaked %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, "https://hooks.example") || !strings.Contains(got, "http://proxy.internal:8080") {
		t.Fatalf("expected sanitized scheme://host preserved, got %q", got)
	}

	disp := NewDispatcher(nil)
	defer disp.Close()
	for _, blockedURL := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://0.1.2.3/hook",
	} {
		err := disp.deliverOne(context.Background(), storage.Webhook{Name: "IMDS", Kind: "generic", URL: blockedURL}, Event{Type: "test"}, "")
		if err == nil {
			t.Fatalf("deliverOne(%q) succeeded, want SSRF block error", blockedURL)
		}
	}
}
