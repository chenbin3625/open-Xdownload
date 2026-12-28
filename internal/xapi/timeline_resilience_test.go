package xapi

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestFullTimelineItemsToleratesUnknownInstructionsAndEntries(t *testing.T) {
	payload := fullTweetPage(`[
		{"__typename":"TimelineShowAlert","alertType":"NewTweets"},
		{"__typename":"TimelineFutureExperimentalInstruction"},
		{"__typename":"TimelineAddEntries","entries":[
			{"content":{"__typename":"TimelineTimelinePrompt","header":"Try Grok"}},
			` + fullTweetEntry("205", "42") + `,
			{"content":{"__typename":"TimelineTimelineCursor","cursor_type":"Bottom","value":"next-cur"}}
		]}
	]`)
	items, next, err := FullTimelineItems([]byte(payload))
	if err != nil {
		t.Fatalf("FullTimelineItems should tolerate unknown instructions/entries: %v", err)
	}
	if next != "next-cur" || len(items) != 1 || TweetResultID(items[0].Result) != "205" {
		t.Fatalf("items=%+v next=%q", items, next)
	}

	// Completely unrecognized instruction set must still fail.
	broken := fullTweetPage(`[{"__typename":"TimelineCompletelyUnknown"}]`)
	if _, _, err := FullTimelineItems([]byte(broken)); err == nil {
		t.Fatal("expected error when no instruction is recognized")
	}
}

func TestWalkUserTweetsSkipsSinglePoisonPillAndFailsWhenAllBroken(t *testing.T) {
	t.Run("skips single malformed tweet and continues", func(t *testing.T) {
		brokenEntry := `{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"999"}}}}}`
		payload := fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[` +
			brokenEntry + `,` + fullTweetEntry("205", "42") +
			`]}]`)
		requester := &fakeRequester{pages: []string{payload}}
		var got []parser.TweetData
		err := WalkUserTweets(context.Background(), requester, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{}, func(page TweetTimelinePage) error {
			got = append(got, page.Tweets...)
			return nil
		})
		if err != nil {
			t.Fatalf("WalkUserTweets aborted on single malformed tweet: %v", err)
		}
		if len(got) != 1 || got[0].ID != "205" {
			t.Fatalf("tweets = %+v, want [205]", got)
		}
	})

	t.Run("fails when every tweet fails to parse without advancing progress", func(t *testing.T) {
		brokenEntry := `{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"999"}}}}}`
		payload := fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[` + brokenEntry + `]}]`)
		requester := &fakeRequester{pages: []string{payload}}
		saved := false
		err := WalkUserTweets(context.Background(), requester, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{}, func(page TweetTimelinePage) error {
			saved = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "全部解析失败") {
			t.Fatalf("err = %v, want all-failed parse error", err)
		}
		if saved {
			t.Fatal("save callback must not run when all tweets failed to parse")
		}
	})
}

