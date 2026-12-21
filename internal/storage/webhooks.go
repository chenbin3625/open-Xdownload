package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
)

// Webhook 定义一条外部推送通知通道。
type Webhook struct {
	ID         int64        `json:"id" db:"id"`
	Name       string       `json:"name" db:"name"`
	Kind       string       `json:"kind" db:"kind"`
	URL        string       `json:"url" db:"url"`
	Secret     string       `json:"secret,omitempty" db:"secret"`
	EventsJSON string       `json:"-" db:"events_json"`
	Events     []string     `json:"events" db:"-"`
	Enabled    bool         `json:"enabled" db:"enabled"`
	LastStatus string       `json:"lastStatus,omitempty" db:"last_status"`
	LastError  string       `json:"lastError,omitempty" db:"last_error"`
	LastSentAt sql.NullTime `json:"-" db:"last_sent_at"`
	LastSent   *time.Time   `json:"lastSentAt,omitempty" db:"-"`
	CreatedAt  time.Time    `json:"createdAt" db:"created_at"`
	UpdatedAt  time.Time    `json:"updatedAt" db:"updated_at"`
}

var ValidWebhookKinds = map[string]bool{
	"generic":  true,
	"telegram": true,
	"discord":  true,
	"bark":     true,
	"feishu":   true,
	"wecom":    true,
	"dingtalk": true,
}

var ValidWebhookEvents = map[string]bool{
	"job.completed":             true,
	"job.failed":                true,
	"job.completed_with_errors": true,
	"schedule.ran":              true,
	"account.disabled":          true,
	"account.rate_limited":      true,
}

func (w Webhook) Redacted() Webhook {
	rawURL := w.URL
	rawSecret := strings.TrimSpace(w.Secret)
	if rawSecret != "" {
		w.Secret = config.SecretPlaceholder
	}
	w.URL = redactWebhookURL(rawURL, w.Kind)
	if w.LastError != "" {
		w.LastError = redactWebhookError(w.LastError, rawURL, rawSecret, w.Kind)
	}
	return w
}

// webhookSecretQueryRe 匹配错误文本中常见的凭据查询参数，用于兜底脱敏上游响应/重定向
// 产生的、与原始 URL 字面不同的错误消息。
var webhookSecretQueryRe = regexp.MustCompile(`(?i)\b(access_token|token|key|sign|signature|secret|password|passwd|auth|authorization|api_key|apikey|api-key|sig)=([^&\s"'<>]+)`)

var webhookSecretQueryKeys = map[string]bool{
	"access_token":  true,
	"token":         true,
	"key":           true,
	"sign":          true,
	"signature":     true,
	"sig":           true,
	"secret":        true,
	"password":      true,
	"passwd":        true,
	"auth":          true,
	"authorization": true,
	"api_key":       true,
	"apikey":        true,
	"api-key":       true,
	"bot_token":     true,
	"hook_token":    true,
	"device_key":    true,
	"devicekey":     true,
}

// splitRawURL 在不重新编码的前提下拆分 URL，保证脱敏后的显示文本与原始 URL 的
// host/path/query 结构一致，前端原样回传时可以精确匹配并恢复。
func splitRawURL(rawURL string) (scheme, authority, path, query, fragment string, hasQuery, ok bool) {
	idx := strings.Index(rawURL, "://")
	if idx <= 0 {
		return "", "", "", "", "", false, false
	}
	scheme = rawURL[:idx]
	rest := rawURL[idx+3:]
	if hash := strings.IndexByte(rest, '#'); hash >= 0 {
		fragment = rest[hash+1:]
		rest = rest[:hash]
	}
	if q := strings.IndexByte(rest, '?'); q >= 0 {
		query = rest[q+1:]
		hasQuery = true
		rest = rest[:q]
	}
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		authority = rest[:slash]
		path = rest[slash:]
	} else {
		authority = rest
	}
	return scheme, authority, path, query, fragment, hasQuery, true
}

func joinRawURL(scheme, authority, path, query, fragment string, hasQuery bool) string {
	var b strings.Builder
	b.WriteString(scheme)
	b.WriteString("://")
	b.WriteString(authority)
	b.WriteString(path)
	if hasQuery {
		b.WriteByte('?')
		b.WriteString(query)
	}
	if fragment != "" {
		b.WriteByte('#')
		b.WriteString(fragment)
	}
	return b.String()
}

func rawURLHostname(authority string) string {
	host := authority
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		host = host[at+1:]
	}
	if strings.HasPrefix(host, "[") {
		if end := strings.IndexByte(host, ']'); end > 0 {
			return strings.ToLower(host[:end+1])
		}
	}
	if colon := strings.LastIndexByte(host, ':'); colon >= 0 {
		host = host[:colon]
	}
	return strings.ToLower(host)
}

func isWebhookSecretQueryKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	if decoded, err := url.QueryUnescape(key); err == nil {
		key = strings.ToLower(strings.TrimSpace(decoded))
	}
	return webhookSecretQueryKeys[key]
}

// redactWebhookURLWithSecrets 遮盖 URL userinfo 以及各通知渠道写在路径/查询参数里的
// bot token（Telegram/Discord/飞书/Bark 路径段，钉钉/企业微信等查询参数），并返回被遮盖
// 的原始秘密值列表，供错误信息二次脱敏使用。
func redactWebhookURLWithSecrets(rawURL, kind string) (string, []string) {
	if rawURL == "" {
		return "", nil
	}
	scheme, authority, path, query, fragment, hasQuery, ok := splitRawURL(rawURL)
	if !ok {
		return config.RedactURLUserinfo(rawURL), nil
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = "generic"
	}
	host := rawURLHostname(authority)
	segments := strings.Split(path, "/")
	var secrets []string
	addSecret := func(value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			secrets = append(secrets, value)
		}
	}
	maskFirstNonEmptySegment := func() {
		for i := 1; i < len(segments); i++ {
			if segments[i] != "" {
				addSecret(segments[i])
				segments[i] = config.SecretPlaceholder
				return
			}
		}
	}
	maskTelegram := func() {
		for i := 1; i < len(segments); i++ {
			seg := segments[i]
			if len(seg) <= 3 || !strings.EqualFold(seg[:3], "bot") {
				continue
			}
			addSecret(seg)
			if colon := strings.IndexByte(seg, ':'); colon >= 0 && colon+1 < len(seg) {
				addSecret(seg[colon+1:])
				segments[i] = seg[:colon+1] + config.SecretPlaceholder
			} else {
				segments[i] = seg[:3] + config.SecretPlaceholder
			}
			return
		}
	}
	maskDiscord := func() {
		for i := 1; i+2 < len(segments); i++ {
			if strings.EqualFold(segments[i], "webhooks") && segments[i+1] != "" && segments[i+2] != "" {
				addSecret(segments[i+2])
				segments[i+2] = config.SecretPlaceholder
				return
			}
		}
	}
	maskFeishu := func() {
		for i := 1; i+1 < len(segments); i++ {
			if strings.EqualFold(segments[i], "hook") && segments[i+1] != "" {
				addSecret(segments[i+1])
				segments[i+1] = config.SecretPlaceholder
				return
			}
		}
	}
	switch kind {
	case "telegram":
		maskTelegram()
	case "discord":
		maskDiscord()
	case "feishu":
		maskFeishu()
	case "bark":
		maskFirstNonEmptySegment()
	}
	if kind == "generic" || kind == "" {
		switch {
		case host == "api.telegram.org" || strings.HasSuffix(host, ".telegram.org"):
			maskTelegram()
		case host == "discord.com" || strings.HasSuffix(host, ".discord.com") ||
			host == "discordapp.com" || strings.HasSuffix(host, ".discordapp.com"):
			maskDiscord()
		case host == "open.feishu.cn" || strings.HasSuffix(host, ".feishu.cn") ||
			host == "open.larksuite.com" || strings.HasSuffix(host, ".larksuite.com"):
			maskFeishu()
		case host == "api.day.app" || strings.HasSuffix(host, ".day.app"):
			maskFirstNonEmptySegment()
		}
	}
	if hasQuery && query != "" {
		parts := strings.Split(query, "&")
		for i, part := range parts {
			key, value, found := strings.Cut(part, "=")
			if !found || value == "" || !isWebhookSecretQueryKey(key) {
				continue
			}
			addSecret(value)
			if decoded, err := url.QueryUnescape(value); err == nil && decoded != value {
				addSecret(decoded)
			}
			parts[i] = key + "=" + config.SecretPlaceholder
		}
		query = strings.Join(parts, "&")
	}
	redacted := joinRawURL(scheme, authority, strings.Join(segments, "/"), query, fragment, hasQuery)
	redacted = config.RedactURLUserinfo(redacted)
	if parsed, err := url.Parse(rawURL); err == nil && parsed.User != nil {
		if pass, hasPass := parsed.User.Password(); hasPass && pass != "" {
			addSecret(pass)
		}
	}
	return redacted, secrets
}

func redactWebhookURL(rawURL, kind string) string {
	redacted, _ := redactWebhookURLWithSecrets(rawURL, kind)
	return redacted
}

