package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// Event 表示一次可推送给外部 Webhook 通道的通知事件。
type Event struct {
	Type      string         `json:"event"`
	Title     string         `json:"title"`
	Message   string         `json:"message"`
	Severity  string         `json:"severity"` // info | success | warning | error
	Timestamp time.Time      `json:"timestamp"`
	Data      map[string]any `json:"data,omitempty"`
}

// Dispatcher 异步调度并投递 Webhook 通知，保证不阻塞任务执行。
type Dispatcher struct {
	store  *storage.Store
	client *http.Client
	queue  chan Event
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func NewDispatcher(store *storage.Store) *Dispatcher {
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dispatcher{
		store:  store,
		queue:  make(chan Event, 128),
		ctx:    ctx,
		cancel: cancel,
	}
	d.wg.Add(1)
	go d.worker()
	return d
}

// SetHTTPClient 用于测试替换 HTTP 客户端。
func (d *Dispatcher) SetHTTPClient(client *http.Client) {
	d.mu.Lock()
	d.client = client
	d.mu.Unlock()
}

// Emit 非阻塞入队一条通知事件；队列满或已关闭时静默丢弃。
func (d *Dispatcher) Emit(ev Event) {
	if d == nil || d.store == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if ev.Severity == "" {
		ev.Severity = "info"
	}
	// 关闭检查与入队必须在同一把锁内完成，否则 Close 可能在两者之间关闭队列，
	// 导致 send on closed channel。入队是非阻塞的，持锁时间很短，不会卡住 Close。
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	dropped := false
	select {
	case d.queue <- ev:
	default:
		dropped = true
	}
	d.mu.Unlock()
	if dropped {
		log.Printf("notify: queue full, dropping event %s", ev.Type)
	}
}

func (d *Dispatcher) baseContext() context.Context {
	if d != nil && d.ctx != nil {
		return d.ctx
	}
	return context.Background()
}

func (d *Dispatcher) Close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.queue)
	}
	cancel := d.cancel
	d.mu.Unlock()
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(closeDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
		if cancel != nil {
			cancel()
		}
	case <-timer.C:
		if cancel != nil {
			cancel()
		}
		<-done
	}
}

const (
	webhookDispatchConcurrency = 6
	webhookLookupTimeout       = 5 * time.Second
	webhookDeliveryTimeout     = 10 * time.Second
	closeDrainTimeout          = 2 * time.Second
)

func (d *Dispatcher) worker() {
	defer d.wg.Done()
	for ev := range d.queue {
		d.dispatch(ev)
	}
}

func (d *Dispatcher) dispatch(ev Event) {
	baseCtx := d.baseContext()
	if baseCtx.Err() != nil {
		return
	}
	lookupCtx, cancelLookup := context.WithTimeout(baseCtx, webhookLookupTimeout)
	webhooks, err := d.store.ListWebhooks(lookupCtx)
	if err != nil || len(webhooks) == 0 {
		cancelLookup()
		return
	}
	proxyURL := ""
	if cfg, err := d.store.GetConfig(lookupCtx); err == nil {
		proxyURL = resolveWebhookProxy(cfg.ProxyURL)
	}
	cancelLookup()

	targets := make([]storage.Webhook, 0, len(webhooks))
	for _, wh := range webhooks {
		if wh.Enabled && webhookSubscribes(wh, ev.Type) {
			targets = append(targets, wh)
		}
	}
	if len(targets) == 0 {
		return
	}
	if len(targets) == 1 {
		deliverCtx, cancel := context.WithTimeout(baseCtx, webhookDeliveryTimeout)
		_ = d.deliverOne(deliverCtx, targets[0], ev, proxyURL)
		cancel()
		return
	}
	workers := min(webhookDispatchConcurrency, len(targets))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, wh := range targets {
		sem <- struct{}{}
		wg.Add(1)
		go func(target storage.Webhook) {
			defer wg.Done()
			defer func() { <-sem }()
			deliverCtx, cancel := context.WithTimeout(baseCtx, webhookDeliveryTimeout)
			defer cancel()
			_ = d.deliverOne(deliverCtx, target, ev, proxyURL)
		}(wh)
	}
	wg.Wait()
}