func TestWalkUserMediaPagesPageZeroDeletedStopIDAndUntaggedPinned(t *testing.T) {
	makeEntry := func(id string) string {
		return fmt.Sprintf(`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":%q,"core":{"user_results":{"result":{"rest_id":"u1","legacy":{"screen_name":"alice","name":"Alice"}}}},"legacy":{"id_str":%q,"full_text":"hi","extended_entities":{"media":[{"id_str":"m%s","type":"photo","media_url_https":"https://pbs.twimg.com/media/%s.jpg"}]}}}}}}}`, id, id, id, id)
	}
	makePage := func(entries []string, next string) string {
		all := append([]string(nil), entries...)
		if next != "" {
			all = append(all, fmt.Sprintf(`{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":%q}}`, next))
		}
		return fmt.Sprintf(`{"data":{"user_result_by_screen_name":{"result":{"profile_user_photo_timeline":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[%s]}]}}}}}}`, strings.Join(all, ","))
	}

	t.Run("stops on page 0 when StopID was deleted", func(t *testing.T) {
		req := newMediaTimelineRequester([]string{
			makePage([]string{makeEntry("120"), makeEntry("90"), makeEntry("80")}, "cursor-page-2"),
			makePage([]string{makeEntry("70")}, ""),
		}, nil)
		tweets, stats, err := GetUserTimelineWithStats(context.Background(), req, User{ID: "u1", ScreenName: "alice"}, parser.ParseOptions{StopAtTweetID: "100"})
		if err != nil {
			t.Fatalf("GetUserTimelineWithStats: %v", err)
		}
		if len(req.photoCursors) != 1 || len(req.videoCursors) != 1 || stats.Requests != 2 || stats.Pages != 2 {
			t.Fatalf("expected early stop on photo page 0 without fetching page 1, photo requests=%d video requests=%d stats=%+v", len(req.photoCursors), len(req.videoCursors), stats)
		}
		if len(tweets) != 1 || tweets[0].ID != "120" {
			t.Fatalf("tweets = %+v, want only [120]", tweets)
		}
	})

	t.Run("continues to page 1 when untagged pinned old tweet precedes newer tweets", func(t *testing.T) {
		req := newMediaTimelineRequester([]string{
			makePage([]string{makeEntry("50"), makeEntry("200"), makeEntry("150")}, "cursor-page-2"),
			makePage([]string{makeEntry("120"), makeEntry("90")}, ""),
		}, nil)
		tweets, stats, err := GetUserTimelineWithStats(context.Background(), req, User{ID: "u1", ScreenName: "alice"}, parser.ParseOptions{StopAtTweetID: "100"})
		if err != nil {
			t.Fatalf("GetUserTimelineWithStats: %v", err)
		}
		if len(req.photoCursors) != 2 || len(req.videoCursors) != 1 || stats.Requests != 3 || stats.Pages != 3 {
			t.Fatalf("expected 2 photo pages and 1 empty video page, photo=%d video=%d stats=%+v", len(req.photoCursors), len(req.videoCursors), stats)
		}
		if len(tweets) < 3 {
			t.Fatalf("tweets = %+v, want newer tweets 200, 150, 120 kept", tweets)
		}
		gotIDs := map[string]bool{}
		for _, tw := range tweets {
			gotIDs[tw.ID] = true
		}
		for _, wantID := range []string{"200", "150", "120"} {
			if !gotIDs[wantID] {
				t.Fatalf("missing newer tweet %s in %+v", wantID, tweets)
			}
		}
	})
}

func TestWalkUserTweetsDoesNotTruncateOnFilteredPages(t *testing.T) {
	pages := make([]string, 0, MaxConsecutiveEmptyPages+2)
	for i := 0; i < MaxConsecutiveEmptyPages+1; i++ {
		pages = append(pages, fullTweetPage(fmt.Sprintf(`[{"__typename":"TimelineAddEntries","entries":[%s,{"content":{"__typename":"TimelineTimelineCursor","cursor_type":"Bottom","value":"cur-%d"}}]}]`,
			fullTweetEntry(fmt.Sprintf("%d", 500-i), "other-user"), i+1)))
	}
	pages = append(pages, fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[`+fullTweetEntry("101", "42")+`]}]`))

	req := &fakeRequester{pages: pages}
	var got []parser.TweetData
	var last TweetTimelinePage
	err := WalkUserTweets(context.Background(), req, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{}, func(p TweetTimelinePage) error {
		last = p
		got = append(got, p.Tweets...)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkUserTweets unexpectedly failed: %v", err)
	}
	if req.calls != len(pages) || !last.Complete || len(got) != 1 || got[0].ID != "101" {
		t.Fatalf("filtered pages truncated timeline: calls=%d last=%+v tweets=%+v", req.calls, last, got)
	}
}

func TestWalkUserTweetsPausesResumablyOnConsecutiveUnavailablePages(t *testing.T) {
	unavailableEntry := `{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"__typename":"TweetUnavailable"}}}}}`
	pages := make([]string, 0, MaxConsecutiveEmptyPages+1)
	for i := 0; i < MaxConsecutiveEmptyPages; i++ {
		pages = append(pages, fullTweetPage(fmt.Sprintf(`[{"__typename":"TimelineAddEntries","entries":[%s,{"content":{"__typename":"TimelineTimelineCursor","cursor_type":"Bottom","value":"next-%d"}}]}]`, unavailableEntry, i+1)))
	}
	pages = append(pages, fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[`+fullTweetEntry("77", "42")+`]}]`))

	req := &fakeRequester{pages: pages}
	var last TweetTimelinePage
	save := func(p TweetTimelinePage) error {
		last = p
		return nil
	}
	err := WalkUserTweets(context.Background(), req, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{}, save)
	wantCursor := fmt.Sprintf("next-%d", MaxConsecutiveEmptyPages)
	if err == nil || req.calls != MaxConsecutiveEmptyPages || last.Complete || last.Cursor != wantCursor {
		t.Fatalf("expected resumable pause: calls=%d last=%+v err=%v", req.calls, last, err)
	}

	if err := WalkUserTweets(context.Background(), req, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{Cursor: last.Cursor}, save); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if !last.Complete || len(last.Tweets) != 1 || last.Tweets[0].ID != "77" {
		t.Fatalf("resumed walk lost older tweet: %+v", last)
	}
}

