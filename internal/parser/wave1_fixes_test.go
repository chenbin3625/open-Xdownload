package parser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tidwall/gjson"
)

func TestCardBindingValueTypesAndNoRawJSON(t *testing.T) {
	if got := cardBindingValue(gjson.Parse(`{"boolean_value":true}`)); got != "true" {
		t.Fatalf("boolean_value true = %q", got)
	}
	if got := cardBindingValue(gjson.Parse(`{"booleanValue":false}`)); got != "false" {
		t.Fatalf("booleanValue false = %q", got)
	}
	if got := cardBindingValue(gjson.Parse(`{"integer_value":42}`)); got != "42" {
		t.Fatalf("integer_value = %q", got)
	}
	if got := cardBindingValue(gjson.Parse(`{"float_value":3.5}`)); got != "3.5" {
		t.Fatalf("float_value = %q", got)
	}
	if got := cardBindingValue(gjson.Parse(`{"user_value":{"id_str":"123"}}`)); got != "" {
		t.Fatalf("raw JSON object leaked: %q", got)
	}
	poll := parseTweetPoll(gjson.Parse(`{
		"legacy": {
			"name": "poll2choice_text_only",
			"binding_values": [
				{"key": "choice1_label", "value": {"string_value": "A"}},
				{"key": "choice1_count", "value": {"integer_value": 10}},
				{"key": "counts_are_final", "value": {"boolean_value": true}}
			]
		}
	}`))
	if poll == nil || poll.VotingStatus != "true" || poll.TotalVotes != 10 {
		t.Fatalf("poll = %+v", poll)
	}
}

func TestParseSyndicationMetricsConversationCountFallback(t *testing.T) {
	metrics := parseSyndicationMetrics(gjson.Parse(`{"favorite_count":5,"conversation_count":7}`))
	if metrics == nil || metrics.Likes != 5 || metrics.Retweets != 0 || metrics.Replies != 7 {
		t.Fatalf("metrics = %+v, want likes=5 retweets=0 replies=7", metrics)
	}
}

func TestBestVariantSinglePassSelection(t *testing.T) {
	best := BestVariant([]MediaVariant{
		{URL: "https://video.twimg.com/ext_tw_video/1/pl/master.m3u8", ContentType: "application/x-mpegURL", Bitrate: 999999},
		{URL: "https://evil.example/video.mp4", ContentType: "video/mp4", Bitrate: 999999},
		{URL: "https://video.twimg.com/ext_tw_video/1/pu/vid/640x360/a.mp4", ContentType: "video/mp4", Bitrate: 800000},
		{URL: "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/b.mp4", ContentType: "video/mp4", Bitrate: 800000},
		{URL: "https://video.twimg.com/ext_tw_video/1/pu/vid/1920x1080/c.mp4", ContentType: "video/mp4", Bitrate: 500000},
	})
	if best.URL != "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/b.mp4" {
		t.Fatalf("best = %+v", best)
	}
}

func TestAppendUniqueMediaReplacesPriorPhotoThumbnail(t *testing.T) {
	items := []Media{}
	seen := map[string]struct{}{}
	thumbURL := "https://pbs.twimg.com/ext_tw_video_thumb/42/pu/img/thumb.jpg"
	videoURL := "https://video.twimg.com/ext_tw_video/42/pu/vid/1280x720/clip.mp4"
	appendUniqueMedia(&items, seen, []Media{{
		ID:         "42",
		Type:       MediaPhoto,
		URL:        thumbURL,
		PreviewURL: thumbURL,
		BestURL:    thumbURL,
	}})
	appendUniqueMedia(&items, seen, []Media{{
		ID:         "42",
		Type:       MediaVideo,
		URL:        thumbURL,
		PreviewURL: thumbURL,
		BestURL:    videoURL,
	}})
	if len(items) != 1 || items[0].Type != MediaVideo || items[0].BestURL != videoURL {
		t.Fatalf("items = %+v, want single MediaVideo replacing thumbnail", items)
	}
}

func TestTweetFromSyndicationArticleFallback(t *testing.T) {
	tweet, err := tweetFromSyndication("", "alice", "100", gjson.Parse(`{
		"id_str": "100",
		"created_at": "2026-11-10T12:00:00Z",
		"text": "",
		"article": {"title": "Article Headline", "preview_text": "Preview"}
	}`), ParseOptions{})
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if tweet.Text != "Article Headline" {
		t.Fatalf("text = %q, want Article Headline", tweet.Text)
	}
	tweetPreview, err := tweetFromSyndication("", "alice", "101", gjson.Parse(`{
		"id_str": "101",
		"created_at": "2026-11-10T12:00:00Z",
		"text": "",
		"article": {"preview_text": "Only Preview"}
	}`), ParseOptions{})
	if err != nil || tweetPreview.Text != "Only Preview" {
		t.Fatalf("tweetPreview = %+v err=%v", tweetPreview, err)
	}
}

func TestAppendScannedMediaKeepsHighestResolution(t *testing.T) {
	items := []Media{}
	seen := map[string]int{}
	appendScannedMedia(&items, seen, Media{
		ID:      "url-1",
		Type:    MediaVideo,
		URL:     "https://video.twimg.com/ext_tw_video/1/pu/vid/640x360/clip.mp4",
		BestURL: "https://video.twimg.com/ext_tw_video/1/pu/vid/640x360/clip.mp4",
	})
	appendScannedMedia(&items, seen, Media{
		ID:      "url-1",
		Type:    MediaVideo,
		URL:     "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/clip.mp4",
		BestURL: "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/clip.mp4",
	})
	if len(items) != 1 || items[0].BestURL != "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/clip.mp4" {
		t.Fatalf("items = %+v", items)
	}
}

func TestSyndicationDefaultClientSkipsExtraGuardWrap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id_str":"200","created_at":"2026-11-10T12:00:00Z","text":"ok"}`))
	}))
	defer srv.Close()
	svc := NewService()
	svc.syndicationURL = srv.URL
	tweet, err := svc.ParseTweetLinkWithClient(context.Background(), "https://x.com/alice/status/200", nil, ParseOptions{})
	if err != nil || tweet.ID != "200" {
		t.Fatalf("tweet=%+v err=%v", tweet, err)
	}
}
