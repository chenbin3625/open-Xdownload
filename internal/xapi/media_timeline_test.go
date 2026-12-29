package xapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/tidwall/gjson"
)

// mediaTimelineQueue 是单条上游媒体时间线的响应队列。
type mediaTimelineQueue struct {
	pages []string
	errs  []error
	next  int
}

func (q *mediaTimelineQueue) reply(field string) ([]byte, error) {
	if q.next < len(q.errs) && q.errs[q.next] != nil {
		err := q.errs[q.next]
		q.next++
		return nil, err
	}
	if q.next >= len(q.pages) {
		return []byte(`{"data":{"user_result_by_screen_name":{"result":{"` + field + `":{"timeline":{"instructions":[]}}}}}}`), nil
	}
	page := q.pages[q.next]
	q.next++
	return []byte(page), nil
}

func (q *mediaTimelineQueue) calls() int { return q.next }

// mediaTimelineRequester 按 GraphQL operation 路由图片/视频时间线响应，并记录每个
// stream 收到的 cursor，便于验证双流合并游标的续跑行为。
type mediaTimelineRequester struct {
	photo, video *mediaTimelineQueue
	photoCursors []string
	videoCursors []string
	paths        []string
}

func newMediaTimelineRequester(photoPages, videoPages []string) *mediaTimelineRequester {
	return &mediaTimelineRequester{
		photo: &mediaTimelineQueue{pages: photoPages},
		video: &mediaTimelineQueue{pages: videoPages},
	}
}

func (m *mediaTimelineRequester) GraphQL(_ context.Context, path string, values url.Values) ([]byte, error) {
	m.paths = append(m.paths, path)
	cursor := ""
	if raw := values.Get("variables"); raw != "" {
		cursor = gjson.Get(raw, "cursor").String()
	}
	switch {
	case strings.HasSuffix(path, "/UserPhotoTimeline"):
		m.photoCursors = append(m.photoCursors, cursor)
		return m.photo.reply("profile_user_photo_timeline")
	case strings.HasSuffix(path, "/UserVideoTimeline"):
		m.videoCursors = append(m.videoCursors, cursor)
		return m.video.reply("profile_user_video_timeline")
	default:
		return nil, fmt.Errorf("unexpected media timeline path: %s", path)
	}
}

func newXWebMediaTweet(id, mediaID, mediaType string) string {
	media := `{"__typename":"Media","id_str":"` + mediaID + `","type":"` + mediaType + `","media_url_https":"https://pbs.twimg.com/media/` + mediaID + `.jpg","original_info":{"width":1200,"height":800}}`
	if mediaType == "video" || mediaType == "animated_gif" {
		media = `{"__typename":"Media","id_str":"` + mediaID + `","type":"` + mediaType + `","media_url_https":"https://pbs.twimg.com/ext_tw_video_thumb/` + mediaID + `.jpg","original_info":{"width":1280,"height":720},"video_info":{"variants":[{"bitrate":832000,"content_type":"video/mp4","url":"https://video.twimg.com/ext_tw_video/` + mediaID + `.mp4"}]}}`
	}
	return `{"__typename":"Tweet","rest_id":"` + id + `","core":{"user_results":{"result":{"__typename":"User","rest_id":"42","core":{"name":"Author","screen_name":"author"},"avatar":{"image_url":"https://pbs.twimg.com/profile_images/1/a_normal.jpg"},"privacy":{"protected":false}}}},"details":{"full_text":"media ` + id + `","created_at_ms":1766500000000},"legacy":{"lang":"en","entities":{}},"media_entities2":[` + media + `]}`
}

func newXWebMediaPage(field string, tweetIDs []string, mediaType string, cursor string) string {
	entries := make([]string, 0, len(tweetIDs)+1)
	for _, id := range tweetIDs {
		entries = append(entries, `{"entry_id":"tweet-`+id+`","content":{"__typename":"TimelineTimelineItem","itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":`+newXWebMediaTweet(id, "m"+id, mediaType)+`}}}}`)
	}
	if cursor != "" {
		entries = append(entries, fmt.Sprintf(`{"entry_id":"cursor-bottom","content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":%q}}`, cursor))
	}
	return `{"data":{"user_result_by_screen_name":{"result":{"__typename":"User","` + field + `":{"timeline":{"instructions":[{"__typename":"TimelineClearCache"},{"__typename":"TimelineAddEntries","entries":[` + strings.Join(entries, ",") + `]}]}}}}}}`
}

