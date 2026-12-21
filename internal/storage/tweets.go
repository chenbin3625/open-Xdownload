package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/jmoiron/sqlx"
)

type ArchiveMode string

const (
	ArchiveMedia  ArchiveMode = "media"
	ArchiveTweets ArchiveMode = "tweets"
	ArchiveBoth   ArchiveMode = "both"
)

func (m ArchiveMode) Valid() bool {
	return m == "" || m == ArchiveMedia || m == ArchiveTweets || m == ArchiveBoth
}
func (m ArchiveMode) Normalized() ArchiveMode {
	if m == "" {
		return ArchiveMedia
	}
	return m
}
func (m ArchiveMode) IncludesTweets() bool { return m == ArchiveTweets || m == ArchiveBoth }

type ArchivedTweet struct {
	parser.TweetData
	JobIDs      []int64          `json:"jobIds"`
	BodyStatus  string           `json:"bodyStatus"`
	MediaStatus string           `json:"mediaStatus"`
	MediaError  string           `json:"mediaError,omitempty"`
	Downloads   []DownloadRecord `json:"downloads"`
	ArchivedAt  time.Time        `json:"archivedAt"`
	Starred     bool             `json:"starred"`
}

type TweetFilter struct {
	Sort, Retweets                                          string
	Search, Author, From, To, MediaType, ID, ConversationID string
	JobID                                                   int64
	Starred                                                 *bool
	Page, PageSize                                          int
	// CursorMode 开启游标（keyset）分页：忽略 Page/OFFSET，按 Cursor 指向的
	// 最后一条排序键继续取下一页。Cursor 为空表示游标模式的第一页（照常 COUNT），
	// 非空时跳过 COUNT，Pagination.Total/TotalPages 返回 0。
	CursorMode bool
	Cursor     string
	// AnchorMonth 只在游标模式的第一页（Cursor 为空）生效：从该年月（UTC）开始列出，
	// 用于时间导航跳转到尚未加载的月份。同样跳过 COUNT，仅支持按发布时间排序。
	AnchorMonth time.Time
}
type TweetPage struct {
	Items      []ArchivedTweet `json:"items"`
	Pagination Pagination      `json:"pagination"`
	// 仅游标模式填充；由 HTTP 层按需输出，避免改变旧分页接口的 JSON 形状。
	NextCursor string `json:"-"`
	HasMore    bool   `json:"-"`
}
type TweetAuthor struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

const (
	legacyTweetPublishedAtPredicate = `published_at <> '' AND (length(published_at) <> 30 OR substr(published_at, 11, 1) <> 'T' OR substr(published_at, 30, 1) <> 'Z')`
	legacyTweetUpdatedAtPredicate   = `updated_at <> '' AND (length(updated_at) <> 30 OR substr(updated_at, 11, 1) <> 'T' OR substr(updated_at, 30, 1) <> 'Z')`
)

func (s *Store) invalidateTweetAuthorsCache() {
	s.tweetAuthorsGen.Add(1)
	s.tweetAuthorsMu.Lock()
	s.tweetAuthorsCache = nil
	s.tweetAuthorsIndex = nil
	s.tweetAuthorsOK = false
	s.tweetAuthorsGenBuilt = 0
	s.tweetAuthorsMaxRowID = 0
	s.tweetAuthorsMu.Unlock()
}

func (s *Store) hasLegacyTweetPublishedAt(ctx context.Context) bool {
	// 未运行 ANALYZE 时 SQLite 可能选择扫描完整的 idx_tweets_starred。
	// 这里仅需判断旧时间戳部分索引是否为空。
	var exists bool
	err := s.reader().GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM tweets INDEXED BY idx_tweets_legacy_published_at WHERE `+legacyTweetPublishedAtPredicate+`)`)
	return err != nil || exists
}

func (s *Store) hasLegacyTweetTimestamps(ctx context.Context) bool {
	if s.hasLegacyTweetPublishedAt(ctx) {
		return true
	}
	var exists bool
	// 旧库迁移完成后该部分索引为空。显式指定索引，避免 SQLite 在大表上
	// 选择扫描 tweets 或其它低选择性索引。
	err := s.reader().GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM tweets INDEXED BY idx_tweets_legacy_updated_at WHERE `+legacyTweetUpdatedAtPredicate+`)`)
	return err != nil || exists
}

type archivedTweetAuthor struct {
	authorID   string
	screenName string
	authorName string
	// root 为 false 表示关联推文的作者：它们不会单独出现在作者列表里。
	root bool
}

type archivedTweetSummary struct {
	ids      []string
	authors  []archivedTweetAuthor
	maxRowID int64
}

func (s *Store) noteArchivedTweetAuthors(authors []archivedTweetAuthor, maxRowID int64) {
	if len(authors) == 0 {
		return
	}
	s.tweetAuthorsMu.Lock()
	defer s.tweetAuthorsMu.Unlock()
	if !s.tweetAuthorsOK {
		// 冷缓存状态下可能有并发 ListTweetAuthors 正在扫描旧数据；递增代数防止其把
		// 写入前的旧作者列表回填进缓存（即便 maxRowID 未变化，例如旧推文作者改名）。
		s.tweetAuthorsGen.Add(1)
		return
	}
	for _, a := range authors {
		if a.screenName == "" {
			continue
		}
		key := a.authorID
		if key == "" {
			key = "sn:" + strings.ToLower(a.screenName)
		}
		existing, ok := s.tweetAuthorsIndex[key]
		if !ok && !a.root {
			// 只经由转推/引用/回复出现的作者不进入列表；已在列表中的作者改名仍需失效。
			continue
		}
		if !ok || existing.Value != a.screenName || existing.Label != a.authorName {
			s.tweetAuthorsGen.Add(1)
			s.tweetAuthorsCache = nil
			s.tweetAuthorsIndex = nil
			s.tweetAuthorsOK = false
			s.tweetAuthorsGenBuilt = 0
			s.tweetAuthorsMaxRowID = 0
			return
		}
	}
	if maxRowID > s.tweetAuthorsMaxRowID {
		s.tweetAuthorsMaxRowID = maxRowID
	}
}

