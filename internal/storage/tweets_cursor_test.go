package storage

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

var cursorTestSorts = []string{"", "desc", "asc", "likes_desc", "retweets_desc", "views_desc"}

func newCursorTestStore(t *testing.T) (*Store, int64) {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "cursor.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	job, err := store.CreateArchiveJob(context.Background(), JobDraft{Kind: JobKindUser, Input: "owner", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	return store, job.ID
}

func archiveCursorTweet(t *testing.T, store *Store, jobID int64, id string, at time.Time, likes, retweets, views int64) {
	t.Helper()
	tweet := parser.TweetData{
		ID: id, Text: "body " + id, Author: parser.Author{ID: "2", ScreenName: "owner"}, CreatedAt: at,
		Metrics: &parser.TweetMetrics{Likes: likes, Retweets: retweets, Views: views},
	}
	if err := store.ArchiveTweet(context.Background(), jobID, tweet, "not_requested"); err != nil {
		t.Fatal(err)
	}
}

// seedCursorTweets 构造 23 条推文：published_at 每 3 条重复一次、计数大量并列，
// 覆盖所有排序键在并列时依赖后续键（最终 id）定序的路径。
func seedCursorTweets(t *testing.T, store *Store, jobID int64) {
	t.Helper()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 23; i++ {
		archiveCursorTweet(t, store, jobID, fmt.Sprintf("%d", 1000+i), base.Add(time.Duration(i/3)*time.Hour), int64(i%4), int64(i%3), int64(i%5)*10)
	}
}

func tweetIDs(items []ArchivedTweet) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}

// walkCursor 用游标逐页遍历；between 在每页取完后调用（可用于中途写入）。
func walkCursor(t *testing.T, store *Store, base TweetFilter, between func(page int)) []string {
	t.Helper()
	ctx := context.Background()
	var ids []string
	cursor := ""
	for page := 1; ; page++ {
		if page > 100 {
			t.Fatal("cursor walk did not terminate")
		}
		f := base
		f.CursorMode, f.Cursor = true, cursor
		result, err := store.ListTweets(ctx, f)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if cursor == "" {
			if result.Pagination.Total == 0 {
				t.Fatalf("first cursor page must report total: %+v", result.Pagination)
			}
		} else if result.Pagination.Total != 0 || result.Pagination.TotalPages != 0 {
			t.Fatalf("later cursor pages must skip COUNT: %+v", result.Pagination)
		}
		ids = append(ids, tweetIDs(result.Items)...)
		if result.HasMore != (result.NextCursor != "") {
			t.Fatalf("hasMore/nextCursor mismatch: %v %q", result.HasMore, result.NextCursor)
		}
		if !result.HasMore {
			return ids
		}
		if len(result.Items) != f.PageSize {
			t.Fatalf("non-final page must be full: %d", len(result.Items))
		}
		if between != nil {
			between(page)
		}
		cursor = result.NextCursor
	}
}

func assertSameIDs(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d ids, want %d\ngot  %v\nwant %v", label, len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: mismatch at %d\ngot  %v\nwant %v", label, i, got, want)
		}
	}
}