func TestUserMediaTimelineEndpointContracts(t *testing.T) {
	if GraphQLQueryIDs.UserPhotoTimeline != "2pYYeC3MBq5qhG_Xl6PsZw" || GraphQLQueryIDs.UserVideoTimeline != "lY-ZPVeACOA3-6jxhfq17w" {
		t.Fatalf("media query IDs = photo:%q video:%q", GraphQLQueryIDs.UserPhotoTimeline, GraphQLQueryIDs.UserVideoTimeline)
	}
	if UserPhotoTimelinePath != GraphQLPath(GraphQLQueryIDs.UserPhotoTimeline, "UserPhotoTimeline") ||
		UserVideoTimelinePath != GraphQLPath(GraphQLQueryIDs.UserVideoTimeline, "UserVideoTimeline") {
		t.Fatalf("media paths = photo:%q video:%q", UserPhotoTimelinePath, UserVideoTimelinePath)
	}
	if RequestQueue(UserPhotoTimelinePath) != "UserMedia" || RequestQueue(UserVideoTimelinePath) != "UserMedia" {
		t.Fatalf("RequestQueue photo=%q video=%q, want UserMedia", RequestQueue(UserPhotoTimelinePath), RequestQueue(UserVideoTimelinePath))
	}
	for name, values := range map[string]url.Values{
		"photo": UserPhotoTimelineValues("author", ""),
		"video": UserVideoTimelineValues("author", ""),
	} {
		if values.Get("features") != "" || values.Get("fieldToggles") != "" {
			t.Fatalf("%s values must not send legacy features/fieldToggles: %v", name, values)
		}
		raw := values.Get("variables")
		vars := gjson.Parse(raw)
		if vars.Get("screenName").String() != "author" || vars.Get("count").Int() != 100 {
			t.Fatalf("%s variables = %s", name, raw)
		}
		if vars.Get("userId").Exists() || vars.Get("sortByMostLiked").Exists() {
			t.Fatalf("%s variables include legacy/unsupported fields: %s", name, raw)
		}
		if !strings.Contains(raw, `"cursor":null`) {
			t.Fatalf("%s first page variables = %s, want explicit cursor:null", name, raw)
		}
		if value := vars.Get("__relay_internal__pv__xclientsfeaturesappviewerisloggedinrelayprovider"); !value.Exists() || value.Type != gjson.False {
			t.Fatalf("%s missing relay variable: %s", name, raw)
		}
		next := gjson.Parse(UserPhotoTimelineValues("author", "cursor-2").Get("variables"))
		if next.Get("cursor").String() != "cursor-2" {
			t.Fatalf("%s next cursor = %s", name, next.Get("cursor"))
		}
	}
	if values := UserVideoTimelineValues("author", "v-cursor"); gjson.Parse(values.Get("variables")).Get("cursor").String() != "v-cursor" {
		t.Fatalf("video next cursor = %s", values.Get("variables"))
	}
}