func redactWebhookError(errMsg, rawURL, secret, kind string) string {
	if errMsg == "" {
		return ""
	}
	out := errMsg
	if rawURL != "" {
		redactedURL, secrets := redactWebhookURLWithSecrets(rawURL, kind)
		if redactedURL != rawURL {
			out = strings.ReplaceAll(out, rawURL, redactedURL)
		}
		sort.SliceStable(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
		for _, value := range secrets {
			out = strings.ReplaceAll(out, value, config.SecretPlaceholder)
		}
	}
	if secret != "" {
		out = strings.ReplaceAll(out, secret, config.SecretPlaceholder)
	}
	out = webhookSecretQueryRe.ReplaceAllString(out, "${1}="+config.SecretPlaceholder)
	return scrubEmbeddedURLUserinfo(out)
}

// restoreWebhookURL 还原前端原样回传的脱敏 URL（含路径/查询中的 token 占位符）。
func restoreWebhookURL(submitted, kind, oldKind, stored string) string {
	if stored != "" {
		for _, candidateKind := range []string{kind, oldKind} {
			if submitted == redactWebhookURL(stored, candidateKind) {
				return stored
			}
		}
	}
	return config.RestoreURLUserinfo(submitted, stored)
}

func scrubEmbeddedURLUserinfo(text string) string {
	if !strings.Contains(text, "://") || !strings.Contains(text, "@") {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	i := 0
	for i < len(text) {
		httpIdx := strings.Index(text[i:], "http://")
		httpsIdx := strings.Index(text[i:], "https://")
		idx := -1
		switch {
		case httpIdx >= 0 && httpsIdx >= 0:
			idx = min(httpIdx, httpsIdx)
		case httpIdx >= 0:
			idx = httpIdx
		case httpsIdx >= 0:
			idx = httpsIdx
		}
		if idx < 0 {
			b.WriteString(text[i:])
			break
		}
		b.WriteString(text[i : i+idx])
		start := i + idx
		end := start
		for end < len(text) {
			c := text[end]
			if c <= ' ' || c == '"' || c == '\'' || c == '<' || c == '>' || c == ')' || c == ']' || c == ',' {
				break
			}
			end++
		}
		token := text[start:end]
		b.WriteString(config.RedactURLUserinfo(token))
		i = end
	}
	return b.String()
}

func hydrateWebhook(w Webhook) Webhook {
	if strings.TrimSpace(w.EventsJSON) != "" {
		_ = json.Unmarshal([]byte(w.EventsJSON), &w.Events)
	}
	if w.Events == nil {
		w.Events = []string{}
	}
	if w.LastSentAt.Valid {
		v := w.LastSentAt.Time.UTC()
		w.LastSent = &v
	}
	return w
}

func validateWebhook(w Webhook) (Webhook, error) {
	w.Name = strings.TrimSpace(w.Name)
	if w.Name == "" {
		return Webhook{}, ErrValidation("通知通道名称不能为空")
	}
	w.Kind = strings.ToLower(strings.TrimSpace(w.Kind))
	if w.Kind == "" {
		w.Kind = "generic"
	}
	if !ValidWebhookKinds[w.Kind] {
		return Webhook{}, ErrValidation(fmt.Sprintf("不支持的通知通道类型: %s", w.Kind))
	}
	w.URL = strings.TrimSpace(w.URL)
	if w.URL == "" {
		return Webhook{}, ErrValidation("Webhook 地址不能为空")
	}
	parsed, err := url.Parse(w.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return Webhook{}, ErrValidation("Webhook 地址必须为有效的 http(s) URL")
	}
	if httpx.BlockedHost(parsed.Hostname()) {
		return Webhook{}, ErrValidation("Webhook 地址指向受限主机")
	}
	if strings.Contains(w.URL, config.SecretPlaceholder) {
		return Webhook{}, ErrValidation("Webhook 地址包含脱敏占位符，请填写完整地址")
	}
	w.Secret = strings.TrimSpace(w.Secret)
	events := make([]string, 0, len(w.Events))
	seen := map[string]bool{}
	for _, ev := range w.Events {
		ev = strings.TrimSpace(ev)
		if ev == "" || seen[ev] {
			continue
		}
		if !ValidWebhookEvents[ev] {
			return Webhook{}, ErrValidation(fmt.Sprintf("不支持的通知事件: %s", ev))
		}
		seen[ev] = true
		events = append(events, ev)
	}
	if len(events) == 0 {
		events = []string{"job.failed", "account.disabled", "account.rate_limited"}
	}
	rawEvents, err := json.Marshal(events)
	if err != nil {
		return Webhook{}, err
	}
	w.Events = events
	w.EventsJSON = string(rawEvents)
	return w, nil
}

func (s *Store) migrateWebhooks() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS webhooks (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'generic',
  url TEXT NOT NULL,
  secret TEXT NOT NULL DEFAULT '',
  events_json TEXT NOT NULL DEFAULT '[]',
  enabled INTEGER NOT NULL DEFAULT 1,
  last_status TEXT NOT NULL DEFAULT '',
  last_error TEXT NOT NULL DEFAULT '',
  last_sent_at DATETIME,
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL
);
`)
	return err
}

func (s *Store) ListWebhooks(ctx context.Context) ([]Webhook, error) {
	items := []Webhook{}
	if err := s.reader().SelectContext(ctx, &items, `SELECT * FROM webhooks ORDER BY id ASC`); err != nil {
		return nil, err
	}
	for i := range items {
		items[i] = hydrateWebhook(items[i])
	}
	return items, nil
}

func (s *Store) GetWebhook(ctx context.Context, id int64) (Webhook, error) {
	var item Webhook
	err := s.reader().GetContext(ctx, &item, `SELECT * FROM webhooks WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Webhook{}, ErrNotFound("通知通道不存在", err)
	}
	if err != nil {
		return Webhook{}, err
	}
	return hydrateWebhook(item), nil
}

