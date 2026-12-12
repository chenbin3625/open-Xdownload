package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestListTweetsCursorPagination(t *testing.T) {
	store, handler, _ := newLibraryTestServer(t)
	ctx := context.Background()
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "owner", ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	archive := func(id string, at time.Time) {
		t.Helper()
		tweet := parser.TweetData{ID: id, Text: "body", Author: parser.Author{ID: "2", ScreenName: "owner"}, CreatedAt: at}
		if err := store.ArchiveTweet(ctx, job.ID, tweet, "not_requested"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		archive(fmt.Sprintf("%d", 100+i), base.Add(time.Duration(i)*time.Hour))
	}

	type cursorPage struct {
		Items      []storage.ArchivedTweet `json:"items"`
		Pagination storage.Pagination      `json:"pagination"`
		NextCursor *string                 `json:"nextCursor"`
		HasMore    *bool                   `json:"hasMore"`
	}
	get := func(query string) (int, cursorPage, string) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, newLoopbackRequest(http.MethodGet, "/api/archive/tweets?"+query, nil))
		var page cursorPage
		if response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
		}
		return response.Code, page, response.Body.String()
	}

	// 不带 cursor 参数：旧契约不变，不输出游标字段。
	code, legacy, body := get("pageSize=2")
	if code != http.StatusOK || legacy.NextCursor != nil || legacy.HasMore != nil || legacy.Pagination.Total != 5 || legacy.Pagination.TotalPages != 3 {
		t.Fatalf("page mode must keep old shape: %d %s", code, body)
	}

	code, first, body := get("pageSize=2&cursor=")
	if code != http.StatusOK || first.HasMore == nil || !*first.HasMore || first.NextCursor == nil || *first.NextCursor == "" || first.Pagination.Total != 5 {
		t.Fatalf("first cursor page: %d %s", code, body)
	}
	ids := []string{}
	for _, item := range first.Items {
		ids = append(ids, item.ID)
	}
	// 翻页途中入库一条更新的推文，不应影响后续页。
	archive("999", base.Add(48*time.Hour))
	cursor := *first.NextCursor
	for cursor != "" {
		code, page, body := get("pageSize=2&cursor=" + url.QueryEscape(cursor))
		if code != http.StatusOK || page.HasMore == nil || page.NextCursor == nil {
			t.Fatalf("next cursor page: %d %s", code, body)
		}
		if page.Pagination.Total != 0 || page.Pagination.TotalPages != 0 {
			t.Fatalf("later pages must skip COUNT: %s", body)
		}
		if *page.HasMore != (*page.NextCursor != "") {
			t.Fatalf("hasMore/nextCursor mismatch: %s", body)
		}
		for _, item := range page.Items {
			ids = append(ids, item.ID)
		}
		cursor = *page.NextCursor
	}
	if got := strings.Join(ids, ","); got != "104,103,102,101,100" {
		t.Fatalf("cursor walk order: %s", got)
	}

	for _, query := range []string{"cursor=not-a-cursor", "sort=asc&cursor=" + url.QueryEscape(*first.NextCursor)} {
		if code, _, body := get(query); code != http.StatusBadRequest || !strings.Contains(body, "error") {
			t.Fatalf("invalid cursor %q: %d %s", query, code, body)
		}
	}
}