func TestWalkUserMediaPagesUsesPhotoAndVideoTimelines(t *testing.T) {
	photoPage1 := newXWebMediaPage("profile_user_photo_timeline", []string{"300", "250"}, "photo", "photo-2")
	videoPage1 := newXWebMediaPage("profile_user_video_timeline", []string{"280", "200"}, "video", "video-2")
	photoPage2 := newXWebMediaPage("profile_user_photo_timeline", []string{"100"}, "photo", "")
	videoPage2 := newXWebMediaPage("profile_user_video_timeline", []string{"80"}, "animated_gif", "")

	requester := newMediaTimelineRequester(
		[]string{photoPage1, photoPage2},
		[]string{videoPage1, videoPage2},
	)
	var saved []UserMediaTimelinePage
	stats, err := WalkUserMediaPages(context.Background(), requester, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{}, func(page UserMediaTimelinePage) error {
		saved = append(saved, page)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkUserMediaPages: %v", err)
	}
	if stats.Requests != 4 || stats.Pages != 4 || stats.LastSeenTweetID != "300" {
		t.Fatalf("stats = %+v, want 4 requests/pages and newest 300", stats)
	}
	if len(requester.photoCursors) != 2 || requester.photoCursors[0] != "" || requester.photoCursors[1] != "photo-2" {
		t.Fatalf("photo cursors = %q", requester.photoCursors)
	}
	if len(requester.videoCursors) != 2 || requester.videoCursors[0] != "" || requester.videoCursors[1] != "video-2" {
		t.Fatalf("video cursors = %q", requester.videoCursors)
	}
	if len(saved) != 4 || !saved[len(saved)-1].Complete {
		t.Fatalf("saved pages = %+v, want 4 pages with final Complete", saved)
	}
	if saved[0].Complete || saved[1].Complete || saved[2].Complete {
		t.Fatalf("complete set too early: %+v", saved)
	}
	ids := []string{}
	mediaTypes := map[string]string{}
	for _, page := range saved {
		for _, tw := range page.Tweets {
			ids = append(ids, tw.ID)
			if len(tw.Media) > 0 {
				mediaTypes[tw.ID] = string(tw.Media[0].Type)
			}
		}
	}
	if got := strings.Join(ids, ","); got != "300,250,280,200,100,80" {
		t.Fatalf("tweet order = %q", got)
	}
	if mediaTypes["280"] != "video" || mediaTypes["80"] != "animated_gif" || mediaTypes["300"] != "photo" {
		t.Fatalf("media types = %v", mediaTypes)
	}
}

func TestWalkUserMediaPagesDeduplicatesAcrossStreams(t *testing.T) {
	photo := newXWebMediaPage("profile_user_photo_timeline", []string{"300", "250"}, "photo", "")
	video := newXWebMediaPage("profile_user_video_timeline", []string{"300", "200", "250"}, "video", "")
	requester := newMediaTimelineRequester([]string{photo}, []string{video})
	var tweets []parser.TweetData
	var last UserMediaTimelinePage
	stats, err := WalkUserMediaPages(context.Background(), requester, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{}, func(page UserMediaTimelinePage) error {
		last = page
		tweets = append(tweets, page.Tweets...)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkUserMediaPages: %v", err)
	}
	if !last.Complete {
		t.Fatalf("last page not complete: %+v", last)
	}
	if stats.Requests != 2 {
		t.Fatalf("requests = %d, want 2", stats.Requests)
	}
	ids := []string{}
	for _, tw := range tweets {
		ids = append(ids, tw.ID)
	}
	if got := strings.Join(ids, ","); got != "300,250,200" {
		t.Fatalf("deduped tweet IDs = %q, want 300,250,200", got)
	}
	if stats.LastSeenTweetID != "300" {
		t.Fatalf("LastSeenTweetID = %q, want 300", stats.LastSeenTweetID)
	}
}

func TestWalkUserMediaPagesIncrementalStopAppliesToBothStreams(t *testing.T) {
	photoPages := []string{
		newXWebMediaPage("profile_user_photo_timeline", []string{"400", "350"}, "photo", "photo-2"),
		newXWebMediaPage("profile_user_photo_timeline", []string{"300", "250", "200"}, "photo", "photo-3"),
		newXWebMediaPage("profile_user_photo_timeline", []string{"150"}, "photo", ""),
	}
	videoPages := []string{
		newXWebMediaPage("profile_user_video_timeline", []string{"380", "240"}, "video", "video-2"),
		newXWebMediaPage("profile_user_video_timeline", []string{"100"}, "video", ""),
	}
	requester := newMediaTimelineRequester(photoPages, videoPages)
	var tweets []parser.TweetData
	var last UserMediaTimelinePage
	stats, err := WalkUserMediaPages(context.Background(), requester, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{StopID: "250"}, func(page UserMediaTimelinePage) error {
		tweets = append(tweets, page.Tweets...)
		last = page
		return nil
	})
	if err != nil {
		t.Fatalf("WalkUserMediaPages: %v", err)
	}
	if !last.Complete {
		t.Fatalf("last page not complete: %+v", last)
	}
	ids := []string{}
	for _, tw := range tweets {
		ids = append(ids, tw.ID)
	}
	got := map[string]bool{}
	for _, id := range ids {
		if got[id] {
			t.Fatalf("duplicate tweet %s in %v", id, ids)
		}
		got[id] = true
	}
	for _, want := range []string{"400", "350", "380", "300"} {
		if !got[want] {
			t.Fatalf("missing newer tweet %s in %v", want, ids)
		}
	}
	for _, archived := range []string{"250", "240", "200", "150", "100"} {
		if got[archived] {
			t.Fatalf("archived tweet %s should stop: %v", archived, ids)
		}
	}
	if len(requester.photoCursors) != 2 || len(requester.videoCursors) != 1 {
		t.Fatalf("requests photo=%q video=%q, want photo 2 pages and video 1 page stop", requester.photoCursors, requester.videoCursors)
	}
	if stats.Requests != 3 {
		t.Fatalf("stats.Requests = %d, want 3", stats.Requests)
	}
}

func TestWalkUserMediaPagesResumesEachTimelineFromCombinedCursor(t *testing.T) {
	// 第一轮：图片页成功保存，视频请求被限流。游标应已包含图片页码，视频未开始。
	first := newMediaTimelineRequester(
		[]string{newXWebMediaPage("profile_user_photo_timeline", []string{"300"}, "photo", "photo-2")},
		nil,
	)
	first.video.errs = []error{&RateLimitedError{RetryAt: time.Now().Add(time.Minute), Cause: ErrAllClientsRateLimited}}
	var saved []UserMediaTimelinePage
	_, err := WalkUserMediaPages(context.Background(), first, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{}, func(page UserMediaTimelinePage) error {
		saved = append(saved, page)
		return nil
	})
	if err == nil {
		t.Fatal("walk should stop at the simulated video rate limit")
	}
	if len(saved) != 1 || saved[0].Complete || len(saved[0].Tweets) != 1 || saved[0].Tweets[0].ID != "300" {
		t.Fatalf("saved pages = %+v", saved)
	}
	if saved[0].Cursor == "" || saved[0].Cursor == "photo-2" {
		t.Fatalf("combined cursor = %q, want encoded multi-timeline state", saved[0].Cursor)
	}
	if len(first.photoCursors) != 1 || first.photoCursors[0] != "" || len(first.videoCursors) != 1 || first.videoCursors[0] != "" {
		t.Fatalf("first cursors photo=%q video=%q", first.photoCursors, first.videoCursors)
	}

	// 续跑：图片从 photo-2 继续，视频从首页开始，两条独立走到完成。
	second := newMediaTimelineRequester(
		[]string{
			newXWebMediaPage("profile_user_photo_timeline", []string{"200"}, "photo", ""),
		},
		[]string{
			newXWebMediaPage("profile_user_video_timeline", []string{"250"}, "video", "video-2"),
			newXWebMediaPage("profile_user_video_timeline", []string{"100"}, "video", ""),
		},
	)
	var resumed []UserMediaTimelinePage
	_, err = WalkUserMediaPages(context.Background(), second, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{Cursor: saved[0].Cursor}, func(page UserMediaTimelinePage) error {
		resumed = append(resumed, page)
		return nil
	})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(second.photoCursors) != 1 || second.photoCursors[0] != "photo-2" {
		t.Fatalf("resumed photo cursors = %q, want [photo-2]", second.photoCursors)
	}
	if len(second.videoCursors) != 2 || second.videoCursors[0] != "" || second.videoCursors[1] != "video-2" {
		t.Fatalf("resumed video cursors = %q, want empty then video-2", second.videoCursors)
	}
	if len(resumed) == 0 || !resumed[len(resumed)-1].Complete {
		t.Fatalf("resumed pages = %+v, want final Complete", resumed)
	}
	ids := []string{}
	for _, page := range resumed {
		for _, tw := range page.Tweets {
			ids = append(ids, tw.ID)
		}
	}
	if got := strings.Join(ids, ","); got != "200,250,100" {
		t.Fatalf("resumed tweet IDs = %q", got)
	}
}

func TestWalkUserMediaPagesLegacyCursorMapsToPhotoStream(t *testing.T) {
	requester := newMediaTimelineRequester(
		[]string{newXWebMediaPage("profile_user_photo_timeline", []string{"300"}, "photo", "")},
		nil,
	)
	var last UserMediaTimelinePage
	_, err := WalkUserMediaPages(context.Background(), requester, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{Cursor: "legacy-cursor"}, func(page UserMediaTimelinePage) error {
		last = page
		return nil
	})
	if err != nil || !last.Complete {
		t.Fatalf("walk err=%v last=%+v", err, last)
	}
	if len(requester.photoCursors) != 1 || requester.photoCursors[0] != "legacy-cursor" {
		t.Fatalf("photo cursors = %q, want legacy cursor", requester.photoCursors)
	}
}

func TestWalkUserMediaPagesReportsUnavailableUser(t *testing.T) {
	page := `{"data":{"user_result_by_screen_name":{"result":{"__typename":"UserUnavailable","reason":"Suspended","message":"User has been suspended."}}}}`
	requester := &mediaTimelineRequester{
		photo: &mediaTimelineQueue{pages: []string{page}},
		video: &mediaTimelineQueue{},
	}
	_, err := WalkUserMediaPages(context.Background(), requester, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{}, func(UserMediaTimelinePage) error {
		return nil
	})
	if !errors.Is(err, ErrTargetSuspended) {
		t.Fatalf("err = %v, want ErrTargetSuspended", err)
	}
}

func TestWalkUserMediaPagesRejectsMalformedCombinedCursor(t *testing.T) {
	requester := newMediaTimelineRequester(nil, nil)
	_, err := WalkUserMediaPages(context.Background(), requester, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{Cursor: mediaTimelineCursorPrefix + "not-json"}, func(UserMediaTimelinePage) error {
		return nil
	})
	if !IsInvalidTimelineCursor(err) || len(requester.paths) != 0 {
		t.Fatalf("err = %v requests=%q, want invalid cursor before request", err, requester.paths)
	}
}

func TestWalkUserMediaPagesInvalidCursorClassifiedPerStream(t *testing.T) {
	requester := newMediaTimelineRequester(
		[]string{newXWebMediaPage("profile_user_photo_timeline", []string{"300"}, "photo", "")},
		nil,
	)
	requester.video.errs = []error{&HTTPError{StatusCode: http.StatusBadRequest, Payload: `{"errors":[{"message":"Invalid cursor"}]}`}}
	state := encodeMediaTimelineCursor(mediaTimelineStreamState{}, mediaTimelineStreamState{Cursor: "video-stale"})
	_, err := WalkUserMediaPages(context.Background(), requester, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{Cursor: state}, func(UserMediaTimelinePage) error {
		return nil
	})
	if !IsInvalidTimelineCursor(err) {
		t.Fatalf("err = %v, want ErrInvalidTimelineCursor", err)
	}
}

func TestWalkUserMediaPagesStopsOnPinnedOrDuplicateTailWithMutatingCursor(t *testing.T) {
	photoPages := make([]string, 0, MaxConsecutiveEmptyPages+2)
	for i := 1; i <= MaxConsecutiveEmptyPages+2; i++ {
		photoPages = append(photoPages, mediaPageWithPin("200", nil, fmt.Sprintf("photo-cur-%d", i)))
	}
	videoPages := make([]string, 0, MaxConsecutiveEmptyPages+3)
	for i := 1; i <= MaxConsecutiveEmptyPages+3; i++ {
		videoPages = append(videoPages, newXWebMediaPage("profile_user_video_timeline", []string{"300"}, "video", fmt.Sprintf("video-cur-%d", i)))
	}
	req := newMediaTimelineRequester(photoPages, videoPages)
	var got []parser.TweetData
	var last UserMediaTimelinePage
	_, err := WalkUserMediaPages(context.Background(), req, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{}, func(page UserMediaTimelinePage) error {
		last = page
		got = append(got, page.Tweets...)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkUserMediaPages: %v", err)
	}
	if !last.Complete || len(req.photoCursors) != MaxConsecutiveEmptyPages || len(req.videoCursors) != 1+MaxConsecutiveEmptyPages {
		t.Fatalf("last=%+v photoCalls=%d videoCalls=%d, want Complete=true photo=%d video=%d",
			last, len(req.photoCursors), len(req.videoCursors), MaxConsecutiveEmptyPages, 1+MaxConsecutiveEmptyPages)
	}
	if len(got) != 2 || got[0].ID != "200" || got[1].ID != "300" {
		t.Fatalf("tweets = %+v, want [200 300]", got)
	}
}

func TestWalkUserMediaPagesCrossStreamOverlapDoesNotTruncate(t *testing.T) {
	overlapIDs := make([]string, 0, MaxConsecutiveEmptyPages+1)
	videoPages := make([]string, 0, MaxConsecutiveEmptyPages+2)
	for i := 0; i < MaxConsecutiveEmptyPages+1; i++ {
		id := fmt.Sprintf("%d", 300-i)
		overlapIDs = append(overlapIDs, id)
		videoPages = append(videoPages, newXWebMediaPage("profile_user_video_timeline", []string{id}, "video", fmt.Sprintf("video-cur-%d", i+1)))
	}
	videoPages = append(videoPages, newXWebMediaPage("profile_user_video_timeline", []string{"250"}, "video", ""))
	photoPages := []string{
		newXWebMediaPage("profile_user_photo_timeline", overlapIDs, "photo", ""),
	}
	req := newMediaTimelineRequester(photoPages, videoPages)
	var got []parser.TweetData
	var last UserMediaTimelinePage
	_, err := WalkUserMediaPages(context.Background(), req, User{ID: "42", ScreenName: "author"}, UserMediaTimelineOptions{}, func(page UserMediaTimelinePage) error {
		last = page
		got = append(got, page.Tweets...)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkUserMediaPages: %v", err)
	}
	if !last.Complete || len(req.videoCursors) != len(videoPages) {
		t.Fatalf("video stream truncated early: last=%+v videoCalls=%d want=%d", last, len(req.videoCursors), len(videoPages))
	}
	foundFinal := false
	for _, tw := range got {
		if tw.ID == "250" {
			foundFinal = true
		}
	}
	if !foundFinal {
		t.Fatalf("missing unique video tweet 250 in %+v", got)
	}
}