// SendTest 同步向单条 Webhook 发送测试通知，并返回投递结果。
func (d *Dispatcher) SendTest(ctx context.Context, wh storage.Webhook) error {
	proxyURL := ""
	if d.store != nil {
		if cfg, err := d.store.GetConfig(ctx); err == nil {
			proxyURL = resolveWebhookProxy(cfg.ProxyURL)
		}
	}
	ev := Event{
		Type:      "test",
		Title:     "open-Xdownload 测试通知",
		Message:   fmt.Sprintf("通知通道「%s」连通性验证成功。", wh.Name),
		Severity:  "info",
		Timestamp: time.Now().UTC(),
		Data:      map[string]any{"webhookId": wh.ID, "kind": wh.Kind},
	}
	return d.deliverOne(ctx, wh, ev, proxyURL)
}

func webhookSubscribes(wh storage.Webhook, eventType string) bool {
	if eventType == "test" {
		return true
	}
	for _, ev := range wh.Events {
		if ev == eventType || ev == "*" {
			return true
		}
	}
	return false
}

func resolveWebhookProxy(proxyURL string) string {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return ""
	}
	if err := httpx.ValidateProxyURL(proxyURL); err != nil {
		return ""
	}
	if err := httpx.CheckProxy(proxyURL); err != nil {
		return ""
	}
	return proxyURL
}

func (d *Dispatcher) httpClient(proxyURL string) *http.Client {
	d.mu.Lock()
	custom := d.client
	d.mu.Unlock()
	if custom != nil {
		return custom
	}
	client := httpx.Client(proxyURL, 10*time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client
}

var (
	webhookURLRe         = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)
	webhookBasicAuthRe   = regexp.MustCompile(`\b[^\s/@:]+:[^\s/@:]+@`)
	webhookAuthHeaderRe  = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization)([=:\s]+)(?:(?:bearer|basic|token|digest)\s+)?[^\s&"',;]+`)
	webhookSecretParamRe = regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:token|key|secret|password|passwd|sig|sign|bearer))([=:\s]+)[^\s&"',;]+`)
)

func sanitizeWebhookText(raw string) string {
	msg := strings.TrimSpace(raw)
	if msg == "" {
		return ""
	}
	msg = webhookURLRe.ReplaceAllString(msg, "<url>")
	msg = webhookBasicAuthRe.ReplaceAllString(msg, "<redacted>@")
	msg = webhookAuthHeaderRe.ReplaceAllString(msg, "$1$2<redacted>")
	msg = webhookSecretParamRe.ReplaceAllString(msg, "$1$2<redacted>")
	var b strings.Builder
	b.Grow(min(len(msg), 256))
	runes := 0
	for _, r := range msg {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
		runes++
		if runes >= 256 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func sanitizeWebhookError(err error) string {
	return sanitizeWebhookErrorDepth(err, 0)
}

func sanitizeWebhookErrorDepth(err error, depth int) string {
	if err == nil {
		return ""
	}
	if depth >= 8 {
		return "请求失败"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		target := "<webhook>"
		if parsed, parseErr := url.Parse(urlErr.URL); parseErr == nil && parsed.Scheme != "" && parsed.Host != "" {
			target = parsed.Scheme + "://" + parsed.Host
		}
		inner := ""
		if urlErr.Err != nil && urlErr.Err != err {
			inner = sanitizeWebhookErrorDepth(urlErr.Err, depth+1)
		}
		if urlErr.Op != "" {
			if inner != "" {
				return fmt.Sprintf("%s %s: %s", urlErr.Op, target, inner)
			}
			return fmt.Sprintf("%s %s", urlErr.Op, target)
		}
		if inner != "" {
			return fmt.Sprintf("%s: %s", target, inner)
		}
		return target
	}
	return sanitizeWebhookText(err.Error())
}

func checkWebhookAppError(kind string, body []byte) (int64, bool) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "dingtalk", "wecom":
		var res struct {
			ErrCode *int64 `json:"errcode"`
		}
		if err := json.Unmarshal(body, &res); err == nil && res.ErrCode != nil && *res.ErrCode != 0 {
			return *res.ErrCode, true
		}
	case "feishu":
		var res struct {
			Code       *int64 `json:"code"`
			StatusCode *int64 `json:"StatusCode"`
		}
		if err := json.Unmarshal(body, &res); err == nil {
			if res.Code != nil && *res.Code != 0 {
				return *res.Code, true
			}
			if res.StatusCode != nil && *res.StatusCode != 0 {
				return *res.StatusCode, true
			}
		}
	}
	return 0, false
}

func (d *Dispatcher) recordDelivery(wh storage.Webhook, status, errMsg string) {
	if d.store == nil || wh.ID <= 0 {
		return
	}
	saveCtx, cancel := context.WithTimeout(d.baseContext(), 5*time.Second)
	defer cancel()
	_ = d.store.RecordWebhookDelivery(saveCtx, wh.ID, status, errMsg, time.Now().UTC())
}

