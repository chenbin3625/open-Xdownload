package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

	fastDone := make(chan time.Time, 1)
	slowStart := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case slowStart <- struct{}{}:
			default:
			}
			time.Sleep(250 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			return
		}
		fastDone <- time.Now()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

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
	disp.SetHTTPClient(srv.Client())
	start := time.Now()
	disp.Emit(Event{Type: "job.failed", Title: "Failed", Message: "err", Severity: "error"})

	select {
	case fastAt := <-fastDone:
		if fastAt.Sub(start) >= 200*time.Millisecond {
			t.Fatalf("fast webhook waited %v behind slow webhook, want concurrent delivery", fastAt.Sub(start))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fast webhook")
	}
	disp.Close()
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