func (s *Store) anyTweetHasDownload(ctx context.Context, tweetIDs []string) bool {
	if len(tweetIDs) == 0 {
		return false
	}
	unique := make([]string, 0, len(tweetIDs))
	seen := make(map[string]struct{}, len(tweetIDs))
	for _, id := range tweetIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return false
	}
	for start := 0; start < len(unique); start += deleteChunkSize {
		chunk := unique[start:min(start+deleteChunkSize, len(unique))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		var exists bool
		if err := s.reader().GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM downloads WHERE tweet_id IN (`+sqlPlaceholders(len(chunk))+`) AND tweet_id <> '')`, args...); err != nil {
			return true
		}
		if exists {
			return true
		}
	}
	return false
}

func (s *Store) invalidateTweetSummaryCache() {
	s.tweetSummaryGen.Add(1)
	s.tweetSummaryMu.Lock()
	s.tweetSummaryTotal = 0
	s.tweetSummaryMonths = nil
	s.tweetSummaryOK = false
	s.tweetSummaryGenBuilt = 0
	s.tweetSummaryMaxRowID = 0
	s.tweetSummaryMu.Unlock()
}

func (s *Store) ListTweetAuthors(ctx context.Context) ([]TweetAuthor, error) {
	var maxRowID int64
	if err := s.reader().GetContext(ctx, &maxRowID, `SELECT COALESCE(MAX(rowid), 0) FROM tweets`); err != nil {
		return nil, err
	}
	gen := s.tweetAuthorsGen.Load()
	s.tweetAuthorsMu.RLock()
	if s.tweetAuthorsOK && s.tweetAuthorsGenBuilt == gen && s.tweetAuthorsMaxRowID == maxRowID {
		cached := append([]TweetAuthor(nil), s.tweetAuthorsCache...)
		s.tweetAuthorsMu.RUnlock()
		return cached, nil
	}
	s.tweetAuthorsMu.RUnlock()

	s.tweetAuthorsBuildMu.Lock()
	defer s.tweetAuthorsBuildMu.Unlock()

	if err := s.reader().GetContext(ctx, &maxRowID, `SELECT COALESCE(MAX(rowid), 0) FROM tweets`); err != nil {
		return nil, err
	}
	gen = s.tweetAuthorsGen.Load()
	s.tweetAuthorsMu.RLock()
	if s.tweetAuthorsOK && s.tweetAuthorsGenBuilt == gen && s.tweetAuthorsMaxRowID == maxRowID {
		cached := append([]TweetAuthor(nil), s.tweetAuthorsCache...)
		s.tweetAuthorsMu.RUnlock()
		return cached, nil
	}
	s.tweetAuthorsMu.RUnlock()

	type authorRow struct {
		AuthorKey string `db:"author_key"`
		Value     string `db:"value"`
		Label     string `db:"label"`
	}
	rows := []authorRow{}
	// 沿部分索引 idx_tweets_root_author(author_id, screen_name) WHERE is_root = 1 做递归跳跃扫描
	// （Loose Index Scan），只访问每个不同 author_id 一次，再通过 idx_tweets_authors_cover 取最新
	// 昵称与用户名，避免在数十万推文上全量扫描窗口排序。
	query := `
WITH RECURSIVE root_author_ids(author_id) AS (
	SELECT MIN(author_id) FROM tweets WHERE is_root = 1 AND author_id > ''
	UNION ALL
	SELECT (
		SELECT MIN(t.author_id) FROM tweets t
		WHERE t.is_root = 1 AND t.author_id > root_author_ids.author_id
	)
	FROM root_author_ids
	WHERE root_author_ids.author_id IS NOT NULL
),
root_named AS (
	SELECT r.author_id AS author_key,
		(
			SELECT t.screen_name FROM tweets t
			WHERE t.author_id = r.author_id AND t.screen_name <> ''
			ORDER BY t.published_at DESC, t.updated_at DESC, t.id DESC
			LIMIT 1
		) AS value,
		(
			SELECT t.author_name FROM tweets t
			WHERE t.author_id = r.author_id AND t.screen_name <> ''
			ORDER BY t.published_at DESC, t.updated_at DESC, t.id DESC
			LIMIT 1
		) AS label
	FROM root_author_ids r
	WHERE r.author_id IS NOT NULL
)
SELECT author_key, value, label FROM (
	SELECT author_key, value, label FROM root_named WHERE value IS NOT NULL AND value <> ''
	UNION ALL
	SELECT 'sn:' || lower(screen_name) AS author_key, screen_name AS value, author_name AS label
	FROM (
		SELECT screen_name, author_name,
			ROW_NUMBER() OVER (
				PARTITION BY lower(screen_name)
				ORDER BY published_at DESC, updated_at DESC, id DESC
			) AS rn
		FROM tweets
		WHERE screen_name <> '' AND author_id = ''
			AND lower(screen_name) IN (SELECT lower(screen_name) FROM tweets WHERE is_root = 1 AND author_id = '')
	)
	WHERE rn = 1
)
ORDER BY lower(value), value`
	if s.hasLegacyTweetTimestamps(ctx) {
		query = `
SELECT author_key, screen_name AS value, author_name AS label
FROM (
	SELECT CASE WHEN author_id <> '' THEN author_id ELSE 'sn:' || lower(screen_name) END AS author_key,
		screen_name, author_name,
		ROW_NUMBER() OVER (
			PARTITION BY CASE WHEN author_id <> '' THEN author_id ELSE lower(screen_name) END
			ORDER BY COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', published_at), published_at) DESC,
				published_at DESC,
				COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', updated_at), updated_at) DESC,
				updated_at DESC,
				id DESC
		) AS rn
	FROM tweets
	WHERE screen_name <> '' AND (
		(author_id <> '' AND author_id IN (SELECT author_id FROM tweets WHERE is_root = 1 AND author_id <> ''))
		OR (author_id = '' AND lower(screen_name) IN (SELECT lower(screen_name) FROM tweets WHERE is_root = 1 AND author_id = ''))
	)
)
WHERE rn = 1
ORDER BY lower(screen_name), screen_name`
	}
	if err := s.reader().SelectContext(ctx, &rows, query); err != nil {
		return nil, err
	}
	authors := make([]TweetAuthor, len(rows))
	index := make(map[string]TweetAuthor, len(rows))
	for i, row := range rows {
		item := TweetAuthor{Value: row.Value, Label: row.Label}
		authors[i] = item
		index[row.AuthorKey] = item
	}

	var afterMaxRowID int64
	if err := s.reader().GetContext(ctx, &afterMaxRowID, `SELECT COALESCE(MAX(rowid), 0) FROM tweets`); err == nil && afterMaxRowID == maxRowID && s.tweetAuthorsGen.Load() == gen {
		s.tweetAuthorsMu.Lock()
		if s.tweetAuthorsGen.Load() == gen {
			s.tweetAuthorsCache = append([]TweetAuthor(nil), authors...)
			s.tweetAuthorsIndex = index
			s.tweetAuthorsOK = true
			s.tweetAuthorsGenBuilt = gen
			s.tweetAuthorsMaxRowID = maxRowID
		}
		s.tweetAuthorsMu.Unlock()
	}
	return authors, nil
}

// backfillTweetsIsRoot 为 v19 之前的库推断 is_root。旧库没有记录推文是被直接抓取还是
// 作为关联推文写入，这里按 tweet_relations 推断：被其他推文引用（转推原文、引用、
// 回复父推文）的推文，若其作者没有任何未被引用的推文、也不是单条链接/长串任务直接
// 指向的作者，则标为关联推文。作者列表按"作者是否有 is_root=1 的推文"过滤，因此只要
// 作者判定正确即可，不需要逐条精确。旧库里长串任务中他人的回复无法与目标区分，保持 1。
func backfillTweetsIsRoot(exec migrationExecutor) error {
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS temp.backfill_related_ids`,
		`DROP TABLE IF EXISTS temp.backfill_root_authors`,
		`CREATE TEMP TABLE backfill_related_ids(id TEXT PRIMARY KEY) WITHOUT ROWID`,
		`INSERT OR IGNORE INTO backfill_related_ids(id) SELECT related_id FROM tweet_relations WHERE related_id <> ''`,
		`CREATE TEMP TABLE backfill_root_authors(author_key TEXT PRIMARY KEY) WITHOUT ROWID`,
		`INSERT OR IGNORE INTO backfill_root_authors(author_key)
SELECT CASE WHEN author_id <> '' THEN author_id ELSE 'sn:' || lower(screen_name) END
FROM tweets WHERE id NOT IN (SELECT id FROM backfill_related_ids)`,
		// 单条链接/长串任务直接指向的推文即使也被别人转推过，仍是任务目标。
		`INSERT OR IGNORE INTO backfill_root_authors(author_key)
SELECT CASE WHEN t.author_id <> '' THEN t.author_id ELSE 'sn:' || lower(t.screen_name) END
FROM tweets t
JOIN tweet_jobs tj ON tj.tweet_id = t.id
JOIN jobs j ON j.id = tj.job_id
WHERE j.kind IN ('tweet_link', 'thread') AND instr(j.input, t.id) > 0`,
		`UPDATE tweets SET is_root = 0
WHERE id IN (SELECT id FROM backfill_related_ids)
	AND (CASE WHEN author_id <> '' THEN author_id ELSE 'sn:' || lower(screen_name) END) NOT IN (SELECT author_key FROM backfill_root_authors)`,
		`DROP TABLE temp.backfill_related_ids`,
		`DROP TABLE temp.backfill_root_authors`,
	} {
		if _, err := exec.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

type TweetSync struct {
	UserID    string    `json:"userId" db:"user_id"`
	LastID    string    `json:"lastId" db:"last_id"`
	Cursor    string    `json:"cursor" db:"cursor"`
	HeadID    string    `json:"headId" db:"head_id"`
	Status    string    `json:"status" db:"status"`
	Error     string    `json:"error" db:"error"`
	Count     int       `json:"count" db:"count"`
	UpdatedAt time.Time `json:"updatedAt" db:"updated_at"`
}

func (s *Store) migrateArchive() error {
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, col := range []struct{ name, definition string }{{"archive_mode", "TEXT NOT NULL DEFAULT 'media'"}, {"backfill", "BOOLEAN NOT NULL DEFAULT 0"}, {"batch_size", "INTEGER NOT NULL DEFAULT 0"}} {
		var count int
		if err := tx.Get(&count, `SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name=?`, col.name); err != nil {
			return err
		}
		if count == 0 {
			if _, err := tx.Exec(`ALTER TABLE jobs ADD COLUMN ` + col.name + ` ` + col.definition); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(`
CREATE TABLE IF NOT EXISTS tweets (
 id TEXT PRIMARY KEY, author_id TEXT NOT NULL, screen_name TEXT NOT NULL,
 author_name TEXT NOT NULL, body TEXT NOT NULL, published_at DATETIME NOT NULL,
 payload TEXT NOT NULL, archived_at DATETIME NOT NULL, updated_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tweets_date ON tweets(published_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS idx_tweets_author ON tweets(author_id, published_at DESC, id DESC);
-- 全文归档重放按 author_id 过滤、按 id 排序翻页；idx_tweets_author 的
-- 第二列是 published_at，无法避免临时排序。索引必须建在 tweets 表之后
-- （addMissingIndexes 早于本迁移执行）。
CREATE INDEX IF NOT EXISTS idx_tweets_author_id ON tweets(author_id, id);
CREATE TABLE IF NOT EXISTS tweet_relations (
 tweet_id TEXT NOT NULL REFERENCES tweets(id), relation TEXT NOT NULL, related_id TEXT NOT NULL,
 PRIMARY KEY(tweet_id,relation,related_id)
);
CREATE TABLE IF NOT EXISTS tweet_jobs (
 tweet_id TEXT NOT NULL REFERENCES tweets(id), job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
 body_status TEXT NOT NULL DEFAULT 'archived', media_status TEXT NOT NULL DEFAULT 'pending',
 media_error TEXT NOT NULL DEFAULT '', PRIMARY KEY(tweet_id,job_id)
);
DROP INDEX IF EXISTS idx_tweet_jobs_job;
CREATE TABLE IF NOT EXISTS archive_media (
 id TEXT PRIMARY KEY, media_type TEXT NOT NULL, source_url TEXT NOT NULL, payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS tweet_media (
 tweet_id TEXT NOT NULL REFERENCES tweets(id), media_id TEXT NOT NULL REFERENCES archive_media(id),
 position INTEGER NOT NULL, PRIMARY KEY(tweet_id,media_id)
);
CREATE TABLE IF NOT EXISTS tweet_sync (
 user_id TEXT PRIMARY KEY, last_id TEXT NOT NULL DEFAULT '', cursor TEXT NOT NULL DEFAULT '',
 head_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'idle', error TEXT NOT NULL DEFAULT '',
 count INTEGER NOT NULL DEFAULT 0, updated_at DATETIME NOT NULL
);
`)
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, definition string }{
		{"like_count", "INTEGER NOT NULL DEFAULT 0"},
		{"retweet_count", "INTEGER NOT NULL DEFAULT 0"},
		{"reply_count", "INTEGER NOT NULL DEFAULT 0"},
		{"bookmark_count", "INTEGER NOT NULL DEFAULT 0"},
		{"view_count", "INTEGER NOT NULL DEFAULT 0"},
		{"starred", "BOOLEAN NOT NULL DEFAULT 0"},
		{"conversation_id", "TEXT NOT NULL DEFAULT ''"},
		{"alt_texts", "TEXT NOT NULL DEFAULT ''"},
		// is_root 标记任务直接抓取的推文（时间线/搜索/书签/单条链接等的条目本身）；
		// 仅作为转推原文、引用或回复父推文写入的关联推文为 0。旧库由
		// backfill_tweets_is_root 迁移推断。
		{"is_root", "BOOLEAN NOT NULL DEFAULT 1"},
	} {
		var count int
		if err := tx.Get(&count, `SELECT COUNT(*) FROM pragma_table_info('tweets') WHERE name=?`, col.name); err != nil {
			return err
		}
		if count == 0 {
			if _, err := tx.Exec(`ALTER TABLE tweets ADD COLUMN ` + col.name + ` ` + col.definition); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`
CREATE INDEX IF NOT EXISTS idx_tweets_conversation ON tweets(conversation_id, published_at ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_tweets_starred ON tweets(starred, published_at DESC, id DESC);
DROP INDEX IF EXISTS idx_tweets_likes;
CREATE INDEX IF NOT EXISTS idx_tweets_legacy_published_at ON tweets(id)
	WHERE published_at <> '' AND (length(published_at) <> 30 OR substr(published_at, 11, 1) <> 'T' OR substr(published_at, 30, 1) <> 'Z');
CREATE INDEX IF NOT EXISTS idx_tweets_legacy_updated_at ON tweets(id)
	WHERE updated_at <> '' AND (length(updated_at) <> 30 OR substr(updated_at, 11, 1) <> 'T' OR substr(updated_at, 30, 1) <> 'Z');
CREATE INDEX IF NOT EXISTS idx_tweets_screen_name_lower ON tweets(lower(screen_name), published_at DESC, id DESC);
DROP INDEX IF EXISTS idx_tweets_id_author;
CREATE INDEX IF NOT EXISTS idx_tweets_id_author_published ON tweets(id, screen_name, author_name, published_at);
CREATE INDEX IF NOT EXISTS idx_tweets_likes_date ON tweets(like_count DESC, published_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_tweets_retweets_date ON tweets(retweet_count DESC, published_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_tweets_views_date ON tweets(view_count DESC, published_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_tweets_authors_cover ON tweets(author_id, published_at DESC, updated_at DESC, id DESC, screen_name, author_name) WHERE screen_name <> '';
-- 作者列表只收录有任务直接抓取推文（is_root=1）的作者。
CREATE INDEX IF NOT EXISTS idx_tweets_root_author ON tweets(author_id, screen_name) WHERE is_root = 1;
CREATE INDEX IF NOT EXISTS idx_tweet_relations_rel_tweet ON tweet_relations(relation, tweet_id);
CREATE INDEX IF NOT EXISTS idx_tweet_relations_related_id ON tweet_relations(related_id);
CREATE INDEX IF NOT EXISTS idx_archive_media_type_id ON archive_media(media_type, id);
CREATE INDEX IF NOT EXISTS idx_tweet_media_media_tweet ON tweet_media(media_id, tweet_id);
CREATE INDEX IF NOT EXISTS idx_tweet_jobs_job_tweet ON tweet_jobs(job_id, tweet_id);
CREATE INDEX IF NOT EXISTS idx_tweet_jobs_pending ON tweet_jobs(job_id, tweet_id) WHERE media_status = 'pending';
CREATE VIRTUAL TABLE IF NOT EXISTS tweets_fts USING fts5(tweet_id UNINDEXED, screen_name, author_name, body, alt_texts, tokenize='trigram');
`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) backfillTweetsFTS(exec migrationExecutor) error {
	if _, err := exec.Exec(`DELETE FROM tweets_fts`); err != nil {
		return err
	}
	_, err := exec.Exec(`
INSERT INTO tweets_fts(rowid, tweet_id, screen_name, author_name, body, alt_texts)
SELECT rowid, id, screen_name, author_name, body, alt_texts FROM tweets`)
	return err
}

// rebuildTweetsFTSTrigramRowid 一次性把历史库的 tweets_fts 从 unicode61 或错位 rowid
// 升级为 tokenize='trigram' 且 rowid 与 tweets.rowid 严格对齐的全量索引。
func (s *Store) rebuildTweetsFTSTrigramRowid(exec migrationExecutor) error {
	var tableSQL string
	err := exec.Get(&tableSQL, `SELECT sql FROM sqlite_master WHERE type='table' AND name='tweets_fts'`)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	needsRecreate := !strings.Contains(strings.ToLower(tableSQL), "trigram")
	if needsRecreate {
		if _, err := exec.Exec(`DROP TABLE IF EXISTS tweets_fts`); err != nil {
			return err
		}
		if _, err := exec.Exec(`CREATE VIRTUAL TABLE tweets_fts USING fts5(tweet_id UNINDEXED, screen_name, author_name, body, alt_texts, tokenize='trigram')`); err != nil {
			return err
		}
		return s.backfillTweetsFTS(exec)
	}
	var tweetCount, ftsCount int
	if err := exec.Get(&tweetCount, `SELECT COUNT(*) FROM tweets`); err != nil {
		return err
	}
	if err := exec.Get(&ftsCount, `SELECT COUNT(*) FROM tweets_fts`); err != nil {
		return err
	}
	if tweetCount != ftsCount {
		return s.backfillTweetsFTS(exec)
	}
	if tweetCount == 0 {
		return nil
	}
	var misaligned bool
	if err := exec.Get(&misaligned, `SELECT EXISTS(SELECT 1 FROM tweets t WHERE NOT EXISTS (SELECT 1 FROM tweets_fts f WHERE f.rowid = t.rowid AND f.tweet_id = t.id))`); err != nil {
		return err
	}
	if misaligned {
		return s.backfillTweetsFTS(exec)
	}
	return nil
}

func collectTweetAltTexts(tweet parser.TweetData) string {
	parts := make([]string, 0, len(tweet.Media))
	for _, m := range tweet.Media {
		if alt := strings.TrimSpace(m.AltText); alt != "" {
			parts = append(parts, alt)
		}
	}
	if tweet.Article != nil {
		if t := strings.TrimSpace(tweet.Article.Title); t != "" {
			parts = append(parts, t)
		}
		if p := strings.TrimSpace(tweet.Article.PlainText); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "\n")
}

// Each body commits before any media I/O. A later media failure cannot roll it back.
func (s *Store) ArchiveTweet(ctx context.Context, jobID int64, tweet parser.TweetData, mediaStatus string) error {
	return s.archiveTweet(ctx, jobID, tweet, "archived", mediaStatus)
}

// ArchiveTweetMediaOnly records the tweet metadata and media result without
// claiming that the body was requested. This keeps media-only jobs visible in
// the archive and gives their media a durable retry/status row.
func (s *Store) ArchiveTweetMediaOnly(ctx context.Context, jobID int64, tweet parser.TweetData, mediaStatus string) error {
	return s.archiveTweet(ctx, jobID, tweet, "not_requested", mediaStatus)
}

func (s *Store) archiveTweet(ctx context.Context, jobID int64, tweet parser.TweetData, bodyStatus, mediaStatus string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	summary := &archivedTweetSummary{}
	if err := archiveTweetTx(ctx, tx, jobID, tweet, bodyStatus, mediaStatus, mediaStatus, tweet.Media, map[string]struct{}{}, false, false, "", summary); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateTweetSummaryCache()
	s.noteArchivedTweetAuthors(summary.authors, summary.maxRowID)
	// 只有本次归档的推文已关联 downloads 记录（可能更新作者展示名）时才标记媒体库缓存过期，
	// 避免纯文本归档或尚未落盘媒体的推文在后台持续写入时反复打穿媒体库快照。
	if len(summary.ids) > 0 && s.anyTweetHasDownload(ctx, summary.ids) {
		s.markLibraryDownloadsCacheStale()
	}
	return nil
}

func marshalArchivedTweet(tweet parser.TweetData) (string, error) {
	if tweet.Media == nil {
		tweet.Media = []parser.Media{}
	}
	data, err := json.Marshal(tweet)
	return string(data), err
}

// isRelated 表示 tweet 只是另一条推文的转推原文/引用/回复父推文；notRoot 表示 tweet
// 虽由任务直接抓取，但作者不是任务目标（例如长串归档里他人的回复）。两者都会写入
// is_root=0，使作者不进入推文页左侧的用户列表。
func archiveTweetTx(ctx context.Context, tx *sqlx.Tx, jobID int64, tweet parser.TweetData, bodyStatus, mediaStatus, rootMediaStatus string, requestedMedia []parser.Media, ancestors map[string]struct{}, isRelated, notRoot bool, payload string, summary *archivedTweetSummary) error {
	if tweet.ID == "" {
		return ErrValidation("推文缺少 ID")
	}
	if _, inCycle := ancestors[tweet.ID]; inCycle {
		return nil
	}
	ancestors[tweet.ID] = struct{}{}
	defer delete(ancestors, tweet.ID)

	for _, related := range tweet.Related {
		relatedStatus := "not_requested"
		if rootMediaStatus != "not_requested" {
			for _, item := range related.Media {
				itemIdentity := downloader.MediaIdentity(parser.MediaDownloadURL(item))
				for _, requested := range requestedMedia {
					if (item.ID != "" && item.ID == requested.ID) || (itemIdentity != "" && itemIdentity == downloader.MediaIdentity(parser.MediaDownloadURL(requested))) {
						relatedStatus = rootMediaStatus
						break
					}
				}
				if relatedStatus != "not_requested" {
					break
				}
			}
		}
		if err := archiveTweetTx(ctx, tx, jobID, related, bodyStatus, relatedStatus, rootMediaStatus, requestedMedia, ancestors, true, false, "", summary); err != nil {
			return err
		}
	}

	preserveExisting := false
	if isRelated {
		var existingCount int
		if err := tx.GetContext(ctx, &existingCount, `SELECT COUNT(*) FROM tweets WHERE id=?`, tweet.ID); err != nil {
			return err
		}
		preserveExisting = existingCount > 0
	}

	if !preserveExisting {
		if payload == "" {
			var err error
			payload, err = marshalArchivedTweet(tweet)
			if err != nil {
				return err
			}
		}
		isRoot := !isRelated && !notRoot
		now := time.Now().UTC()
		publishedAt := formatSortableTime(tweet.CreatedAt)
		updatedAt := formatSortableTime(now)
		var likeCount, retweetCount, replyCount, bookmarkCount, viewCount int64
		if tweet.Metrics != nil {
			likeCount = tweet.Metrics.Likes
			retweetCount = tweet.Metrics.Retweets
			replyCount = tweet.Metrics.Replies
			bookmarkCount = tweet.Metrics.Bookmarks
			viewCount = tweet.Metrics.Views
		}
		altTexts := collectTweetAltTexts(tweet)
		convID := strings.TrimSpace(tweet.ConversationID)
		var rowID int64
		var storedAltTexts string
		var refreshFTS bool
		// 比较实际索引行，以落盘后的字段补齐缺失或过期的 FTS 条目。
		err := tx.QueryRowxContext(ctx, `INSERT INTO tweets(id,author_id,screen_name,author_name,body,published_at,payload,archived_at,updated_at,like_count,retweet_count,reply_count,bookmark_count,view_count,conversation_id,alt_texts,is_root)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET author_id=excluded.author_id,screen_name=excluded.screen_name,
author_name=excluded.author_name,body=excluded.body,published_at=excluded.published_at,payload=excluded.payload,updated_at=excluded.updated_at,
like_count=CASE WHEN excluded.like_count>0 THEN excluded.like_count ELSE tweets.like_count END,
retweet_count=CASE WHEN excluded.retweet_count>0 THEN excluded.retweet_count ELSE tweets.retweet_count END,
reply_count=CASE WHEN excluded.reply_count>0 THEN excluded.reply_count ELSE tweets.reply_count END,
bookmark_count=CASE WHEN excluded.bookmark_count>0 THEN excluded.bookmark_count ELSE tweets.bookmark_count END,
view_count=CASE WHEN excluded.view_count>0 THEN excluded.view_count ELSE tweets.view_count END,
conversation_id=CASE WHEN excluded.conversation_id<>'' THEN excluded.conversation_id ELSE tweets.conversation_id END,
alt_texts=CASE WHEN excluded.alt_texts<>'' THEN excluded.alt_texts ELSE tweets.alt_texts END,
is_root=CASE WHEN excluded.is_root THEN 1 ELSE tweets.is_root END
RETURNING rowid, alt_texts, NOT EXISTS (
	SELECT 1 FROM tweets_fts f WHERE f.rowid=tweets.rowid AND f.tweet_id=tweets.id
	AND f.screen_name=tweets.screen_name AND f.author_name=tweets.author_name AND f.body=tweets.body AND f.alt_texts=tweets.alt_texts
)`,
			tweet.ID, tweet.Author.ID, tweet.Author.ScreenName, tweet.Author.Name, tweet.Text, publishedAt, payload, updatedAt, updatedAt,
			likeCount, retweetCount, replyCount, bookmarkCount, viewCount, convID, altTexts, isRoot).Scan(&rowID, &storedAltTexts, &refreshFTS)
		if err != nil {
			return err
		}
		if summary != nil {
			summary.ids = append(summary.ids, tweet.ID)
			if rowID > summary.maxRowID {
				summary.maxRowID = rowID
			}
			summary.authors = append(summary.authors, archivedTweetAuthor{
				authorID:   tweet.Author.ID,
				screenName: tweet.Author.ScreenName,
				authorName: tweet.Author.Name,
				root:       isRoot,
			})
		}
		if refreshFTS {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO tweets_fts(rowid,tweet_id,screen_name,author_name,body,alt_texts) VALUES(?,?,?,?,?,?)`,
				rowID, tweet.ID, tweet.Author.ScreenName, tweet.Author.Name, tweet.Text, storedAltTexts); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO tweet_jobs(tweet_id,job_id,body_status,media_status) VALUES(?,?,?,?)
ON CONFLICT(tweet_id,job_id) DO UPDATE SET
	body_status = CASE WHEN tweet_jobs.body_status = 'not_requested' THEN excluded.body_status ELSE tweet_jobs.body_status END,
	media_status = CASE WHEN tweet_jobs.media_status = 'not_requested' THEN excluded.media_status ELSE tweet_jobs.media_status END`, tweet.ID, jobID, bodyStatus, mediaStatus); err != nil {
		return err
	}
	if !preserveExisting {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tweet_relations WHERE tweet_id=?`, tweet.ID); err != nil {
			return err
		}
	}
	for _, rel := range [3]struct{ kind, id string }{
		{"reply", tweet.ReplyToID},
		{"quote", tweet.QuotedTweetID},
		{"retweet", tweet.RetweetedTweetID},
	} {
		if rel.id != "" {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO tweet_relations VALUES(?,?,?)`, tweet.ID, rel.kind, rel.id); err != nil {
				return err
			}
		}
	}
	writeMedia := !preserveExisting
	if preserveExisting && len(tweet.Media) > 0 {
		var existingMedia int
		if err := tx.GetContext(ctx, &existingMedia, `SELECT COUNT(*) FROM tweet_media WHERE tweet_id=?`, tweet.ID); err != nil {
			return err
		}
		writeMedia = existingMedia == 0
	}
	if writeMedia {
		if !preserveExisting {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tweet_media WHERE tweet_id=?`, tweet.ID); err != nil {
				return err
			}
		}
		for i, media := range tweet.Media {
			if media.ID == "" {
				media.ID = media.URL
			}
			if media.ID == "" {
				media.ID = parser.MediaDownloadURL(media)
			}
			if media.ID == "" {
				continue
			}
			data, err := json.Marshal(media)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO archive_media VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET media_type=excluded.media_type,payload=excluded.payload,source_url=excluded.source_url`, media.ID, media.Type, parser.MediaDownloadURL(media), string(data)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO tweet_media VALUES(?,?,?) ON CONFLICT(tweet_id,media_id) DO UPDATE SET position=excluded.position`, tweet.ID, media.ID, i); err != nil {
				return err
			}
		}
	}
	return nil
}

// ArchiveTweetBatchItem 描述一页时间线推文在下载前需批量落盘的条目。
type ArchiveTweetBatchItem struct {
	Tweet       parser.TweetData
	BodyStatus  string
	MediaStatus string
	// NotRoot 表示作者不是任务目标（如长串归档里他人的回复），不进入作者列表。
	NotRoot bool
}

func (s *Store) CountArchivedPageTweets(ctx context.Context, jobID int64, tweets []parser.TweetData) (int, error) {
	if len(tweets) == 0 {
		return 0, nil
	}
	unique := make([]string, 0, len(tweets))
	seen := make(map[string]struct{}, len(tweets))
	for _, tweet := range tweets {
		if tweet.ID == "" {
			continue
		}
		if _, dup := seen[tweet.ID]; dup {
			continue
		}
		seen[tweet.ID] = struct{}{}
		unique = append(unique, tweet.ID)
	}
	if len(unique) == 0 {
		return 0, nil
	}
	total := 0
	for start := 0; start < len(unique); start += deleteChunkSize {
		chunk := unique[start:min(start+deleteChunkSize, len(unique))]
		args := make([]any, 1, len(chunk)+1)
		args[0] = jobID
		for _, id := range chunk {
			args = append(args, id)
		}
		var count int
		if err := s.reader().GetContext(ctx, &count, `SELECT COUNT(*) FROM tweet_jobs WHERE job_id = ? AND body_status = 'archived' AND tweet_id IN (`+sqlPlaceholders(len(chunk))+`)`, args...); err != nil {
			return 0, err
		}
		total += count
	}
	return total, nil
}

// PrepareArchiveTweetsBatch 在单个写事务内批量写入一页推文的 media_context 与推文正文/索引，
// 将每页 2*N 次独立写事务合并为 1 次。
func (s *Store) PrepareArchiveTweetsBatch(ctx context.Context, jobID int64, items []ArchiveTweetBatchItem) error {
	if len(items) == 0 {
		return nil
	}
	// 在占用写连接前准备 JSON 和媒体键。两处写入复用同一份顶层推文 JSON。
	type preparedTweet struct {
		payload   string
		mediaKeys []string
	}
	prepared := make([]preparedTweet, len(items))
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		payload, err := marshalArchivedTweet(item.Tweet)
		if err != nil {
			return err
		}
		keys := make([]string, len(item.Tweet.Media))
		for j, media := range item.Tweet.Media {
			keys[j] = downloader.MediaIdentity(parser.MediaDownloadURL(media))
		}
		prepared[i] = preparedTweet{payload: payload, mediaKeys: keys}
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	summary := &archivedTweetSummary{}
	for i, item := range items {
		payload := prepared[i].payload
		for position, key := range prepared[i].mediaKeys {
			if key == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO media_context VALUES(?,?,?,?) ON CONFLICT(media_key) DO UPDATE SET tweet_id=excluded.tweet_id,payload=excluded.payload,position=excluded.position`, key, item.Tweet.ID, payload, position); err != nil {
				return err
			}
		}
		if err := archiveTweetTx(ctx, tx, jobID, item.Tweet, item.BodyStatus, item.MediaStatus, item.MediaStatus, item.Tweet.Media, map[string]struct{}{}, false, item.NotRoot, payload, summary); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateTweetSummaryCache()
	s.noteArchivedTweetAuthors(summary.authors, summary.maxRowID)
	if len(summary.ids) > 0 && s.anyTweetHasDownload(ctx, summary.ids) {
		s.markLibraryDownloadsCacheStale()
	}
	return nil
}

// TweetMediaResultItem 描述单条推文在下载完成后的状态汇总与失败队列清理标记。
type TweetMediaResultItem struct {
	Tweet       parser.TweetData
	Status      string
	Message     string
	ClearFailed bool
}

// FinalizeTweetMediaResultsBatch 在单个写事务内批量提交推文媒体状态与失败推文清理。
func (s *Store) FinalizeTweetMediaResultsBatch(ctx context.Context, jobID int64, items []TweetMediaResultItem) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var clearIDs []string
	for i := range items {
		item := &items[i]
		if err := setTweetMediaResultWithTweetTx(ctx, tx, jobID, item.Tweet.ID, item.Status, item.Message, &item.Tweet); err != nil {
			return err
		}
		if item.ClearFailed && item.Tweet.ID != "" {
			clearIDs = append(clearIDs, item.Tweet.ID)
		}
	}
	for start := 0; start < len(clearIDs); start += deleteChunkSize {
		chunk := clearIDs[start:min(start+deleteChunkSize, len(clearIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM failed_tweets WHERE tweet_id IN (`+sqlPlaceholders(len(chunk))+`)`, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) SetTweetMediaResult(ctx context.Context, jobID int64, tweetID, status, message string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setTweetMediaResultTx(ctx, tx, jobID, tweetID, status, message); err != nil {
		return err
	}
	return tx.Commit()
}

func setTweetMediaResultTx(ctx context.Context, tx *sqlx.Tx, jobID int64, tweetID, status, message string) error {
	return setTweetMediaResultWithTweetTx(ctx, tx, jobID, tweetID, status, message, nil)
}

func setTweetMediaResultWithTweetTx(ctx context.Context, tx *sqlx.Tx, jobID int64, tweetID, status, message string, tweetHint *parser.TweetData) error {
	_, err := tx.ExecContext(ctx, `UPDATE tweet_jobs SET media_status=?,media_error=? WHERE tweet_id=? AND job_id=?`, status, message, tweetID, jobID)
	if err != nil {
		return err
	}
	var tweet parser.TweetData
	if tweetHint != nil {
		if len(tweetHint.Related) == 0 {
			return nil
		}
		tweet = *tweetHint
	} else {
		// 仅当 payload 含 "related" 时才回传并反序列化 JSON，避免绝大多数无关联推文做无效读取与解析。
		var payload string
		if err := tx.GetContext(ctx, &payload, `SELECT CASE WHEN instr(payload, '"related"') > 0 THEN payload ELSE '' END FROM tweets WHERE id=?`, tweetID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if payload == "" {
			return nil
		}
		if err := json.Unmarshal([]byte(payload), &tweet); err != nil {
			return err
		}
		if len(tweet.Related) == 0 {
			return nil
		}
	}
	visited := map[string]struct{}{tweetID: {}}
	var updateRelated func(parser.TweetData) error
	updateRelated = func(related parser.TweetData) error {
		if related.ID == "" {
			return nil
		}
		if _, seen := visited[related.ID]; seen {
			return nil
		}
		visited[related.ID] = struct{}{}
		requested := 0
		for _, item := range related.Media {
			itemIdentity := downloader.MediaIdentity(parser.MediaDownloadURL(item))
			for _, media := range tweet.Media {
				if (item.ID != "" && item.ID == media.ID) || (itemIdentity != "" && itemIdentity == downloader.MediaIdentity(parser.MediaDownloadURL(media))) {
					requested++
					break
				}
			}
		}
		if requested > 0 {
			relatedStatus, relatedError := status, message
			if status != "pending" {
				downloadable, available := 0, 0
				for _, item := range related.Media {
					itemURL := downloader.NormalizeMediaURL(parser.MediaDownloadURL(item))
					if itemURL == "" {
						continue
					}
					downloadable++
					download, err := getDownloadByTweetMediaTx(ctx, tx, related.ID, itemURL)
					if err != nil {
						return err
					}
					if download != nil {
						available++
					}
				}
				if downloadable == 0 {
					if status == "completed" {
						relatedError = ""
					}
				} else if available == downloadable {
					relatedStatus, relatedError = "completed", ""
				} else if available > 0 {
					relatedStatus = "partial"
				} else {
					relatedStatus = "failed"
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tweet_jobs SET media_status=?,media_error=? WHERE tweet_id=? AND job_id=?`, relatedStatus, relatedError, related.ID, jobID); err != nil {
				return err
			}
		}
		for _, nested := range related.Related {
			if err := updateRelated(nested); err != nil {
				return err
			}
		}
		return nil
	}
	for _, related := range tweet.Related {
		if err := updateRelated(related); err != nil {
			return err
		}
	}
	return nil
}

// LinkRelatedTweetMedia preserves every tweet association while sharing the
// downloaded file and its versioned assets. Nested media is flattened for the
// download loop, but each related tweet must still work when opened on its own.
func (s *Store) LinkRelatedTweetMedia(ctx context.Context, jobID int64, tweet parser.TweetData, media parser.Media) error {
	if len(tweet.Related) == 0 {
		return nil
	}
	mediaURL := downloader.NormalizeMediaURL(parser.MediaDownloadURL(media))
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	record, err := getDownloadByTweetMediaTx(ctx, tx, tweet.ID, mediaURL)
	if err != nil || record == nil {
		return err
	}
	assets, err := downloadAssetsTx(ctx, tx, record.ID)
	if err != nil {
		return err
	}
	var minChangedID int64
	id := downloader.MediaIdentity(mediaURL)
	visited := map[string]struct{}{tweet.ID: {}}
	var link func(parser.TweetData) error
	link = func(related parser.TweetData) error {
		if related.ID == "" {
			return nil
		}
		if _, seen := visited[related.ID]; seen {
			return nil
		}
		visited[related.ID] = struct{}{}
		matches := false
		relatedMediaURL := mediaURL
		for _, item := range related.Media {
			if (media.ID != "" && item.ID == media.ID) || (id != "" && downloader.MediaIdentity(parser.MediaDownloadURL(item)) == id) {
				matches = true
				if candidateURL := downloader.NormalizeMediaURL(parser.MediaDownloadURL(item)); candidateURL != "" {
					relatedMediaURL = candidateURL
				}
				break
			}
		}
		if matches && related.ID != tweet.ID {
			copy := *record
			copy.ID, copy.JobID, copy.TweetID = 0, jobID, related.ID
			copy.MediaURL = relatedMediaURL
			created, err := createDownloadTx(ctx, tx, copy)
			if err != nil {
				return err
			}
			if minChangedID == 0 || created.ID < minChangedID {
				minChangedID = created.ID
			}
			for kind, assetID := range assets {
				if err := linkDownloadAssetTx(ctx, tx, created.ID, kind, assetID); err != nil {
					return err
				}
			}
			status := "completed"
			for _, item := range related.Media {
				itemURL := downloader.NormalizeMediaURL(parser.MediaDownloadURL(item))
				if itemURL == "" {
					continue
				}
				download, err := getDownloadByTweetMediaTx(ctx, tx, related.ID, itemURL)
				if err != nil {
					return err
				}
				if download == nil {
					status = "partial"
					break
				}
			}
			if err := setTweetMediaResultWithTweetTx(ctx, tx, jobID, related.ID, status, "", &related); err != nil {
				return err
			}
		}
		for _, nested := range related.Related {
			if err := link(nested); err != nil {
				return err
			}
		}
		return nil
	}
	for _, related := range tweet.Related {
		if err := link(related); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if minChangedID > 0 {
		s.noteLibraryDownloadWrite(minChangedID)
	}
	return nil
}

func downloadAssetsTx(ctx context.Context, tx *sqlx.Tx, id int64) (map[config.AssetKind]string, error) {
	rows, err := tx.QueryxContext(ctx, `SELECT kind,asset_id FROM download_assets WHERE download_id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[config.AssetKind]string{}
	for rows.Next() {
		var kind config.AssetKind
		var value string
		if err := rows.Scan(&kind, &value); err != nil {
			return nil, err
		}
		result[kind] = value
	}
	return result, rows.Err()
}

func linkDownloadAssetTx(ctx context.Context, tx *sqlx.Tx, downloadID int64, kind config.AssetKind, assetID string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO download_assets VALUES(?,?,?) ON CONFLICT(download_id,kind) DO UPDATE SET asset_id=excluded.asset_id`, downloadID, kind, assetID)
	return err
}

func (s *Store) GetTweet(ctx context.Context, id string) (ArchivedTweet, error) {
	return s.getTweet(ctx, id)
}

// normalizeTweetData 保证数组字段在 JSON 中始终是 []，而不是 null。
// 早期归档或外部导入的数据可能缺少这些字段。
func normalizeTweetData(tweet *parser.TweetData) {
	if tweet.Media == nil {
		tweet.Media = []parser.Media{}
	}
	for index := range tweet.Media {
		if tweet.Media[index].Variants == nil {
			tweet.Media[index].Variants = []parser.MediaVariant{}
		}
	}
	for index := range tweet.Related {
		normalizeTweetData(&tweet.Related[index])
	}
}

type tweetRow struct {
	ID          string    `db:"id"`
	AuthorID    string    `db:"author_id"`
	ScreenName  string    `db:"screen_name"`
	AuthorName  string    `db:"author_name"`
	Body        string    `db:"body"`
	PublishedAt time.Time `db:"published_at"`
	Payload     string    `db:"payload"`
	ArchivedAt  time.Time `db:"archived_at"`
	Starred     bool      `db:"starred"`
}

func hydrateArchivedTweetRow(row tweetRow, jobIDs []int64, bodyStatus, mediaStatus, mediaError string, downloads []DownloadRecord) (ArchivedTweet, error) {
	if jobIDs == nil {
		jobIDs = []int64{}
	}
	if downloads == nil {
		downloads = []DownloadRecord{}
	}
	if bodyStatus == "" {
		bodyStatus = "not_requested"
	}
	if mediaStatus == "" {
		mediaStatus = "not_requested"
	}
	result := ArchivedTweet{
		ArchivedAt:  row.ArchivedAt,
		JobIDs:      jobIDs,
		BodyStatus:  bodyStatus,
		MediaStatus: mediaStatus,
		MediaError:  mediaError,
		Downloads:   downloads,
		Starred:     row.Starred,
	}
	if err := json.Unmarshal([]byte(row.Payload), &result.TweetData); err != nil {
		return result, err
	}
	// 旧版本/外部导入的 payload 可能不完整。列里存的是归档时同一份基础字段，
	// 用它们补全空值，避免列表显示空记录。
	if result.ID == "" {
		result.ID = row.ID
	}
	if result.Author.ID == "" {
		result.Author.ID = row.AuthorID
	}
	if result.Author.ScreenName == "" {
		result.Author.ScreenName = row.ScreenName
	}
	if result.Author.Name == "" {
		result.Author.Name = row.AuthorName
	}
	if result.Text == "" {
		result.Text = row.Body
	}
	if result.CreatedAt.IsZero() {
		result.CreatedAt = row.PublishedAt
	}
	// 旧版本/不完整的 payload 可能没有 media 字段，反序列化后是 nil，
	// 序列化出去会变成 "media": null。API 契约是数组，这里统一归一化，
	// 避免前端对 null 调 .length 导致整页崩溃。
	normalizeTweetData(&result.TweetData)
	return result, nil
}

func (s *Store) getTweet(ctx context.Context, id string) (ArchivedTweet, error) {
	var row tweetRow
	if err := s.reader().GetContext(ctx, &row, `SELECT id,author_id,screen_name,author_name,body,published_at,payload,archived_at,starred FROM tweets WHERE id=?`, id); err != nil {
		return ArchivedTweet{}, err
	}
	type tweetJobRow struct {
		JobID       int64  `db:"job_id"`
		BodyStatus  string `db:"body_status"`
		MediaStatus string `db:"media_status"`
		MediaError  string `db:"media_error"`
	}
	var jobRows []tweetJobRow
	if err := s.reader().SelectContext(ctx, &jobRows, `SELECT job_id, body_status, media_status, media_error FROM tweet_jobs WHERE tweet_id=? ORDER BY job_id DESC`, id); err != nil {
		return ArchivedTweet{}, err
	}
	jobIDs := make([]int64, 0, len(jobRows))
	bodyStatus, mediaStatus, mediaError := "not_requested", "not_requested", ""
	for i, jr := range jobRows {
		jobIDs = append(jobIDs, jr.JobID)
		if jr.BodyStatus == "archived" {
			bodyStatus = "archived"
		}
		if i == 0 {
			mediaStatus = jr.MediaStatus
			mediaError = jr.MediaError
		}
	}
	// 必须写出部分索引谓词 tweet_id <> ''：idx_downloads_tweet_media_unique 是
	// `WHERE tweet_id <> ''` 的部分索引，只写 tweet_id=? 时 SQLite 无法证明谓词成立，
	// 会退化为整表扫描（10 万行约 8ms/次，而 ListTweets 与资产下载路径都会逐条调用）。
	var downloads []DownloadRecord
	if err := s.reader().SelectContext(ctx, &downloads, `SELECT d.*, '' AS user_screen_name, '' AS user_name FROM downloads d WHERE tweet_id=? AND tweet_id<>'' ORDER BY id`, id); err != nil {
		return ArchivedTweet{}, err
	}
	return hydrateArchivedTweetRow(row, jobIDs, bodyStatus, mediaStatus, mediaError, downloads)
}

// splitTweetSearchTokens 将搜索词拆分为 FTS5 trigram 查询（所有 >=3 个字符的词项）
// 与需回退到 instr 匹配的短词项（<3 个字符，trigram 无法索引）。
func splitTweetSearchTokens(search string) (string, []string) {
	fields := strings.Fields(strings.TrimSpace(search))
	if len(fields) == 0 {
		return "", nil
	}
	ftsParts := make([]string, 0, len(fields))
	var shortTokens []string
	for _, field := range fields {
		if utf8.RuneCountInString(field) >= 3 {
			clean := strings.ReplaceAll(field, `"`, `""`)
			ftsParts = append(ftsParts, `"`+clean+`"`)
		} else {
			shortTokens = append(shortTokens, field)
		}
	}
	return strings.Join(ftsParts, " AND "), shortTokens
}

// ListConversationTweets 返回与指定 tweetID 属于同一对话串（conversation_id）的所有已归档推文，
// 按发布时间升序排列，供前端 Thread 串联视图使用。
func (s *Store) ListConversationTweets(ctx context.Context, tweetID string) ([]ArchivedTweet, error) {
	anchor, err := s.GetTweet(ctx, tweetID)
	if err != nil {
		return nil, err
	}
	convID := strings.TrimSpace(anchor.ConversationID)
	if convID == "" {
		convID = anchor.ID
	}
	page, err := s.ListTweets(ctx, TweetFilter{
		ConversationID: convID,
		Sort:           "asc",
		Page:           1,
		PageSize:       100,
	})
	if err != nil {
		return nil, err
	}
	if len(page.Items) == 0 {
		return []ArchivedTweet{anchor}, nil
	}
	found := false
	for _, item := range page.Items {
		if item.ID == anchor.ID {
			found = true
			break
		}
	}
	if !found {
		idx := sort.Search(len(page.Items), func(i int) bool {
			if !page.Items[i].CreatedAt.Equal(anchor.CreatedAt) {
				return page.Items[i].CreatedAt.After(anchor.CreatedAt)
			}
			return page.Items[i].ID > anchor.ID
		})
		page.Items = append(page.Items, ArchivedTweet{})
		copy(page.Items[idx+1:], page.Items[idx:])
		page.Items[idx] = anchor
	}
	return page.Items, nil
}

func normalizeTweetFilterTime(raw string, legacy bool) (string, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			if legacy {
				return parsed.UTC().Format("2006-01-02T15:04:05.000Z"), true
			}
			return formatSortableTime(parsed), true
		}
	}
	return raw, false
}

const legacyTweetPublishedAtSortExpr = `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', t.published_at), t.published_at)`

// tweetSortKey 是 ListTweets 排序键元组中的一列。where 用于 ORDER BY 与游标比较，
// selectExpr 用于取回最后一行的键值写入游标。
type tweetSortKey struct {
	where string
	asc   bool
	// rawText 表示该键是时间文本：DSN 开启了 _texttotime，驱动会把 DATETIME 列
	// 乃至无声明类型的表达式解析成 time.Time，丢失原始字节。游标需要原样回传，
	// 因此用 hex() 取值再在 Go 侧解码（绑定回去时列的 NUMERIC 亲和性保证比较一致）。
	rawText bool
	// integer 表示该键是计数列（INTEGER），游标里的值必须是整数。
	integer bool
}

func (k tweetSortKey) dir() string {
	if k.asc {
		return "ASC"
	}
	return "DESC"
}

func (k tweetSortKey) selectExpr() string {
	if k.rawText {
		return "hex(CAST(" + k.where + " AS TEXT))"
	}
	return k.where
}

// tweetSortKeys 返回排序方式对应的键元组；每种排序内所有键方向一致，
// 因此游标条件可以直接写成 SQLite 行值比较。
func tweetSortKeys(sort string, legacyTS bool) []tweetSortKey {
	publishedAt := tweetSortKey{where: "t.published_at", rawText: true}
	id := tweetSortKey{where: "t.id"}
	if legacyTS {
		legacy := tweetSortKey{where: legacyTweetPublishedAtSortExpr, rawText: true}
		switch sort {
		case "asc":
			legacy.asc, publishedAt.asc, id.asc = true, true, true
			return []tweetSortKey{legacy, publishedAt, id}
		case "likes_desc":
			return []tweetSortKey{{where: "t.like_count", integer: true}, legacy, id}
		case "retweets_desc":
			return []tweetSortKey{{where: "t.retweet_count", integer: true}, legacy, id}
		case "views_desc":
			return []tweetSortKey{{where: "t.view_count", integer: true}, legacy, id}
		}
		return []tweetSortKey{legacy, publishedAt, id}
	}
	switch sort {
	case "asc":
		publishedAt.asc, id.asc = true, true
		return []tweetSortKey{publishedAt, id}
	case "likes_desc":
		return []tweetSortKey{{where: "t.like_count", integer: true}, publishedAt, id}
	case "retweets_desc":
		return []tweetSortKey{{where: "t.retweet_count", integer: true}, publishedAt, id}
	case "views_desc":
		return []tweetSortKey{{where: "t.view_count", integer: true}, publishedAt, id}
	}
	return []tweetSortKey{publishedAt, id}
}

// tweetCursor 是推文列表游标的载荷，对外以 base64url(JSON) 呈现。
type tweetCursor struct {
	Version int    `json:"v"`
	Sort    string `json:"s"`
	Legacy  bool   `json:"l,omitempty"`
	Keys    []any  `json:"k"`
}

func normalizeTweetSort(sort string) string {
	if sort == "" {
		return "desc"
	}
	return sort
}

func encodeTweetCursor(sort string, legacyTS bool, keys []tweetSortKey, values []any) (string, error) {
	payload := tweetCursor{Version: 1, Sort: normalizeTweetSort(sort), Legacy: legacyTS, Keys: make([]any, len(keys))}
	for i, key := range keys {
		if key.rawText {
			encoded, ok := values[i].(string)
			if !ok {
				return "", fmt.Errorf("tweet cursor: unexpected hex sort key type %T", values[i])
			}
			text, err := hex.DecodeString(encoded)
			if err != nil {
				return "", fmt.Errorf("tweet cursor: decode sort key: %w", err)
			}
			payload.Keys[i] = string(text)
			continue
		}
		switch v := values[i].(type) {
		case []byte:
			payload.Keys[i] = string(v)
		case int64, string:
			payload.Keys[i] = v
		default:
			return "", fmt.Errorf("tweet cursor: unsupported sort key type %T", values[i])
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func decodeTweetCursor(raw, sort string, legacyTS bool, keys []tweetSortKey) ([]any, error) {
	invalid := ErrValidation("无效的分页游标")
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(raw, "="))
	if err != nil {
		return nil, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var payload tweetCursor
	if err := decoder.Decode(&payload); err != nil || payload.Version != 1 || len(payload.Keys) != len(keys) {
		return nil, invalid
	}
	if payload.Sort != normalizeTweetSort(sort) {
		return nil, ErrValidation("分页游标与排序方式不符")
	}
	if payload.Legacy != legacyTS {
		// 时间戳格式在翻页期间被迁移，旧游标的键值不再可比，需要从第一页重新加载。
		return nil, ErrValidation("分页游标已失效，请刷新列表")
	}
	values := make([]any, len(keys))
	for i, value := range payload.Keys {
		switch v := value.(type) {
		case string:
			if keys[i].integer {
				return nil, invalid
			}
			values[i] = v
		case json.Number:
			if n, err := v.Int64(); err == nil && keys[i].integer {
				values[i] = n
			} else {
				return nil, invalid
			}
		default:
			return nil, invalid
		}
	}
	return values, nil
}

func (f TweetFilter) HasAnyFilter() bool {
	rt := strings.TrimSpace(f.Retweets)
	return strings.TrimSpace(f.Search) != "" ||
		strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(f.Author), "@")) != "" ||
		strings.TrimSpace(f.From) != "" ||
		strings.TrimSpace(f.To) != "" ||
		strings.TrimSpace(f.MediaType) != "" ||
		strings.TrimSpace(f.ID) != "" ||
		strings.TrimSpace(f.ConversationID) != "" ||
		f.JobID > 0 ||
		f.Starred != nil ||
		rt == "exclude" || rt == "only"
}

func (s *Store) buildTweetWhere(ctx context.Context, f TweetFilter) (string, []any, bool) {
	legacyTS := s.hasLegacyTweetPublishedAt(ctx)
	clause, args := buildTweetWhereWithLegacy(f, legacyTS)
	return clause, args, legacyTS
}

func buildTweetWhereWithLegacy(f TweetFilter, legacyTS bool) (string, []any) {
	where := []string{"1=1"}
	args := []any{}
	if search := strings.TrimSpace(f.Search); search != "" {
		ftsQuery, shortTokens := splitTweetSearchTokens(search)
		if ftsQuery != "" {
			where = append(where, `t.rowid IN (SELECT rowid FROM tweets_fts WHERE tweets_fts MATCH ?)`)
			args = append(args, ftsQuery)
		}
		for _, tok := range shortTokens {
			where = append(where, `(instr(lower(t.body),lower(?))>0 OR instr(lower(t.alt_texts),lower(?))>0 OR instr(lower(t.screen_name),lower(?))>0 OR instr(lower(t.author_name),lower(?))>0)`)
			args = append(args, tok, tok, tok, tok)
		}
	}
	for _, condition := range []struct{ value, sql string }{
		{strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(f.Author), "@")), `t.rowid IN (SELECT rowid FROM tweets WHERE author_id=? UNION SELECT rowid FROM tweets WHERE lower(screen_name)=lower(?))`},
		{strings.TrimSpace(f.ID), `t.id=?`},
		{strings.TrimSpace(f.ConversationID), `t.rowid IN (SELECT rowid FROM tweets WHERE conversation_id=? UNION SELECT rowid FROM tweets WHERE id=?)`},
	} {
		if condition.value != "" {
			where = append(where, condition.sql)
			args = append(args, condition.value)
			if strings.Contains(condition.sql, " UNION ") {
				args = append(args, condition.value)
			}
		}
	}
	if f.Starred != nil {
		if *f.Starred {
			where = append(where, `t.starred=1`)
		} else {
			where = append(where, `t.starred=0`)
		}
	}
	if from := strings.TrimSpace(f.From); from != "" {
		if norm, ok := normalizeTweetFilterTime(from, legacyTS); ok {
			if legacyTS {
				where = append(where, `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', t.published_at), t.published_at)>=?`)
			} else {
				where = append(where, `t.published_at>=?`)
			}
			args = append(args, norm)
		} else {
			where = append(where, `datetime(t.published_at)>=datetime(?)`)
			args = append(args, from)
		}
	}
	if to := strings.TrimSpace(f.To); to != "" {
		if norm, ok := normalizeTweetFilterTime(to, legacyTS); ok {
			if legacyTS {
				where = append(where, `COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', t.published_at), t.published_at)<?`)
			} else {
				where = append(where, `t.published_at<?`)
			}
			args = append(args, norm)
		} else {
			where = append(where, `datetime(t.published_at)<datetime(?)`)
			args = append(args, to)
		}
	}
	if mediaType := strings.TrimSpace(f.MediaType); mediaType != "" {
		if mediaType == "text" {
			where = append(where, `NOT EXISTS(SELECT 1 FROM tweet_media tm WHERE tm.tweet_id=t.id)`)
		} else {
			where = append(where, `EXISTS(SELECT 1 FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id WHERE tm.tweet_id=t.id AND m.media_type=?)`)
			args = append(args, mediaType)
		}
	}
	if f.JobID > 0 {
		where = append(where, `EXISTS(SELECT 1 FROM tweet_jobs tj WHERE tj.tweet_id=t.id AND tj.job_id=?)`)
		args = append(args, f.JobID)
	}
	switch strings.TrimSpace(f.Retweets) {
	case "exclude":
		where = append(where, `NOT EXISTS(SELECT 1 FROM tweet_relations tr WHERE tr.tweet_id=t.id AND tr.relation='retweet')`)
	case "only":
		where = append(where, `EXISTS(SELECT 1 FROM tweet_relations tr WHERE tr.tweet_id=t.id AND tr.relation='retweet')`)
	}
	return strings.Join(where, " AND "), args
}

func (s *Store) ListTweets(ctx context.Context, f TweetFilter) (TweetPage, error) {
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize < 1 || f.PageSize > 100 {
		f.PageSize = 20
	}
	clause, args, legacyTS := s.buildTweetWhere(ctx, f)
	sortKeys := tweetSortKeys(f.Sort, legacyTS)
	var after []any
	if f.CursorMode && f.Cursor != "" {
		decoded, err := decodeTweetCursor(f.Cursor, f.Sort, legacyTS, sortKeys)
		if err != nil {
			return TweetPage{Items: []ArchivedTweet{}, Pagination: Pagination{PageSize: f.PageSize}}, err
		}
		after = decoded
	} else if f.CursorMode && !f.AnchorMonth.IsZero() {
		anchored, err := tweetAnchorValues(f.Sort, legacyTS, f.AnchorMonth, sortKeys)
		if err != nil {
			return TweetPage{Items: []ArchivedTweet{}, Pagination: Pagination{PageSize: f.PageSize}}, err
		}
		after = anchored
	}
	result := TweetPage{Items: []ArchivedTweet{}, Pagination: Pagination{Page: f.Page, PageSize: f.PageSize}}
	searchCursor := f.CursorMode && strings.TrimSpace(f.Search) != ""
	if !f.CursorMode || (after == nil && !searchCursor) {
		total, err := s.countTweets(ctx, clause, args)
		if err != nil {
			return result, err
		}
		result.Pagination.Total = total
		result.Pagination.TotalPages = max(1, (result.Pagination.Total+f.PageSize-1)/f.PageSize)
		result.Pagination.Page = min(f.Page, result.Pagination.TotalPages)
	}
	orderParts := make([]string, len(sortKeys))
	for i, key := range sortKeys {
		orderParts[i] = key.where + " " + key.dir()
	}
	orderClause := strings.Join(orderParts, ", ")
	// 当仅设置了 Author 或 ConversationID 其中一个跨列 OR 条件时，为每个分支分别执行
	// 索引有序的 Top-N rowid 子查询并 UNION 去重，避免 MULTI-INDEX OR 触发全量载荷排序。
	authorFilter := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(f.Author), "@"))
	convFilter := strings.TrimSpace(f.ConversationID)
	var unionBranchA, unionBranchB, unionVal string
	var restClause string
	var restArgs []any
	if !searchCursor && ((authorFilter != "") != (convFilter != "")) {
		if authorFilter != "" {
			unionBranchA, unionBranchB, unionVal = `t.author_id=?`, `lower(t.screen_name)=lower(?)`, authorFilter
			rest := f
			rest.Author = ""
			restClause, restArgs = buildTweetWhereWithLegacy(rest, legacyTS)
		} else {
			unionBranchA, unionBranchB, unionVal = `t.conversation_id=?`, `t.id=?`, convFilter
			rest := f
			rest.ConversationID = ""
			restClause, restArgs = buildTweetWhereWithLegacy(rest, legacyTS)
		}
	}
	var rows []tweetRow
	if f.CursorMode {
		result.Pagination.Page = 1
		if after != nil {
			// 后续页跳过 COUNT，前端只使用第一页的 total。
			result.Pagination.Total, result.Pagination.TotalPages = 0, 0
			lhs := make([]string, len(sortKeys))
			for i, key := range sortKeys {
				lhs[i] = key.where
			}
			op := "<"
			if sortKeys[0].asc {
				op = ">"
			}
			// 行值比较：所有排序键方向一致，可直接用 (a,b,c) op (?,?,?)，
			// 非 legacy 时能沿 idx_tweets_date / idx_tweets_*_date 做索引范围扫描。
			cursorCond := ` AND (` + strings.Join(lhs, ",") + `) ` + op + ` (` + sqlPlaceholders(len(after)) + `)`
			clause += cursorCond
			args = append(args, after...)
			if unionBranchA != "" {
				restClause += cursorCond
				restArgs = append(restArgs, after...)
			}
		}
		type cursorRow struct {
			tweetRow
			Total int `db:"total"`
			K0    any `db:"k0"`
			K1    any `db:"k1"`
			K2    any `db:"k2"`
		}
		selectKeys := []string{"NULL", "NULL", "NULL"}
		for i, key := range sortKeys {
			selectKeys[i] = key.selectExpr()
		}
		fetchLimit := f.PageSize + 1
		cols := `t.id,t.author_id,t.screen_name,t.author_name,t.body,t.published_at,t.payload,t.archived_at,t.starred,` +
			selectKeys[0] + ` AS k0,` + selectKeys[1] + ` AS k1,` + selectKeys[2] + ` AS k2`
		var query string
		var queryArgs []any
		if searchCursor {
			// 短词匹配需逐行检查正文，首屏用同一批匹配结果计数和分页。
			// 只排序行号和排序键，确定本页后再读取大字段 payload。
			total := "0"
			if after == nil {
				total = "COUNT(*) OVER ()"
			}
			query = `WITH page AS MATERIALIZED (
				SELECT t.rowid AS rid, ` + total + ` AS total FROM tweets t WHERE ` + clause +
				` ORDER BY ` + orderClause + ` LIMIT ?
			) SELECT ` + cols + `,page.total FROM page JOIN tweets t ON t.rowid=page.rid ORDER BY ` + orderClause
			queryArgs = append(args, fetchLimit)
		} else if unionBranchA != "" {
			query = `WITH top AS MATERIALIZED (
				SELECT rid FROM (SELECT t.rowid AS rid FROM tweets t WHERE ` + unionBranchA + ` AND ` + restClause + ` ORDER BY ` + orderClause + ` LIMIT ?)
				UNION
				SELECT rid FROM (SELECT t.rowid AS rid FROM tweets t WHERE ` + unionBranchB + ` AND ` + restClause + ` ORDER BY ` + orderClause + ` LIMIT ?)
			) SELECT ` + cols + ` FROM top JOIN tweets t ON t.rowid=top.rid ORDER BY ` + orderClause + ` LIMIT ?`
			queryArgs = make([]any, 0, 2*(len(restArgs)+2)+1)
			queryArgs = append(queryArgs, unionVal)
			queryArgs = append(queryArgs, restArgs...)
			queryArgs = append(queryArgs, fetchLimit)
			queryArgs = append(queryArgs, unionVal)
			queryArgs = append(queryArgs, restArgs...)
			queryArgs = append(queryArgs, fetchLimit, fetchLimit)
		} else {
			query = `SELECT ` + cols + ` FROM tweets t WHERE ` + clause + ` ORDER BY ` + orderClause + ` LIMIT ?`
			queryArgs = append(args, fetchLimit)
		}
		var keyed []cursorRow
		if err := s.reader().SelectContext(ctx, &keyed, query, queryArgs...); err != nil {
			return result, err
		}
		if searchCursor && after == nil {
			if len(keyed) > 0 {
				result.Pagination.Total = keyed[0].Total
			}
			result.Pagination.TotalPages = max(1, (result.Pagination.Total+f.PageSize-1)/f.PageSize)
		}
		if len(keyed) > f.PageSize {
			keyed = keyed[:f.PageSize]
			result.HasMore = true
			last := keyed[len(keyed)-1]
			cursor, err := encodeTweetCursor(f.Sort, legacyTS, sortKeys, []any{last.K0, last.K1, last.K2})
			if err != nil {
				return result, err
			}
			result.NextCursor = cursor
		}
		rows = make([]tweetRow, len(keyed))
		for i := range keyed {
			rows[i] = keyed[i].tweetRow
		}
	} else {
		offset := (result.Pagination.Page - 1) * f.PageSize
		if unionBranchA != "" && offset <= math.MaxInt-f.PageSize {
			fetchLimit := offset + f.PageSize
			query := `WITH top AS MATERIALIZED (
				SELECT rid FROM (SELECT t.rowid AS rid FROM tweets t WHERE ` + unionBranchA + ` AND ` + restClause + ` ORDER BY ` + orderClause + ` LIMIT ?)
				UNION
				SELECT rid FROM (SELECT t.rowid AS rid FROM tweets t WHERE ` + unionBranchB + ` AND ` + restClause + ` ORDER BY ` + orderClause + ` LIMIT ?)
			) SELECT t.id,t.author_id,t.screen_name,t.author_name,t.body,t.published_at,t.payload,t.archived_at,t.starred FROM top JOIN tweets t ON t.rowid=top.rid ORDER BY ` + orderClause + ` LIMIT ? OFFSET ?`
			queryArgs := make([]any, 0, 2*(len(restArgs)+2)+2)
			queryArgs = append(queryArgs, unionVal)
			queryArgs = append(queryArgs, restArgs...)
			queryArgs = append(queryArgs, fetchLimit)
			queryArgs = append(queryArgs, unionVal)
			queryArgs = append(queryArgs, restArgs...)
			queryArgs = append(queryArgs, fetchLimit, f.PageSize, offset)
			if err := s.reader().SelectContext(ctx, &rows, query, queryArgs...); err != nil {
				return result, err
			}
		} else {
			args = append(args, f.PageSize, offset)
			if err := s.reader().SelectContext(ctx, &rows, `SELECT t.id,t.author_id,t.screen_name,t.author_name,t.body,t.published_at,t.payload,t.archived_at,t.starred FROM tweets t WHERE `+clause+
				` ORDER BY `+orderClause+` LIMIT ? OFFSET ?`, args...); err != nil {
				return result, err
			}
		}
	}
	if len(rows) == 0 {
		return result, nil
	}

	idArgs := make([]any, len(rows))
	for i, row := range rows {
		idArgs[i] = row.ID
	}
	placeholders := sqlPlaceholders(len(rows))

	type tweetJobRow struct {
		TweetID     string `db:"tweet_id"`
		JobID       int64  `db:"job_id"`
		BodyStatus  string `db:"body_status"`
		MediaStatus string `db:"media_status"`
		MediaError  string `db:"media_error"`
	}
	var jobRows []tweetJobRow
	if err := s.reader().SelectContext(ctx, &jobRows, `SELECT tweet_id, job_id, body_status, media_status, media_error FROM tweet_jobs WHERE tweet_id IN (`+placeholders+`) ORDER BY tweet_id ASC, job_id DESC`, idArgs...); err != nil {
		return result, err
	}
	type tweetJobAgg struct {
		jobIDs      []int64
		bodyStatus  string
		mediaStatus string
		mediaError  string
		mediaPicked bool
	}
	jobsByTweet := make(map[string]*tweetJobAgg, len(rows))
	for _, jr := range jobRows {
		agg := jobsByTweet[jr.TweetID]
		if agg == nil {
			agg = &tweetJobAgg{bodyStatus: "not_requested", mediaStatus: "not_requested"}
			jobsByTweet[jr.TweetID] = agg
		}
		agg.jobIDs = append(agg.jobIDs, jr.JobID)
		if jr.BodyStatus == "archived" {
			agg.bodyStatus = "archived"
		}
		if !agg.mediaPicked && (f.JobID == 0 || jr.JobID == f.JobID) {
			agg.mediaStatus = jr.MediaStatus
			agg.mediaError = jr.MediaError
			agg.mediaPicked = true
		}
	}

	// 保持部分索引谓词 d.tweet_id <> ''，避免 downloads 整表扫描。
	var downloadRows []DownloadRecord
	if err := s.reader().SelectContext(ctx, &downloadRows, `SELECT d.*, '' AS user_screen_name, '' AS user_name FROM downloads d WHERE d.tweet_id IN (`+placeholders+`) AND d.tweet_id<>'' ORDER BY d.id`, idArgs...); err != nil {
		return result, err
	}
	downloadsByTweet := make(map[string][]DownloadRecord, len(rows))
	for _, d := range downloadRows {
		downloadsByTweet[d.TweetID] = append(downloadsByTweet[d.TweetID], d)
	}

	result.Items = make([]ArchivedTweet, 0, len(rows))
	for _, row := range rows {
		var jobIDs []int64
		bodyStatus, mediaStatus, mediaError := "not_requested", "not_requested", ""
		if agg := jobsByTweet[row.ID]; agg != nil {
			jobIDs = agg.jobIDs
			bodyStatus = agg.bodyStatus
			mediaStatus = agg.mediaStatus
			mediaError = agg.mediaError
		}
		tweet, err := hydrateArchivedTweetRow(row, jobIDs, bodyStatus, mediaStatus, mediaError, downloadsByTweet[row.ID])
		if err != nil {
			return result, err
		}
		result.Items = append(result.Items, tweet)
	}
	return result, nil
}

