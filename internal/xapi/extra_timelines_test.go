package xapi

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

type stubRequester func(ctx context.Context, path string, values url.Values) ([]byte, error)

func (f stubRequester) GraphQL(ctx context.Context, path string, values url.Values) ([]byte, error) {
	return f(ctx, path, values)
}

func TestWalkBookmarksSearchLikesAndThread(t *testing.T) {
	ctx := context.Background()

	// Bookmarks
	bmReq := stubRequester(func(_ context.Context, path string, _ url.Values) ([]byte, error) {
		if !strings.Contains(path, "Bookmarks") {
			t.Fatalf("unexpected path %s", path)
		}
		return []byte(`{"data":{"bookmark_timeline_v2":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[
			{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"501","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"Bookmarked post","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}}
		]}]}}}}`), nil
	})
	var bmTweets []parser.TweetData
	if err := WalkBookmarks(ctx, bmReq, "all", TweetTimelineOptions{StopID: "999"}, func(p TweetTimelinePage) error {
		bmTweets = append(bmTweets, p.Tweets...)
		return nil
	}); err != nil || len(bmTweets) != 1 || bmTweets[0].ID != "501" {
		t.Fatalf("WalkBookmarks failed: %+v err=%v", bmTweets, err)
	}

	// SearchTimeline
	searchReq := stubRequester(func(_ context.Context, path string, values url.Values) ([]byte, error) {
		if !strings.Contains(path, "SearchTimeline") || !strings.Contains(values.Get("variables"), "#golang") {
			t.Fatalf("unexpected search request: %s %s", path, values.Get("variables"))
		}
		return []byte(`{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[
			{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"601","core":{"user_results":{"result":{"rest_id":"u2","core":{"name":"Bob","screen_name":"bob"}}}},"legacy":{"full_text":"Love #golang","created_at":"Tue Nov 10 13:00:00 +0000 2026"}}}}}}
		]}]}}}}}`), nil
	})
	var searchTweets []parser.TweetData
	if err := WalkSearchTimeline(ctx, searchReq, "#golang", "Latest", TweetTimelineOptions{}, func(p TweetTimelinePage) error {
		searchTweets = append(searchTweets, p.Tweets...)
		return nil
	}); err != nil || len(searchTweets) != 1 || searchTweets[0].ID != "601" {
		t.Fatalf("WalkSearchTimeline failed: %+v err=%v", searchTweets, err)
	}

	if err := WalkSearchTimeline(ctx, searchReq, "#golang", "Top", TweetTimelineOptions{StopID: "999"}, func(p TweetTimelinePage) error {
		if len(p.Tweets) != 1 {
			t.Fatal("Top search stopped at an older tweet")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// TweetDetail thread (author self-reply filter vs includeReplies)
	threadReq := stubRequester(func(_ context.Context, path string, _ url.Values) ([]byte, error) {
		if !strings.Contains(path, "TweetDetail") {
			t.Fatalf("unexpected path %s", path)
		}
		return []byte(`{"data":{"threaded_conversation_with_injections_v2":{"instructions":[{"__typename":"TimelineAddEntries","entries":[
			{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"701","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"Thread 1/2","conversation_id_str":"701","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}},
			{"content":{"__typename":"TimelineTimelineModule","items":[
				{"item":{"itemContent":{"tweet_results":{"result":{"rest_id":"702","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"Thread 2/2","conversation_id_str":"701","in_reply_to_status_id_str":"701","created_at":"Tue Nov 10 12:01:00 +0000 2026"}}}}}},
				{"item":{"itemContent":{"tweet_results":{"result":{"rest_id":"703","core":{"user_results":{"result":{"rest_id":"u2","core":{"name":"Bob","screen_name":"bob"}}}},"legacy":{"full_text":"Nice!","conversation_id_str":"701","in_reply_to_status_id_str":"701","created_at":"Tue Nov 10 12:02:00 +0000 2026"}}}}}}
			]}}
		]}]}}}`), nil
	})
	if got, err := FetchTweetThread(ctx, threadReq, "999", false, parser.ParseOptions{}); err == nil || len(got) != 0 {
		t.Fatalf("missing focal tweet: %v %v", got, err)
	}
	for _, failure := range []error{errors.New("page two unavailable"), nil} {
		calls := 0
		paged := stubRequester(func(ctx context.Context, path string, values url.Values) ([]byte, error) {
			calls++
			if calls > 1 {
				return []byte("{}"), failure
			}
			raw, _ := threadReq(ctx, path, values)
			return []byte(strings.Replace(string(raw), `"entries":[`, `"entries":[{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"next"}},`, 1)), nil
		})
		if got, err := FetchTweetThread(ctx, paged, "701", false, parser.ParseOptions{}); err == nil || len(got) > 0 || calls != 2 || failure != nil && !errors.Is(err, failure) {
			t.Fatalf("page error: %v %v", got, err)
		}
	}
	authorOnly, err := FetchTweetThread(ctx, threadReq, "701", false, parser.ParseOptions{})
	if err != nil || len(authorOnly) != 2 || authorOnly[0].ID != "701" || authorOnly[1].ID != "702" {
		t.Fatalf("author-only thread failed: %+v err=%v", authorOnly, err)
	}
	withReplies, err := FetchTweetThread(ctx, threadReq, "701", true, parser.ParseOptions{})
	if err != nil || len(withReplies) != 3 {
		t.Fatalf("withReplies thread failed: %+v err=%v", withReplies, err)
	}
}

func TestGenericTimelineLimitPreservesCursor(t *testing.T) {
	req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
		return []byte(`{"instructions":[{"__typename":"TimelineAddEntries","entries":[{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"next"}}]}]}`), nil
	})
	var saved TweetTimelinePage
	err := walkGenericTweetTimeline(t.Context(), req, BookmarksPath, BookmarksValues, []string{"instructions"}, TweetTimelineOptions{}, 1, func(p TweetTimelinePage) error { saved = p; return nil })
	if !errors.Is(err, ErrTimelinePageLimit) || saved.Complete || saved.Cursor != "next" {
		t.Fatalf("limit: %+v %v", saved, err)
	}
}

func TestGenericTimelinePausesResumablyOnConsecutiveUnavailablePages(t *testing.T) {
	calls := 0
	req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
		calls++
		if calls <= MaxConsecutiveEmptyPages {
			return []byte(`{"instructions":[{"__typename":"TimelineAddEntries","entries":[` +
				`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"__typename":"TweetUnavailable"}}}}},` +
				`{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"next-` + string(rune('0'+calls)) + `"}}` +
				`]}]}`), nil
		}
		return []byte(`{"instructions":[{"__typename":"TimelineAddEntries","entries":[` +
			`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"501","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"after pause","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}}` +
			`]}]}`), nil
	})
	var last TweetTimelinePage
	save := func(p TweetTimelinePage) error {
		last = p
		return nil
	}
	err := walkGenericTweetTimeline(t.Context(), req, BookmarksPath, BookmarksValues, []string{"instructions"}, TweetTimelineOptions{}, 10, save)
	if err == nil || calls != MaxConsecutiveEmptyPages || last.Complete || last.Cursor != "next-3" {
		t.Fatalf("expected resumable pause: calls=%d last=%+v err=%v", calls, last, err)
	}
	if err := walkGenericTweetTimeline(t.Context(), req, BookmarksPath, BookmarksValues, []string{"instructions"}, TweetTimelineOptions{Cursor: last.Cursor}, 10, save); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if !last.Complete || len(last.Tweets) != 1 || last.Tweets[0].ID != "501" {
		t.Fatalf("resumed walk lost older tweet: %+v", last)
	}
}

