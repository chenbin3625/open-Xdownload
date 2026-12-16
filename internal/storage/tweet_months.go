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

// ListTweetMonths 按当前筛选条件统计每个发布年月（UTC）的推文数，按年月倒序返回。
// 只读取 published_at，SQLite 可沿任一包含该列的覆盖索引扫描，不回表读取正文与 payload。
func (s *Store) ListTweetMonths(ctx context.Context, f TweetFilter) ([]TweetMonth, error) {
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
	// 结果列用 hex() 取回：_texttotime 可能把形如 "2026-11" 的文本解析成 time.Time。
	if err := s.reader().SelectContext(ctx, &rows, `SELECT hex(`+expr+`) AS month, COUNT(*) AS count FROM tweets t WHERE `+clause+` GROUP BY 1 ORDER BY 1 DESC`, args...); err != nil {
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
	if _, err := time.Parse("2006-01", month); err != nil {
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
