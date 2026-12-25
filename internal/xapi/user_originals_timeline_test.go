package xapi

import (
	"context"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func newXWebTweetFixture(id, text string) string {
	return `{"__typename":"Tweet","rest_id":"` + id + `","core":{"user_results":{"result":{"__typename":"User","rest_id":"42","core":{"name":"Author","screen_name":"author"},"avatar":{"image_url":"https://pbs.twimg.com/profile_images/1/a_normal.jpg"},"privacy":{"protected":false}}}},"details":{"full_text":"` + text + `","created_at_ms":1766500000000},"legacy":{"lang":"en","entities":{}},"media_entities2":[]}`
}

func newXWebOriginalsPage(pinnedID, bodyID, cursor string) string {
	entries := `{"entry_id":"tweet-body","content":{"__typename":"TimelineTimelineItem","itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":` + newXWebTweetFixture(bodyID, "body") + `}}}}`
	if cursor != "" {
		entries += `,{"entry_id":"cursor-bottom","content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"` + cursor + `"}}`
	}
	return `{"data":{"user_result_by_screen_name":{"result":{"__typename":"User","profile_user_originals_timeline":{"timeline":{"instructions":[
		{"__typename":"TimelineClearCache"},
		{"__typename":"TimelinePinEntry","entry":{"entry_id":"tweet-pin","content":{"__typename":"TimelineTimelineItem","itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":` + newXWebTweetFixture(pinnedID, "pinned") + `}}}}},
		{"__typename":"TimelineAddEntries","entries":[` + entries + `]},
		{"__typename":"TimelineTerminateTimeline","direction":"TopAndBottom"}
	]}}}}}}`
}

func TestUserTweetsPathUsesNewXWebUserOriginalsTimeline(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_USER_TWEETS_QUERY_ID", "")
	path := UserTweetsPath()
	if path != GraphQLPath(GraphQLQueryIDs.UserOriginalsTimeline, "UserOriginalsTimeline") {
		t.Fatalf("UserTweetsPath = %q, want UserOriginalsTimeline path", path)
	}
	if RequestQueue(path) != "UserTweets" {
		t.Fatalf("RequestQueue(%q) = %q, want UserTweets (daily budget/UI queue)", path, RequestQueue(path))
	}
	if RequestQueue(GraphQLPath("qid", "UserByScreenName")) != "UserByScreenName" {
		t.Fatal("non-aliased operation queue changed")
	}

	t.Setenv("OPEN_XDOWNLOAD_USER_TWEETS_QUERY_ID", "overrideQID123")
	if got := UserTweetsPath(); got != GraphQLPath("overrideQID123", "UserOriginalsTimeline") {
		t.Fatalf("env override path = %q", got)
	}
}

func TestUserOriginalsTimelineValuesContract(t *testing.T) {
	values := UserOriginalsTimelineValues("author", "")
	if values.Get("features") != "" {
		t.Fatal("new x-web UserOriginalsTimeline must not send legacy features param")
	}
	vars := gjson.Parse(values.Get("variables"))
	if vars.Get("screenName").String() != "author" || vars.Get("count").Int() != 100 || vars.Get("sortByMostLiked").Bool() {
		t.Fatalf("unexpected variables: %s", values.Get("variables"))
	}
	if !strings.Contains(values.Get("variables"), `"cursor":null`) {
		t.Fatalf("first page variables = %s, want explicit cursor:null", values.Get("variables"))
	}
	for _, key := range []string{
		"__relay_internal__pv__xclientsfeaturesappviewerisloggedinrelayprovider",
		"__relay_internal__pv__replydownvoteenabledrelayprovider",
		"__relay_internal__pv__xclientsfeaturestweetliveeventpostcontextliveeventpostcontextenabledrelayprovider",
	} {
		if value := vars.Get(key); !value.Exists() || value.Type != gjson.False {
			t.Fatalf("relay variable %s missing/false: %v", key, value)
		}
	}
	next := gjson.Parse(UserOriginalsTimelineValues("author", "cursor-2").Get("variables"))
	if next.Get("cursor").String() != "cursor-2" {
		t.Fatalf("next cursor = %s", next.Get("cursor"))
	}
}

func TestFullTimelineItemsSupportsNewXWebProfileOriginalsPath(t *testing.T) {
	payload := newXWebOriginalsPage("1780000000000000001", "1780000000000000000", "next-page")
	// 新 x-web 响应同时带 Profile timeline 的新字段结构：entry_id/client_event_info、
	// __typename、details.full_text/created_at_ms 与无 legacy 用户。
	items, next, err := FullTimelineItems([]byte(payload))
	if err != nil {
		t.Fatalf("FullTimelineItems: %v", err)
	}
	if next != "next-page" || len(items) != 2 {
		t.Fatalf("items=%d next=%q, want 2 and next-page", len(items), next)
	}
	if TweetResultID(items[0].Result) != "1780000000000000001" || !items[0].Pinned {
		t.Fatalf("first item = %+v, want pinned id ...001", items[0])
	}
	if TweetResultID(items[1].Result) != "1780000000000000000" || items[1].Pinned {
		t.Fatalf("second item = %+v, want unpinned id ...000", items[1])
	}
}

func TestWalkUserTweetsUsesUserOriginalsTimelineRequest(t *testing.T) {
	pages := []string{
		newXWebOriginalsPage("1780000000000000000", "1790000000000000000", "cursor-2"),
		newXWebOriginalsPage("1770000000000000000", "1760000000000000000", ""),
	}
	requester := &fakeRequester{pages: pages}
	var saved []TweetTimelinePage
	err := WalkUserTweets(context.Background(), requester, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{}, func(page TweetTimelinePage) error {
		saved = append(saved, page)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkUserTweets: %v", err)
	}
	if !strings.Contains(requester.path, "/UserOriginalsTimeline") {
		t.Fatalf("request path = %q, want UserOriginalsTimeline", requester.path)
	}
	if requester.calls != 2 {
		t.Fatalf("calls = %d, want 2", requester.calls)
	}
	if len(saved) != 2 || saved[0].Cursor != "cursor-2" || saved[0].Complete || !saved[1].Complete {
		t.Fatalf("saved pages = %+v", saved)
	}
	// 置顶项优先输出且不误触发增量早停；body 中最新推文推进 head。
	if len(saved[0].Tweets) != 2 || saved[0].Tweets[0].ID != "1780000000000000000" || saved[0].Tweets[1].ID != "1790000000000000000" {
		t.Fatalf("first page tweets = %+v", saved[0].Tweets)
	}
	if saved[0].Tweets[1].Text != "body" || saved[0].Tweets[1].Author.ScreenName != "author" {
		t.Fatalf("new schema tweet parsed wrong: %+v", saved[0].Tweets[1])
	}
	if saved[1].HeadID != "1790000000000000000" {
		t.Fatalf("head = %q, want newest body tweet", saved[1].HeadID)
	}
}

func TestParseUserNewXWebSchemaWithoutLegacy(t *testing.T) {
	raw := gjson.Parse(`{"result":{
		"__typename":"User",
		"rest_id":"12",
		"core":{"name":"jack","screen_name":"jack"},
		"avatar":{"image_url":"https://pbs.twimg.com/profile_images/1/a_normal.jpg"},
		"privacy":{"protected":true},
		"relationship_counts":{"followers":10,"following":3}
	}}`)
	user, err := ParseUser(raw)
	if err != nil {
		t.Fatalf("ParseUser: %v", err)
	}
	if user.ID != "12" || user.Name != "jack" || user.ScreenName != "jack" || !user.Protected || user.FriendsCount != 3 {
		t.Fatalf("user = %+v", user)
	}
	if user.AvatarURL != "https://pbs.twimg.com/profile_images/1/a_400x400.jpg" {
		t.Fatalf("AvatarURL = %q", user.AvatarURL)
	}

	// rest_id 缺失时从 Relay 全局 ID（base64 "User:<id>"）兜底。
	relay := gjson.Parse(`{"__typename":"User","id":"VXNlcjo0NDE5NjM5Nw==","core":{"screen_name":"elonmusk"},"legacy":{"screen_name":"elonmusk"}}`)
	user, err = ParseUser(relay)
	if err != nil || user.ID != "44196397" || user.ScreenName != "elonmusk" {
		t.Fatalf("relay-id ParseUser = %+v err=%v", user, err)
	}
}