func (s *Store) CreateWebhook(ctx context.Context, input Webhook) (Webhook, error) {
	input.Secret = strings.TrimSpace(input.Secret)
	if input.Secret == config.SecretPlaceholder || input.Secret == config.ClearSentinel {
		return Webhook{}, ErrValidation("Webhook 密钥不能为占位符")
	}
	validated, err := validateWebhook(input)
	if err != nil {
		return Webhook{}, err
	}
	now := formatSortableTime(time.Now().UTC())
	var created Webhook
	err = s.db.GetContext(ctx, &created, `
INSERT INTO webhooks(name, kind, url, secret, events_json, enabled, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING *`,
		validated.Name, validated.Kind, validated.URL, validated.Secret, validated.EventsJSON, validated.Enabled, now, now)
	if err != nil {
		return Webhook{}, err
	}
	return hydrateWebhook(created), nil
}

func (s *Store) UpdateWebhook(ctx context.Context, id int64, input Webhook) (Webhook, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Webhook{}, err
	}
	defer tx.Rollback()

	var current Webhook
	err = tx.GetContext(ctx, &current, `SELECT * FROM webhooks WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Webhook{}, ErrNotFound("通知通道不存在", err)
	}
	if err != nil {
		return Webhook{}, err
	}
	// 占位符还原：保留既有密钥或 URL 凭据（含路径/查询中的 token 占位符）
	input.URL = strings.TrimSpace(input.URL)
	kind := strings.ToLower(strings.TrimSpace(input.Kind))
	if kind == "" {
		kind = "generic"
	}
	input.URL = restoreWebhookURL(input.URL, kind, current.Kind, current.URL)
	input.Secret = strings.TrimSpace(input.Secret)
	switch input.Secret {
	case "", config.SecretPlaceholder:
		input.Secret = current.Secret
	case config.ClearSentinel:
		input.Secret = ""
	}
	validated, err := validateWebhook(input)
	if err != nil {
		return Webhook{}, err
	}
	now := formatSortableTime(time.Now().UTC())
	var updated Webhook
	err = tx.GetContext(ctx, &updated, `
UPDATE webhooks SET name = ?, kind = ?, url = ?, secret = ?, events_json = ?, enabled = ?, updated_at = ?
WHERE id = ? RETURNING *`,
		validated.Name, validated.Kind, validated.URL, validated.Secret, validated.EventsJSON, validated.Enabled, now, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Webhook{}, ErrNotFound("通知通道不存在", err)
	}
	if err != nil {
		return Webhook{}, err
	}
	if err := tx.Commit(); err != nil {
		return Webhook{}, err
	}
	return hydrateWebhook(updated), nil
}

func (s *Store) DeleteWebhook(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM webhooks WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound("通知通道不存在", sql.ErrNoRows)
	}
	return nil
}

func (s *Store) RecordWebhookDelivery(ctx context.Context, id int64, status, errMsg string, sentAt time.Time) error {
	var wh Webhook
	if err := s.reader().GetContext(ctx, &wh, `SELECT * FROM webhooks WHERE id = ?`, id); err == nil {
		errMsg = redactWebhookError(errMsg, wh.URL, strings.TrimSpace(wh.Secret), wh.Kind)
	} else {
		errMsg = scrubEmbeddedURLUserinfo(errMsg)
		errMsg = webhookSecretQueryRe.ReplaceAllString(errMsg, "${1}="+config.SecretPlaceholder)
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE webhooks SET last_status = ?, last_error = ?, last_sent_at = ?, updated_at = ? WHERE id = ?`,
		status, errMsg, formatSortableTime(sentAt.UTC()), formatSortableTime(time.Now().UTC()), id)
	return err
}
