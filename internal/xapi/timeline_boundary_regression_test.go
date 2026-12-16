package xapi

import (
	"context"
	"net/http"
	"net/url"
	"testing"
)

// 第 2 页推文 299 解析失败时，本轮不能把增量边界推进到 300，否则下一轮会按
// StopID=300 早停，299 恢复正常后也永远抓不到。
func TestWalkSearchTimelineParseFailureDoesNotAdvanceBoundary(t *testing.T) {
	calls := 0
	req := stubRequester(func(_ context.Context, _ string, _ url.Values) ([]byte, error) {
		calls++
		entries := fullTweetEntry("300", "101") + `,{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"secondPage"}}`
		if calls > 1 {
			entries = `{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"__typename":"Tweet","rest_id":"299"}}}}}`
		}
		return []byte(`{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[` + entries + `]}]}}}}}`), nil
	})
	var last TweetTimelinePage
	err := WalkSearchTimeline(context.Background(), req, "topic", "Latest", TweetTimelineOptions{StopID: "280"}, func(p TweetTimelinePage) error {
		last = p
		return nil
	})
	if err != nil || calls != 2 || !last.Complete {
		t.Fatalf("walk: calls=%d last=%+v err=%v", calls, last, err)
	}
	if TweetIDNewerThan(last.HeadID, "298") {
		t.Fatalf("HeadID = %q, must stay below failed tweet 299", last.HeadID)
	}
}

// 解析失败但拿不到推文 ID 时无法定位失败区间，边界最多回到本轮 StopID。
func TestWalkSearchTimelineUnknownIDParseFailureKeepsStopBoundary(t *testing.T) {
	req := stubRequester(func(_ context.Context, _ string, _ url.Values) ([]byte, error) {
		entries := fullTweetEntry("300", "101") + `,{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"__typename":"Tweet"}}}}}`
		return []byte(`{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[` + entries + `]}]}}}}}`), nil
	})
	var last TweetTimelinePage
	err := WalkSearchTimeline(context.Background(), req, "topic", "Latest", TweetTimelineOptions{StopID: "280"}, func(p TweetTimelinePage) error {
		last = p
		return nil
	})
	if err != nil || !last.Complete || len(last.Tweets) != 1 {
		t.Fatalf("walk: last=%+v err=%v", last, err)
	}
	if TweetIDNewerThan(last.HeadID, "280") {
		t.Fatalf("HeadID = %q, must not pass StopID 280", last.HeadID)
	}
}

func TestWalkUserTweetsParseFailureDoesNotAdvanceBoundary(t *testing.T) {
	first := fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[` + fullTweetEntry("300", "42") + `,{"content":{"__typename":"TimelineTimelineCursor","cursor_type":"Bottom","value":"secondPage"}}]}]`)
	second := fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"299"}}}}},` + fullTweetEntry("250", "42") + `]}]`)
	req := &fakeRequester{pages: []string{first, second}}
	var last TweetTimelinePage
	err := WalkUserTweets(t.Context(), req, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{}, func(p TweetTimelinePage) error {
		last = p
		return nil
	})
	if err != nil || !last.Complete || len(last.Tweets) != 1 || last.Tweets[0].ID != "250" {
		t.Fatalf("walk: last=%+v err=%v", last, err)
	}
	if TweetIDNewerThan(last.HeadID, "298") {
		t.Fatalf("HeadID = %q, must stay below failed tweet 299", last.HeadID)
	}
}

// 续跑时上一切片带来的 HeadID 也必须被压到失败推文之下。
func TestWalkUserTweetsParseFailureCapsResumedHead(t *testing.T) {
	page := fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"299"}}}}},` + fullTweetEntry("250", "42") + `]}]`)
	req := &fakeRequester{pages: []string{page}}
	var last TweetTimelinePage
	err := WalkUserTweets(t.Context(), req, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{Cursor: "resume", HeadID: "300"}, func(p TweetTimelinePage) error {
		last = p
		return nil
	})
	if err != nil || !last.Complete {
		t.Fatalf("walk: last=%+v err=%v", last, err)
	}
	if last.HeadID != "298" {
		t.Fatalf("HeadID = %q, want 298", last.HeadID)
	}
}

func TestInvalidCursorClassificationRequiresCursorError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"plain invalid cursor", &HTTPError{StatusCode: http.StatusBadRequest, Payload: "invalid cursor"}, true},
		{"json cursor message", &HTTPError{StatusCode: http.StatusBadRequest, Payload: `{"errors":[{"message":"Invalid cursor"}]}`}, true},
		{"json invalid cursor variable", &HTTPError{StatusCode: http.StatusBadRequest, Payload: `{"errors":[{"message":"Invalid variables: cursor"}]}`}, true},
		{"api error cursor message", &APIError{Code: 214, Raw: `{"errors":[{"message":"Cursor is expired","code":214}]}`}, true},
		{"plain invalid variable", &HTTPError{StatusCode: http.StatusBadRequest, Payload: "Invalid variables: count"}, false},
		{"json invalid variable", &HTTPError{StatusCode: http.StatusBadRequest, Payload: `{"errors":[{"message":"Invalid variables: count"}]}`}, false},
		{"cursor only in data", &APIError{Code: 88, Raw: `{"errors":[{"message":"Invalid request","code":88}],"data":{"entries":[{"cursorType":"Bottom","value":"cursor-1"}]}}`}, false},
		{"non 400 http", &HTTPError{StatusCode: http.StatusInternalServerError, Payload: "invalid cursor"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isInvalidCursorError(tc.err); got != tc.want {
				t.Fatalf("isInvalidCursorError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestFetchUserPageInvalidVariablesKeepsCursor(t *testing.T) {
	req := &fakeRequester{errs: []error{&HTTPError{StatusCode: http.StatusBadRequest, Payload: "Invalid variables: count"}}}
	_, err := FetchUserPage(context.Background(), req, ListMembersPath, "data.list.members_timeline.timeline.instructions", map[string]any{"listId": "l1"}, "saved")
	if err == nil || IsInvalidTimelineCursor(err) {
		t.Fatalf("err = %v, want plain request error", err)
	}
}

func TestHeadCeilingKeepsStrictestLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures []string
		stopID   string
		head     string
		want     string
	}{
		{"no failure", nil, "", "300", "300"},
		{"numeric failure", []string{"299"}, "", "300", "298"},
		{"older failure wins", []string{"299", "250"}, "", "300", "249"},
		{"failure at or below stop ignored", []string{"200"}, "200", "300", "300"},
		{"unknown id without stop blocks advance", []string{"", "299"}, "", "300", ""},
		{"unknown id with stop caps at stop", []string{""}, "280", "300", "280"},
		{"head already below ceiling", []string{"299"}, "", "250", "250"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := headCeiling{}
			for _, id := range tc.failures {
				c.parseFailed(id, tc.stopID)
			}
			if got := c.cap(tc.head); got != tc.want {
				t.Fatalf("cap(%q) = %q, want %q", tc.head, got, tc.want)
			}
		})
	}
}
