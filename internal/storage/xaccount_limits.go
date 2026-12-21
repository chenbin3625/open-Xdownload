package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const (
	DefaultDailyUserTweetsLimit = 1000
	DefaultDaily429Limit        = 10
	maxXAccountDailyLimit       = 1<<31 - 1
)

// XAccountDailyLimits 是每个账号继承的全局默认值，0 表示不限。
type XAccountDailyLimits struct {
	UserTweets int64 `db:"user_tweets" json:"userTweets"`
	HTTP429    int64 `db:"http_429" json:"http429"`
}

func migrateXAccountDailyLimits(exec migrationExecutor) error {
	_, err := exec.Exec(`
ALTER TABLE x_accounts ADD COLUMN daily_user_tweets_limit INTEGER NOT NULL DEFAULT -1;
ALTER TABLE x_accounts ADD COLUMN daily_429_limit INTEGER NOT NULL DEFAULT -1;
ALTER TABLE x_account_stats ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE x_account_stats ADD COLUMN rate_limited INTEGER NOT NULL DEFAULT 0;
UPDATE x_account_stats SET attempts = requests;
CREATE TABLE x_account_daily_limits (
  id INTEGER PRIMARY KEY CHECK(id = 1),
  user_tweets INTEGER NOT NULL,
  http_429 INTEGER NOT NULL
);
INSERT INTO x_account_daily_limits VALUES (1, ?, ?);`, DefaultDailyUserTweetsLimit, DefaultDaily429Limit)
	return err
}

func validXAccountLimit(limit, minimum int64) bool {
	return limit >= minimum && limit <= maxXAccountDailyLimit
}

func (s *Store) GetXAccountDailyLimits(ctx context.Context) (XAccountDailyLimits, error) {
	var limits XAccountDailyLimits
	err := s.reader().GetContext(ctx, &limits, `SELECT user_tweets, http_429 FROM x_account_daily_limits WHERE id = 1`)
	return limits, err
}

func (s *Store) UpdateXAccountDailyLimits(ctx context.Context, userTweets, http429 *int64) (XAccountDailyLimits, error) {
	if (userTweets != nil && !validXAccountLimit(*userTweets, 0)) || (http429 != nil && !validXAccountLimit(*http429, 0)) {
		return XAccountDailyLimits{}, ErrValidation("每日上限必须是 0 至 2147483647 之间的整数")
	}
	var limits XAccountDailyLimits
	err := s.db.GetContext(ctx, &limits, `
UPDATE x_account_daily_limits SET user_tweets = COALESCE(?, user_tweets), http_429 = COALESCE(?, http_429)
WHERE id = 1 RETURNING user_tweets, http_429`, userTweets, http429)
	return limits, err
}

// XAccountRequestBlock 合并上游冷却和日预算。Daily 表示日预算也已耗尽；Reason 为命中锁的原因。
type XAccountRequestBlock struct {
	Until  time.Time
	Daily  bool
	Reason string
}

type xAccountRequestUsage struct {
	ID             int64  `db:"id"`
	Attempts       int64  `db:"attempts"`
	RateLimited    int64  `db:"rate_limited"`
	UserTweets     int64  `db:"user_tweets"`
	HTTP429        int64  `db:"http_429"`
	Upstream       string `db:"upstream"`
	UpstreamReason string `db:"upstream_reason"`
}

const xAccountRequestUsageQuery = `
SELECT a.id,
  COALESCE((SELECT stat.attempts FROM x_account_stats stat
    WHERE stat.account_id = a.id AND stat.day = ? AND stat.queue = 'UserTweets'), 0) AS attempts,
  COALESCE((SELECT SUM(stat.rate_limited) FROM x_account_stats stat
    WHERE stat.account_id = a.id AND stat.day = ?), 0) AS rate_limited,
  COALESCE(NULLIF(a.daily_user_tweets_limit, -1), limits.user_tweets) AS user_tweets,
  COALESCE(NULLIF(a.daily_429_limit, -1), limits.http_429) AS http_429,
  COALESCE((SELECT l.until FROM x_account_locks l
    WHERE l.account_id = a.id AND l.queue IN (?, '*') AND l.until > ?
    ORDER BY l.until DESC, CASE WHEN l.queue = '*' THEN 0 ELSE 1 END ASC
    LIMIT 1), '') AS upstream,
  COALESCE((SELECT l.reason FROM x_account_locks l
    WHERE l.account_id = a.id AND l.queue IN (?, '*') AND l.until > ?
    ORDER BY l.until DESC, CASE WHEN l.queue = '*' THEN 0 ELSE 1 END ASC
    LIMIT 1), '') AS upstream_reason
FROM x_accounts a CROSS JOIN x_account_daily_limits limits WHERE a.active = 1 AND limits.id = 1`

