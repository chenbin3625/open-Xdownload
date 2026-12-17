package downloader

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenRetriesTransientCDN5xxAndSkips4xx(t *testing.T) {
	origBackoff := openRetryBackoff
	openRetryBackoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() { openRetryBackoff = origBackoff })

	t.Run("retries 503 and succeeds with User-Agent", func(t *testing.T) {
		var attempts atomic.Int32
		var gotUA atomic.Value
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotUA.Store(r.Header.Get("User-Agent"))
			if attempts.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("busy"))
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("jpegdata"))
		}))
		defer server.Close()

		resp, err := newTestDownloader().Open(context.Background(), server.URL+"/pic.jpg", Options{})
		if err != nil {
			t.Fatalf("expected transient 503 retry to succeed, got %v", err)
		}
		resp.Body.Close()
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
		if ua, _ := gotUA.Load().(string); ua != defaultUserAgent {
			t.Fatalf("User-Agent = %q, want %q", ua, defaultUserAgent)
		}
	})

	t.Run("does not retry permanent 404", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		_, err := newTestDownloader().Open(context.Background(), server.URL+"/missing.jpg", Options{})
		var statusErr *HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound {
			t.Fatalf("err = %v, want 404 HTTPStatusError", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (no retry on 404)", attempts.Load())
		}
	})
}

func TestOpenScopesMediaSessionHeaders(t *testing.T) {
	options := Options{
		AuthToken:    "auth-token",
		CSRFToken:    "csrf-token",
		ExtraCookies: map[string]string{"guest_id": "guest", "bad;name": "ignored", "bad": "line\nfeed"},
		UserAgent:    "test-browser",
	}
	type hop struct {
		origin  string
		session bool
	}
	for _, test := range []struct {
		name      string
		hops      []hop
		downgrade bool
	}{
		{"authorized image and video CDNs", []hop{{"https://pbs.twimg.com", true}, {"https://video.twimg.com:443", true}}, false},
		{"HTTP stays anonymous", []hop{{"http://pbs.twimg.com", false}}, false},
		{"HTTP upgrade stays anonymous", []hop{{"http://pbs.twimg.com", false}, {"https://pbs.twimg.com", false}}, false},
		{"other CDN host stays anonymous", []hop{{"https://abs.twimg.com", false}}, false},
		{"nonstandard HTTPS port stays anonymous", []hop{{"https://pbs.twimg.com:8443", false}}, false},
		{"redirect strips session and keeps later hops anonymous", []hop{{"https://pbs.twimg.com", true}, {"https://sub.pbs.twimg.com", false}, {"https://pbs.twimg.com", false}}, false},
		{"HTTPS downgrade is rejected", []hop{{"https://video.twimg.com", true}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				index := int(requests.Add(1)) - 1
				if index >= len(test.hops) {
					t.Errorf("unexpected request to %s%s", r.Host, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				step := test.hops[index]
				want := http.Header{"User-Agent": {defaultUserAgent}}
				if step.session {
					want.Set("User-Agent", "test-browser")
					want.Set("Cookie", "auth_token=auth-token; ct0=csrf-token; guest_id=guest")
					want.Set("X-Csrf-Token", "csrf-token")
					want.Set("X-Twitter-Auth-Type", "OAuth2Session")
					want.Set("X-Twitter-Active-User", "yes")
				}
				for _, name := range []string{"User-Agent", "Cookie", "X-Csrf-Token", "X-Twitter-Auth-Type", "X-Twitter-Active-User"} {
					if got := r.Header.Get(name); got != want.Get(name) {
						t.Errorf("%s %s header = %q, want %q", step.origin, name, got, want.Get(name))
						w.WriteHeader(http.StatusForbidden)
						return
					}
				}
				if index == 0 && r.Referer() != "https://x.com/" {
					t.Errorf("initial Referer = %q, want https://x.com/", r.Referer())
				}
				if next := index + 1; next < len(test.hops) {
					http.Redirect(w, r, fmt.Sprintf("%s/hop-%d.jpg", test.hops[next].origin, next), http.StatusFound)
					return
				}
				if test.downgrade {
					http.Redirect(w, r, "http://video.twimg.com/downgrade.jpg", http.StatusFound)
					return
				}
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write([]byte("jpegdata"))
			})
			httpServer := httptest.NewServer(handler)
			defer httpServer.Close()
			tlsServer := httptest.NewTLSServer(handler)
			defer tlsServer.Close()
			transport := tlsServer.Client().Transport.(*http.Transport).Clone()
			defer transport.CloseIdleConnections()
			// 保留请求中的 CDN 域名，通过回环地址连接测试服务器并校验测试证书。
			transport.TLSClientConfig.ServerName = "127.0.0.1"
			transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				localAddress := tlsServer.Listener.Addr().String()
				if port == "80" {
					localAddress = httpServer.Listener.Addr().String()
				}
				return (&net.Dialer{}).DialContext(ctx, network, localAddress)
			}
			initialURL, err := url.Parse(test.hops[0].origin + "/hop-0.jpg")
			if err != nil {
				t.Fatal(err)
			}
			resp, err := New().openMedia(context.Background(), initialURL, options, transport)
			if resp != nil {
				resp.Body.Close()
			}
			if test.downgrade {
				if err == nil || !strings.Contains(err.Error(), "拒绝 HTTPS 媒体降级重定向") {
					t.Fatalf("downgrade error = %v, want HTTPS downgrade rejection", err)
				}
			} else if err != nil {
				t.Fatalf("open media: %v", err)
			}
			if got := int(requests.Load()); got != len(test.hops) {
				t.Errorf("requests = %d, want %d", got, len(test.hops))
			}
		})
	}
}

func TestRemoveStaleTempFilesCleansXdlTmpSubdir(t *testing.T) {
	root := t.TempDir()
	staleDir := filepath.Join(root, ".xdl-tmp", "asset-old")
	freshDir := filepath.Join(root, ".xdl-tmp", "asset-new")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(freshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(staleDir, "source.mp4")
	freshFile := filepath.Join(freshDir, "source.mp4")
	if err := os.WriteFile(staleFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshFile, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldStamp := time.Now().Add(-3 * time.Hour)
	_ = os.Chtimes(staleFile, oldStamp, oldStamp)
	_ = os.Chtimes(staleDir, oldStamp, oldStamp)

	removed, err := RemoveStaleTempFiles(context.Background(), root, time.Hour)
	if err != nil {
		t.Fatalf("RemoveStaleTempFiles: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatal("stale .xdl-tmp file should have been removed")
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatal("empty stale .xdl-tmp subdir should have been removed")
	}
	if _, err := os.Stat(freshFile); err != nil {
		t.Fatalf("fresh .xdl-tmp file should be kept: %v", err)
	}
}