// tweetArchivedBeforeSQL 兼容已归一化的 30 字节定宽纳秒 UTC 时间戳与旧库空格分隔时间戳：
// 新行按纳秒定宽文本精确比较（避免同一毫秒内边界截断），旧行回退到 strftime 毫秒规范化比较。
const tweetArchivedBeforeSQL = `(
	CASE
		WHEN length(t.archived_at) = 30 AND substr(t.archived_at, 11, 1) = 'T' AND substr(t.archived_at, 30, 1) = 'Z'
		THEN t.archived_at <= ?
		ELSE COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', t.archived_at), t.archived_at) <= ?
	END
)`

// Replay uses immutable IDs and the original archive time so updates and newly
// archived tweets cannot shift a saved page boundary.
func (s *Store) ListTweetReplay(ctx context.Context, authorID, afterID string, archivedBefore time.Time, limit int) ([]parser.TweetData, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	beforeUTC := archivedBefore.UTC()
	var payloads []string
	if err := s.reader().SelectContext(ctx, &payloads, `
SELECT t.payload FROM tweets t
WHERE t.author_id=?
  AND `+tweetArchivedBeforeSQL+`
  AND t.id>?
ORDER BY t.id
LIMIT ?`, authorID, formatSortableTime(beforeUTC), beforeUTC.Format("2006-01-02T15:04:05.000Z"), afterID, limit); err != nil {
		return nil, err
	}
	items := make([]parser.TweetData, 0, len(payloads))
	for _, payload := range payloads {
		var tweet parser.TweetData
		if err := json.Unmarshal([]byte(payload), &tweet); err != nil {
			return nil, err
		}
		items = append(items, tweet)
	}
	return items, nil
}

