package parser

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseFxTwitterMapsTweetMediaQuotePollAndMetrics(t *testing.T) {
	const payload = `{
		"code": 200,
		"message": "OK",
		"status": {
			"url": "https://x.com/alice/status/440322224407314432",
			"id": "440322224407314432",
			"text": "hello &amp; media",
			"author": {
				"id": "42",
				"name": "Alice",
				"screen_name": "alice",
				"avatar_url": "https://pbs.twimg.com/profile_images/1/a_normal.jpg"
			},
			"replies": 12,
			"retweets": 34,
			"likes": 56,
			"bookmarks": 7,
			"views": 890,
			"created_timestamp": 1700000000,
			"replying_to": {"screen_name": "bob", "status": "123"},
			"media": {
				"all": [
					{
						"type": "photo",
						"id": "m-photo",
						"url": "https://pbs.twimg.com/media/photo.jpg?name=orig",
						"width": 1920,
						"height": 1080,
						"altText": "alt text"
					},
					{
						"type": "video",
						"url": "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/v.mp4",
						"thumbnail_url": "https://pbs.twimg.com/ext_tw_video_thumb/1/pu/img/v.jpg",
						"width": 1280,
						"height": 720,
						"format": "video/mp4",
						"formats": [
							{"url": "https://video.twimg.com/ext_tw_video/1/pl/playlist.m3u8", "container": "m3u8"},
							{"url": "https://video.twimg.com/ext_tw_video/1/pu/vid/640x360/low.mp4", "bitrate": 500000, "container": "mp4"},
							{"url": "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/v.mp4", "bitrate": 2000000, "container": "mp4"}
						]
					},
					{
						"type": "gif",
						"url": "https://video.twimg.com/tweet_video/g.mp4",
						"thumbnail_url": "https://pbs.twimg.com/tweet_video_thumb/g.jpg",
						"format": "video/mp4"
					}
				]
			},
			"poll": {
				"choices": [
					{"label": "A", "count": 3, "percentage": 30},
					{"label": "B", "count": 7, "percentage": 70}
				],
				"total_votes": 10,
				"ends_at": "2026-01-01T00:00:00.000Z"
			},
			"quote": {
				"id": "999",
				"text": "quoted post",
				"created_timestamp": 1699999000,
				"author": {"id": "7", "name": "Bob", "screen_name": "bob"},
				"media": {
					"all": [{"type": "photo", "url": "https://pbs.twimg.com/media/q.jpg?name=orig"}]
				}
			}
		}
	}`

	var gotPath, gotUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	svc := NewService()
	tweet, err := svc.ParseFxTwitterWithClient(context.Background(), "https://x.com/alice/status/440322224407314432", server.Client(), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseFxTwitterWithClient: %v", err)
	}
	if gotPath != "/2/status/440322224407314432" {
		t.Fatalf("request path = %q", gotPath)
	}
	if !strings.Contains(gotUA, "open-Xdownload") {
		t.Fatalf("user agent = %q, want descriptive UA", gotUA)
	}
	if tweet.ID != "440322224407314432" || tweet.Text != "hello & media" {
		t.Fatalf("id/text = %q/%q", tweet.ID, tweet.Text)
	}
	if tweet.Author.ID != "42" || tweet.Author.ScreenName != "alice" || tweet.Author.Name != "Alice" {
		t.Fatalf("author = %+v", tweet.Author)
	}
	if !tweet.CreatedAt.Equal(time.Unix(1700000000, 0).UTC()) {
		t.Fatalf("createdAt = %v", tweet.CreatedAt)
	}
	if tweet.ReplyToID != "123" || tweet.QuotedTweetID != "999" || len(tweet.Related) != 1 {
		t.Fatalf("relations = reply:%q quote:%q related:%d", tweet.ReplyToID, tweet.QuotedTweetID, len(tweet.Related))
	}
	if tweet.Related[0].ID != "999" || tweet.Related[0].Text != "quoted post" || len(tweet.Related[0].Media) != 1 {
		t.Fatalf("related = %+v", tweet.Related[0])
	}
	if len(tweet.Media) != 3 {
		t.Fatalf("media count = %d, want 3", len(tweet.Media))
	}
	photo, video, gif := tweet.Media[0], tweet.Media[1], tweet.Media[2]
	if photo.Type != MediaPhoto || photo.ID != "m-photo" || photo.BestURL != "https://pbs.twimg.com/media/photo.jpg?name=orig" || photo.AltText != "alt text" {
		t.Fatalf("photo = %+v", photo)
	}
	if video.Type != MediaVideo || video.BestURL != "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/v.mp4" || video.PreviewURL != "https://pbs.twimg.com/ext_tw_video_thumb/1/pu/img/v.jpg" {
		t.Fatalf("video = %+v", video)
	}
	if len(video.Variants) != 2 || video.Variants[0].URL != "https://video.twimg.com/ext_tw_video/1/pu/vid/640x360/low.mp4" || video.Variants[1].Bitrate != 2000000 {
		t.Fatalf("video variants = %+v, want mp4 formats sorted by bitrate", video.Variants)
	}
	if gif.Type != MediaGIF || gif.BestURL != "https://video.twimg.com/tweet_video/g.mp4" {
		t.Fatalf("gif = %+v", gif)
	}
	if tweet.Poll == nil || tweet.Poll.TotalVotes != 10 || len(tweet.Poll.Choices) != 2 || tweet.Poll.Choices[1].Votes != 7 {
		t.Fatalf("poll = %+v", tweet.Poll)
	}
	if tweet.Metrics == nil || tweet.Metrics.Likes != 56 || tweet.Metrics.Retweets != 34 || tweet.Metrics.Replies != 12 || tweet.Metrics.Bookmarks != 7 || tweet.Metrics.Views != 890 {
		t.Fatalf("metrics = %+v", tweet.Metrics)
	}
}

