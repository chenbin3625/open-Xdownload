package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/httpapi"
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// 确认 ReadTimeout 不会掐断长连接流式响应（SSE）。
func TestReadTimeoutDoesNotKillStreamingResponse(t *testing.T) {
	const ticks = 4
	const tickInterval = 110 * time.Millisecond

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("ResponseWriter 不支持 Flush")
			return
		}
		for i := 0; i < ticks; i++ {
			if i > 0 {
				time.Sleep(tickInterval)
			}
			fmt.Fprintf(w, "data: tick-%d\n\n", i)
			flusher.Flush()
		}
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := newHTTPServer(listener.Addr().String(), handler)
	if server.ReadTimeout <= 0 {
		t.Fatal("本测试的前提是 ReadTimeout 已设置")
	}
	if server.WriteTimeout != 0 {
		t.Fatalf("流式响应依赖未设置 WriteTimeout，当前为 %v", server.WriteTimeout)
	}
	// 缩短 ReadTimeout 至 100ms 并持续流式输出 >300ms，避免测试因默认 60s 超时而形同虚设。
	server.ReadTimeout = 100 * time.Millisecond
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})

	started := time.Now()
	response, err := http.Get("http://" + listener.Addr().String() + "/api/events")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer response.Body.Close()

	reader := bufio.NewReader(response.Body)
	for i := 0; i < ticks; i++ {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("第 %d 条事件读取失败（流被提前关闭？）: %v", i, err)
		}
		want := fmt.Sprintf("data: tick-%d\n", i)
		if line != want {
			t.Fatalf("got %q, want %q", line, want)
		}
		if _, err := reader.ReadString('\n'); err != nil {
			t.Fatalf("读取空行失败: %v", err)
		}
	}
	if elapsed := time.Since(started); elapsed < 300*time.Millisecond {
		t.Fatalf("流式输出耗时 %v 短于 300ms，未充分覆盖 ReadTimeout=%v", elapsed, server.ReadTimeout)
	}
}

func TestWebAppSecurityHeaders(t *testing.T) {
	recorder := httptest.NewRecorder()
	setWebAppSecurityHeaders(recorder)
	header := recorder.Header()

	for key, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"X-Frame-Options":        "DENY",
	} {
		if got := header.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	csp := header.Get("Content-Security-Policy")
	// antd 的 CSS-in-JS 必须能注入 <style>；未使用的 Google Fonts 不应出现在 CSP 中。
	for _, required := range []string{
		"default-src 'self'",
		"script-src 'self'",
		"'unsafe-inline'",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, required) {
			t.Errorf("CSP 缺少 %q: %s", required, csp)
		}
	}
	for _, forbidden := range []string{
		"https://fonts.googleapis.com",
		"https://fonts.gstatic.com",
	} {
		if strings.Contains(csp, forbidden) {
			t.Errorf("CSP 不应包含未使用的 %q: %s", forbidden, csp)
		}
	}
	// 可执行脚本不得放开 unsafe-inline / unsafe-eval。
	scriptDirective := ""
	for _, part := range strings.Split(csp, ";") {
		if strings.Contains(part, "script-src") {
			scriptDirective = part
		}
	}
	if strings.Contains(scriptDirective, "unsafe-inline") || strings.Contains(scriptDirective, "unsafe-eval") {
		t.Errorf("script-src 不应放开 unsafe-*: %s", scriptDirective)
	}
}

// 浏览器开着页面（/api/events 长连接）时，Shutdown 必须很快返回，而不是等满超时。
func TestShutdownDoesNotWaitForOpenEventStream(t *testing.T) {
	eventBus := jobs.NewEventBus()
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	api := httpapi.NewServer(store, nil, nil, eventBus)
	handler := api.Routes()
	setup := httptest.NewRequest("POST", "/api/auth/setup", strings.NewReader(`{"username":"owner","password":"initial-password"}`))
	setup.Header.Set("Content-Type", "application/json")
	created := httptest.NewRecorder()
	handler.ServeHTTP(created, setup)
	if created.Code != http.StatusCreated {
		t.Fatalf("setup: %d %s", created.Code, created.Body.String())
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := newHTTPServer(listener.Addr().String(), handler)
	server.RegisterOnShutdown(eventBus.CloseAll)
	go func() { _ = server.Serve(listener) }()

	request, err := http.NewRequest("GET", "http://"+listener.Addr().String()+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(created.Result().Cookies()[0])
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer response.Body.Close()
	if line, err := bufio.NewReader(response.Body).ReadString('\n'); err != nil || !strings.HasPrefix(line, ": connected") {
		t.Fatalf("event stream not established: %q %v", line, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := time.Now()
	if err := server.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v (blocked %v on the open event stream)", err, time.Since(started))
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("shutdown took %v with an open event stream", elapsed)
	}
}
