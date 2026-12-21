package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/jmoiron/sqlx"
)

// 代理用途与流量周期相关的常量。
const (
	ProxyMinResetDay        = 1
	ProxyMaxResetDay        = 28
	MaxProxyNameLength      = 80
	ProxyQuotaLockReason    = "代理流量已达上限"
	ProxyDisabledLockReason = "代理已停用"
)

// Proxy 是 proxies 表的一行。URL 含代理凭据，只存库；对外输出前必须用
// config.RedactURLUserinfo 脱敏，错误文案和日志里只使用 Name。
type Proxy struct {
	ID                int64     `db:"id" json:"id"`
	Name              string    `db:"name" json:"name"`
	URL               string    `db:"url" json:"-"`
	API               bool      `db:"api" json:"api"`
	Media             bool      `db:"media" json:"media"`
	IsDefault         bool      `db:"is_default" json:"isDefault"`
	Enabled           bool      `db:"enabled" json:"enabled"`
	TrafficLimitBytes int64     `db:"traffic_limit_bytes" json:"trafficLimitBytes"`
	ResetDay          int       `db:"reset_day" json:"resetDay"`
	PeriodStart       string    `db:"period_start" json:"periodStart"`
	UsedBytes         int64     `db:"used_bytes" json:"usedBytes"`
	CreatedAt         time.Time `db:"created_at" json:"createdAt"`
	UpdatedAt         time.Time `db:"updated_at" json:"updatedAt"`
}

// ProxyPatch 是 UpdateProxy 的部分更新载荷；nil 表示不修改。
type ProxyPatch struct {
	Name *string
	URL  *string
	// URLResolver 非 nil 时在 UpdateProxy 的同一 SQLite 写事务里以当前持久化 URL
	// 为入参解析最终代理地址（用于打码代理凭据的原子还原，消除先读后写 TOCTOU）。
	// 优先于 URL 字段。
	URLResolver       func(currentURL string) (string, error)
	API               *bool
	Media             *bool
	IsDefault         *bool
	Enabled           *bool
	TrafficLimitBytes *int64
	ResetDay          *int
}

// NormalizeProxyResetDay 把每月重置日限制在 1..28（每月都有这些日期，避免月末差异）。
func NormalizeProxyResetDay(day int) int {
	if day < ProxyMinResetDay {
		return ProxyMinResetDay
	}
	if day > ProxyMaxResetDay {
		return ProxyMaxResetDay
	}
	return day
}

// ProxyPeriodStart 返回 now 所在计费周期的起始日（UTC 零点，YYYY-MM-DD）。
// 周期从每月 reset_day 日 UTC 零点开始，到下一月同日零点结束。
func ProxyPeriodStart(resetDay int, now time.Time) string {
	day := NormalizeProxyResetDay(resetDay)
	now = now.UTC()
	year, month, dom := now.Date()
	start := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	if dom < day {
		start = start.AddDate(0, -1, 0)
	}
	return start.Format("2006-01-02")
}

// NextProxyResetAt 返回 now 之后的下一次重置时间（UTC 零点）。
func NextProxyResetAt(resetDay int, now time.Time) time.Time {
	day := NormalizeProxyResetDay(resetDay)
	now = now.UTC()
	year, month, _ := now.Date()
	next := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	if !next.After(now) {
		next = next.AddDate(0, 1, 0)
	}
	return next
}

func proxyHostLabel(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "代理"
	}
	label := u.Host
	if runes := []rune(label); len(runes) > MaxProxyNameLength {
		label = string(runes[:MaxProxyNameLength])
	}
	return label
}

func normalizeProxyName(name, rawURL string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = proxyHostLabel(rawURL)
	}
	if runes := []rune(name); len(runes) > MaxProxyNameLength {
		name = string(runes[:MaxProxyNameLength])
	}
	return name
}

// validateProxyURL 校验代理地址。解析错误可能带出整段地址（含密码），这里只返回通用提示。
func validateProxyURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ErrValidation("代理地址不能为空")
	}
	if err := httpx.ValidateProxyURL(raw); err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return ErrValidation("代理地址无效")
		}
		return ErrValidation(err.Error())
	}
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		user := u.User.Username()
		pass, hasPass := u.User.Password()
		if strings.Contains(user, config.SecretPlaceholder) || (hasPass && strings.Contains(pass, config.SecretPlaceholder)) {
			return ErrValidation("代理地址包含脱敏占位符，请填写完整凭据")
		}
	}
	return nil
}