func TestParseFxTwitterFiltersNonTwimgMedia(t *testing.T) {
	const payload = `{"code":200,"message":"OK","tweet":{
		"id":"123","text":"x","created_timestamp":1700000000,
		"author":{"id":"1","name":"a","screen_name":"a"},
		"media":{"all":[
			{"type":"photo","url":"http://127.0.0.1/ssrf.jpg"},
			{"type":"video","url":"http://169.254.169.254/latest/meta-data"}
		]}
	}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	tweet, err := NewService().ParseFxTwitterByIDWithClient(context.Background(), "123", server.Client(), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseFxTwitterByIDWithClient: %v", err)
	}
	if len(tweet.Media) != 0 {
		t.Fatalf("media = %+v, want non-twimg media filtered", tweet.Media)
	}
}

func TestParseFxTwitterUnavailableAndDisabled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":404,"message":"NOT_FOUND","tweet":null}`))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	_, err := NewService().ParseFxTwitterByIDWithClient(context.Background(), "123", server.Client(), ParseOptions{})
	if !errors.Is(err, ErrTweetUnavailable) {
		t.Fatalf("err = %v, want ErrTweetUnavailable", err)
	}

	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", "off")
	_, err = NewService().ParseFxTwitterByIDWithClient(context.Background(), "123", server.Client(), ParseOptions{})
	if !errors.Is(err, ErrFxTwitterDisabled) {
		t.Fatalf("err = %v, want ErrFxTwitterDisabled", err)
	}
}