func TestWalkUserTweetsAllParseFailedNotBypassedByStopID(t *testing.T) {
	brokenNew := `{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"120"}}}}}`
	for _, tc := range []struct {
		name    string
		entries string
	}{
		{
			name:    "exact StopID owner tweet",
			entries: brokenNew + `,` + fullTweetEntry("100", "42"),
		},
		{
			name:    "deleted StopID with older owner and other-author tweets",
			entries: brokenNew + `,` + fullTweetEntry("90", "other") + `,` + fullTweetEntry("80", "42"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[` + tc.entries + `]}]`)
			req := &fakeRequester{pages: []string{payload}}
			saved := false
			err := WalkUserTweets(context.Background(), req, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{StopID: "100"}, func(TweetTimelinePage) error {
				saved = true
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "全部解析失败") {
				t.Fatalf("err = %v, want all-parse-failed error", err)
			}
			if saved {
				t.Fatal("save callback must not run when all new tweets failed to parse")
			}
		})
	}
}

func TestWalkUserMediaPagesAllParseFailedNotBypassedByDeletedStopID(t *testing.T) {
	brokenNew := `{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"120"}}}}}`
	validMedia := func(id string) string {
		return fmt.Sprintf(`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":%q,"legacy":{"id_str":%q,"full_text":"hi","extended_entities":{"media":[{"id_str":"m%s","type":"photo","media_url_https":"https://pbs.twimg.com/media/%s.jpg"}]}}}}}}}`, id, id, id, id)
	}
	validText := func(id string) string {
		return fmt.Sprintf(`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":%q,"legacy":{"id_str":%q,"full_text":"old text"}}}}}}`, id, id)
	}
	wrap := func(entries ...string) string {
		return fmt.Sprintf(`{"data":{"user_result_by_screen_name":{"result":{"profile_user_photo_timeline":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[%s]}]}}}}}}`, strings.Join(entries, ","))
	}

	for _, tc := range []struct {
		name    string
		payload string
	}{
		{
			name: "deleted StopID page-0 filtering drops old media and text tweets",
			payload: wrap(
				brokenNew,
				validMedia("90"),
				validText("80"),
				`{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"page-2"}}`,
			),
		},
		{
			name:    "untagged pinned old media tweet precedes malformed new tweet and exact StopID",
			payload: wrap(validMedia("50"), brokenNew, validMedia("100")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &fakeRequester{pages: []string{tc.payload}}
			saved := false
			_, err := WalkUserMediaPages(context.Background(), req, User{ID: "u1", ScreenName: "alice"}, UserMediaTimelineOptions{StopID: "100"}, func(UserMediaTimelinePage) error {
				saved = true
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "全部解析失败") {
				t.Fatalf("err = %v, want all-parse-failed error", err)
			}
			if saved {
				t.Fatal("save callback must not run when all new tweets failed to parse")
			}
		})
	}
}
