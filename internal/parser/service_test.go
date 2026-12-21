package parser

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/tidwall/gjson"
)

func TweetFromGraphQLResult(rawURL string, fallbackUsername string, fallbackID string, result gjson.Result) (TweetData, error) {
	return TweetFromGraphQLResultWithOptions(rawURL, fallbackUsername, fallbackID, result, ParseOptions{})
}

func parseSyndicationMedia(result gjson.Result, options ParseOptions) []Media {
	return parseSyndicationMediaWithArticle(result, nil, false, options)
}

func TestExtractTweetURL(t *testing.T) {
	username, id, err := ExtractTweetURL("https://x.com/openai/status/1234567890?s=20")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if username != "openai" || id != "1234567890" {
		t.Fatalf("unexpected parsed URL: %s %s", username, id)
	}
}

func TestExtractOfficialWebStatusURL(t *testing.T) {
	_, id, err := ExtractTweetURL("https://x.com/i/web/status/12345")
	if err != nil || id != "12345" {
		t.Fatalf("id=%q error=%v", id, err)
	}
}

func TestTweetLongTextAndInvalidTimestamp(t *testing.T) {
	result := gjson.Parse(`{"rest_id":"123","legacy":{"full_text":"truncated","created_at":"Tue Jan 12 23:02:33 +0000 2021"},"note_tweet":{"note_tweet_results":{"result":{"text":"complete long text"}}}}`)
	tweet, err := TweetFromGraphQLResult("", "user", "123", result)
	if err != nil || tweet.Text != "complete long text" {
		t.Fatalf("tweet=%+v error=%v", tweet, err)
	}
	invalid := gjson.Parse(`{"rest_id":"123","legacy":{"created_at":"broken"}}`)
	if _, err := TweetFromGraphQLResult("", "user", "123", invalid); err == nil {
		t.Fatal("invalid timestamp accepted")
	}
	if _, err := tweetFromSyndication("", "user", "123", gjson.Parse(`{"created_at":"broken"}`), ParseOptions{}); err == nil {
		t.Fatal("invalid syndication timestamp accepted")
	}
}

func TestBestVariantPrefersHighestMP4Bitrate(t *testing.T) {
	got := BestVariant([]MediaVariant{
		{URL: "https://video.twimg.com/low.mp4", ContentType: "video/mp4", Bitrate: 832000},
		{URL: "https://video.twimg.com/playlist.m3u8", ContentType: "application/x-mpegURL", Bitrate: 0},
		{URL: "https://video.twimg.com/high.mp4", ContentType: "video/mp4", Bitrate: 2176000},
	})
	if got.URL != "https://video.twimg.com/high.mp4" {
		t.Fatalf("unexpected best URL: %s", got.URL)
	}
}