func fullOrder(t *testing.T, store *Store, sort string) []string {
	t.Helper()
	all, err := store.ListTweets(context.Background(), TweetFilter{Sort: sort, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	return tweetIDs(all.Items)
}

func TestListTweetsCursorMatchesFullOrderForAllSorts(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	seedCursorTweets(t, store, jobID)
	for _, sort := range cursorTestSorts {
		for _, size := range []int{1, 4, 23, 50} {
			t.Run(fmt.Sprintf("%s/%d", sort, size), func(t *testing.T) {
				want := fullOrder(t, store, sort)
				if len(want) != 23 {
					t.Fatalf("seed: %d", len(want))
				}
				assertSameIDs(t, "cursor walk", walkCursor(t, store, TweetFilter{Sort: sort, PageSize: size}, nil), want)
			})
		}
	}
}

func TestListTweetsCursorTiesOnPublishedAtPageByID(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"501", "502", "503", "504", "505", "506", "507"} {
		archiveCursorTweet(t, store, jobID, id, at, 0, 0, 0)
	}
	assertSameIDs(t, "desc", walkCursor(t, store, TweetFilter{PageSize: 2}, nil), []string{"507", "506", "505", "504", "503", "502", "501"})
	assertSameIDs(t, "asc", walkCursor(t, store, TweetFilter{Sort: "asc", PageSize: 3}, nil), []string{"501", "502", "503", "504", "505", "506", "507"})
	assertSameIDs(t, "likes", walkCursor(t, store, TweetFilter{Sort: "likes_desc", PageSize: 2}, nil), []string{"507", "506", "505", "504", "503", "502", "501"})
}

func TestListTweetsCursorStableWhenNewerTweetsArrive(t *testing.T) {
	for _, sort := range cursorTestSorts {
		t.Run(sort, func(t *testing.T) {
			store, jobID := newCursorTestStore(t)
			seedCursorTweets(t, store, jobID)
			want := fullOrder(t, store, sort)
			inserted := 0
			got := walkCursor(t, store, TweetFilter{Sort: sort, PageSize: 5}, func(page int) {
				// 每翻一页都写入两条“更新”的推文：发布时间最新且计数最大，
				// 在 desc/likes 等排序下排到已读区域之前，OFFSET 分页会因此重复。
				for i := 0; i < 2; i++ {
					inserted++
					archiveCursorTweet(t, store, jobID, fmt.Sprintf("%d", 9000+inserted), time.Date(2026, 12, 1, inserted, 0, 0, 0, time.UTC), 1000, 1000, 100000)
				}
			})
			if inserted == 0 {
				t.Fatal("expected mid-walk inserts")
			}
			if sort == "asc" {
				// 升序时新推文排在末尾，应在后续页里出现，且原有顺序不受影响。
				if len(got) != len(want)+inserted {
					t.Fatalf("asc should append new tweets: got %d want %d", len(got), len(want)+inserted)
				}
				assertSameIDs(t, "asc prefix", got[:len(want)], want)
				seen := map[string]bool{}
				for _, id := range got {
					if seen[id] {
						t.Fatalf("duplicate id %s", id)
					}
					seen[id] = true
				}
				return
			}
			assertSameIDs(t, "walk with inserts", got, want)
		})
	}
}

func TestListTweetsCursorRespectsFilters(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	seedCursorTweets(t, store, jobID)
	other := parser.TweetData{ID: "7777", Text: "other", Author: parser.Author{ID: "3", ScreenName: "someone"}, CreatedAt: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)}
	if err := store.ArchiveTweet(context.Background(), jobID, other, "not_requested"); err != nil {
		t.Fatal(err)
	}
	all, err := store.ListTweets(context.Background(), TweetFilter{Author: "owner", PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	got := walkCursor(t, store, TweetFilter{Author: "owner", PageSize: 4}, nil)
	assertSameIDs(t, "author filter", got, tweetIDs(all.Items))
}

func TestListTweetsSearchCursorMatchesPagedResults(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	seedCursorTweets(t, store, jobID)
	ctx := context.Background()
	for _, order := range cursorTestSorts {
		for _, search := range []string{"body", "01", "OWNER 01", "未命中"} {
			filter := TweetFilter{Search: search, JobID: jobID, Sort: order, PageSize: 100}
			want, err := store.ListTweets(ctx, filter)
			if err != nil {
				t.Fatal(err)
			}
			filter.CursorMode, filter.PageSize = true, 4
			first, err := store.ListTweets(ctx, filter)
			if err != nil {
				t.Fatal(err)
			}
			n := len(want.Items)
			if first.Pagination.Total != n || first.Pagination.TotalPages != max(1, (n+3)/4) || len(first.Items) != min(n, 4) || first.HasMore != (n > 4) {
				t.Fatalf("%q %q: first page %+v, want %d matches", order, search, first.Pagination, n)
			}
			if n > 0 {
				assertSameIDs(t, order+" "+search, walkCursor(t, store, filter, nil), tweetIDs(want.Items))
			}
		}
	}
}

func TestListTweetsCursorRejectsInvalidCursor(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	seedCursorTweets(t, store, jobID)
	ctx := context.Background()
	first, err := store.ListTweets(ctx, TweetFilter{Sort: "likes_desc", PageSize: 5, CursorMode: true})
	if err != nil || first.NextCursor == "" {
		t.Fatalf("first page: %v %+v", err, first.Pagination)
	}
	enc := func(raw string) string { return base64.RawURLEncoding.EncodeToString([]byte(raw)) }
	for name, test := range map[string]struct{ sort, cursor string }{
		"not base64":        {"", "!!!"},
		"not json":          {"", enc("nope")},
		"wrong version":     {"", enc(`{"v":2,"s":"desc","k":["x","1"]}`)},
		"wrong key count":   {"", enc(`{"v":1,"s":"desc","k":["x"]}`)},
		"wrong key type":    {"likes_desc", enc(`{"v":1,"s":"likes_desc","k":["x","y","z"]}`)},
		"object key":        {"", enc(`{"v":1,"s":"desc","k":[{},"1"]}`)},
		"sort mismatch":     {"desc", first.NextCursor},
		"default vs likes":  {"", first.NextCursor},
		"legacy mismatch":   {"", enc(`{"v":1,"s":"desc","l":true,"k":["a","b","c"]}`)},
		"float count value": {"likes_desc", enc(`{"v":1,"s":"likes_desc","k":[1.5,"x","y"]}`)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := store.ListTweets(ctx, TweetFilter{Sort: test.sort, PageSize: 5, CursorMode: true, Cursor: test.cursor})
			var uf *UserFacingError
			if !errors.As(err, &uf) || uf.Status != 400 {
				t.Fatalf("want 400 validation error, got %v", err)
			}
		})
	}
	// 显式 desc 与默认空排序等价，游标可互用。
	desc, err := store.ListTweets(ctx, TweetFilter{PageSize: 5, CursorMode: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ListTweets(ctx, TweetFilter{Sort: "desc", PageSize: 5, CursorMode: true, Cursor: desc.NextCursor}); err != nil {
		t.Fatalf("desc should accept default-sort cursor: %v", err)
	}
}

func TestListTweetsCursorLegacyTimestamps(t *testing.T) {
	store, _ := newCursorTestStore(t)
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 17; i++ {
		at := base.Add(time.Duration(i/2) * time.Hour)
		// 混用 RFC3339（旧格式）与可排序格式，触发 hasLegacyTweetPublishedAt 路径。
		published := at.Format(time.RFC3339)
		if i%3 == 0 {
			published = formatSortableTime(at)
		}
		if _, err := store.db.Exec(`INSERT INTO tweets(id,author_id,screen_name,author_name,body,published_at,payload,archived_at,updated_at,like_count,retweet_count,view_count)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, fmt.Sprintf("%d", 300+i), "2", "owner", "Owner", "legacy", published, `{}`, at, at, i%3, i%2, i%4); err != nil {
			t.Fatal(err)
		}
	}
	if !store.hasLegacyTweetPublishedAt(context.Background()) {
		t.Fatal("fixture must trigger legacy timestamp path")
	}
	for _, sort := range cursorTestSorts {
		t.Run(sort, func(t *testing.T) {
			assertSameIDs(t, "legacy walk", walkCursor(t, store, TweetFilter{Sort: sort, PageSize: 3}, nil), fullOrder(t, store, sort))
		})
	}
}

func TestListTweetsCursorUsesIndexForDefaultSort(t *testing.T) {
	store, jobID := newCursorTestStore(t)
	seedCursorTweets(t, store, jobID)
	type planRow struct {
		ID     int    `db:"id"`
		Parent int    `db:"parent"`
		NotUse int    `db:"notused"`
		Detail string `db:"detail"`
	}
	for _, test := range []struct{ sort, index string }{{"", "idx_tweets_date"}, {"asc", "idx_tweets_date"}, {"likes_desc", "idx_tweets_likes_date"}} {
		keys := tweetSortKeys(test.sort, false)
		lhs, order, op := "", "", "<"
		if keys[0].asc {
			op = ">"
		}
		for i, key := range keys {
			if i > 0 {
				lhs += ","
				order += ","
			}
			lhs += key.where
			order += key.where + " " + key.dir()
		}
		args := []any{"2026-11-01T00:00:00.000000000Z", "1005"}
		if len(keys) == 3 {
			args = append([]any{int64(1)}, args...)
		}
		var plan []planRow
		if err := store.db.Select(&plan, `EXPLAIN QUERY PLAN SELECT t.id FROM tweets t WHERE 1=1 AND (`+lhs+`) `+op+` (`+sqlPlaceholders(len(args))+`) ORDER BY `+order+` LIMIT 21`, args...); err != nil {
			t.Fatal(err)
		}
		var details string
		for _, row := range plan {
			details += row.Detail + "; "
		}
		if !strings.Contains(details, test.index) || strings.Contains(details, "TEMP B-TREE") {
			t.Fatalf("sort %q plan should walk %s without temp sort: %s", test.sort, test.index, details)
		}
	}
}
