package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestWebhookHTTPCRUDAndRedaction(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()

	createdResp := xAccountsRequest(t, httpServer, http.MethodPost, "/api/webhooks", map[string]any{
		"name":    "Hook",
		"kind":    "generic",
		"url":     "https://example.com/hook?token=url-secret-value",
		"secret":  "hook-hmac-secret",
		"events":  []string{"job.failed"},
		"enabled": true,
	})
	createdText := readBodyString(t, createdResp)
	if createdResp.StatusCode != http.StatusCreated {
		t.Fatalf("create webhook status=%d body=%s", createdResp.StatusCode, createdText)
	}
	if strings.Contains(createdText, "hook-hmac-secret") {
		t.Fatalf("create response leaked webhook secret: %s", createdText)
	}
	var created storage.Webhook
	if err := json.Unmarshal([]byte(createdText), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID <= 0 || created.Secret != config.SecretPlaceholder {
		t.Fatalf("created webhook = %+v", created)
	}

	listResp := xAccountsRequest(t, httpServer, http.MethodGet, "/api/webhooks", nil)
	listText := readBodyString(t, listResp)
	if listResp.StatusCode != http.StatusOK || strings.Contains(listText, "hook-hmac-secret") {
		t.Fatalf("list webhook status=%d body=%s", listResp.StatusCode, listText)
	}
	var listed []storage.Webhook
	if err := json.Unmarshal([]byte(listText), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("listed webhooks=%+v err=%v", listed, err)
	}

	// 回传占位符保留原密钥。
	updateResp := xAccountsRequest(t, httpServer, http.MethodPut, fmt.Sprintf("/api/webhooks/%d", created.ID), map[string]any{
		"name":    "Hook renamed",
		"kind":    "generic",
		"url":     created.URL,
		"secret":  config.SecretPlaceholder,
		"events":  []string{"job.failed"},
		"enabled": true,
	})
	updateText := readBodyString(t, updateResp)
	if updateResp.StatusCode != http.StatusOK {
		t.Fatalf("update webhook status=%d body=%s", updateResp.StatusCode, updateText)
	}
	stored, err := server.store.GetWebhook(ctx, created.ID)
	if err != nil || stored.Secret != "hook-hmac-secret" || stored.Name != "Hook renamed" {
		t.Fatalf("stored webhook = %+v err=%v", stored, err)
	}

	// __CLEAR__ 清除密钥。
	clearResp := xAccountsRequest(t, httpServer, http.MethodPut, fmt.Sprintf("/api/webhooks/%d", created.ID), map[string]any{
		"name":    "Hook renamed",
		"kind":    "generic",
		"url":     stored.URL,
		"secret":  config.ClearSentinel,
		"events":  []string{"job.failed"},
		"enabled": true,
	})
	if text := readBodyString(t, clearResp); clearResp.StatusCode != http.StatusOK {
		t.Fatalf("clear webhook secret status=%d body=%s", clearResp.StatusCode, text)
	}
	stored, err = server.store.GetWebhook(ctx, created.ID)
	if err != nil || stored.Secret != "" {
		t.Fatalf("secret after clear = %q err=%v", stored.Secret, err)
	}

	deleteResp := xAccountsRequest(t, httpServer, http.MethodDelete, fmt.Sprintf("/api/webhooks/%d", created.ID), nil)
	if text := readBodyString(t, deleteResp); deleteResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete webhook status=%d body=%s", deleteResp.StatusCode, text)
	}
}

func TestWebhookTestEndpointAndLastErrorDoNotExposeUpstreamBody(t *testing.T) {
	upstreamBody := `{"echo":"UPSTREAM_SECRET_BODY","token":"upstream-token-value"}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(upstreamBody))
	}))
	defer upstream.Close()

	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	createdResp := xAccountsRequest(t, httpServer, http.MethodPost, "/api/webhooks", map[string]any{
		"name":    "Fail Hook",
		"kind":    "generic",
		"url":     upstream.URL + "/hook",
		"secret":  "webhook-secret-value",
		"events":  []string{"job.failed"},
		"enabled": true,
	})
	createdText := readBodyString(t, createdResp)
	if createdResp.StatusCode != http.StatusCreated {
		t.Fatalf("create webhook status=%d body=%s", createdResp.StatusCode, createdText)
	}
	var created storage.Webhook
	if err := json.Unmarshal([]byte(createdText), &created); err != nil {
		t.Fatal(err)
	}

	testResp := xAccountsRequest(t, httpServer, http.MethodPost, fmt.Sprintf("/api/webhooks/%d/test", created.ID), nil)
	testText := readBodyString(t, testResp)
	if testResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("webhook test failure status=%d body=%s", testResp.StatusCode, testText)
	}
	if strings.Contains(testText, "UPSTREAM_SECRET_BODY") || strings.Contains(testText, "upstream-token-value") {
		t.Fatalf("webhook test response leaked upstream body: %s", testText)
	}
	if !strings.Contains(testText, "上游返回 HTTP 500") {
		t.Fatalf("webhook test response should summarize status: %s", testText)
	}

	// 历史或外部写入的 last_error 含响应体时，列表响应也必须剥离。
	legacyErr := `上游返回 HTTP 502: {"echo":"LEGACY_BODY_LEAK"}`
	if err := server.store.RecordWebhookDelivery(ctx, created.ID, "failed", legacyErr, time.Now()); err != nil {
		t.Fatal(err)
	}
	listResp := xAccountsRequest(t, httpServer, http.MethodGet, "/api/webhooks", nil)
	listText := readBodyString(t, listResp)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list webhooks status=%d body=%s", listResp.StatusCode, listText)
	}
	if strings.Contains(listText, "LEGACY_BODY_LEAK") || strings.Contains(listText, "webhook-secret-value") {
		t.Fatalf("GET /api/webhooks leaked last_error body/secret: %s", listText)
	}
	var listed []storage.Webhook
	if err := json.Unmarshal([]byte(listText), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("listed webhooks=%+v err=%v", listed, err)
	}
	if listed[0].LastError != "上游返回 HTTP 502" {
		t.Fatalf("lastError = %q, want status summary", listed[0].LastError)
	}
}
