package storage

import (
	"context"
	"encoding/hex"
	"time"
)

// TweetMonth 是推文时间导航中的一个年月分组（UTC）。
type TweetMonth struct {
	Month string `json:"month"` // YYYY-MM
	Count int    `json:"count"`
}

// countTweets 复用预热后的无筛选总数，冷态仍由 SQLite 直接计数。
func (s *Store) countTweets(ctx context.Context, clause string, args []any) (int, error) {
	query := `SELECT COUNT(*) FROM tweets t`
	if clause != "1=1" {
		query += ` WHERE ` + clause
	} else {
		gen := s.tweetSummaryGen.Load()
		s.tweetSummaryMu.RLock()
		valid := s.tweetSummaryOK && s.tweetSummaryGenBuilt == gen
		total, cachedMaxRowID := s.tweetSummaryTotal, s.tweetSummaryMaxRowID
		s.tweetSummaryMu.RUnlock()
		if valid {
			var maxRowID int64
			if err := s.reader().GetContext(ctx, &maxRowID, `SELECT COALESCE(MAX(rowid), 0) FROM tweets`); err != nil {
				return 0, err
			}
			if maxRowID == cachedMaxRowID && s.tweetSummaryGen.Load() == gen {
				return total, nil
			}
		}
	}
	var total int
	err := s.reader().GetContext(ctx, &total, query, args...)
	return total, err
}

// tweetSummary 计算并缓存无筛选推文总数与按月分布，供 ListTweets 首页 COUNT 与
// ListTweetMonths 共用；并发冷读通过 tweetSummaryBuildMu 合并为单次覆盖索引扫描。
func (s *Store) tweetSummary(ctx context.Context) (int, []TweetMonth, error) {
	var maxRowID int64
	if err := s.reader().GetContext(ctx, &maxRowID, `SELECT COALESCE(MAX(rowid), 0) FROM tweets`); err != nil {
		return 0, nil, err
	}
	legacyTS := s.hasLegacyTweetPublishedAt(ctx)
	gen := s.tweetSummaryGen.Load()
	s.tweetSummaryMu.RLock()
	if s.tweetSummaryOK && s.tweetSummaryGenBuilt == gen && s.tweetSummaryMaxRowID == maxRowID && s.tweetSummaryLegacy == legacyTS {
		total := s.tweetSummaryTotal
		months := append([]TweetMonth(nil), s.tweetSummaryMonths...)
		s.tweetSummaryMu.RUnlock()
		return total, months, nil
	}
	s.tweetSummaryMu.RUnlock()

	s.tweetSummaryBuildMu.Lock()
	defer s.tweetSummaryBuildMu.Unlock()

	if err := s.reader().GetContext(ctx, &maxRowID, `SELECT COALESCE(MAX(rowid), 0) FROM tweets`); err != nil {
		return 0, nil, err
	}
	legacyTS = s.hasLegacyTweetPublishedAt(ctx)
	gen = s.tweetSummaryGen.Load()
	s.tweetSummaryMu.RLock()
	if s.tweetSummaryOK && s.tweetSummaryGenBuilt == gen && s.tweetSummaryMaxRowID == maxRowID && s.tweetSummaryLegacy == legacyTS {
		total := s.tweetSummaryTotal
		months := append([]TweetMonth(nil), s.tweetSummaryMonths...)
		s.tweetSummaryMu.RUnlock()
		return total, months, nil
	}
	s.tweetSummaryMu.RUnlock()

	expr := `substr(CAST(t.published_at AS TEXT),1,7)`
	if legacyTS {
		expr = `substr(CAST(` + legacyTweetPublishedAtSortExpr + ` AS TEXT),1,7)`
	}
	type monthRow struct {
		Month string `db:"month"`
		Count int    `db:"count"`
	}
	var rows []monthRow
	if err := s.reader().SelectContext(ctx, &rows, `SELECT hex(month) AS month, count FROM (SELECT `+expr+` AS month, COUNT(*) AS count FROM tweets t GROUP BY 1) ORDER BY 1 DESC`); err != nil {
		return 0, nil, err
	}
	total := 0
	months := make([]TweetMonth, 0, len(rows))
	for _, row := range rows {
		total += row.Count
		month, ok := decodeHexMonth(row.Month)
		if !ok || row.Count <= 0 {
			continue
		}
		months = append(months, TweetMonth{Month: month, Count: row.Count})
	}

	var afterMaxRowID int64
	if err := s.reader().GetContext(ctx, &afterMaxRowID, `SELECT COALESCE(MAX(rowid), 0) FROM tweets`); err == nil && afterMaxRowID == maxRowID && s.tweetSummaryGen.Load() == gen {
		s.tweetSummaryMu.Lock()
		if s.tweetSummaryGen.Load() == gen {
			s.tweetSummaryTotal = total
			s.tweetSummaryMonths = append([]TweetMonth(nil), months...)
			s.tweetSummaryOK = true
			s.tweetSummaryLegacy = legacyTS
			s.tweetSummaryGenBuilt = gen
			s.tweetSummaryMaxRowID = maxRowID
		}
		s.tweetSummaryMu.Unlock()
	}
	return total, months, nil
}