// ListTweetReplayPending 仅返回有媒体且尚未有任一任务将媒体标记为 completed 的历史推文，
// 避免非回溯的 ArchiveBoth 每次都全量重扫/重写已完成的历史推文。
func (s *Store) ListTweetReplayPending(ctx context.Context, authorID, afterID string, archivedBefore time.Time, limit int) ([]parser.TweetData, error) {
	return s.ListTweetReplayPendingForJob(ctx, authorID, afterID, archivedBefore, 0, limit)
}

// ListTweetReplayPendingForJob 在 ListTweetReplayPending 的基础上，当 jobID > 0 时同时
// 包含当前任务仍在 tweet_jobs 中标记为 media_status = 'pending' 的推文，确保分片/重跑任务
// 不会跳过自己尚未完成媒体下载的条目。
func (s *Store) ListTweetReplayPendingForJob(ctx context.Context, authorID, afterID string, archivedBefore time.Time, jobID int64, limit int) ([]parser.TweetData, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	beforeUTC := archivedBefore.UTC()
	var payloads []string
	if err := s.reader().SelectContext(ctx, &payloads, `
SELECT t.payload FROM tweets t
WHERE t.author_id = ?
  AND `+tweetArchivedBeforeSQL+`
  AND t.id > ?
  AND EXISTS (SELECT 1 FROM tweet_media tm WHERE tm.tweet_id = t.id)
  AND (
    NOT EXISTS (
      SELECT 1 FROM tweet_jobs tj
      WHERE tj.tweet_id = t.id AND tj.media_status = 'completed'
    )
    OR (? > 0 AND EXISTS (
      SELECT 1 FROM tweet_jobs tj
      WHERE tj.tweet_id = t.id AND tj.job_id = ? AND tj.media_status = 'pending'
    ))
  )
ORDER BY t.id
LIMIT ?`, authorID, formatSortableTime(beforeUTC), beforeUTC.Format("2006-01-02T15:04:05.000Z"), afterID, jobID, jobID, limit); err != nil {
		return nil, err
	}
	items := make([]parser.TweetData, 0, len(payloads))
	for _, payload := range payloads {
		var tweet parser.TweetData
		if err := json.Unmarshal([]byte(payload), &tweet); err != nil {
			return nil, err
		}
		items = append(items, tweet)
	}
	return items, nil
}