func TestParseTweetLinkUsesSyndicationMedia(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("id"); got != "1349129669258448897" {
			t.Fatalf("unexpected id query: %s", got)
		}
		if got := r.URL.Query().Get("token"); got == "" {
			t.Fatal("expected syndication token")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"__typename": "Tweet",
			"id_str": "1349129669258448897",
			"text": "hello media",
			"created_at": "2021-01-12T23:02:33.000Z",
			"user": {"id_str": "44196397", "name": "Elon Musk", "screen_name": "elonmusk"},
			"mediaDetails": [{
				"id_str": "1",
				"type": "photo",
				"media_url_https": "https://pbs.twimg.com/media/example.jpg"
			}]
		}`))
	}))
	defer server.Close()

	service := NewService()
	service.client = server.Client()
	service.syndicationURL = server.URL

	tweet, err := service.ParseTweetLinkWithClient(context.Background(), "https://x.com/elonmusk/status/1349129669258448897", nil, ParseOptions{})
	if err != nil {
		t.Fatalf("ParseTweetLink returned error: %v", err)
	}
	if tweet.Author.ScreenName != "elonmusk" {
		t.Fatalf("unexpected author: %#v", tweet.Author)
	}
	urls := tweet.BestMediaURLs()
	if len(urls) != 1 || urls[0] != "https://pbs.twimg.com/media/example.jpg" {
		t.Fatalf("unexpected media urls: %#v", urls)
	}
}

func TestTweetFromGraphQLResultParsesUnifiedCardVideo(t *testing.T) {
	unifiedCard := `{
		"media_entities": {
			"card-video": {
				"id_str": "card-video",
				"type": "video",
				"media_url_https": "https://pbs.twimg.com/media/card.jpg",
				"video_info": {
					"variants": [
						{"content_type": "application/x-mpegURL", "url": "https://video.twimg.com/ext_tw_video/card/playlist.m3u8"},
						{"bitrate": 832000, "content_type": "video/mp4", "url": "https://video.twimg.com/ext_tw_video/card/640x360.mp4"},
						{"bitrate": 2176000, "content_type": "video/mp4", "url": "https://video.twimg.com/ext_tw_video/card/1280x720.mp4"}
					]
				}
			}
		},
		"component_objects": {
			"component-1": {"data": {"media_id": "card-video"}}
		}
	}`
	result := gjson.Parse(`{
		"__typename": "Tweet",
		"rest_id": "100",
		"core": {"user_results": {"result": {"rest_id": "u1", "legacy": {"name": "OpenAI", "screen_name": "openai"}}}},
		"legacy": {"full_text": "card video", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
		"card": {"legacy": {"binding_values": [
			{"key": "unified_card", "value": {"string_value": ` + strconv.Quote(unifiedCard) + `}}
		]}}
	}`)

	tweet, err := TweetFromGraphQLResult("", "openai", "100", result)
	if err != nil {
		t.Fatalf("TweetFromGraphQLResult returned error: %v", err)
	}
	urls := tweet.BestMediaURLs()
	if len(urls) != 1 || urls[0] != "https://video.twimg.com/ext_tw_video/card/1280x720.mp4" {
		t.Fatalf("unexpected media urls: %#v", urls)
	}
}

func TestTweetFromGraphQLResultParsesUnifiedCardImageFallback(t *testing.T) {
	unifiedCard := `{
		"component_objects": {
			"component-1": {"data": {"image_url": "https://pbs.twimg.com/media/card-image.jpg?format=jpg&name=large"}}
		}
	}`
	result := gjson.Parse(`{
		"__typename": "Tweet",
		"rest_id": "101",
		"core": {"user_results": {"result": {"rest_id": "u1", "legacy": {"name": "OpenAI", "screen_name": "openai"}}}},
		"legacy": {"full_text": "card image", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
		"card": {"legacy": {"binding_values": [
			{"key": "unified_card", "value": {"string_value": ` + strconv.Quote(unifiedCard) + `}}
		]}}
	}`)

	tweet, err := TweetFromGraphQLResult("", "openai", "101", result)
	if err != nil {
		t.Fatalf("TweetFromGraphQLResult returned error: %v", err)
	}
	urls := tweet.BestMediaURLs()
	if len(urls) != 1 || urls[0] != "https://pbs.twimg.com/media/card-image.jpg?format=jpg&name=large" {
		t.Fatalf("unexpected media urls: %#v", urls)
	}
	if tweet.Media[0].Type != MediaPhoto {
		t.Fatalf("media type = %s, want %s", tweet.Media[0].Type, MediaPhoto)
	}
}

func TestTweetFromGraphQLResultNestedTweetMediaRequiresOption(t *testing.T) {
	result := gjson.Parse(`{
		"__typename": "Tweet",
		"rest_id": "200",
		"core": {"user_results": {"result": {"legacy": {"name": "Root", "screen_name": "root"}}}},
		"legacy": {"full_text": "quote", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
		"quoted_status_result": {"result": {
			"__typename": "Tweet",
			"rest_id": "201",
			"core": {"user_results": {"result": {"legacy": {"name": "Quoted", "screen_name": "quoted"}}}},
			"legacy": {
				"full_text": "nested media",
				"created_at": "Tue Jan 12 23:03:33 +0000 2021",
				"extended_entities": {"media": [{
					"id_str": "nested-photo",
					"type": "photo",
					"media_url_https": "https://pbs.twimg.com/media/nested.jpg"
				}]}
			}
		}}
	}`)

	defaultTweet, err := TweetFromGraphQLResultWithOptions("", "root", "200", result, ParseOptions{})
	if err != nil {
		t.Fatalf("default parse returned error: %v", err)
	}
	if len(defaultTweet.Media) != 0 {
		t.Fatalf("default parse should ignore nested media: %#v", defaultTweet.Media)
	}

	nestedTweet, err := TweetFromGraphQLResultWithOptions("", "root", "200", result, ParseOptions{IncludeNestedTweets: true})
	if err != nil {
		t.Fatalf("nested parse returned error: %v", err)
	}
	urls := nestedTweet.BestMediaURLs()
	if len(urls) != 1 || urls[0] != "https://pbs.twimg.com/media/nested.jpg" {
		t.Fatalf("unexpected nested media urls: %#v", urls)
	}
}

func TestTweetFromGraphQLResultMergesEquivalentMediaAcrossRetweet(t *testing.T) {
	// 推文自身与被转推推文重复列出同一张照片，且写法各异（裸 .jpg、?format=jpg、
	// ?name=small 缩略图）。这些都是同一张照片，必须合并成一份；不同编码（png）才是
	// 另一份媒体。
	result := gjson.Parse(`{
		"__typename": "Tweet", "rest_id": "200",
		"legacy": {
			"extended_entities": {"media": [
				{"type": "photo", "media_url_https": "https://pbs.twimg.com/media/shared.jpg"},
				{"type": "photo", "media_url_https": "https://pbs.twimg.com/media/shared?format=jpg&name=small"}
			]}
		},
		"retweeted_status_result": {"result": {
			"legacy": {"extended_entities": {"media": [
				{"type": "photo", "media_url_https": "https://pbs.twimg.com/media/shared?format=jpg"},
				{"type": "photo", "media_url_https": "https://pbs.twimg.com/media/shared?format=jpg&name=large"},
				{"type": "photo", "media_url_https": "https://pbs.twimg.com/media/shared?format=png"}
			]}}
		}}
	}`)
	// 关闭"引用/转推媒体入库"时，X 复制到外层转推 legacy.extended_entities.media
	// 中的被转推媒体也不得入库。
	defaultTweet, err := TweetFromGraphQLResultWithOptions("", "root", "200", result, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(defaultTweet.Media) != 0 {
		t.Fatalf("retweet should have no media when IncludeNestedTweets=false, got %#v", defaultTweet.Media)
	}

	tweet, err := TweetFromGraphQLResultWithOptions("", "root", "200", result, ParseOptions{IncludeNestedTweets: true})
	if err != nil {
		t.Fatal(err)
	}
	urls := tweet.BestMediaURLs()
	want := []string{
		"https://pbs.twimg.com/media/shared.jpg",
		"https://pbs.twimg.com/media/shared?format=png",
	}
	if len(urls) != len(want) {
		t.Fatalf("media URLs = %#v, want %#v", urls, want)
	}
	for index, url := range want {
		if urls[index] != url {
			t.Fatalf("media URLs = %#v, want %#v", urls, want)
		}
	}
}

func TestSyndicationRetweetSkipsDuplicatedMediaWhenNestedDisabled(t *testing.T) {
	result := gjson.Parse(`{
		"id_str": "300",
		"text": "RT @orig: hello",
		"created_at": "2026-11-10T10:00:00.000Z",
		"retweeted_status_id_str": "301",
		"mediaDetails": [{"type": "photo", "media_url_https": "https://pbs.twimg.com/media/rt.jpg"}],
		"photos": [{"url": "https://pbs.twimg.com/media/rt.jpg"}],
		"retweeted_status": {
			"id_str": "301",
			"text": "hello",
			"created_at": "2026-11-10T09:00:00.000Z",
			"mediaDetails": [{"type": "photo", "media_url_https": "https://pbs.twimg.com/media/rt.jpg"}]
		}
	}`)
	if items := parseSyndicationMedia(result, ParseOptions{}); len(items) != 0 {
		t.Fatalf("expected 0 media for syndication retweet when IncludeNestedTweets=false, got %#v", items)
	}
	if items := parseSyndicationMedia(result, ParseOptions{IncludeNestedTweets: true}); len(items) != 1 {
		t.Fatalf("expected 1 media for syndication retweet when IncludeNestedTweets=true, got %#v", items)
	}
}

func TestSyndicationMediaMergesPhotoURLForms(t *testing.T) {
	result := gjson.Parse(`{
		"mediaDetails": [{"type": "photo", "media_url_https": "https://pbs.twimg.com/media/shared.jpg"}],
		"photos": [{"url": "https://pbs.twimg.com/media/shared?format=jpg"}]
	}`)
	items := parseSyndicationMedia(result, ParseOptions{})
	if len(items) != 1 {
		t.Fatalf("media = %#v, want one photo", items)
	}
}

func TestMediaFromDetailRejectsNonTwimgURL(t *testing.T) {
	twimg := gjson.Parse(`{
		"id_str": "p1",
		"type": "photo",
		"media_url_https": "https://pbs.twimg.com/media/example.jpg"
	}`)
	parsed := mediaFromDetail(twimg)
	if parsed.URL != "https://pbs.twimg.com/media/example.jpg" || parsed.BestURL != "https://pbs.twimg.com/media/example.jpg" {
		t.Fatalf("twimg photo not preserved: %#v", parsed)
	}

	evil := gjson.Parse(`{
		"id_str": "p2",
		"type": "photo",
		"media_url_https": "https://attacker.example/example.jpg"
	}`)
	parsed = mediaFromDetail(evil)
	if parsed.URL != "" || parsed.BestURL != "" || parsed.PreviewURL != "" {
		t.Fatalf("non-twimg photo not rejected: %#v", parsed)
	}
}

func TestMediaFromDetailRejectsNonTwimgVideoVariant(t *testing.T) {
	item := gjson.Parse(`{
		"id_str": "v1",
		"type": "video",
		"media_url_https": "https://pbs.twimg.com/media/video-poster.jpg",
		"video_info": {"variants": [
			{"bitrate": 832000, "content_type": "video/mp4", "url": "https://pbs.twimg.com/media/low.mp4"},
			{"bitrate": 2176000, "content_type": "video/mp4", "url": "https://attacker.example/high.mp4"}
		]}
	}`)
	parsed := mediaFromDetail(item)
	if parsed.BestURL != "https://pbs.twimg.com/media/low.mp4" {
		t.Fatalf("best URL should fall back to twimg variant, got %q (variants %#v)", parsed.BestURL, parsed.Variants)
	}
	for _, variant := range parsed.Variants {
		if !isTwimgMediaURL(variant.URL) {
			t.Fatalf("non-twimg variant URL leaked into Variants: %#v", parsed.Variants)
		}
	}

	allEvil := gjson.Parse(`{
		"id_str": "v2",
		"type": "video",
		"media_url_https": "https://attacker.example/poster.jpg",
		"video_info": {"variants": [
			{"bitrate": 2176000, "content_type": "video/mp4", "url": "https://attacker.example/high.mp4"}
		]}
	}`)
	parsed = mediaFromDetail(allEvil)
	if parsed.BestURL != "" || parsed.URL != "" || len(parsed.Variants) != 0 {
		t.Fatalf("all-non-twimg video not fully rejected: %#v", parsed)
	}
}

func TestBestVariantSkipsNonTwimgHosts(t *testing.T) {
	got := BestVariant([]MediaVariant{
		{URL: "https://attacker.example/high.mp4", ContentType: "video/mp4", Bitrate: 99999999},
		{URL: "https://video.twimg.com/low.mp4", ContentType: "video/mp4", Bitrate: 832000},
	})
	if got.URL != "https://video.twimg.com/low.mp4" {
		t.Fatalf("unexpected best URL: %q", got.URL)
	}
	empty := BestVariant([]MediaVariant{
		{URL: "https://attacker.example/high.mp4", ContentType: "video/mp4", Bitrate: 99999999},
	})
	if empty.URL != "" {
		t.Fatalf("all-non-twimg variants should yield empty best, got %q", empty.URL)
	}
}

func TestParseSyndicationMediaRejectsNonTwimgPhotos(t *testing.T) {
	result := gjson.Parse(`{
		"photos": [
			{"url": "https://pbs.twimg.com/media/ok.jpg"},
			{"url": "https://attacker.example/evil.jpg"}
		]
	}`)
	media := parseSyndicationMedia(result, ParseOptions{})
	if len(media) != 1 || media[0].BestURL != "https://pbs.twimg.com/media/ok.jpg" {
		t.Fatalf("unexpected photos media: %#v", media)
	}
}

func TestParseTweetLinkWithClientUsesProvidedClient(t *testing.T) {
	// M1：单推解析应使用调用方注入的 client（httpapi 用它带配置代理）。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"__typename": "Tweet",
			"id_str": "101",
			"text": "via client",
			"user": {"id_str": "u1", "name": "A", "screen_name": "a"},
			"mediaDetails": [{"id_str": "m1", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/x.jpg"}]
		}`))
	}))
	defer server.Close()

	service := NewService()
	service.syndicationURL = server.URL
	// 故意不设置 service.client（保持 nil→DefaultClient 路径）；传入的 client 必须被使用。
	tweet, err := service.ParseTweetLinkWithClient(context.Background(), "https://x.com/a/status/101", server.Client(), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseTweetLinkWithClient: %v", err)
	}
	if tweet.ID != "101" {
		t.Fatalf("tweet id = %q, want 101", tweet.ID)
	}
}