func TestFetchFxUserStatusesPageFiltersAndRetries(t *testing.T) {
	const payload = `{"code":200,"results":[
		{"type":"status","id":"300","text":"own one","created_timestamp":1700000100,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"},
		 "media":{"all":[{"type":"photo","id":"p1","url":"https://pbs.twimg.com/media/p.jpg?name=orig","width":100,"height":100}]}},
		{"type":"status","id":"299","text":"someone else","created_timestamp":1700000050,
		 "author":{"id":"7","name":"Bob","screen_name":"bob"}},
		{"type":"tombstone","id":"298"},
		{"type":"status","id":"297","text":"own reply","created_timestamp":1700000000,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"},
		 "replying_to":{"screen_name":"bob","status":"296"}}
	],"cursor":{"bottom":"CUR1"}}`
	attempts := 0
	var gotQuery url.Values
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		gotPath = r.URL.Path
		gotQuery = r.URL.Query()
		if attempts == 1 {
			http.Error(w, "temporary upstream error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	page, err := NewService().FetchFxUserStatusesPage(context.Background(), "42", "", server.Client(), ParseOptions{})
	if err != nil {
		t.Fatalf("FetchFxUserStatusesPage: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (retry on 500)", attempts)
	}
	if gotPath != "/2/profile/id:42/statuses" || gotQuery.Get("with_replies") != "true" || gotQuery.Get("cursor") != "" {
		t.Fatalf("request path=%q query=%v", gotPath, gotQuery)
	}
	if len(page.Tweets) != 2 || page.RawCount != 4 || page.Cursor != "CUR1" {
		t.Fatalf("page = tweets:%d raw:%d cursor:%q", len(page.Tweets), page.RawCount, page.Cursor)
	}
	if page.Tweets[0].ID != "300" || page.Tweets[0].Author.ID != "42" || len(page.Tweets[0].Media) != 1 {
		t.Fatalf("first tweet = %+v", page.Tweets[0])
	}
	if page.Tweets[1].ID != "297" || page.Tweets[1].ReplyToID != "296" {
		t.Fatalf("second tweet = %+v", page.Tweets[1])
	}
}

func TestParseFxTwitterArticle(t *testing.T) {
	const payload = `{"code":200,"message":"OK","status":{
		"id":"555","text":"","created_timestamp":1700000000,
		"author":{"id":"42","name":"Alice","screen_name":"alice"},
		"article":{
			"id":"art1","title":"Long title","preview_text":"preview",
			"content":{"blocks":[{"text":"First paragraph"},{"text":"Second paragraph"}]},
			"cover_media":{"id":"c1","media_info":{"__typename":"ApiImage","original_img_url":"https://pbs.twimg.com/media/cover.jpg","original_img_width":1200,"original_img_height":800}},
			"media_entities":[]
		}
	}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	tweet, err := NewService().ParseFxTwitterByIDWithClient(context.Background(), "555", server.Client(), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseFxTwitterByIDWithClient: %v", err)
	}
	if tweet.Article == nil || tweet.Article.Title != "Long title" || !strings.Contains(tweet.Article.PlainText, "First paragraph") || !strings.Contains(tweet.Article.PlainText, "Second paragraph") {
		t.Fatalf("article = %+v", tweet.Article)
	}
	if tweet.Article.CoverImageURL != "https://pbs.twimg.com/media/cover.jpg" || len(tweet.Article.Media) != 1 {
		t.Fatalf("article media = %+v", tweet.Article)
	}
	if tweet.Text != "Long title" {
		t.Fatalf("text = %q, want article title fallback", tweet.Text)
	}
}

func TestFetchFxUserStatusesPageStopsAfterTwoNotFoundAttempts(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":404,"results":[],"cursor":{"top":null,"bottom":null}}`))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	_, err := NewService().FetchFxUserStatusesPage(context.Background(), "42", "", server.Client(), ParseOptions{})
	if !errors.Is(err, ErrTweetUnavailable) {
		t.Fatalf("err = %v, want ErrTweetUnavailable", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (404 不参与完整 8 次重试)", attempts)
	}
}

func TestParseFxTwitterRejectsOversizedTweetID(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"code":200,"status":{"id":"1","text":"x","author":{"id":"1","screen_name":"a"}}}`))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	_, err := NewService().ParseFxTwitterWithClient(context.Background(), "https://x.com/alice/status/123456789012345678901", server.Client(), ParseOptions{})
	if err == nil || hits != 0 {
		t.Fatalf("err = %v hits = %d, want ID validation error before request", err, hits)
	}
}

func TestFetchFxUserStatusesPageRecordsFailedOwnTweetIDs(t *testing.T) {
	const payload = `{"code":200,"results":[
		{"type":"status","id":"250","text":"broken date","created_at":"not-a-date",
		 "author":{"id":"42","name":"Alice","screen_name":"alice"}},
		{"type":"status","id":"249","text":"other author broken","created_at":"not-a-date",
		 "author":{"id":"7","name":"Bob","screen_name":"bob"}}
	],"cursor":{"bottom":""}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	page, err := NewService().FetchFxUserStatusesPage(context.Background(), "42", "", server.Client(), ParseOptions{})
	if err != nil {
		t.Fatalf("FetchFxUserStatusesPage: %v", err)
	}
	if len(page.FailedIDs) != 1 || page.FailedIDs[0] != "250" {
		t.Fatalf("FailedIDs = %v, want [250] (仅目标作者解析失败计入)", page.FailedIDs)
	}
}