func TestGenericTimelineAllParseFailedNotBypassedByStopID(t *testing.T) {
	brokenNew := `{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"120"}}}}}`
	validOld := func(id string) string {
		return `{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"` + id + `","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"old","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}}`
	}
	for _, tc := range []struct {
		name    string
		entries string
	}{
		{name: "exact StopID", entries: brokenNew + `,` + validOld("100")},
		{name: "deleted StopID", entries: brokenNew + `,` + validOld("90")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
				return []byte(`{"instructions":[{"__typename":"TimelineAddEntries","entries":[` + tc.entries + `]}]}`), nil
			})
			saved := false
			err := walkGenericTweetTimeline(t.Context(), req, SearchTimelinePath, func(c string) url.Values { return SearchTimelineValues("q", "Latest", c) }, []string{"instructions"}, TweetTimelineOptions{StopID: "100"}, 10, func(TweetTimelinePage) error {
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

func TestFetchTweetThreadStopsOnConsecutiveEmptyPages(t *testing.T) {
	calls := 0
	req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
		calls++
		if calls == 1 {
			return []byte(`{"data":{"threaded_conversation_with_injections_v2":{"instructions":[{"__typename":"TimelineAddEntries","entries":[` +
				`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"701","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"focal","conversation_id_str":"701","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}},` +
				`{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"cur-1"}}` +
				`]}]}}}`), nil
		}
		return []byte(`{"data":{"threaded_conversation_with_injections_v2":{"instructions":[{"__typename":"TimelineAddEntries","entries":[` +
			`{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"cur-` + string(rune('0'+calls)) + `"}}` +
			`]}]}}}`), nil
	})
	tweets, err := FetchTweetThread(context.Background(), req, "701", true, parser.ParseOptions{})
	if err != nil {
		t.Fatalf("FetchTweetThread: %v", err)
	}
	if calls != 1+MaxConsecutiveEmptyPages || len(tweets) != 1 || tweets[0].ID != "701" {
		t.Fatalf("calls=%d tweets=%+v, want %d calls and focal tweet 701", calls, tweets, 1+MaxConsecutiveEmptyPages)
	}
}

func TestWalkersSeedResumedCursorInSeenCursors(t *testing.T) {
	t.Run("WalkUserMediaPages", func(t *testing.T) {
		req := newMediaTimelineRequester([]string{
			mediaPage([]string{"300"}, "c2"),
			mediaPage([]string{"200"}, "c1"),
			mediaPage([]string{"100"}, ""),
		}, nil)
		var last UserMediaTimelinePage
		_, err := WalkUserMediaPages(context.Background(), req, User{ID: "u1", ScreenName: "u"}, UserMediaTimelineOptions{Cursor: "c1"}, func(p UserMediaTimelinePage) error {
			last = p
			return nil
		})
		if err != nil || len(req.photoCursors) != 2 || !last.Complete {
			t.Fatalf("WalkUserMediaPages did not stop on bounce-back cursor: photo calls=%d last=%+v err=%v", len(req.photoCursors), last, err)
		}
	})

	t.Run("WalkUserTweets", func(t *testing.T) {
		req := &fakeRequester{pages: []string{
			fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[` + fullTweetEntry("300", "42") + `,{"content":{"__typename":"TimelineTimelineCursor","cursor_type":"Bottom","value":"c2"}}]}]`),
			fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[` + fullTweetEntry("200", "42") + `,{"content":{"__typename":"TimelineTimelineCursor","cursor_type":"Bottom","value":"c1"}}]}]`),
			fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[` + fullTweetEntry("100", "42") + `]}]`),
		}}
		var last TweetTimelinePage
		err := WalkUserTweets(context.Background(), req, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{Cursor: "c1"}, func(p TweetTimelinePage) error {
			last = p
			return nil
		})
		if err != nil || req.calls != 2 || !last.Complete {
			t.Fatalf("WalkUserTweets did not stop on bounce-back cursor: calls=%d last=%+v err=%v", req.calls, last, err)
		}
	})

	t.Run("walkGenericTweetTimeline", func(t *testing.T) {
		calls := 0
		req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
			calls++
			next := "c2"
			id := "300"
			if calls == 2 {
				next = "c1"
				id = "200"
			}
			return []byte(`{"instructions":[{"__typename":"TimelineAddEntries","entries":[` +
				`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"` + id + `","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"hi","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}},` +
				`{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"` + next + `"}}` +
				`]}]}`), nil
		})
		var last TweetTimelinePage
		err := walkGenericTweetTimeline(context.Background(), req, BookmarksPath, BookmarksValues, []string{"instructions"}, TweetTimelineOptions{Cursor: "c1"}, 10, func(p TweetTimelinePage) error {
			last = p
			return nil
		})
		if err != nil || calls != 2 || !last.Complete {
			t.Fatalf("walkGenericTweetTimeline did not stop on bounce-back cursor: calls=%d last=%+v err=%v", calls, last, err)
		}
	})
}

func TestGenericTimelineStopsOnPinnedOrDuplicateTailWithMutatingCursor(t *testing.T) {
	tweetEntry := func(id string) string {
		return `{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"` + id + `","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"hi","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}}`
	}

	t.Run("pinned only tail", func(t *testing.T) {
		calls := 0
		req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
			calls++
			entries := `{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"cur-` + string(rune('0'+calls)) + `"}}`
			if calls == 1 {
				entries = tweetEntry("501") + `,` + entries
			}
			return []byte(`{"instructions":[` +
				`{"__typename":"TimelinePinEntry","entry":` + tweetEntry("500") + `},` +
				`{"__typename":"TimelineAddEntries","entries":[` + entries + `]}` +
				`]}`), nil
		})
		var got []parser.TweetData
		var last TweetTimelinePage
		err := walkGenericTweetTimeline(t.Context(), req, BookmarksPath, BookmarksValues, []string{"instructions"}, TweetTimelineOptions{}, 20, func(p TweetTimelinePage) error {
			last = p
			got = append(got, p.Tweets...)
			return nil
		})
		if err != nil || !last.Complete || calls != 1+MaxConsecutiveEmptyPages || len(got) != 2 {
			t.Fatalf("calls=%d last=%+v tweets=%+v err=%v, want %d calls, Complete=true, 2 tweets", calls, last, got, err, 1+MaxConsecutiveEmptyPages)
		}
	})

	t.Run("duplicate non-pinned tail", func(t *testing.T) {
		calls := 0
		req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
			calls++
			return []byte(`{"instructions":[{"__typename":"TimelineAddEntries","entries":[` +
				tweetEntry("501") + `,` +
				`{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"cur-` + string(rune('0'+calls)) + `"}}` +
				`]}]}`), nil
		})
		var got []parser.TweetData
		var last TweetTimelinePage
		err := walkGenericTweetTimeline(t.Context(), req, BookmarksPath, BookmarksValues, []string{"instructions"}, TweetTimelineOptions{}, 20, func(p TweetTimelinePage) error {
			last = p
			got = append(got, p.Tweets...)
			return nil
		})
		if err != nil || !last.Complete || calls != 1+MaxConsecutiveEmptyPages || len(got) != 1 {
			t.Fatalf("calls=%d last=%+v tweets=%+v err=%v, want %d calls, Complete=true, 1 tweet", calls, last, got, err, 1+MaxConsecutiveEmptyPages)
		}
	})
}

func TestFetchTweetThreadStopsOnDuplicateOnlyPagesWithMutatingCursor(t *testing.T) {
	calls := 0
	req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
		calls++
		return []byte(`{"data":{"threaded_conversation_with_injections_v2":{"instructions":[{"__typename":"TimelineAddEntries","entries":[` +
			`{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"701","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"focal","conversation_id_str":"701","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}},` +
			`{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"cur-` + string(rune('0'+calls)) + `"}}` +
			`]}]}}}`), nil
	})
	tweets, err := FetchTweetThread(context.Background(), req, "701", true, parser.ParseOptions{})
	if err != nil {
		t.Fatalf("FetchTweetThread: %v", err)
	}
	if calls != 1+MaxConsecutiveEmptyPages || len(tweets) != 1 || tweets[0].ID != "701" {
		t.Fatalf("calls=%d tweets=%+v, want %d calls and focal tweet 701", calls, tweets, 1+MaxConsecutiveEmptyPages)
	}
}