func TestBestVariantNeverPicksHLSPlaylist(t *testing.T) {
	// 没有 mp4 时不能退回 m3u8：仓库里没有 HLS 处理，下载到的只是一个文本播放列表。
	got := BestVariant([]MediaVariant{
		{URL: "https://video.twimg.com/ext_tw_video/1/pl/playlist.m3u8", ContentType: "application/x-mpegURL"},
	})
	if got.URL != "" {
		t.Fatalf("BestVariant picked %q, want no variant when only HLS is available", got.URL)
	}
}

func TestVideoWithoutPlayableVariantHasNoDownloadURL(t *testing.T) {
	item := gjson.Parse(`{
		"id_str": "m1",
		"type": "video",
		"media_url_https": "https://pbs.twimg.com/ext_tw_video_thumb/1/pu/img/thumb.jpg",
		"video_info": {"variants": [
			{"content_type": "application/x-mpegURL", "url": "https://video.twimg.com/ext_tw_video/1/pl/playlist.m3u8"}
		]}
	}`)
	media := mediaFromDetail(item)
	// 缩略图只能作预览：拿它当视频下载，会把一张 jpg 当成视频存档并标记为已完成。
	if media.BestURL != "" {
		t.Fatalf("BestURL = %q, want empty for a video without mp4 variants", media.BestURL)
	}
	if media.PreviewURL == "" {
		t.Fatal("thumbnail should still be kept as the preview")
	}
	tweet := TweetData{Media: []Media{media}}
	if urls := tweet.BestMediaURLs(); len(urls) != 0 {
		t.Fatalf("BestMediaURLs = %v, want no download URL for an unplayable video", urls)
	}
	if got := MediaDownloadURL(media); got != "" {
		t.Fatalf("MediaDownloadURL = %q, want empty for an unplayable video", got)
	}
}

func TestMediaDownloadURLForPhotoAndVideo(t *testing.T) {
	photo := Media{Type: MediaPhoto, URL: "https://pbs.twimg.com/media/a.jpg"}
	if got := MediaDownloadURL(photo); got != photo.URL {
		t.Fatalf("photo download URL = %q", got)
	}
	video := Media{Type: MediaVideo, URL: "https://pbs.twimg.com/ext_tw_video_thumb/t.jpg", BestURL: "https://video.twimg.com/v.mp4"}
	if got := MediaDownloadURL(video); got != video.BestURL {
		t.Fatalf("video download URL = %q", got)
	}
	legacy := Media{Type: MediaVideo, Variants: []MediaVariant{
		{URL: "https://video.twimg.com/p.m3u8", ContentType: "application/x-mpegURL"},
		{URL: "https://video.twimg.com/v.mp4", ContentType: "video/mp4", Bitrate: 1},
	}}
	if got := MediaDownloadURL(legacy); got != "https://video.twimg.com/v.mp4" {
		t.Fatalf("legacy payload without BestURL: download URL = %q, want the mp4 variant", got)
	}
}