func (s *Store) GetTweetSync(ctx context.Context, userID string) (TweetSync, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO tweet_sync(user_id,updated_at) VALUES(?,?) ON CONFLICT(user_id) DO NOTHING`, userID, time.Now().UTC()); err != nil {
		return TweetSync{}, err
	}
	var state TweetSync
	err := s.reader().GetContext(ctx, &state, `SELECT * FROM tweet_sync WHERE user_id=?`, userID)
	return state, err
}

// TouchTweetSync 只推进 updated_at，不清空全文归档的进度字段。用于让没有产生
// tweet_sync 的受保护用户也能按“最久未处理”轮转到队尾。
func (s *Store) TouchTweetSync(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO tweet_sync(user_id, updated_at) VALUES(?, ?)
ON CONFLICT(user_id) DO UPDATE SET updated_at=excluded.updated_at`,
		userID, time.Now().UTC())
	return err
}

// ListTweetSyncUpdatedAt 返回每个用户最近一次全文归档时间。只读，不像
// GetTweetSync 那样为不存在的用户插入空行。
func (s *Store) ListTweetSyncUpdatedAt(ctx context.Context) (map[string]time.Time, error) {
	rows := []struct {
		UserID    string    `db:"user_id"`
		UpdatedAt time.Time `db:"updated_at"`
	}{}
	if err := s.reader().SelectContext(ctx, &rows, `SELECT user_id, updated_at FROM tweet_sync`); err != nil {
		return nil, err
	}
	result := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		result[row.UserID] = row.UpdatedAt
	}
	return result, nil
}