func validateProxyPurposes(api, media bool) error {
	if !api && !media {
		return ErrValidation("代理用途至少选择一项（API 获取或媒体下载）")
	}
	return nil
}

func validateProxyLimit(limit int64) error {
	if limit < 0 {
		return ErrValidation("流量上限不能为负数")
	}
	return nil
}

func validateProxyResetDay(day int) error {
	if day < ProxyMinResetDay || day > ProxyMaxResetDay {
		return ErrValidation(fmt.Sprintf("每月重置日必须在 %d 到 %d 之间", ProxyMinResetDay, ProxyMaxResetDay))
	}
	return nil
}

const proxiesSchema = `
CREATE TABLE IF NOT EXISTS proxies (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL UNIQUE,
  api INTEGER NOT NULL DEFAULT 1,
  media INTEGER NOT NULL DEFAULT 0,
  is_default INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1,
  traffic_limit_bytes INTEGER NOT NULL DEFAULT 0,
  reset_day INTEGER NOT NULL DEFAULT 1,
  period_start TEXT NOT NULL DEFAULT '',
  used_bytes INTEGER NOT NULL DEFAULT 0,
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_proxies_default ON proxies(is_default);
`

// migrateProxies 建代理表并给 x_accounts 补 proxy_id 列（v19）。
// 必须在 migrateXAccounts 之后调用：新库的 x_accounts 由 migrateXAccounts 直接带上 proxy_id，
// 旧库在这里补列。检查与 ALTER 放在同一写事务里，避免多进程同时首次启动撞列。
func (s *Store) migrateProxies() error {
	if _, err := s.db.Exec(proxiesSchema); err != nil {
		return err
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback() // Commit 后为 no-op
	var exists int
	if err := tx.Get(&exists, `SELECT COUNT(*) FROM pragma_table_info('x_accounts') WHERE name = 'proxy_id'`); err != nil {
		return err
	}
	if exists == 0 {
		if _, err := tx.Exec(`ALTER TABLE x_accounts ADD COLUMN proxy_id INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_x_accounts_proxy_id ON x_accounts(proxy_id)`); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateProxiesFromLegacy 把旧配置迁移到代理列表（v19 一次性迁移，幂等）：
//   - app_config.proxy_url 非空 → 默认代理（API + 媒体用途）；
//   - 各账号上非空的 proxy URL → 复用或新建 API 用途代理，并写回 x_accounts.proxy_id；
//   - 重新计算 app_config.proxy_url 兼容镜像。
func (s *Store) migrateProxiesFromLegacy(exec migrationExecutor) error {
	now := time.Now().UTC()
	globalURL := ""
	var legacy struct {
		ProxyURL string `db:"proxy_url"`
	}
	if err := exec.Get(&legacy, `SELECT proxy_url FROM app_config WHERE id = 1`); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	} else {
		globalURL = strings.TrimSpace(legacy.ProxyURL)
	}
	var globalID int64
	if globalURL != "" {
		id, err := legacyProxyID(exec, globalURL, true, true, true, now)
		if err != nil {
			return err
		}
		globalID = id
	}
	var accounts []struct {
		ID    int64  `db:"id"`
		Proxy string `db:"proxy"`
	}
	if err := exec.Select(&accounts, `SELECT id, proxy FROM x_accounts WHERE proxy_id = 0 AND TRIM(proxy) <> ''`); err != nil {
		return err
	}
	for _, account := range accounts {
		raw := strings.TrimSpace(account.Proxy)
		if raw == "" {
			continue
		}
		var id int64
		if globalID != 0 && raw == globalURL {
			id = globalID
		} else {
			created, err := legacyProxyID(exec, raw, true, false, false, now)
			if err != nil {
				return err
			}
			id = created
		}
		if _, err := exec.Exec(`UPDATE x_accounts SET proxy_id = ? WHERE id = ?`, id, account.ID); err != nil {
			return err
		}
	}
	return syncLegacyProxyMirror(exec)
}

// legacyProxyID 按 URL 查找或新建迁移用代理。已存在时仅在 makeDefault 为真时补默认标记，
// 不修改其用途勾选（除新建外）。幂等：重复执行命中同一行。
func legacyProxyID(exec migrationExecutor, rawURL string, api, media, makeDefault bool, now time.Time) (int64, error) {
	var existing Proxy
	err := exec.Get(&existing, `SELECT * FROM proxies WHERE url = ?`, rawURL)
	if err == nil {
		if makeDefault && !existing.IsDefault {
			if _, err := exec.Exec(`UPDATE proxies SET is_default = 0, updated_at = ? WHERE is_default = 1 AND id <> ?`, now, existing.ID); err != nil {
				return 0, err
			}
			if _, err := exec.Exec(`UPDATE proxies SET is_default = 1, updated_at = ? WHERE id = ?`, now, existing.ID); err != nil {
				return 0, err
			}
		}
		return existing.ID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if makeDefault {
		if _, err := exec.Exec(`UPDATE proxies SET is_default = 0, updated_at = ? WHERE is_default = 1`, now); err != nil {
			return 0, err
		}
	}
	var id int64
	err = exec.Get(&id, `
INSERT INTO proxies (name, url, api, media, is_default, enabled, traffic_limit_bytes, reset_day, period_start, used_bytes, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, 1, 0, 1, ?, 0, ?, ?)
RETURNING id`,
		proxyHostLabel(rawURL), rawURL, api, media, makeDefault, ProxyPeriodStart(1, now), now, now)
	if err != nil {
		if isSQLiteUniqueViolation(err) {
			var existing Proxy
			if getErr := exec.Get(&existing, `SELECT * FROM proxies WHERE url = ?`, rawURL); getErr != nil {
				return 0, getErr
			}
			return existing.ID, nil
		}
		return 0, err
	}
	return id, nil
}

// legacyAPIProxyURL 返回兼容镜像使用的全局 API 代理 URL：仅取勾选了 API 用途的全局默认
// 代理；没有默认代理或默认代理未勾选 API 时为空（未绑定账号直连，保持旧 proxyUrl 清空语义）。
// 其他 api 用途代理只用于账号绑定，不会自动成为未绑定账号的出口。
func legacyAPIProxyURL(exec migrationExecutor) (string, error) {
	var rawURL string
	err := exec.Get(&rawURL, `SELECT url FROM proxies WHERE api = 1 AND is_default = 1 ORDER BY id ASC LIMIT 1`)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return rawURL, nil
}

// syncLegacyProxyMirror 把代理列表的全局 API 出口写回 app_config.proxy_url 兼容镜像。
func syncLegacyProxyMirror(exec migrationExecutor) error {
	mirror, err := legacyAPIProxyURL(exec)
	if err != nil {
		return err
	}
	_, err = exec.Exec(`UPDATE app_config SET proxy_url = ? WHERE id = 1`, mirror)
	return err
}

// syncProxyFromLegacyURL 把旧接口 PUT /api/config 提交的 proxyUrl 同步到代理列表：
//   - 空值：取消当前默认代理的默认标记（代理保留在列表中）；
//   - 命中已有代理：设为默认，并确保 API 与媒体用途、启用状态打开；
//   - 否则：更新当前默认代理的地址，或新建一个默认代理（API + 媒体用途）。
func syncProxyFromLegacyURL(exec migrationExecutor, oldURL, newURL string, now time.Time) error {
	oldURL = strings.TrimSpace(oldURL)
	newURL = strings.TrimSpace(newURL)
	if newURL == oldURL {
		return nil
	}
	if newURL == "" {
		if _, err := exec.Exec(`UPDATE proxies SET is_default = 0, updated_at = ? WHERE is_default = 1`, now); err != nil {
			return err
		}
		// 取消全局默认代理后，未绑定账号切回直连，清除旧的代理超限/停用锁。
		query, args := unlockProxyQuotaAccountsSQL(0, true)
		_, err := exec.Exec(query, args...)
		return err
	}
	if err := validateProxyURL(newURL); err != nil {
		return err
	}
	var existing Proxy
	err := exec.Get(&existing, `SELECT * FROM proxies WHERE url = ?`, newURL)
	if err == nil {
		if _, err := exec.Exec(`UPDATE proxies SET is_default = 0, updated_at = ? WHERE is_default = 1 AND id <> ?`, now, existing.ID); err != nil {
			return err
		}
		if _, err := exec.Exec(`UPDATE proxies SET is_default = 1, api = 1, media = 1, enabled = 1, updated_at = ? WHERE id = ?`, now, existing.ID); err != nil {
			return err
		}
		// 复用已有代理并重新启用/设为默认时，清除绑定账号和未绑定账号的旧锁。
		query, args := unlockProxyQuotaAccountsSQL(existing.ID, true)
		_, err := exec.Exec(query, args...)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var current Proxy
	err = exec.Get(&current, `SELECT * FROM proxies WHERE is_default = 1 ORDER BY id ASC LIMIT 1`)
	if err == nil {
		if _, err := exec.Exec(`UPDATE proxies SET url = ?, api = 1, media = 1, enabled = 1, updated_at = ? WHERE id = ?`, newURL, now, current.ID); err != nil {
			return err
		}
		if _, err := exec.Exec(`UPDATE x_accounts SET proxy = ?, updated_at = ? WHERE proxy_id = ?`, newURL, now, current.ID); err != nil {
			return err
		}
		// 地址变更后旧的超限/停用锁不再适用（含使用默认代理的未绑定账号）。
		query, args := unlockProxyQuotaAccountsSQL(current.ID, true)
		_, err := exec.Exec(query, args...)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := exec.Exec(`
INSERT INTO proxies (name, url, api, media, is_default, enabled, traffic_limit_bytes, reset_day, period_start, used_bytes, created_at, updated_at)
VALUES (?, ?, 1, 1, 1, 1, 0, 1, ?, 0, ?, ?)`,
		proxyHostLabel(newURL), newURL, ProxyPeriodStart(1, now), now, now); err != nil {
		return err
	}
	query, args := unlockProxyQuotaAccountsSQL(0, true)
	_, err = exec.Exec(query, args...)
	return err
}

func unlockProxyQuotaAccountsSQL(proxyID int64, includeUnbound bool) (string, []any) {
	if includeUnbound {
		if proxyID == 0 {
			return `DELETE FROM x_account_locks WHERE reason IN (?, ?) AND account_id IN (SELECT id FROM x_accounts WHERE proxy_id = 0)`,
				[]any{ProxyQuotaLockReason, ProxyDisabledLockReason}
		}
		return `DELETE FROM x_account_locks WHERE reason IN (?, ?) AND account_id IN (SELECT id FROM x_accounts WHERE proxy_id IN (?, 0))`,
			[]any{ProxyQuotaLockReason, ProxyDisabledLockReason, proxyID}
	}
	return `DELETE FROM x_account_locks WHERE reason IN (?, ?) AND account_id IN (SELECT id FROM x_accounts WHERE proxy_id = ?)`,
		[]any{ProxyQuotaLockReason, ProxyDisabledLockReason, proxyID}
}

// unlockProxyQuotaAccounts 清除绑定到 proxyID 的账号上由流量超限或代理停用写入的锁。
// includeUnbound 为 true 时一并清除未绑定账号（proxy_id = 0，跟随全局默认代理）的同类锁。
func unlockProxyQuotaAccounts(ctx context.Context, exec sqlx.ExecerContext, proxyID int64, includeUnbound bool) error {
	query, args := unlockProxyQuotaAccountsSQL(proxyID, includeUnbound)
	_, err := exec.ExecContext(ctx, query, args...)
	return err
}

// invalidateStoredConfigCache 清空 GetStoredConfig 的缓存，供代理表变更后刷新兼容镜像。
func (s *Store) invalidateStoredConfigCache() {
	s.configMu.Lock()
	s.configGen.Add(1)
	s.cachedStored = nil
	s.cachedStoredAt = time.Time{}
	s.configMu.Unlock()
}

// ListProxies 返回全部代理，按 id 升序。
func (s *Store) ListProxies(ctx context.Context) ([]Proxy, error) {
	proxies := []Proxy{}
	err := s.reader().SelectContext(ctx, &proxies, `SELECT * FROM proxies ORDER BY id ASC`)
	return proxies, err
}

// GetProxy 按 id 读取代理；不存在返回 ErrNotFound。
func (s *Store) GetProxy(ctx context.Context, id int64) (Proxy, error) {
	proxy := Proxy{}
	err := s.reader().GetContext(ctx, &proxy, `SELECT * FROM proxies WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Proxy{}, ErrNotFound("代理不存在", err)
	}
	return proxy, err
}

// CreateProxy 新建代理。URL 唯一；isDefault=true 时清掉其他代理的默认标记。
func (s *Store) CreateProxy(ctx context.Context, proxy Proxy) (Proxy, error) {
	proxy.URL = strings.TrimSpace(proxy.URL)
	if err := validateProxyURL(proxy.URL); err != nil {
		return Proxy{}, err
	}
	if err := validateProxyPurposes(proxy.API, proxy.Media); err != nil {
		return Proxy{}, err
	}
	if err := validateProxyLimit(proxy.TrafficLimitBytes); err != nil {
		return Proxy{}, err
	}
	if proxy.ResetDay == 0 {
		proxy.ResetDay = ProxyMinResetDay
	}
	if err := validateProxyResetDay(proxy.ResetDay); err != nil {
		return Proxy{}, err
	}
	proxy.Name = normalizeProxyName(proxy.Name, proxy.URL)
	now := time.Now().UTC()
	proxy.PeriodStart = ProxyPeriodStart(proxy.ResetDay, now)
	proxy.UsedBytes = 0
	proxy.CreatedAt = now
	proxy.UpdatedAt = now

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Proxy{}, err
	}
	defer tx.Rollback() // Commit 后为 no-op
	if proxy.IsDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE proxies SET is_default = 0, updated_at = ? WHERE is_default = 1`, now); err != nil {
			return Proxy{}, err
		}
	}
	var created Proxy
	err = tx.GetContext(ctx, &created, `
INSERT INTO proxies (name, url, api, media, is_default, enabled, traffic_limit_bytes, reset_day, period_start, used_bytes, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
RETURNING *`,
		proxy.Name, proxy.URL, proxy.API, proxy.Media, proxy.IsDefault, proxy.Enabled,
		proxy.TrafficLimitBytes, proxy.ResetDay, proxy.PeriodStart, now, now)
	if err != nil {
		if isSQLiteUniqueViolation(err) {
			return Proxy{}, ErrValidation("该代理地址已存在")
		}
		return Proxy{}, err
	}
	if created.IsDefault {
		if err := unlockProxyQuotaAccounts(ctx, tx, 0, true); err != nil {
			return Proxy{}, err
		}
	}
	if err := syncLegacyProxyMirror(tx); err != nil {
		return Proxy{}, err
	}
	if err := tx.Commit(); err != nil {
		return Proxy{}, err
	}
	s.invalidateStoredConfigCache()
	return created, nil
}

// UpdateProxy 部分更新代理。取消 API 用途前要求没有账号绑定；修改地址时同步更新
// 绑定账号的 proxy 冗余列；清掉绑定账号的超限锁（上限调高/重新启用后立即恢复）。
func (s *Store) UpdateProxy(ctx context.Context, id int64, patch ProxyPatch) (Proxy, error) {
	now := time.Now().UTC()
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Proxy{}, err
	}
	defer tx.Rollback() // Commit 后为 no-op

	current := Proxy{}
	if err := tx.GetContext(ctx, &current, `SELECT * FROM proxies WHERE id = ?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Proxy{}, ErrNotFound("代理不存在", err)
		}
		return Proxy{}, err
	}
	next := current
	if patch.Name != nil {
		next.Name = *patch.Name
	}
	urlProvided := false
	if patch.URLResolver != nil {
		resolvedURL, resolveErr := patch.URLResolver(current.URL)
		if resolveErr != nil {
			return Proxy{}, resolveErr
		}
		next.URL = strings.TrimSpace(resolvedURL)
		urlProvided = true
	} else if patch.URL != nil {
		next.URL = strings.TrimSpace(*patch.URL)
		urlProvided = true
	}
	if patch.API != nil {
		next.API = *patch.API
	}
	if patch.Media != nil {
		next.Media = *patch.Media
	}
	if patch.IsDefault != nil {
		next.IsDefault = *patch.IsDefault
	}
	if patch.Enabled != nil {
		next.Enabled = *patch.Enabled
	}
	if patch.TrafficLimitBytes != nil {
		next.TrafficLimitBytes = *patch.TrafficLimitBytes
	}
	if patch.ResetDay != nil {
		next.ResetDay = *patch.ResetDay
	}

	urlChanged := next.URL != current.URL
	if urlProvided || urlChanged {
		if err := validateProxyURL(next.URL); err != nil {
			return Proxy{}, err
		}
	}
	if err := validateProxyPurposes(next.API, next.Media); err != nil {
		return Proxy{}, err
	}
	if err := validateProxyLimit(next.TrafficLimitBytes); err != nil {
		return Proxy{}, err
	}
	if err := validateProxyResetDay(next.ResetDay); err != nil {
		return Proxy{}, err
	}
	if current.API && !next.API {
		var bound int
		if err := tx.GetContext(ctx, &bound, `SELECT COUNT(*) FROM x_accounts WHERE proxy_id = ?`, id); err != nil {
			return Proxy{}, err
		}
		if bound > 0 {
			return Proxy{}, ErrValidation(fmt.Sprintf("仍有 %d 个 X 账号绑定该代理，不能取消「API 获取」用途", bound))
		}
	}
	next.Name = normalizeProxyName(next.Name, next.URL)
	if next.ResetDay != current.ResetDay {
		next.PeriodStart = ProxyPeriodStart(next.ResetDay, now)
		if next.PeriodStart != current.PeriodStart {
			// 重置日变化导致进入新的计费周期：已用流量归零。
			next.UsedBytes = 0
		}
	}
	if next.IsDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE proxies SET is_default = 0, updated_at = ? WHERE is_default = 1 AND id <> ?`, now, id); err != nil {
			return Proxy{}, err
		}
	}
	updated := Proxy{}
	err = tx.GetContext(ctx, &updated, `
UPDATE proxies SET
  name = ?, url = ?, api = ?, media = ?, is_default = ?, enabled = ?,
  traffic_limit_bytes = ?, reset_day = ?, period_start = ?, used_bytes = ?, updated_at = ?
WHERE id = ?
RETURNING *`,
		next.Name, next.URL, next.API, next.Media, next.IsDefault, next.Enabled,
		next.TrafficLimitBytes, next.ResetDay, next.PeriodStart, next.UsedBytes, now, id)
	if err != nil {
		if isSQLiteUniqueViolation(err) {
			return Proxy{}, ErrValidation("该代理地址已存在")
		}
		return Proxy{}, err
	}
	if urlChanged {
		if _, err := tx.ExecContext(ctx, `UPDATE x_accounts SET proxy = ?, updated_at = ? WHERE proxy_id = ?`, next.URL, now, id); err != nil {
			return Proxy{}, err
		}
	}
	defaultChanged := next.IsDefault != current.IsDefault || (next.IsDefault && next.API != current.API)
	proxyUsable := next.Enabled && (urlChanged || next.TrafficLimitBytes == 0 || next.UsedBytes < next.TrafficLimitBytes)
	if proxyUsable {
		if err := unlockProxyQuotaAccounts(ctx, tx, id, next.IsDefault || defaultChanged); err != nil {
			return Proxy{}, err
		}
	} else if defaultChanged {
		if err := unlockProxyQuotaAccounts(ctx, tx, 0, true); err != nil {
			return Proxy{}, err
		}
	}
	if err := syncLegacyProxyMirror(tx); err != nil {
		return Proxy{}, err
	}
	if err := tx.Commit(); err != nil {
		return Proxy{}, err
	}
	s.invalidateStoredConfigCache()
	return updated, nil
}

// DeleteProxy 删除代理。仍有 X 账号绑定时拒绝删除（避免静默改变账号出口）。
func (s *Store) DeleteProxy(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // Commit 后为 no-op
	var current struct {
		IsDefault bool `db:"is_default"`
	}
	if err := tx.GetContext(ctx, &current, `SELECT is_default FROM proxies WHERE id = ?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound("代理不存在", sql.ErrNoRows)
		}
		return err
	}
	var bound int
	if err := tx.GetContext(ctx, &bound, `SELECT COUNT(*) FROM x_accounts WHERE proxy_id = ?`, id); err != nil {
		return err
	}
	if bound > 0 {
		return ErrValidation(fmt.Sprintf("仍有 %d 个 X 账号绑定该代理，请先解绑后再删除", bound))
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM proxies WHERE id = ?`, id); err != nil {
		return err
	}
	if current.IsDefault {
		if err := unlockProxyQuotaAccounts(ctx, tx, 0, true); err != nil {
			return err
		}
	}
	if err := syncLegacyProxyMirror(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateStoredConfigCache()
	return nil
}

// AddProxyUsage 把 delta 字节计入 proxyID 当前周期的已用流量。若库内 period_start 与
// 传入的 periodStart 不一致（已跨周期），则以 delta 作为新周期的起始用量。
func (s *Store) AddProxyUsage(ctx context.Context, id int64, periodStart string, delta int64, now time.Time) error {
	if delta <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE proxies SET
  used_bytes = CASE WHEN period_start = ? THEN used_bytes + ? ELSE ? END,
  period_start = ?,
  updated_at = ?
WHERE id = ? AND period_start <= ?`, periodStart, delta, delta, periodStart, now.UTC(), id, periodStart)
	return err
}

// AddProxyUsageForResetDay 仅在库内 reset_day 与调用方观察到的重置日一致时计入流量，
// 防止 UpdateProxy(ResetDay) 修改计费周期后，在途的旧周期 flush 覆盖新 period_start。
func (s *Store) AddProxyUsageForResetDay(ctx context.Context, id int64, resetDay int, periodStart string, delta int64, now time.Time) error {
	if delta <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE proxies SET
  used_bytes = CASE WHEN period_start = ? THEN used_bytes + ? ELSE ? END,
  period_start = ?,
  updated_at = ?
WHERE id = ? AND reset_day = ? AND period_start <= ?`, periodStart, delta, delta, periodStart, now.UTC(), id, resetDay, periodStart)
	return err
}

// ResetProxyUsage 进入新计费周期：已用流量清零并记录新的周期起始日。
func (s *Store) ResetProxyUsage(ctx context.Context, id int64, periodStart string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE proxies SET used_bytes = 0, period_start = ?, updated_at = ? WHERE id = ? AND period_start < ?`, periodStart, now.UTC(), id, periodStart)
	return err
}

// ResetProxyUsageForResetDay 仅在库内 reset_day 与调用方观察到的重置日一致时重置计费周期。
func (s *Store) ResetProxyUsageForResetDay(ctx context.Context, id int64, resetDay int, periodStart string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE proxies SET used_bytes = 0, period_start = ?, updated_at = ? WHERE id = ? AND reset_day = ? AND period_start < ?`, periodStart, now.UTC(), id, resetDay, periodStart)
	return err
}

// UnlockProxyQuotaAccounts 清除绑定到 proxyID 的账号上的「代理流量已达上限」/「代理已停用」锁。
// 若该代理是全局默认代理，同时解锁未绑定代理（proxy_id = 0）的账号。
func (s *Store) UnlockProxyQuotaAccounts(ctx context.Context, proxyID int64) error {
	_, err := s.db.ExecContext(ctx, `
DELETE FROM x_account_locks
WHERE reason IN (?, ?)
  AND account_id IN (
    SELECT id FROM x_accounts
    WHERE proxy_id = ?
       OR (proxy_id = 0 AND EXISTS (SELECT 1 FROM proxies WHERE id = ? AND is_default = 1))
  )`, ProxyQuotaLockReason, ProxyDisabledLockReason, proxyID, proxyID)
	return err
}

// ResolveOrCreateAPIProxy 把账号上提交的代理地址映射到代理列表：地址命中已有代理则复用
// （脱敏地址按打码值匹配），否则新建一个仅启用 API 用途的代理。submitted 可以是编辑页
// 回传的脱敏地址，stored 是账号当前绑定代理的真实地址，用于还原 userinfo。
func (s *Store) ResolveOrCreateAPIProxy(ctx context.Context, submitted, stored string) (Proxy, error) {
	submitted = strings.TrimSpace(submitted)
	if submitted == "" {
		return Proxy{}, ErrValidation("代理地址不能为空")
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Proxy{}, err
	}
	defer tx.Rollback() // Commit 后为 no-op
	proxy, created, err := resolveOrCreateAPIProxyTx(ctx, tx, submitted, stored)
	if err != nil {
		return Proxy{}, err
	}
	if !created {
		return proxy, nil
	}
	if err := tx.Commit(); err != nil {
		return Proxy{}, err
	}
	return proxy, nil
}

// resolveOrCreateAPIProxyTx 在写事务内解析或创建 API 用途代理。submitted 可以是脱敏地址，
// stored 是当前账号绑定代理的真实地址。返回的 created 表示本次是否新建了代理记录。
func resolveOrCreateAPIProxyTx(ctx context.Context, tx *sqlx.Tx, submitted, stored string) (Proxy, bool, error) {
	submitted = strings.TrimSpace(submitted)
	stored = strings.TrimSpace(stored)
	if stored == "" && strings.Contains(submitted, config.SecretPlaceholder) {
		var proxies []Proxy
		if err := tx.SelectContext(ctx, &proxies, `SELECT * FROM proxies ORDER BY id ASC`); err != nil {
			return Proxy{}, false, err
		}
		var matched *Proxy
		for i := range proxies {
			if config.RedactURLUserinfo(proxies[i].URL) == submitted {
				if matched != nil {
					return Proxy{}, false, ErrValidation("脱敏代理地址匹配到多个代理，请直接选择代理或填写完整地址")
				}
				matched = &proxies[i]
			}
		}
		if matched == nil {
			return Proxy{}, false, ErrValidation("脱敏代理地址未匹配到已有代理，请直接选择代理或填写完整地址")
		}
		if !matched.API {
			return Proxy{}, false, ErrValidation("该代理未启用「API 获取」用途，请在「设置 → 代理管理」中勾选后再绑定")
		}
		return *matched, false, nil
	}
	restored := config.RestoreURLUserinfo(submitted, stored)
	if err := validateProxyURL(restored); err != nil {
		return Proxy{}, false, err
	}
	var exact Proxy
	err := tx.GetContext(ctx, &exact, `SELECT * FROM proxies WHERE url = ?`, restored)
	if err == nil {
		if !exact.API {
			return Proxy{}, false, ErrValidation("该代理未启用「API 获取」用途，请在「设置 → 代理管理」中勾选后再绑定")
		}
		return exact, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Proxy{}, false, err
	}
	now := time.Now().UTC()
	created := Proxy{}
	err = tx.GetContext(ctx, &created, `
INSERT INTO proxies (name, url, api, media, is_default, enabled, traffic_limit_bytes, reset_day, period_start, used_bytes, created_at, updated_at)
VALUES (?, ?, 1, 0, 0, 1, 0, 1, ?, 0, ?, ?)
RETURNING *`,
		proxyHostLabel(restored), restored, ProxyPeriodStart(1, now), now, now)
	if err != nil {
		if isSQLiteUniqueViolation(err) {
			var existing Proxy
			if getErr := tx.GetContext(ctx, &existing, `SELECT * FROM proxies WHERE url = ?`, restored); getErr != nil {
				return Proxy{}, false, getErr
			}
			if !existing.API {
				return Proxy{}, false, ErrValidation("该代理未启用「API 获取」用途，请在「设置 → 代理管理」中勾选后再绑定")
			}
			return existing, false, nil
		}
		return Proxy{}, false, err
	}
	return created, true, nil
}

// ProxyAccountCounts 返回每个代理绑定的 X 账号数量（按 proxy_id 统计）。
func (s *Store) ProxyAccountCounts(ctx context.Context) (map[int64]int, error) {
	var rows []struct {
		ProxyID int64 `db:"proxy_id"`
		Count   int   `db:"count"`
	}
	if err := s.reader().SelectContext(ctx, &rows, `SELECT proxy_id, COUNT(*) AS count FROM x_accounts WHERE proxy_id > 0 GROUP BY proxy_id`); err != nil {
		return nil, err
	}
	counts := make(map[int64]int, len(rows))
	for _, row := range rows {
		counts[row.ProxyID] = row.Count
	}
	return counts, nil
}

// lookupAPIProxyTx 在账号写事务内按 proxy_id 读取代理并校验 API 用途。
func lookupAPIProxyTx(ctx context.Context, tx *sqlx.Tx, proxyID int64) (Proxy, error) {
	var p Proxy
	err := tx.GetContext(ctx, &p, `SELECT * FROM proxies WHERE id = ?`, proxyID)
	if errors.Is(err, sql.ErrNoRows) {
		return Proxy{}, ErrValidation("所选代理不存在")
	}
	if err != nil {
		return Proxy{}, err
	}
	if !p.API {
		return Proxy{}, ErrValidation("所选代理未启用「API 获取」用途")
	}
	return p, nil
}
