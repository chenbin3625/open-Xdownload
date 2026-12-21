package httpapi

import (
	"crypto/sha256"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestSessionCacheGenerationPreventsLogoutResurrection(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := NewServer(db, nil, nil, nil)
	handler := server.Routes()
	setup := authRequest(handler, http.MethodPost, "/api/auth/setup", `{"username":"owner","password":"initial-password"}`, "")
	if setup.Code != http.StatusCreated {
		t.Fatalf("setup: %d %s", setup.Code, setup.Body.String())
	}
	token := responseToken(t, setup)
	tokenHash := sha256.Sum256([]byte(token))

	// 只读复检（SSE 心跳路径）不得把结果写入会话缓存。
	server.invalidateSessionCache()
	req := httptest.NewRequest(http.MethodGet, "http://downloads.example/api/rss/tweets", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	account, err := server.requestAccountReadOnly(req)
	if err != nil || account == nil {
		t.Fatalf("requestAccountReadOnly = %v, %v", account, err)
	}
	if server.isCachedSessionValid(tokenHash, time.Now()) {
		t.Fatal("read-only session recheck must not populate session cache")
	}

	// 模拟注销前开始的复检在注销后才完成并尝试回填缓存：代数已递增必须丢弃。
	staleGen := server.sessionCacheGeneration()
	logout := authRequest(handler, http.MethodPost, "/api/auth/logout", "", token)
	if logout.Code != http.StatusOK {
		t.Fatalf("logout: %d %s", logout.Code, logout.Body.String())
	}
	server.cacheValidSessionForGen(tokenHash, time.Now(), staleGen)
	if server.isCachedSessionValid(tokenHash, time.Now()) {
		t.Fatal("stale recheck resurrected logged-out session in cache")
	}
	if rec := authRequest(handler, http.MethodGet, "/api/jobs", "", token); rec.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out session status = %d, want 401", rec.Code)
	}

	// 已预热缓存的会话在注销后也必须立即失效。
	second := authRequest(handler, http.MethodPost, "/api/auth/login", `{"username":"owner","password":"initial-password"}`, "")
	if second.Code != http.StatusOK {
		t.Fatalf("login: %d %s", second.Code, second.Body.String())
	}
	token2 := responseToken(t, second)
	if rec := authRequest(handler, http.MethodGet, "/api/jobs", "", token2); rec.Code != http.StatusOK {
		t.Fatalf("warm request: %d %s", rec.Code, rec.Body.String())
	}
	if rec := authRequest(handler, http.MethodPost, "/api/auth/logout", "", token2); rec.Code != http.StatusOK {
		t.Fatalf("logout2: %d %s", rec.Code, rec.Body.String())
	}
	if rec := authRequest(handler, http.MethodGet, "/api/jobs", "", token2); rec.Code != http.StatusUnauthorized {
		t.Fatalf("cached session survived logout: status=%d", rec.Code)
	}
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	old, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestTrustedProxyExplicitEmptyAndRealIPPriority(t *testing.T) {
	t.Run("explicit_empty_trusts_no_proxy", func(t *testing.T) {
		t.Setenv("OPEN_XDOWNLOAD_TRUSTED_PROXIES", "")
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
		req.RemoteAddr = "127.0.0.1:43210"
		req.Header.Set("X-Forwarded-For", "203.0.113.10")
		req.Header.Set("X-Real-IP", "203.0.113.20")
		if got := loginClientKey(req); got != "127.0.0.1" {
			t.Fatalf("explicit empty trusted proxies key = %q, want 127.0.0.1", got)
		}
		if isTrustedProxyRequest(req) {
			t.Fatal("explicit empty trusted proxies must not trust loopback")
		}
	})

	t.Run("unset_trusts_loopback_and_prefers_real_ip", func(t *testing.T) {
		unsetEnvForTest(t, "OPEN_XDOWNLOAD_TRUSTED_PROXIES")
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
		req.RemoteAddr = "127.0.0.1:43210"
		req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.42")
		req.Header.Set("X-Real-IP", "203.0.113.99")
		if got := loginClientKey(req); got != "203.0.113.99" {
			t.Fatalf("both headers key = %q, want X-Real-IP 203.0.113.99", got)
		}
		// X-Real-IP 畸形时回退到 XFF 的右起第一个非可信地址。
		req.Header.Set("X-Real-IP", "not-an-ip, 1.2.3.4")
		if got := loginClientKey(req); got != "203.0.113.42" {
			t.Fatalf("fallback XFF key = %q, want 203.0.113.42", got)
		}
	})
}

func TestAuthWriteLockDoesNotBlockAuthenticatedReads(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := NewServer(db, nil, nil, nil)
	handler := server.Routes()
	setup := authRequest(handler, http.MethodPost, "/api/auth/setup", `{"username":"owner","password":"initial-password"}`, "")
	if setup.Code != http.StatusCreated {
		t.Fatalf("setup: %d %s", setup.Code, setup.Body.String())
	}
	token := responseToken(t, setup)

	server.authWriteMu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			server.authWriteMu.Unlock()
		}
	}()
	done := make(chan int, 1)
	go func() {
		rec := authRequest(handler, http.MethodGet, "/api/jobs", "", token)
		done <- rec.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("read while authWriteMu held = %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("authenticated read blocked by auth write mutex")
	}
	statusDone := make(chan int, 1)
	go func() {
		rec := authRequest(handler, http.MethodGet, "/api/auth/session", "", token)
		statusDone <- rec.Code
	}()
	select {
	case code := <-statusDone:
		if code != http.StatusOK {
			t.Fatalf("session status while authWriteMu held = %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session status blocked by auth write mutex")
	}
	server.authWriteMu.Unlock()
	unlocked = true
}

func TestSanitizeHTTPHostIPv6Validation(t *testing.T) {
	valid := []string{"example.com", "example.com:8080", "127.0.0.1:8787", "[::1]", "[::1]:8080", "[2001:db8::1]:443"}
	for _, host := range valid {
		if got := sanitizeHTTPHost(host); got != host {
			t.Fatalf("sanitizeHTTPHost(%q) = %q, want unchanged", host, got)
		}
	}
	invalid := []string{
		"", "bad host", "evil.com/path", "[not-an-ip]:8080", "[::zz]:80",
		"[::1]extra", "::1", "[::1]:0", "[::1]:99999", "[::1]:abc", "[::1",
	}
	for _, host := range invalid {
		if got := sanitizeHTTPHost(host); got != "127.0.0.1" {
			t.Fatalf("sanitizeHTTPHost(%q) = %q, want 127.0.0.1", host, got)
		}
	}
}

func TestForwardedProtoUsesRightmostTrustedHop(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_TRUSTED_PROXIES", "")
	req := httptest.NewRequest(http.MethodGet, "http://backend.internal", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	req.Header.Set("X-Forwarded-Proto", "https, http")
	if requestForwardedProtoHTTPS(req) {
		t.Fatal("explicit empty trusted proxies must ignore X-Forwarded-Proto")
	}
	unsetEnvForTest(t, "OPEN_XDOWNLOAD_TRUSTED_PROXIES")
	if requestForwardedProtoHTTPS(req) {
		t.Fatal("rightmost proto 'http' must not be treated as https")
	}
	req.Header.Set("X-Forwarded-Proto", "http, https")
	if !requestForwardedProtoHTTPS(req) {
		t.Fatal("rightmost proto 'https' should be trusted from loopback proxy")
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	req.RemoteAddr = "198.51.100.10:43210"
	if requestForwardedProtoHTTPS(req) {
		t.Fatal("untrusted remote must ignore X-Forwarded-Proto")
	}
}

func TestRSSEscapesDescriptionAndRejectsUnsafeLinks(t *testing.T) {
	db, handler, _ := newLibraryTestServer(t)
	ctx := t.Context()
	job, err := db.CreateJob(ctx, storage.JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	newTweet := func(id, screenName, text, link string, created time.Time) parser.TweetData {
		return parser.TweetData{
			ID: id, URL: link, Text: text, CreatedAt: created,
			Author: parser.Author{ID: "u-" + screenName, ScreenName: screenName, Name: screenName},
		}
	}
	tweetText := `<script>alert(1)</script> & <T>tag</T>`
	if err := db.ArchiveTweet(ctx, job.ID, newTweet("501", "evil", tweetText, "javascript:alert(1)", time.Now().UTC()), "completed"); err != nil {
		t.Fatal(err)
	}
	if err := db.ArchiveTweet(ctx, job.ID, newTweet("502", "safe", "safe text", "https://x.com/safe/status/502", time.Now().UTC().Add(-time.Second)), "completed"); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, handler, http.MethodGet, "/api/rss/tweets", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rss status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `isPermaLink="false"`) {
		t.Fatalf("rss guid missing isPermaLink=false: %s", body)
	}
	if strings.Contains(body, "javascript:") {
		t.Fatalf("rss leaked javascript link: %s", body)
	}
	if strings.Contains(body, "<script>") {
		t.Fatalf("rss output contains unescaped script tag: %s", body)
	}
	var feed struct {
		Channel struct {
			Items []struct {
				Link        string `xml:"link"`
				Description string `xml:"description"`
				GUID        struct {
					IsPermaLink string `xml:"isPermaLink,attr"`
					Value       string `xml:",chardata"`
				} `xml:"guid"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal([]byte(body), &feed); err != nil {
		t.Fatal(err)
	}
	if len(feed.Channel.Items) != 2 {
		t.Fatalf("rss items = %d, want 2", len(feed.Channel.Items))
	}
	byGUID := map[string]int{}
	for i, item := range feed.Channel.Items {
		byGUID[item.GUID.Value] = i
		if item.GUID.IsPermaLink != "false" {
			t.Fatalf("item %d isPermaLink = %q", i, item.GUID.IsPermaLink)
		}
	}
	evilIdx, ok := byGUID["open-xdownload:tweet:501"]
	if !ok {
		t.Fatalf("missing evil tweet item: %+v", feed.Channel.Items)
	}
	evil := feed.Channel.Items[evilIdx]
	if strings.HasPrefix(evil.Link, "javascript:") || !strings.HasPrefix(evil.Link, "http://") {
		t.Fatalf("unsafe tweet link = %q", evil.Link)
	}
	if !strings.Contains(evil.Link, "/tweets?id=501") {
		t.Fatalf("fallback link = %q", evil.Link)
	}
	// XML 解码后 description 仍是 HTML 转义文本，阅读器渲染时不会执行脚本。
	if !strings.Contains(evil.Description, "&lt;script&gt;") || !strings.Contains(evil.Description, "&lt;T&gt;") {
		t.Fatalf("description not HTML-escaped: %q", evil.Description)
	}
	safeIdx := byGUID["open-xdownload:tweet:502"]
	if got := feed.Channel.Items[safeIdx].Link; got != "https://x.com/safe/status/502" {
		t.Fatalf("safe link = %q", got)
	}
}