func (s *Store) SaveTweetSync(ctx context.Context, state TweetSync) error {
	state.UpdatedAt = time.Now().UTC()
	_, err := s.db.NamedExecContext(ctx, `
INSERT INTO tweet_sync (user_id, last_id, cursor, head_id, status, error, count, updated_at)
VALUES (:user_id, :last_id, :cursor, :head_id, :status, :error, :count, :updated_at)
ON CONFLICT(user_id) DO UPDATE SET
	last_id = excluded.last_id,
	cursor = excluded.cursor,
	head_id = excluded.head_id,
	status = excluded.status,
	error = excluded.error,
	count = excluded.count,
	updated_at = excluded.updated_at`, state)
	return err
}

func (s *Store) ListTweetSync(ctx context.Context) ([]TweetSync, error) {
	items := []TweetSync{}
	err := s.reader().SelectContext(ctx, &items, `SELECT * FROM tweet_sync ORDER BY COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', updated_at), updated_at) DESC, updated_at DESC, user_id ASC LIMIT 200`)
	return items, err
}

func (s *Store) CreateArchiveJob(ctx context.Context, draft JobDraft) (Job, error) {
	// 单个归档任务由明确的用户操作创建（重试单条推文/立即归档），不做批量入队去重：
	// 去重只用于批量创建与定时计划，避免内部调用方拿不到刚创建的任务行。
	items, err := s.createJobs(ctx, []JobDraft{draft}, false)
	if err != nil {
		return Job{}, err
	}
	if len(items) != 1 {
		return Job{}, fmt.Errorf("job creation returned no row")
	}
	return items[0], nil
}