func (usage xAccountRequestUsage) block(queue string, now time.Time) XAccountRequestBlock {
	upstream, _ := parseStoredTimestamp(usage.Upstream)
	if (usage.HTTP429 > 0 && usage.RateLimited >= usage.HTTP429) ||
		(queue == "UserTweets" && usage.UserTweets > 0 && usage.Attempts >= usage.UserTweets) {
		year, month, day := now.UTC().Date()
		midnight := time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
		reason := ""
		if upstream.After(midnight) {
			midnight = upstream
			reason = usage.UpstreamReason
		}
		return XAccountRequestBlock{Until: midnight, Daily: true, Reason: reason}
	}
	return XAccountRequestBlock{Until: upstream, Reason: usage.UpstreamReason}
}

// XAccountRequestBlocks 返回指定接口当前被阻止的活跃账号，供选号和计算恢复时间。
func (s *Store) XAccountRequestBlocks(ctx context.Context, queue string, now time.Time) (map[int64]XAccountRequestBlock, error) {
	day := now.UTC().Format("2006-01-02")
	nowText := formatSortableTime(now)
	var usage []xAccountRequestUsage
	if err := s.reader().SelectContext(ctx, &usage, xAccountRequestUsageQuery, day, day, queue, nowText, queue, nowText); err != nil {
		return nil, err
	}
	blocks := make(map[int64]XAccountRequestBlock)
	for _, account := range usage {
		if block := account.block(queue, now); !block.Until.IsZero() {
			blocks[account.ID] = block
		}
	}
	return blocks, nil
}

func (s *Store) XAccountRequestBlock(ctx context.Context, id int64, queue string, now time.Time) (XAccountRequestBlock, error) {
	day := now.UTC().Format("2006-01-02")
	nowText := formatSortableTime(now)
	var usage xAccountRequestUsage
	err := s.reader().GetContext(ctx, &usage, xAccountRequestUsageQuery+` AND a.id = ?`, day, day, queue, nowText, queue, nowText, id)
	if errors.Is(err, sql.ErrNoRows) {
		return XAccountRequestBlock{}, ErrXAccountUnavailable
	}
	if err != nil {
		return XAccountRequestBlock{}, err
	}
	return usage.block(queue, now), nil
}

var ErrXAccountUnavailable = errors.New("X 账号已停用、删除或更换凭据")

// ReserveXAccountRequest 在同一个 SQLite 写事务里检查限制并预占一次发送额度。
func (s *Store) ReserveXAccountRequest(ctx context.Context, id int64, token, queue string, now time.Time) (XAccountRequestBlock, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return XAccountRequestBlock{}, err
	}
	defer tx.Rollback()
	day := now.UTC().Format("2006-01-02")
	nowText := formatSortableTime(now)
	var usage xAccountRequestUsage
	err = tx.GetContext(ctx, &usage, xAccountRequestUsageQuery+` AND a.id = ? AND a.auth_token = ?`, day, day, queue, nowText, queue, nowText, id, token)
	if errors.Is(err, sql.ErrNoRows) {
		return XAccountRequestBlock{}, ErrXAccountUnavailable
	}
	if err != nil {
		return XAccountRequestBlock{}, err
	}
	if block := usage.block(queue, now); !block.Until.IsZero() {
		return block, nil
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO x_account_stats (account_id, queue, day, attempts) VALUES (?, ?, ?, 1)
ON CONFLICT(account_id, queue, day) DO UPDATE SET attempts = attempts + 1`, id, queue, day)
	if err != nil {
		return XAccountRequestBlock{}, err
	}
	return XAccountRequestBlock{}, tx.Commit()
}

// RecordXAccount429 在响应所在的 UTC 日计数，并原子保留对应接口的上游冷却。
func (s *Store) RecordXAccount429(ctx context.Context, id int64, queue string, now, reset time.Time) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
INSERT INTO x_account_stats (account_id, queue, day, rate_limited) VALUES (?, ?, ?, 1)
ON CONFLICT(account_id, queue, day) DO UPDATE SET rate_limited = rate_limited + 1`, id, queue, now.UTC().Format("2006-01-02"))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, lockXAccountSQL, id, queue, formatSortableTime(reset), "rate limit"); err != nil {
		return err
	}
	return tx.Commit()
}
