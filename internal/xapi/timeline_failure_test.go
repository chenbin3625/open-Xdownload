package xapi

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestMediaTimelinePausesAfterConsecutiveUnavailablePages(t *testing.T) {
	var photoPages []string
	for i := 0; i < MaxConsecutiveEmptyPages; i++ {
		result := `{"__typename":"TweetUnavailable"}`
		if i == 1 {
			result = `{"rest_id":"99","legacy":{"full_text":"RT","retweeted_status_results":{"result":{"__typename":"TweetTombstone","rest_id":"88"}}}}`
		}
		photoPages = append(photoPages, fmt.Sprintf(`{"data":{"user_result_by_screen_name":{"result":{"profile_user_photo_timeline":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[
			{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":%s}}}},
			{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"next-%d"}}
		]}]}}}}}}`, result, i+1))
	}
	photoPages = append(photoPages, mediaPage([]string{"77"}, ""))
	req := newMediaTimelineRequester(photoPages, nil)
	user := User{ID: "u1", ScreenName: "owner"}
	opts := UserMediaTimelineOptions{Parse: parser.ParseOptions{IncludeNestedTweets: true}}
	var last UserMediaTimelinePage
	save := func(page UserMediaTimelinePage) error {
		last = page
		return nil
	}
	_, err := WalkUserMediaPages(t.Context(), req, user, opts, save)
	wantCursor := fmt.Sprintf("next-%d", MaxConsecutiveEmptyPages)
	if err == nil || len(req.photoCursors) != MaxConsecutiveEmptyPages || len(req.videoCursors) != 1 || last.Complete || !strings.Contains(last.Cursor, `"`+wantCursor+`"`) {
		t.Fatalf("expected resumable pause, photo requests=%d video requests=%d last=%+v err=%v", len(req.photoCursors), len(req.videoCursors), last, err)
	}
	opts.Cursor = last.Cursor
	if _, err := WalkUserMediaPages(t.Context(), req, user, opts, save); err != nil || !last.Complete || len(last.Tweets) != 1 || last.Tweets[0].ID != "77" {
		t.Fatalf("resume lost older media: %+v err=%v", last, err)
	}
	if len(req.photoCursors) != MaxConsecutiveEmptyPages+1 || req.photoCursors[len(req.photoCursors)-1] != wantCursor {
		t.Fatalf("resumed photo cursors = %q, want final %q", req.photoCursors, wantCursor)
	}
}

func TestUserMediaTimelineParseFailureAccounting(t *testing.T) {
	for _, tc := range []struct {
		name       string
		results    []string
		stopID     string
		wantError  bool
		skippedIDs []string
	}{
		{
			name:       "all malformed with IDs",
			results:    []string{`{"rest_id":"300"}`, `{"rest_id":"299"}`},
			wantError:  true,
			skippedIDs: []string{"300", "299"},
		},
		{
			name:       "all malformed without IDs",
			results:    []string{`{"__typename":"Tweet"}`, `{"__typename":"Tweet"}`},
			wantError:  true,
			skippedIDs: []string{"", ""},
		},
		{
			name:       "duplicate malformed tweet counts once",
			results:    []string{`{"rest_id":"300"}`, `{"rest_id":"300"}`},
			wantError:  true,
			skippedIDs: []string{"300"},
		},
		{
			name:       "incremental boundary is not a successful parse",
			results:    []string{`{"rest_id":"300"}`, `{"rest_id":"200","legacy":{"full_text":"already archived"}}`},
			stopID:     "200",
			wantError:  true,
			skippedIDs: []string{"300"},
		},
		{
			name:       "valid text without media is not a parse failure",
			results:    []string{`{"rest_id":"300"}`, `{"rest_id":"299","legacy":{"full_text":"text"}}`},
			skippedIDs: []string{"300"},
		},
		{
			name:    "only unavailable tweet is tolerated",
			results: []string{`{"rest_id":"299","__typename":"TweetUnavailable"}`},
		},
		{
			name:       "unavailable tweet does not mask all malformed candidates",
			results:    []string{`{"rest_id":"300"}`, `{"rest_id":"299","__typename":"TweetUnavailable"}`},
			wantError:  true,
			skippedIDs: []string{"300"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := make([]string, 0, len(tc.results))
			for _, result := range tc.results {
				entries = append(entries, fmt.Sprintf(`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":%s}}}}`, result))
			}
			payload := fmt.Sprintf(`{"data":{"user_result_by_screen_name":{"result":{"profile_user_photo_timeline":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[%s]}]}}}}}}`, strings.Join(entries, ","))
			requester := newMediaTimelineRequester([]string{payload}, nil)

			tweets, stats, err := GetUserTimelineWithStats(context.Background(), requester,
				User{ID: "u1", ScreenName: "owner"}, parser.ParseOptions{StopAtTweetID: tc.stopID})

			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "全部解析失败") {
					t.Fatalf("all malformed candidates must fail, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("valid non-media or unavailable tweet must be tolerated: %v", err)
			}
			if len(tweets) != 0 {
				t.Fatalf("unexpected media tweets: %+v", tweets)
			}
			if stats.SkippedTweets != len(tc.skippedIDs) || !reflect.DeepEqual(stats.SkippedTweetIDs, tc.skippedIDs) {
				t.Errorf("incorrect skipped tweet accounting: %+v, want IDs %v", stats, tc.skippedIDs)
			}
			wantRequests := 2
			if tc.wantError {
				wantRequests = 1
			}
			if stats.Requests != wantRequests || stats.Pages != wantRequests || len(requester.photoCursors) != 1 {
				t.Errorf("unexpected pagination: stats=%+v photo requests=%d video requests=%d", stats, len(requester.photoCursors), len(requester.videoCursors))
			}
		})
	}
}