// RetryTweetMedia checks and enqueues in one immediate transaction so repeated
// requests cannot create parallel retries for the same archived tweet.
func (s *Store) RetryTweetMedia(ctx context.Context, tweetID string) (Job, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	var payload string
	if err := tx.GetContext(ctx, &payload, `SELECT payload FROM tweets WHERE id=?`, tweetID); err != nil {
		return Job{}, err
	}
	var tweet parser.TweetData
	if err := json.Unmarshal([]byte(payload), &tweet); err != nil {
		return Job{}, err
	}
	var active int
	if err := tx.GetContext(ctx, &active, `SELECT COUNT(*) FROM jobs j WHERE status IN (`+activeJobStatusesSQL+`) AND
EXISTS(SELECT 1 FROM tweet_jobs tj WHERE tj.job_id=j.id AND tj.tweet_id=?)`, tweetID); err != nil {
		return Job{}, err
	}
	if active > 0 {
		return Job{}, ErrJobRetryBusy
	}
	tweetURL := strings.TrimSpace(tweet.URL)
	if tweetURL == "" {
		tweetURL = "https://x.com/i/web/status/" + tweetID
	}
	var inputs []string
	if err := tx.SelectContext(ctx, &inputs, `SELECT input FROM jobs WHERE kind=? AND status IN (`+activeJobStatusesSQL+`)`, JobKindTweetLink); err != nil {
		return Job{}, err
	}
	for _, input := range inputs {
		_, activeTweetID, err := parser.ExtractTweetURL(input)
		if input == tweetURL || (err == nil && activeTweetID == tweetID) {
			return Job{}, ErrJobRetryBusy
		}
	}
	if err := checkJobQueueCapacity(ctx, tx, 1); err != nil {
		return Job{}, err
	}
	now := time.Now().UTC()
	nowTS := formatSortableTime(now)
	var job Job
	if err := tx.GetContext(ctx, &job, `INSERT INTO jobs(kind,status,input,title,archive_mode,progress,message,created_at,updated_at,enqueued_at,enqueue_ns,source)
VALUES(?,?,?,?,?,0,?,?,?,?,?,?) RETURNING *`, JobKindTweetLink, JobPending, tweetURL, "Retry media "+tweetID, ArchiveMedia, "排队中", nowTS, nowTS, nowTS, now.UnixNano(), JobSourceManual); err != nil {
		return Job{}, err
	}
	return job, tx.Commit()
}
