package xapi

import (
	"bytes"
	"context"
	"log"
	"net/url"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestGraphQLQueryIDsRotatedValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{"Likes", GraphQLQueryIDs.Likes, "T3d9dQSqYsXq277yhUgNJQ"},
		{"Bookmarks", GraphQLQueryIDs.Bookmarks, "-o3LMml9J5Q8INq3-2dxlw"},
		{"BookmarkFolderTimeline", GraphQLQueryIDs.BookmarkFolderTimeline, "IBPR7BliC4dF-i_sAv8c8A"},
		{"SearchTimeline", GraphQLQueryIDs.SearchTimeline, "sWZ1gDRWJeyq091NSuyu8A"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s queryId = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
	if !strings.Contains(LikesPath, GraphQLQueryIDs.Likes) || !strings.Contains(BookmarksPath, GraphQLQueryIDs.Bookmarks) ||
		!strings.Contains(BookmarkFolderPath, GraphQLQueryIDs.BookmarkFolderTimeline) || !strings.Contains(SearchTimelinePath, GraphQLQueryIDs.SearchTimeline) {
		t.Fatal("GraphQL paths were not built from the updated queryIds")
	}
}

func TestGenericTimelineSupportsTypeInstructionsAndNestedModules(t *testing.T) {
	tweet := func(id string) string {
		return `{"rest_id":"` + id + `","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"post ` + id + `","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}`
	}
	payload := []byte(`{"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[
		{"type":"TimelineClearCache"},
		{"type":"TimelineAddEntries","entries":[
			{"entryId":"tweet-1","content":{"entryType":"TimelineTimelineItem","itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":` + tweet("801") + `}}}},
			{"entryId":"module-1","content":{"type":"TimelineTimelineModule","items":[
				{"item":{"item":{"content":{"__typename":"TimelineTweet","tweet_results":{"result":` + tweet("802") + `}}}}},
				{"item":{"item":{"itemContent":{"tweet_results":{"result":` + tweet("803") + `}}}}}
			]}},
			{"entryId":"cursor-bottom-1","content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"next-cursor"}}
		]},
		{"type":"TimelineTerminateTimeline"}
	]}}}}}`)
	tweets, next, err := extractGenericTimelineTweets(payload, "data.user.result.timeline_v2.timeline.instructions")
	if err != nil {
		t.Fatalf("extractGenericTimelineTweets: %v", err)
	}
	if next != "next-cursor" {
		t.Fatalf("next = %q, want next-cursor", next)
	}
	var ids []string
	for _, item := range tweets {
		ids = append(ids, TweetResultID(item))
	}
	want := []string{"801", "802", "803"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("tweet IDs = %v, want %v", ids, want)
	}
}

func TestFullTimelineItemsSupportsTypeInstructionsAndNestedModules(t *testing.T) {
	payload := []byte(`{"data":{"user_result_by_screen_name":{"result":{"profile_with_replies_timeline_v2":{"timeline":{"instructions":[
		{"type":"TimelineClearCache"},
		{"type":"TimelineAddEntries","entries":[
			{"content":{"entryType":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"901"}}}}},
			{"content":{"type":"TimelineTimelineModule","items":[
				{"item":{"item":{"content":{"tweet_results":{"result":{"rest_id":"902"}}}}}}
			]}},
			{"content":{"type":"TimelineTimelineCursor","cursorType":"Bottom","value":"full-next"}}
		]},
		{"type":"TimelineTerminateTimeline"}
	]}}}}}}`)
	items, next, err := FullTimelineItems(payload)
	if err != nil {
		t.Fatalf("FullTimelineItems: %v", err)
	}
	if next != "full-next" {
		t.Fatalf("next = %q, want full-next", next)
	}
	if len(items) != 2 || TweetResultID(items[0].Result) != "901" || TweetResultID(items[1].Result) != "902" {
		t.Fatalf("items = %+v", items)
	}
}

func TestFetchTweetThreadSupportsTypeInstructions(t *testing.T) {
	req := stubRequester(func(_ context.Context, _ string, _ url.Values) ([]byte, error) {
		return []byte(`{"data":{"threaded_conversation_with_injections_v2":{"instructions":[
			{"type":"TimelineClearCache"},
			{"type":"TimelineAddEntries","entries":[
				{"content":{"entryType":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"1001","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"Thread 1/2","conversation_id_str":"1001","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}},
				{"content":{"entryType":"TimelineTimelineModule","items":[
					{"item":{"itemContent":{"tweet_results":{"result":{"rest_id":"1002","core":{"user_results":{"result":{"rest_id":"u1","core":{"name":"Alice","screen_name":"alice"}}}},"legacy":{"full_text":"Thread 2/2","conversation_id_str":"1001","in_reply_to_status_id_str":"1001","created_at":"Tue Nov 10 12:01:00 +0000 2026"}}}}}}
				]}}
			]},
			{"type":"TimelineTerminateTimeline"}
		]}}}`), nil
	})
	got, err := FetchTweetThread(context.Background(), req, "1001", false, parser.ParseOptions{})
	if err != nil || len(got) != 2 || got[0].ID != "1001" || got[1].ID != "1002" {
		t.Fatalf("FetchTweetThread = %+v, err=%v", got, err)
	}
	if maxTweetThreadPages <= 20 {
		t.Fatalf("maxTweetThreadPages = %d, should allow long threads beyond 20 pages", maxTweetThreadPages)
	}
}

func TestTimelineItemsAndFullTimelineV2SupportNestedModulesAndAddToModule(t *testing.T) {
	const path = "data.user.result.timeline_v2.timeline.instructions"
	payload := []byte(`{"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[
		{"type":"TimelineClearCache"},
		{"type":"TimelineAddEntries","entries":[
			{"entryId":"tweet-1","content":{"entryType":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1101"}}}}},
			{"entryId":"module-1","content":{"type":"TimelineTimelineModule","items":[
				{"item":{"item":{"content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1102"}}}}}},
				{"item":{"item":{"itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1103"}}}}}}
			]}},
			{"entryId":"cursor-bottom-1","content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"v2-next"}}
		]},
		{"type":"TimelineAddToModule","moduleItems":[
			{"item":{"item":{"content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1104"}}}}}}
		]},
		{"type":"TimelineAddToModule","module_items":[
			{"item":{"item":{"itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1105"}}}}}}
		]},
		{"type":"TimelinePinEntry","entry":{"content":{"entryType":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1106"}}}}}},
		{"type":"TimelineReplaceEntry","entry":{"content":{"entryType":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1107"}}}}}},
		{"type":"TimelineTerminateTimeline"}
	]}}}}}`)

	want := []string{"1101", "1102", "1103", "1104", "1105", "1106", "1107"}

	rawItems, next, err := TimelineItems(payload, path)
	if err != nil {
		t.Fatalf("TimelineItems: %v", err)
	}
	if next != "v2-next" {
		t.Fatalf("TimelineItems next = %q, want v2-next", next)
	}
	var rawIDs []string
	for _, item := range rawItems {
		rawIDs = append(rawIDs, item.Get("tweet_results.result.rest_id").String())
	}
	if strings.Join(rawIDs, ",") != strings.Join(want, ",") {
		t.Fatalf("TimelineItems IDs = %v, want %v", rawIDs, want)
	}

	fullItems, fullNext, err := FullTimelineItems(payload)
	if err != nil {
		t.Fatalf("FullTimelineItems: %v", err)
	}
	if fullNext != "v2-next" {
		t.Fatalf("FullTimelineItems next = %q, want v2-next", fullNext)
	}
	var fullIDs []string
	for _, item := range fullItems {
		id := TweetResultID(item.Result)
		fullIDs = append(fullIDs, id)
		if (id == "1106") != item.Pinned {
			t.Fatalf("FullTimelineItems item %s pinned = %v, want %v", id, item.Pinned, id == "1106")
		}
	}
	if strings.Join(fullIDs, ",") != strings.Join(want, ",") {
		t.Fatalf("FullTimelineItems IDs = %v, want %v", fullIDs, want)
	}
}

func TestTimelineItemsControlOnlyAndUnknownInstructions(t *testing.T) {
	const path = "data.user.result.timeline_v2.timeline.instructions"

	controlOnly := []byte(`{"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[
		{"type":"TimelineClearCache"},
		{"type":"TimelineTerminateTimeline"}
	]}}}}}`)
	items, next, err := TimelineItems(controlOnly, path)
	if err != nil {
		t.Fatalf("control-only TimelineItems err = %v, want nil", err)
	}
	if len(items) != 0 || next != "" {
		t.Fatalf("control-only TimelineItems = (%d items, next=%q), want empty", len(items), next)
	}

	unknown := []byte(`{"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[
		{"type":"TimelineSomethingNew"}
	]}}}}}`)
	if _, _, err := TimelineItems(unknown, path); err == nil || !strings.Contains(err.Error(), "无法识别 timeline 结构") {
		t.Fatalf("unknown instruction err = %v, want substring %q", err, "无法识别 timeline 结构")
	}
}

func TestFullTimelineItemsProfileWithRepliesCompat(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	payload := []byte(`{"data":{"user_result_by_screen_name":{"result":{"profile_with_replies_timeline_v2":{"timeline":{"instructions":[
		{"type":"TimelineAddToModule","moduleItems":[
			{"item":{"item":{"itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1201"}}}}}},
			{"item":{"item":{"itemContent":{"__typename":"TimelineTweet","tweet_results":{"rest_id":"1298"}}}}}
		]},
		{"type":"TimelineAddEntries","entries":[
			{"content":{"entryType":"TimelineTimelineItem","itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1202"}}}}},
			{"content":{"type":"TimelineTimelineModule","items":[
				{"item":{"item":{"itemContent":{"__typename":"TimelineTweet","tweet_results":{"rest_id":"1299"}}}}},
				{"item":{"item":{"itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":{"rest_id":"1203"}}}}}}
			]}},
			{"content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"pwr-next"}}
		]}
	]}}}}}}`)

	items, next, err := FullTimelineItems(payload)
	if err != nil {
		t.Fatalf("FullTimelineItems: %v", err)
	}
	if next != "pwr-next" {
		t.Fatalf("next = %q, want pwr-next", next)
	}
	var ids []string
	for _, item := range items {
		ids = append(ids, TweetResultID(item.Result))
	}
	want := []string{"1201", "1202", "1203"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("tweet IDs = %v, want %v", ids, want)
	}
	if strings.Contains(logBuf.String(), "缺少推文内容") {
		t.Fatalf("unexpected missing-content log for unavailable tombstones: %s", logBuf.String())
	}

	logBuf.Reset()
	emptyItemPayload := []byte(`{"data":{"user_result_by_screen_name":{"result":{"profile_with_replies_timeline_v2":{"timeline":{"instructions":[
		{"type":"TimelineAddEntries","entries":[
			{"content":{"entryType":"TimelineTimelineItem","content":{"__typename":"TimelineTweet"},"itemContent":{"__typename":"TimelineTweet"}}}
		]}
	]}}}}}}`)
	emptyItems, _, err := FullTimelineItems(emptyItemPayload)
	if err != nil || len(emptyItems) != 0 {
		t.Fatalf("emptyItemPayload = (%v, %v), want empty nil err", emptyItems, err)
	}
	if got := strings.Count(logBuf.String(), "跳过缺少推文内容的全文条目"); got != 1 {
		t.Fatalf("missing-content log count = %d, want 1; log=%s", got, logBuf.String())
	}
}