func TestLinkPreviewCardIsNotTweetMedia(t *testing.T) {
	// 普通链接卡片（summary_large_image）的配图不是推文媒体：纯链接推文不应解析出"照片"。
	result := gjson.Parse(`{
		"__typename": "Tweet",
		"rest_id": "102",
		"core": {"user_results": {"result": {"rest_id": "u1", "legacy": {"name": "OpenAI", "screen_name": "openai"}}}},
		"legacy": {"full_text": "read this https://t.co/x", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
		"card": {"legacy": {"name": "summary_large_image", "binding_values": [
			{"key": "thumbnail_image_large", "value": {"image_value": {"url": "https://pbs.twimg.com/card_img/1/abc?format=jpg&name=800x419", "width": 800, "height": 419}, "type": "IMAGE"}},
			{"key": "title", "value": {"string_value": "An article", "type": "STRING"}},
			{"key": "site", "value": {"user_value": {"id_str": "9"}, "type": "USER"}}
		]}}
	}`)
	tweet, err := TweetFromGraphQLResult("", "openai", "102", result)
	if err != nil {
		t.Fatalf("TweetFromGraphQLResult returned error: %v", err)
	}
	if urls := tweet.BestMediaURLs(); len(urls) != 0 {
		t.Fatalf("link preview card produced media %v, want none", urls)
	}
}

// TestUnifiedCardFallbackMergesVariantsOfSameVideo：卡片兜底扫描会把同一个视频的每个
// 清晰度变体都扫成一条媒体，导致同一个视频被下载多份。同一个媒体 ID 的变体只能保留一条，
// 并且保留分辨率最高的那个（而不是先出现的那个）；不同媒体 ID 的视频仍各自保留。
func TestUnifiedCardFallbackMergesVariantsOfSameVideo(t *testing.T) {
	low := "https://video.twimg.com/ext_tw_video/123/pu/vid/avc1/640x360/low.mp4"
	high := "https://video.twimg.com/ext_tw_video/123/pu/vid/avc1/1280x720/high.mp4"
	other := "https://video.twimg.com/ext_tw_video/456/pu/vid/avc1/640x360/other.mp4"
	bindings := map[string]string{
		"json":       `{"component_objects": {"media": {"data": {"variants": [` + strconv.Quote(low) + `, ` + strconv.Quote(high) + `, ` + strconv.Quote(other) + `]}}}}`,
		"plain text": "variants " + low + " " + high + " " + other,
	}
	for name, unifiedCard := range bindings {
		t.Run(name, func(t *testing.T) {
			result := gjson.Parse(`{
				"__typename": "Tweet",
				"rest_id": "104",
				"core": {"user_results": {"result": {"rest_id": "u1", "legacy": {"name": "OpenAI", "screen_name": "openai"}}}},
				"legacy": {"full_text": "card video", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
				"card": {"legacy": {"binding_values": [
					{"key": "unified_card", "value": {"string_value": ` + strconv.Quote(unifiedCard) + `}}
				]}}
			}`)
			tweet, err := TweetFromGraphQLResult("", "openai", "104", result)
			if err != nil {
				t.Fatalf("TweetFromGraphQLResult returned error: %v", err)
			}
			urls := tweet.BestMediaURLs()
			want := []string{high, other}
			if len(urls) != len(want) {
				t.Fatalf("media URLs = %#v, want %#v", urls, want)
			}
			for index := range want {
				if urls[index] != want[index] {
					t.Fatalf("media URLs = %#v, want %#v", urls, want)
				}
			}
		})
	}
}

func TestUnifiedCardFallbackIgnoresProfileImages(t *testing.T) {
	unifiedCard := `{
		"component_objects": {
			"details": {"data": {"title": {"content": "App"}}},
			"media": {"data": {"image_url": "https://pbs.twimg.com/media/card-image.jpg?format=jpg&name=large"}}
		},
		"users": {"9": {"profile_image_url_https": "https://pbs.twimg.com/profile_images/1/avatar_normal.jpg", "profile_banner_url": "https://pbs.twimg.com/profile_banners/9/1"}}
	}`
	result := gjson.Parse(`{
		"__typename": "Tweet",
		"rest_id": "103",
		"core": {"user_results": {"result": {"rest_id": "u1", "legacy": {"name": "OpenAI", "screen_name": "openai"}}}},
		"legacy": {"full_text": "card", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
		"card": {"legacy": {"binding_values": [
			{"key": "unified_card", "value": {"string_value": ` + strconv.Quote(unifiedCard) + `}}
		]}}
	}`)
	tweet, err := TweetFromGraphQLResult("", "openai", "103", result)
	if err != nil {
		t.Fatalf("TweetFromGraphQLResult returned error: %v", err)
	}
	urls := tweet.BestMediaURLs()
	if len(urls) != 1 || urls[0] != "https://pbs.twimg.com/media/card-image.jpg?format=jpg&name=large" {
		t.Fatalf("media urls = %#v, want only the card media image (no avatar/banner)", urls)
	}
}

func TestExtractTweetURLAcceptsMobileHosts(t *testing.T) {
	for _, raw := range []string{
		"https://mobile.twitter.com/openai/status/123",
		"https://mobile.x.com/openai/status/123",
		"https://www.x.com/openai/status/123",
	} {
		user, id, err := ExtractTweetURL(raw)
		if err != nil || user != "openai" || id != "123" {
			t.Errorf("ExtractTweetURL(%q) = %q, %q, %v", raw, user, id, err)
		}
	}
	if _, _, err := ExtractTweetURL("https://evil.x.com.example/openai/status/123"); err == nil {
		t.Error("lookalike host must be rejected")
	}
}

func TestSyndicationTombstoneIsReportedAsUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"__typename":"TweetTombstone","tombstone":{"text":{"text":"This Post was deleted"}}}`))
	}))
	defer server.Close()
	service := NewService()
	service.syndicationURL = server.URL
	// 已删除推文不能被当成"一条没有媒体的推文"：用户需要看到推文不可用。
	_, err := service.ParseTweetLinkWithClient(context.Background(), "https://x.com/openai/status/1349129669258448897", nil, ParseOptions{})
	if err == nil || !strings.Contains(err.Error(), "不可用") {
		t.Fatalf("err = %v, want an unavailable-tweet error", err)
	}
}

func TestParseAuthorReadsCoreFields(t *testing.T) {
	// X 已把 screen_name / name 从 user_results.result.legacy 迁到 result.core；
	// 新旧两种结构都要能解析。
	result := gjson.Parse(`{"rest_id": "u1", "core": {"screen_name": "openai", "name": "OpenAI"}, "legacy": {}}`)
	author := parseAuthor(result, "fallback")
	if author.ScreenName != "openai" || author.Name != "OpenAI" {
		t.Fatalf("author = %+v, want core.screen_name/core.name", author)
	}
	legacy := gjson.Parse(`{"rest_id": "u1", "legacy": {"screen_name": "old", "name": "Old"}}`)
	if author := parseAuthor(legacy, "fallback"); author.ScreenName != "old" || author.Name != "Old" {
		t.Fatalf("legacy author = %+v", author)
	}
}

func TestSyndicationTokenMatchesFrontendGolden(t *testing.T) {
	// 黄金值由 X 前端等价算法在 Node 中生成：
	// ((Number(id)/1e15)*Math.PI).toString(36).replace(/(0+|\.)/g,"")
	cases := map[string]string{
		"20":                  "6dq1a2xwd93",
		"1349129669258448897": "39qeyy97t9x",
		"1234567890123456789": "2zqic77uqyk",
		"1580000000000000000": "3tvpsgldru",
		"999999999999999999":  "2f9lc2ug9mm",
		"1111111111111111111": "2oynpf5u2p5",
		"1834484144308728205": "4g379ocr8tv",
		"1580676752465002496": "3txubufjgku",
	}
	for id, want := range cases {
		if got := syndicationToken(id); got != want {
			t.Fatalf("syndicationToken(%s) = %q, want %q", id, got, want)
		}
	}
	if got := syndicationToken("not-a-number"); got != "" {
		t.Fatalf("non-numeric id token = %q, want empty", got)
	}
}

func TestQualityFromURLParsesResolution(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://video.twimg.com/ext_tw_video/123/pu/vid/1280x720/abc.mp4", "1280x720"},
		{"https://video.twimg.com/ext_tw_video/123/pu/vid/640x360/abc.mp4?tag=12", "640x360"},
		{"https://video.twimg.com/ext_tw_video/123/pu/vid/abc.mp4", ""},
		{"https://pbs.twimg.com/media/abc.jpg", ""},
		{"not a url", ""},
	}
	for _, tc := range cases {
		if got := qualityFromURL(tc.raw); got != tc.want {
			t.Fatalf("qualityFromURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestMediaIDSnowflakeFirstAndStableHashFallback(t *testing.T) {
	withID := gjson.Parse(`{"id_str":"1234567890","type":"photo","media_url_https":"https://pbs.twimg.com/media/abc.jpg"}`)
	if media := mediaFromDetail(withID); media.ID != "1234567890" {
		t.Fatalf("media ID = %q, want snowflake id", media.ID)
	}
	withoutID := gjson.Parse(`{"type":"photo","media_url_https":"https://pbs.twimg.com/media/abc.jpg"}`)
	first := mediaFromDetail(withoutID)
	if !strings.HasPrefix(first.ID, "url-") {
		t.Fatalf("fallback media ID = %q, want url-<hash>", first.ID)
	}
	if second := mediaFromDetail(withoutID); second.ID != first.ID {
		t.Fatalf("fallback media ID not stable: %q vs %q", first.ID, second.ID)
	}
	// 同一媒体的不同 URL 写法（.jpg 与 ?format=jpg）应得到同一个稳定 ID。
	urlA := mediaFromURL("https://pbs.twimg.com/media/abc.jpg")
	urlB := mediaFromURL("https://pbs.twimg.com/media/abc?format=jpg")
	if urlA.ID == "" || urlA.ID != urlB.ID {
		t.Fatalf("equivalent media URLs got different IDs: %q vs %q", urlA.ID, urlB.ID)
	}
	// syndication photos 不再用会漂移的 photo-N 序号。
	payload := gjson.Parse(`{"photos":[{"url":"https://pbs.twimg.com/media/abc.jpg"}]}`)
	items := parseSyndicationMedia(payload, ParseOptions{})
	if len(items) != 1 || !strings.HasPrefix(items[0].ID, "url-") {
		t.Fatalf("syndication photo ID = %+v, want stable url-<hash>", items)
	}
}

func TestParseSyndicationTweetDoesNotMutateClientEnforcesRedirectAndLimit(t *testing.T) {
	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://attacker.example/other", http.StatusFound)
	}))
	defer redirectServer.Close()

	service := NewService()
	service.syndicationURL = redirectServer.URL
	callerCheckCalled := false
	callerClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			callerCheckCalled = true
			return nil
		},
	}
	origCheck := callerClient.CheckRedirect
	origTransport := callerClient.Transport

	if _, err := service.ParseTweetLinkWithClient(context.Background(), "https://x.com/a/status/101", callerClient, ParseOptions{}); err == nil {
		t.Fatal("expected foreign redirect from syndication endpoint to be rejected")
	}
	if callerCheckCalled {
		t.Fatal("restricted redirect check should reject before caller CheckRedirect runs")
	}
	if callerClient.Transport != origTransport || callerClient.CheckRedirect == nil {
		t.Fatal("caller http.Client was mutated")
	}
	// Verify callerClient.CheckRedirect is still the original function.
	_ = origCheck(nil, nil)
	if !callerCheckCalled {
		t.Fatal("callerClient.CheckRedirect was replaced")
	}

	// Oversized response body (>4MB) must return ErrBodyTooLarge instead of silent truncation.
	largeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bytes.Repeat([]byte{'a'}, (4<<20)+10))
	}))
	defer largeServer.Close()
	service.syndicationURL = largeServer.URL
	if _, err := service.ParseTweetLinkWithClient(context.Background(), "https://x.com/a/status/102", largeServer.Client(), ParseOptions{}); !errors.Is(err, httpx.ErrBodyTooLarge) {
		t.Fatalf("oversized syndication err = %v, want ErrBodyTooLarge", err)
	}
}

func TestGraphQLVideoDeduplicatesThumbnailPhoto(t *testing.T) {
	result := gjson.Parse(`{
		"__typename": "Tweet",
		"rest_id": "300",
		"core": {"user_results": {"result": {"legacy": {"name": "User", "screen_name": "user"}}}},
		"legacy": {
			"full_text": "video tweet",
			"created_at": "Tue Jan 12 23:02:33 +0000 2021",
			"extended_entities": {"media": [{
				"id_str": "999000",
				"type": "video",
				"media_url_https": "https://pbs.twimg.com/ext_tw_video_thumb/999000/pu/img/thumb.jpg",
				"video_info": {"variants": [
					{"bitrate": 2176000, "content_type": "video/mp4", "url": "https://video.twimg.com/ext_tw_video/999000/pu/vid/1280x720/v.mp4"}
				]}
			}]},
			"entities": {"media": [{
				"id_str": "999000",
				"type": "photo",
				"media_url_https": "https://pbs.twimg.com/ext_tw_video_thumb/999000/pu/img/thumb.jpg"
			}]}
		}
	}`)
	tweet, err := TweetFromGraphQLResult("", "user", "300", result)
	if err != nil {
		t.Fatalf("TweetFromGraphQLResult: %v", err)
	}
	if len(tweet.Media) != 1 || tweet.Media[0].Type != MediaVideo {
		t.Fatalf("expected 1 video media without duplicate thumbnail photo, got %#v", tweet.Media)
	}
}

func TestIsPhotoMediaURLBlocksTrailingDotAndDotDotTraversal(t *testing.T) {
	if isPhotoMediaURL("https://pbs.twimg.com./profile_images/1/avatar.jpg") {
		t.Fatal("trailing dot pbs.twimg.com. must not bypass profile_images check")
	}
	if isPhotoMediaURL("https://pbs.twimg.com/media/../profile_images/1/avatar.jpg") {
		t.Fatal("dot-dot traversal must not bypass /media/ prefix check")
	}
	if !isPhotoMediaURL("https://pbs.twimg.com/media/abc.jpg") {
		t.Fatal("valid pbs.twimg.com/media/ path rejected")
	}
}

func TestCollectMediaURLsHandlesEscapedUnicodeQuery(t *testing.T) {
	unifiedCard := `{"component_objects":{"c1":{"data":{"image_url":"https://pbs.twimg.com/media/abc?name=small&format=jpg"}}}}`
	result := gjson.Parse(`{
		"__typename": "Tweet",
		"rest_id": "400",
		"core": {"user_results": {"result": {"legacy": {"name": "User", "screen_name": "user"}}}},
		"legacy": {"full_text": "card", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
		"card": {"legacy": {"binding_values": [
			{"key": "unified_card", "value": {"string_value": ` + strconv.Quote(unifiedCard) + `}}
		]}}
	}`)
	tweet, err := TweetFromGraphQLResult("", "user", "400", result)
	if err != nil {
		t.Fatalf("TweetFromGraphQLResult: %v", err)
	}
	urls := tweet.BestMediaURLs()
	want := "https://pbs.twimg.com/media/abc?name=small&format=jpg"
	if len(urls) != 1 || urls[0] != want {
		t.Fatalf("urls = %#v, want [%q]", urls, want)
	}
}

func TestTweetRelationsSkipNullAndEmptyObjects(t *testing.T) {
	gql := gjson.Parse(`{
		"rest_id": "500",
		"legacy": {"full_text": "main", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
		"quoted_tweet_results": {"result": null},
		"quoted_status_result": {"result": {"rest_id": "501", "legacy": {"full_text": "quoted", "created_at": "Tue Jan 12 23:01:33 +0000 2021"}}}
	}`)
	tweet, err := TweetFromGraphQLResultWithOptions("", "user", "500", gql, ParseOptions{RequireRelated: true})
	if err != nil || tweet.QuotedTweetID != "501" || len(tweet.Related) != 1 {
		t.Fatalf("GraphQL null relation not skipped: %+v, %v", tweet, err)
	}

	syn := gjson.Parse(`{
		"id_str": "500",
		"text": "main",
		"created_at": "2026-11-10T12:00:00.000Z",
		"user": {"id_str": "1", "screen_name": "user"},
		"quoted_tweet": {},
		"quoted_status": {"id_str": "501", "text": "quoted", "created_at": "2026-11-10T11:00:00.000Z", "user": {"id_str": "2", "screen_name": "other"}}
	}`)
	synTweet, err := tweetFromSyndication("", "user", "500", syn, ParseOptions{RequireRelated: true})
	if err != nil || synTweet.QuotedTweetID != "501" || len(synTweet.Related) != 1 {
		t.Fatalf("syndication empty relation not skipped: %+v, %v", synTweet, err)
	}
}

func TestBestVariantIsMP4VariantPatternAndV8Base36Overflow(t *testing.T) {
	// Bitrate tie broken by resolutionPixels.
	best := BestVariant([]MediaVariant{
		{URL: "https://video.twimg.com/ext_tw_video/1/pu/vid/640x360/low.mp4", ContentType: "video/mp4", Bitrate: 0},
		{URL: "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/high.mp4", ContentType: "video/mp4", Bitrate: 0},
	})
	if best.URL != "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/high.mp4" {
		t.Fatalf("BestVariant tie-break = %q, want 1280x720", best.URL)
	}

	if isMP4Variant(MediaVariant{URL: "https://video.twimg.com/clip.mp4/playlist.m3u8", ContentType: "application/x-mpegURL"}) {
		t.Fatal("non-mp4 ContentType must be rejected")
	}
	if isMP4Variant(MediaVariant{URL: "https://video.twimg.com/clip.mp4.m3u8"}) {
		t.Fatal(".mp4.m3u8 must be rejected")
	}
	if !mediaURLPattern.MatchString("HTTPS://PBS.TWIMG.COM/media/foo.jpg") {
		t.Fatal("mediaURLPattern must match case-insensitively")
	}
	if _, ok := v8Base36(1e20); ok {
		t.Fatal("v8Base36(1e20) should return ok=false rather than overflowing int64")
	}
}

func TestExtractTweetURLRestrictsScreenNameAndWebStatus(t *testing.T) {
	for _, raw := range []string{
		"https://x.com/i/web/status/12345",
		"https://x.com/I/WEB/status/12345?s=20",
		"https://twitter.com/i/web/status/12345",
	} {
		user, id, err := ExtractTweetURL(raw)
		if err != nil || user != "" || id != "12345" {
			t.Fatalf("ExtractTweetURL(%q) = (%q, %q, %v), want (\"\", \"12345\", nil)", raw, user, id, err)
		}
	}
	for _, invalid := range []string{
		"https://x.com/../status/12345",
		"https://x.com/./status/12345",
		"https://x.com/user-name/status/12345",
		"https://x.com/abcdefghijklmnop/status/12345",
		"https://x.com/a%2Fb/status/12345",
	} {
		if user, id, err := ExtractTweetURL(invalid); err == nil {
			t.Fatalf("ExtractTweetURL(%q) = (%q, %q, nil), want error", invalid, user, id)
		}
	}
	for _, badFallback := range []string{"..", ".", "i/web", "bad-name", "abcdefghijklmnop"} {
		if author := parseAuthor(gjson.Parse(`{}`), badFallback); author.ScreenName != "" {
			t.Fatalf("parseAuthor fallback %q leaked into ScreenName=%q", badFallback, author.ScreenName)
		}
	}
}

func TestMediaFromURLInspectsPathExtensionOnly(t *testing.T) {
	for _, bypass := range []string{
		"https://pbs.twimg.com/profile_images/1/avatar.jpg?x=.mp4",
		"https://pbs.twimg.com/profile_images/1/avatar.jpg#.mp4",
		"https://pbs.twimg.com/card_img/1/banner.png?fake=.mp4",
	} {
		if m := mediaFromURL(bypass); m.URL != "" || m.BestURL != "" {
			t.Fatalf("mediaFromURL(%q) = %+v, want empty (must not bypass photo whitelist via query/fragment .mp4)", bypass, m)
		}
	}
	video := mediaFromURL("https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/clip.mp4?tag=12")
	if video.Type != MediaVideo || video.BestURL == "" {
		t.Fatalf("mediaFromURL valid mp4 = %+v, want MediaVideo", video)
	}
}

func TestMediaURLPatternTightBoundaries(t *testing.T) {
	text := `{"u":"https://pbs.twimg.com/media/abc.jpg","v":"https://video.twimg.com/ext_tw_video/1/v.mp4"}; see (https://pbs.twimg.com/media/def.png), https://pbs.twimg.com/media/ghi.jpg! https://pbs.twimg.com/media/jkl.jpg... https://pbs.twimg.com.evil.com/media/nope.jpg`
	got := mediaURLPattern.FindAllString(text, -1)
	want := []string{
		"https://pbs.twimg.com/media/abc.jpg",
		"https://video.twimg.com/ext_tw_video/1/v.mp4",
		"https://pbs.twimg.com/media/def.png",
		"https://pbs.twimg.com/media/ghi.jpg",
		"https://pbs.twimg.com/media/jkl.jpg",
	}
	if len(got) != len(want) {
		t.Fatalf("mediaURLPattern.FindAllString = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("match[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSyndicationWrappedUnavailableRelationsAndBodyMissingStubs(t *testing.T) {
	// Wrapped tombstones under quoted_status_result / retweeted_status_result must retain IDs from unwrapped result.
	wrappedTombstones := gjson.Parse(`{
		"id_str": "1422692337499660290",
		"text": "main tweet",
		"created_at": "2026-11-10T12:00:00.000Z",
		"user": {"id_str": "1", "screen_name": "alice"},
		"quoted_status_result": {"result": {"__typename": "TweetUnavailable", "id_str": "701"}},
		"retweeted_status_result": {"result": {"__typename": "TweetTombstone", "rest_id": "702"}}
	}`)
	tweet, err := tweetFromSyndication("", "alice", "1422692337499660290", wrappedTombstones, ParseOptions{RequireRelated: true})
	if err != nil {
		t.Fatalf("wrapped tombstones failed: %v", err)
	}
	if tweet.QuotedTweetID != "701" || tweet.RetweetedTweetID != "702" {
		t.Fatalf("wrapped tombstone IDs lost: quoted=%q retweeted=%q", tweet.QuotedTweetID, tweet.RetweetedTweetID)
	}
	if len(tweet.Related) != 0 {
		t.Fatalf("unavailable relations should not be added to Related: %+v", tweet.Related)
	}

	// Body-less top-level syndication stub under RequireRelated must fail with errTweetBodyMissing.
	bodyless := gjson.Parse(`{"id_str": "1422678915915583489"}`)
	if _, err := tweetFromSyndication("", "alice", "", bodyless, ParseOptions{RequireRelated: true}); !errors.Is(err, errTweetBodyMissing) {
		t.Fatalf("body-less top-level syndication err = %v, want errTweetBodyMissing", err)
	}

	// Top-level syndication tweet with article and no text field must still succeed under RequireRelated.
	articleOnly := gjson.Parse(`{
		"id_str": "1422678915915583489",
		"created_at": "2026-11-10T12:00:00.000Z",
		"article": {"title": "Article Only"}
	}`)
	if artTweet, err := tweetFromSyndication("", "alice", "", articleOnly, ParseOptions{RequireRelated: true}); err != nil || artTweet.Text != "Article Only" {
		t.Fatalf("article-only syndication under RequireRelated: tweet=%+v err=%v", artTweet, err)
	}

	// Nested body-less syndication stub under RequireRelated must keep relation ID without failing or archiving stub.
	nestedStub := gjson.Parse(`{
		"id_str": "1422692337499660290",
		"text": "main tweet",
		"created_at": "2026-11-10T12:00:00.000Z",
		"quoted_status_result": {"result": {"id_str": "1422678915915583489"}}
	}`)
	tweet, err = tweetFromSyndication("", "alice", "", nestedStub, ParseOptions{RequireRelated: true})
	if err != nil {
		t.Fatalf("nested body-less syndication stub failed parent: %v", err)
	}
	if tweet.QuotedTweetID != "1422678915915583489" || len(tweet.Related) != 0 {
		t.Fatalf("nested stub result: quoted=%q related=%+v", tweet.QuotedTweetID, tweet.Related)
	}
}

func TestCollectSyndicationMediaIncludesWrappedResultKeys(t *testing.T) {
	for _, key := range []string{
		"quoted_status_result",
		"quoted_tweet_result",
		"retweeted_status_result",
		"retweeted_tweet_result",
	} {
		t.Run(key, func(t *testing.T) {
			payload := gjson.Parse(`{
				"id_str": "600",
				"text": "outer",
				"created_at": "2026-11-10T12:00:00.000Z",
				"` + key + `": {"result": {
					"id_str": "601",
					"text": "inner",
					"created_at": "2026-11-10T11:00:00.000Z",
					"mediaDetails": [{"id_str": "m1", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/wrapped.jpg"}]
				}}
			}`)
			if items := parseSyndicationMedia(payload, ParseOptions{IncludeNestedTweets: false}); len(items) != 0 {
				t.Fatalf("IncludeNestedTweets=false produced %+v, want empty", items)
			}
			items := parseSyndicationMedia(payload, ParseOptions{IncludeNestedTweets: true})
			if len(items) != 1 || items[0].BestURL != "https://pbs.twimg.com/media/wrapped.jpg" {
				t.Fatalf("IncludeNestedTweets=true for %s = %+v, want wrapped.jpg", key, items)
			}
		})
	}
}

func TestParseUnifiedCardMediaIteratesObjectContainersInOrder(t *testing.T) {
	// destination_objects appears first in JSON, component_objects second; both are JSON objects.
	// Iterating component_objects before destination_objects should pick comp-1 before dest-1.
	unifiedCard := `{
		"destination_objects": {
			"dest-obj": {"data": {"media_id": "dest-1"}}
		},
		"component_objects": {
			"comp-obj": {"data": {"media_id": "comp-1"}}
		}
	}`
	card := gjson.Parse(`{
		"legacy": {
			"media_entities": {
				"comp-1": {"id_str": "comp-1", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/comp.jpg"},
				"dest-1": {"id_str": "dest-1", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/dest.jpg"}
			},
			"binding_values": [
				{"key": "unified_card", "value": {"string_value": ` + strconv.Quote(unifiedCard) + `}}
			]
		}
	}`)
	media := parseCardMedia(card)
	if len(media) != 2 {
		t.Fatalf("media count = %d (%+v), want 2", len(media), media)
	}
	if media[0].ID != "comp-1" || media[1].ID != "dest-1" {
		t.Fatalf("media order = [%s, %s], want [comp-1, dest-1]", media[0].ID, media[1].ID)
	}
}

func TestAppendUniqueMediaPlayableVideoReplacesUnplayableHLSOnly(t *testing.T) {
	thumbURL := "https://pbs.twimg.com/ext_tw_video_thumb/42/pu/img/thumb.jpg"
	hlsURL := "https://video.twimg.com/ext_tw_video/42/pl/playlist.m3u8"
	mp4URL := "https://video.twimg.com/ext_tw_video/42/pu/vid/1280x720/clip.mp4"

	t.Run("match_by_snowflake_id", func(t *testing.T) {
		items := []Media{}
		seen := map[string]struct{}{}
		appendUniqueMedia(&items, seen, []Media{{
			ID:         "42",
			Type:       MediaVideo,
			URL:        thumbURL,
			PreviewURL: thumbURL,
			BestURL:    "",
			Variants:   []MediaVariant{{URL: hlsURL, ContentType: "application/x-mpegURL"}},
		}})
		appendUniqueMedia(&items, seen, []Media{{
			ID:         "42",
			Type:       MediaVideo,
			URL:        thumbURL,
			PreviewURL: thumbURL,
			BestURL:    mp4URL,
			Variants:   []MediaVariant{{URL: mp4URL, ContentType: "video/mp4", Bitrate: 2176000}},
		}})
		if len(items) != 1 || items[0].BestURL != mp4URL {
			t.Fatalf("items = %+v, want single playable video", items)
		}
	})

	t.Run("match_by_preview_url_without_snowflake_id", func(t *testing.T) {
		items := []Media{}
		seen := map[string]struct{}{}
		appendUniqueMedia(&items, seen, []Media{{
			ID:         "url-hls-only",
			Type:       MediaVideo,
			URL:        thumbURL,
			PreviewURL: thumbURL,
			BestURL:    "",
			Variants:   []MediaVariant{{URL: hlsURL, ContentType: "application/x-mpegURL"}},
		}})
		appendUniqueMedia(&items, seen, []Media{{
			ID:         "url-playable",
			Type:       MediaVideo,
			URL:        thumbURL,
			PreviewURL: thumbURL,
			BestURL:    mp4URL,
		}})
		if len(items) != 1 || items[0].BestURL != mp4URL {
			t.Fatalf("items = %+v, want single playable video replacing HLS-only by PreviewURL", items)
		}
	})

	t.Run("playable_first_ignores_later_unplayable", func(t *testing.T) {
		items := []Media{}
		seen := map[string]struct{}{}
		appendUniqueMedia(&items, seen, []Media{{
			ID:         "42",
			Type:       MediaVideo,
			URL:        thumbURL,
			PreviewURL: thumbURL,
			BestURL:    mp4URL,
		}})
		appendUniqueMedia(&items, seen, []Media{{
			ID:       "42",
			Type:     MediaVideo,
			BestURL:  "",
			Variants: []MediaVariant{{URL: hlsURL, ContentType: "application/x-mpegURL"}},
		}})
		if len(items) != 1 || items[0].BestURL != mp4URL {
			t.Fatalf("items = %+v, want playable video preserved without duplicate unplayable", items)
		}
	})
}

func TestTweetFromResultLegacyIDFallbackAndSkipSelfReferencingRelations(t *testing.T) {
	// Missing rest_id falls back to legacy.id_str.
	legacyIDOnly := gjson.Parse(`{
		"legacy": {
			"id_str": "800",
			"full_text": "legacy id tweet",
			"created_at": "Tue Jan 12 23:02:33 +0000 2021"
		}
	}`)
	tweet, err := TweetFromGraphQLResultWithOptions("", "alice", "", legacyIDOnly, ParseOptions{RequireRelated: true})
	if err != nil || tweet.ID != "800" {
		t.Fatalf("legacy.id_str fallback: tweet=%+v err=%v", tweet, err)
	}

	// Self-referencing quoted relation (both full tweet and unavailable stub) must not set QuotedTweetID or Related.
	selfRefGQL := gjson.Parse(`{
		"rest_id": "801",
		"legacy": {"full_text": "self ref", "created_at": "Tue Jan 12 23:02:33 +0000 2021"},
		"quoted_status_result": {"result": {"rest_id": "801", "legacy": {"full_text": "self ref", "created_at": "Tue Jan 12 23:02:33 +0000 2021"}}},
		"retweeted_status_result": {"result": {"__typename": "TweetUnavailable", "rest_id": "801"}}
	}`)
	tweet, err = TweetFromGraphQLResultWithOptions("", "alice", "", selfRefGQL, ParseOptions{RequireRelated: true})
	if err != nil {
		t.Fatalf("selfRefGQL failed: %v", err)
	}
	if tweet.QuotedTweetID != "" || tweet.RetweetedTweetID != "" || len(tweet.Related) != 0 {
		t.Fatalf("self-referencing GraphQL relations not skipped: quoted=%q retweeted=%q related=%+v", tweet.QuotedTweetID, tweet.RetweetedTweetID, tweet.Related)
	}

	selfRefSyn := gjson.Parse(`{
		"id_str": "802",
		"text": "self ref syn",
		"created_at": "2026-11-10T12:00:00.000Z",
		"quoted_status_result": {"result": {"__typename": "TweetUnavailable", "id_str": "802"}}
	}`)
	synTweet, err := tweetFromSyndication("", "alice", "", selfRefSyn, ParseOptions{RequireRelated: true})
	if err != nil {
		t.Fatalf("selfRefSyn failed: %v", err)
	}
	if synTweet.QuotedTweetID != "" || len(synTweet.Related) != 0 {
		t.Fatalf("self-referencing syndication relation not skipped: quoted=%q related=%+v", synTweet.QuotedTweetID, synTweet.Related)
	}
}