func (d *Dispatcher) deliverOne(ctx context.Context, wh storage.Webhook, ev Event, proxyURL string) error {
	req, err := buildWebhookRequest(ctx, wh, ev)
	if err != nil {
		msg := sanitizeWebhookError(err)
		d.recordDelivery(wh, "failed", msg)
		return errors.New(msg)
	}
	if req.URL == nil || (!strings.EqualFold(req.URL.Scheme, "http") && !strings.EqualFold(req.URL.Scheme, "https")) || req.URL.Hostname() == "" {
		msg := "Webhook 地址无效"
		d.recordDelivery(wh, "failed", msg)
		return errors.New(msg)
	}
	if httpx.BlockedHost(req.URL.Hostname()) {
		msg := fmt.Sprintf("拒绝访问受限地址: %s", req.URL.Hostname())
		d.recordDelivery(wh, "failed", msg)
		return errors.New(msg)
	}
	client := d.httpClient(resolveWebhookProxy(proxyURL))
	resp, err := client.Do(req)
	if err != nil {
		msg := sanitizeWebhookError(err)
		d.recordDelivery(wh, "failed", msg)
		return errors.New(msg)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		errMsg := fmt.Sprintf("上游返回 HTTP %d", resp.StatusCode)
		d.recordDelivery(wh, "failed", errMsg)
		return errors.New(errMsg)
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if code, failed := checkWebhookAppError(wh.Kind, bodyBytes); failed {
		errMsg := fmt.Sprintf("上游业务错误 (code %d)", code)
		d.recordDelivery(wh, "failed", errMsg)
		return errors.New(errMsg)
	}
	d.recordDelivery(wh, "ok", "")
	return nil
}

func buildWebhookRequest(ctx context.Context, wh storage.Webhook, ev Event) (*http.Request, error) {
	targetURL := wh.URL
	var body any
	headers := map[string]string{
		"Content-Type": "application/json; charset=utf-8",
		"User-Agent":   "open-Xdownload-Webhook/1.0",
	}
	summaryText := fmt.Sprintf("[%s] %s\n%s", ev.Type, ev.Title, ev.Message)
	switch wh.Kind {
	case "telegram":
		// 支持 URL 中携带 ?chat_id=...，同时兼容直接写标准 sendMessage 地址
		parsed, err := url.Parse(targetURL)
		if err != nil {
			return nil, err
		}
		chatID := parsed.Query().Get("chat_id")
		payload := map[string]any{
			"text":                     summaryText,
			"disable_web_page_preview": true,
		}
		if chatID != "" {
			payload["chat_id"] = chatID
		}
		body = payload
	case "discord":
		color := 0x2563EB
		switch ev.Severity {
		case "success":
			color = 0x16A34A
		case "warning":
			color = 0xD97706
		case "error":
			color = 0xDC2626
		}
		body = map[string]any{
			"embeds": []map[string]any{{
				"title":       ev.Title,
				"description": ev.Message,
				"color":       color,
				"timestamp":   ev.Timestamp.UTC().Format(time.RFC3339),
				"footer":      map[string]any{"text": "open-Xdownload · " + ev.Type},
			}},
		}
	case "bark":
		body = map[string]any{
			"title": ev.Title,
			"body":  ev.Message,
			"group": "open-Xdownload",
		}
	case "feishu":
		payload := map[string]any{
			"msg_type": "text",
			"content":  map[string]string{"text": summaryText},
		}
		if wh.Secret != "" {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			mac := hmac.New(sha256.New, []byte(ts+"\n"+wh.Secret))
			payload["timestamp"] = ts
			payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
		}
		body = payload
	case "wecom":
		body = map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": summaryText},
		}
	case "dingtalk":
		if wh.Secret != "" {
			ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
			mac := hmac.New(sha256.New, []byte(wh.Secret))
			_, _ = mac.Write([]byte(ts + "\n" + wh.Secret))
			sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
			if parsed, err := url.Parse(targetURL); err == nil {
				q := parsed.Query()
				q.Set("timestamp", ts)
				q.Set("sign", sign)
				parsed.RawQuery = q.Encode()
				targetURL = parsed.String()
			}
		}
		body = map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": summaryText},
		}
	default:
		body = ev
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if wh.Kind == "generic" && wh.Secret != "" {
		mac := hmac.New(sha256.New, []byte(wh.Secret))
		_, _ = mac.Write(encoded)
		headers["X-XDownload-Signature-256"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	headers["X-XDownload-Event"] = ev.Type
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req, nil
}
