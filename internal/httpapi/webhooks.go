package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/chenbin3625/open-Xdownload/internal/notify"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

var (
	webhookHTTPStatusPrefixRe = regexp.MustCompile(`^(?:上游返回\s*)?HTTP\s+(\d{3})\b`)
	webhookURLRe              = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)
	webhookSecretParamRe      = regexp.MustCompile(`(?i)\b(token|key|secret|password|sig|sign|authorization|bearer)([=:\s]+)[^\s&"',;]+`)
)

// sanitizeWebhookPublicError 对历史遗留或外部写入的 last_error 做输出侧兜底：
// 只保留状态码摘要，剥离可能回显的上游响应体，其余错误沿用测试接口的脱敏规则。
func sanitizeWebhookPublicError(lastError string) string {
	msg := strings.TrimSpace(lastError)
	if msg == "" {
		return ""
	}
	if matches := webhookHTTPStatusPrefixRe.FindStringSubmatch(msg); len(matches) == 2 {
		return "上游返回 HTTP " + matches[1]
	}
	return sanitizeWebhookTestError(errors.New(msg))
}

func redactedWebhookForAPI(w storage.Webhook) storage.Webhook {
	redacted := w.Redacted()
	if redacted.LastError != "" {
		redacted.LastError = sanitizeWebhookPublicError(redacted.LastError)
	}
	return redacted
}

func sanitizeWebhookTestError(err error) string {
	if err == nil {
		return "连接失败"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "请求超时"
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "请求超时"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	msg := strings.TrimSpace(err.Error())
	if matches := webhookHTTPStatusPrefixRe.FindStringSubmatch(msg); len(matches) == 2 {
		return "上游返回 HTTP " + matches[1]
	}
	msg = webhookURLRe.ReplaceAllString(msg, "<url>")
	msg = webhookSecretParamRe.ReplaceAllString(msg, "$1$2<redacted>")
	var b strings.Builder
	b.Grow(min(len(msg), 120))
	runes := 0
	for _, r := range msg {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
		runes++
		if runes >= 120 {
			break
		}
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return "连接失败"
	}
	return cleaned
}

// SetNotifier 注入外部通知派发器（供测试发送及账号检测失败告警使用）。
func (s *Server) SetNotifier(dispatcher *notify.Dispatcher) {
	s.notifier = dispatcher
}

func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListWebhooks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]storage.Webhook, len(items))
	for i, item := range items {
		out[i] = redactedWebhookForAPI(item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) createWebhook(w http.ResponseWriter, r *http.Request) {
	var req storage.Webhook
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	created, err := s.store.CreateWebhook(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, redactedWebhookForAPI(created))
}

func (s *Server) updateWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var req storage.Webhook
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	updated, err := s.store.UpdateWebhook(r.Context(), id, req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, redactedWebhookForAPI(updated))
}

func (s *Server) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.store.DeleteWebhook(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) testWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	wh, err := s.store.GetWebhook(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	dispatcher := s.notifier
	if dispatcher == nil {
		dispatcher = notify.NewDispatcher(s.store)
		defer dispatcher.Close()
	}
	if err := dispatcher.SendTest(r.Context(), wh); err != nil {
		writeError(w, http.StatusBadGateway, &storage.UserFacingError{
			Status:  http.StatusBadGateway,
			Message: "测试推送失败: " + sanitizeWebhookTestError(err),
			Cause:   err,
		})
		return
	}
	updated, err := s.store.GetWebhook(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "webhook": redactedWebhookForAPI(updated)})
}
