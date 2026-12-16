package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

// seedMonthTweets 在 2025-11、2025-12、2026-02 三个月各写入若干推文，2026-01 留空。
func seedMonthTweets(t *testing.T, store *Store, jobID int64) map[string][]string {
	t.Helper()
	plan := map[string]int{"2025-11": 3, "2025-12": 4, "2026-02": 2}
	ids := map[string][]string{}
	n := 0
	for month, count := range plan {
		base, err := time.Parse("2006-01", month)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < count; i++ {
			n++
			id := fmt.Sprintf("%d", 5000+n)
			archiveCursorTweet(t, store, jobID, id, base.Add(time.Duration(i)*24*time.Hour+time.Hour), 0, 0, 0)
			ids[month] = append(ids[month], id)
		}
	}
	return ids
}

func TestListTweetMonthsCountsByMonthDescending(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	seedMonthTweets(t, store, jobID)
	other := parser.TweetData{ID: "9999", Text: "other", Author: parser.Author{ID: "3", ScreenName: "someone"}, CreatedAt: time.Date(2024, 5, 3, 0, 0, 0, 0, time.UTC)}
	if err := store.ArchiveTweet(context.Background(), jobID, other, "not_requested"); err != nil {
		t.Fatal(err)
	}
	months, err := store.ListTweetMonths(context.Background(), TweetFilter{})
	if err != nil {
		t.Fatal(err)
	}
	want := []TweetMonth{{"2026-02", 2}, {"2025-12", 4}, {"2025-11", 3}, {"2024-05", 1}}
	if fmt.Sprint(months) != fmt.Sprint(want) {
		t.Fatalf("months = %v, want %v", months, want)
	}
	filtered, err := store.ListTweetMonths(context.Background(), TweetFilter{Author: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(filtered) != fmt.Sprint(want[:3]) {
		t.Fatalf("author filter months = %v", filtered)
	}
}

func TestListTweetsAnchorMonthStartsAtMonthAndContinuesWithCursor(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	seedMonthTweets(t, store, jobID)
	ctx := context.Background()
	full := fullOrder(t, store, "desc")
	dec, _ := time.Parse("2006-01", "2025-12")

	page, err := store.ListTweets(ctx, TweetFilter{CursorMode: true, AnchorMonth: dec, PageSize: 3})
	if err != nil {
		t.Fatal(err)
	}
	// 倒序：从 2025-12 的最新一条开始，跳过 2026-02。
	start := 2
	assertSameIDs(t, "desc anchor first page", tweetIDs(page.Items), full[start:start+3])
	if !page.HasMore || page.NextCursor == "" || page.Pagination.Total != 0 {
		t.Fatalf("anchor page must paginate by cursor and skip COUNT: %+v", page)
	}
	next, err := store.ListTweets(ctx, TweetFilter{CursorMode: true, Cursor: page.NextCursor, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	assertSameIDs(t, "desc anchor rest", tweetIDs(next.Items), full[start+3:])

	// 空月份：2026-01 倒序时直接落到 2025-12。
	jan, _ := time.Parse("2006-01", "2026-01")
	page, err = store.ListTweets(ctx, TweetFilter{CursorMode: true, AnchorMonth: jan, PageSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	assertSameIDs(t, "empty month falls through", tweetIDs(page.Items), full[2:3])

	// 正序：从 2025-12 的最早一条开始。
	asc := fullOrder(t, store, "asc")
	page, err = store.ListTweets(ctx, TweetFilter{CursorMode: true, Sort: "asc", AnchorMonth: dec, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	assertSameIDs(t, "asc anchor", tweetIDs(page.Items), asc[3:])

	if _, err := store.ListTweets(ctx, TweetFilter{CursorMode: true, Sort: "likes_desc", AnchorMonth: dec, PageSize: 3}); err == nil {
		t.Fatal("anchor must reject non-time sorts")
	}
}

func TestListTweetsAnchorMonthWithLegacyTimestamps(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	ctx := context.Background()
	archiveCursorTweet(t, store, jobID, "1", time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC), 0, 0, 0)
	archiveCursorTweet(t, store, jobID, "2", time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), 0, 0, 0)
	now := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	// 旧格式时间戳（RFC3339，非 30 字节可排序格式）。
	if _, err := store.db.Exec(`INSERT INTO tweets(id,author_id,screen_name,author_name,body,published_at,payload,archived_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		"3", "2", "owner", "Owner", "legacy", "2026-02-10T08:00:00Z", `{}`, now, now); err != nil {
		t.Fatal(err)
	}
	if !store.hasLegacyTweetPublishedAt(ctx) {
		t.Skip("legacy timestamp not detected; migration normalised it")
	}
	months, err := store.ListTweetMonths(ctx, TweetFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(months) != fmt.Sprint([]TweetMonth{{"2026-03", 1}, {"2026-02", 1}, {"2026-01", 1}}) {
		t.Fatalf("legacy months = %v", months)
	}
	feb, _ := time.Parse("2006-01", "2026-02")
	page, err := store.ListTweets(ctx, TweetFilter{CursorMode: true, AnchorMonth: feb, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	assertSameIDs(t, "legacy anchor", tweetIDs(page.Items), []string{"3", "2"})
}

func TestListTweetMonthsUsesIndexWithoutTableScan(t *testing.T) {
	store, _ := newCursorTestStore(t)
	ctx := context.Background()
	clause, args, _ := store.buildTweetWhere(ctx, TweetFilter{})
	var plan []struct {
		ID     int    `db:"id"`
		Parent int    `db:"parent"`
		NotU   int    `db:"notused"`
		Detail string `db:"detail"`
	}
	if err := store.reader().SelectContext(ctx, &plan, `EXPLAIN QUERY PLAN SELECT hex(substr(CAST(t.published_at AS TEXT),1,7)) AS month, COUNT(*) FROM tweets t WHERE `+clause+` GROUP BY 1 ORDER BY 1 DESC`, args...); err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, row := range plan {
		details = append(details, row.Detail)
	}
	joined := strings.Join(details, " | ")
	if !strings.Contains(joined, "COVERING INDEX") {
		t.Fatalf("month histogram must read a covering index, plan: %s", joined)
	}
}