// ListTweetMonths 按当前筛选条件统计每个发布年月（UTC）的推文数，按年月倒序返回。
// 只读取 published_at，SQLite 可沿任一包含该列的覆盖索引扫描，不回表读取正文与 payload。
func (s *Store) ListTweetMonths(ctx context.Context, f TweetFilter) ([]TweetMonth, error) {
	if !f.HasAnyFilter() {
		_, months, err := s.tweetSummary(ctx)
		return months, err
	}
	clause, args, legacyTS := s.buildTweetWhere(ctx, f)
	expr := `substr(CAST(t.published_at AS TEXT),1,7)`
	if legacyTS {
		expr = `substr(CAST(` + legacyTweetPublishedAtSortExpr + ` AS TEXT),1,7)`
	}
	type monthRow struct {
		Month string `db:"month"`
		Count int    `db:"count"`
	}
	var rows []monthRow
	// 结果列在 GROUP BY 子查询外用 hex() 取回：既保持索引覆盖分组，又避免 _texttotime 把 "2026-11" 解析成 time.Time。
	if err := s.reader().SelectContext(ctx, &rows, `SELECT hex(month) AS month, count FROM (SELECT `+expr+` AS month, COUNT(*) AS count FROM tweets t WHERE `+clause+` GROUP BY 1) ORDER BY 1 DESC`, args...); err != nil {
		return nil, err
	}
	months := make([]TweetMonth, 0, len(rows))
	for _, row := range rows {
		month, ok := decodeHexMonth(row.Month)
		if !ok || row.Count <= 0 {
			continue
		}
		months = append(months, TweetMonth{Month: month, Count: row.Count})
	}
	return months, nil
}

func decodeHexMonth(encoded string) (string, bool) {
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	month := string(raw)
	parsed, err := time.Parse("2006-01", month)
	if err != nil || parsed.Year() <= 1 {
		return "", false
	}
	return month, true
}

// tweetAnchorValues 把"从某年月开始"换算成一个虚拟游标：倒序时从下个月第一刻之前开始，
// 正序时从当月第一刻开始。末尾键用空字符串，使 (published_at,id) 行值比较退化为
// 单纯的时间边界（所有推文 id 都非空），从而复用游标翻页的索引范围扫描。
func tweetAnchorValues(sort string, legacyTS bool, month time.Time, keys []tweetSortKey) ([]any, error) {
	sort = normalizeTweetSort(sort)
	if sort != "desc" && sort != "asc" {
		return nil, ErrValidation("按年月定位仅支持按发布时间排序")
	}
	boundary := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	if sort == "desc" {
		boundary = boundary.AddDate(0, 1, 0)
	}
	ts := formatSortableTime(boundary)
	if legacyTS {
		ts = boundary.Format("2006-01-02T15:04:05.000Z")
	}
	values := make([]any, len(keys))
	values[0] = ts
	for i := 1; i < len(values); i++ {
		values[i] = ""
	}
	return values, nil
}
