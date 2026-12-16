package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestTweetMonthsAndAnchorJump(t *testing.T) {
	store, handler, _ := newLibraryTestServer(t)
	ctx := context.Background()
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "owner", ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	archive := func(id, screenName string, at time.Time) {
		t.Helper()
		tweet := parser.TweetData{ID: id, Text: "body", Author: parser.Author{ID: screenName, ScreenName: screenName}, CreatedAt: at}
		if err := store.ArchiveTweet(ctx, job.ID, tweet, "not_requested"); err != nil {
			t.Fatal(err)
		}
	}
	archive("301", "owner", time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC))
	archive("302", "owner", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	archive("303", "owner", time.Date(2026, 1, 9, 0, 0, 0, 0, time.UTC))
	archive("304", "other", time.Date(2025, 12, 31, 23, 0, 0, 0, time.UTC))

	get := func(path string) (int, []byte) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, newLoopbackRequest(http.MethodGet, path, nil))
		return response.Code, response.Body.Bytes()
	}

	code, body := get("/api/archive/tweets/months?author=owner")
	var months struct {
		Items []storage.TweetMonth `json:"items"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &months) != nil {
		t.Fatalf("months: %d %s", code, body)
	}
	if fmt.Sprint(months.Items) != fmt.Sprint([]storage.TweetMonth{{Month: "2026-03", Count: 1}, {Month: "2026-01", Count: 2}}) {
		t.Fatalf("months = %+v", months.Items)
	}

	code, body = get("/api/archive/tweets?cursor=&pageSize=1&at=2026-02")
	var page struct {
		Items      []storage.ArchivedTweet `json:"items"`
		NextCursor string                  `json:"nextCursor"`
		HasMore    bool                    `json:"hasMore"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &page) != nil {
		t.Fatalf("anchor: %d %s", code, body)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "303" || !page.HasMore || page.NextCursor == "" {
		t.Fatalf("anchor page = %s", body)
	}
	// 后续页只看 cursor，at 被忽略。
	code, body = get("/api/archive/tweets?pageSize=5&at=2026-03&cursor=" + page.NextCursor)
	if code != http.StatusOK || json.Unmarshal(body, &page) != nil || len(page.Items) != 2 || page.Items[0].ID != "302" || page.Items[1].ID != "304" {
		t.Fatalf("anchor continuation: %d %s", code, body)
	}

	if code, body := get("/api/archive/tweets?cursor=&at=2026-13"); code != http.StatusBadRequest {
		t.Fatalf("invalid month must be rejected: %d %s", code, body)
	}
	if code, body := get("/api/archive/tweets?cursor=&at=2026-01&sort=likes_desc"); code != http.StatusBadRequest {
		t.Fatalf("anchor with metric sort must be rejected: %d %s", code, body)
	}
}
