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

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestErrorClassifications(t *testing.T) {
	if !IsWAFChallengeError(ErrWAFChallenge) {
		t.Fatal("expected ErrWAFChallenge to be classified as WAF challenge")
	}
	if !IsWAFChallengeError(fmt.Errorf("wrapped: %w", ErrWAFChallenge)) {
		t.Fatal("expected wrapped ErrWAFChallenge to be classified as WAF challenge")
	}
	if IsTransientError(httpx.ErrProxyDisabled) {
		t.Fatal("ErrProxyDisabled must not be transient")
	}
	if IsTransientError(httpx.ErrProxyQuotaExceeded) {
		t.Fatal("ErrProxyQuotaExceeded must not be transient")
	}
	rt := httpx.GuardedRoundTripper(http.DefaultTransport)
	req, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	if _, err := rt.RoundTrip(req); !httpx.IsBlockedTargetError(err) || IsTransientError(err) {
		t.Fatalf("blocked target error = %v, must not be transient", err)
	}
	if !IsFatalAPIErrorCode(353) {
		t.Fatal("code 353 must be fatal")
	}
}

func TestLooksLikeWAFChallengeJSONShortCircuit(t *testing.T) {
	if LooksLikeWAFChallenge("application/json; charset=utf-8", []byte(`{"error":"cloudflare challenge"}`)) {
		t.Fatal("application/json must not look like WAF challenge")
	}
	if LooksLikeWAFChallenge("text/plain", []byte(`{"errors":[{"message":"cloudflare challenge"}]}`)) {
		t.Fatal("valid JSON payload must not look like WAF challenge")
	}
	if !LooksLikeWAFChallenge("text/html", []byte(`<html>Just a moment</html>`)) {
		t.Fatal("HTML challenge page must be detected")
	}
}

func TestParseAPIErrorAndHasUsableData(t *testing.T) {
	payload := []byte(`{"data":{"user":{"rest_id":"1"}},"errors":[{"kind":"NonFatal","code":999,"message":"minor"}]}`)
	if err := ParseAPIError(payload); err != nil {
		t.Fatalf("tolerable partial error returned %v", err)
	}
	fatal353 := []byte(`{"data":{"user":{"rest_id":"1"}},"errors":[{"kind":"NonFatal","code":353,"message":"csrf"}]}`)
	if err := ParseAPIError(fatal353); err == nil {
		t.Fatal("code 353 must not be tolerated as partial error")
	}
}

func TestTimelinePinAndReplaceWithoutSyntheticParse(t *testing.T) {
	payload := []byte(`{"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[
		{"__typename":"TimelinePinEntry","entry":{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"10"}}}}}},
		{"__typename":"TimelineReplaceEntry","entry":{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"11"}}}}}},
		{"__typename":"TimelineReplaceEntry","entry":{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"c2"}}}
	]}}}}}}`)
	items, next, err := FullTimelineItems(payload)
	if err != nil {
		t.Fatalf("FullTimelineItems: %v", err)
	}
	if next != "c2" || len(items) != 2 {
		t.Fatalf("items=%d next=%q, want 2 and c2", len(items), next)
	}
	if TweetResultID(items[0].Result) != "10" || !items[0].Pinned {
		t.Fatalf("first item = %+v, want pinned id 10", items[0])
	}
	if TweetResultID(items[1].Result) != "11" || items[1].Pinned {
		t.Fatalf("second item = %+v, want unpinned id 11", items[1])
	}
}

func TestFetchTweetThreadSkipsMalformedReplyAndSortsNumerically(t *testing.T) {
	req := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
		return []byte(`{"data":{"threaded_conversation_with_injections_v2":{"instructions":[{"__typename":"TimelineAddEntries","entries":[
			{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"10","core":{"user_results":{"result":{"rest_id":"u1","core":{"screen_name":"a"}}}},"legacy":{"full_text":"ten","conversation_id_str":"9","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}},
			{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"9","core":{"user_results":{"result":{"rest_id":"u1","core":{"screen_name":"a"}}}},"legacy":{"full_text":"nine","conversation_id_str":"9","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}},
			{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"99"}}}}}
		]}]}}}`), nil
	})
	tweets, err := FetchTweetThread(context.Background(), req, "9", true, parser.ParseOptions{})
	if err != nil {
		t.Fatalf("FetchTweetThread: %v", err)
	}
	if len(tweets) != 2 || tweets[0].ID != "9" || tweets[1].ID != "10" {
		t.Fatalf("got %+v, want ids [9, 10]", tweets)
	}

	malformedFocal := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
		return []byte(`{"data":{"threaded_conversation_with_injections_v2":{"instructions":[{"__typename":"TimelineAddEntries","entries":[
			{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"9"}}}}}
		]}]}}}`), nil
	})
	if _, err := FetchTweetThread(context.Background(), malformedFocal, "9", true, parser.ParseOptions{}); err == nil {
		t.Fatal("expected error when focal tweet fails to parse")
	}
}

func TestSharedHelpersAndQueryIDs(t *testing.T) {
	if GraphQLQueryIDs.UserTweets == "" || GraphQLQueryIDs.TweetResultByRestId == "" {
		t.Fatal("default GraphQLQueryIDs must include UserTweets and TweetResultByRestId")
	}
	a, _ := url.Parse("HTTPS://X.COM:443/a")
	b, _ := url.Parse("https://x.com/b")
	if !SameOrigin(a, b) {
		t.Fatal("SameOrigin should match case-insensitively with default port")
	}
	httpURL, _ := url.Parse("http://x.com/b")
	if err := CheckRedirect(&http.Request{URL: httpURL}, []*http.Request{{URL: a}}); err == nil {
		t.Fatal("CheckRedirect must reject HTTPS downgrade")
	}
	if d := RequestRetryDelay(0); d < 750*time.Millisecond || d > 1126*time.Millisecond {
		t.Fatalf("RequestRetryDelay(0) = %s", d)
	}

	now := time.Now().Truncate(time.Second)
	if _, ok := ParseRateLimitResetStrict(http.Header{"Retry-After": {"60"}}, now); ok {
		t.Fatal("ParseRateLimitResetStrict must not fall back to Retry-After")
	}
	if got := ParseRateLimitReset(http.Header{"Retry-After": {"30"}}, now, time.Minute); got.Sub(now) < 29*time.Second || got.Sub(now) > 31*time.Second {
		t.Fatalf("ParseRateLimitReset Retry-After fallback = %s", got.Sub(now))
	}
	if got := ParseRateLimitReset(http.Header{}, now, 2*time.Minute); !got.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("ParseRateLimitReset fallback = %s", got)
	}
	if got := TwidUserID(map[string]string{"twid": "u%3D123456"}); got != "123456" {
		t.Fatalf("TwidUserID = %q", got)
	}
	if code, msg := ProbeErrorCode([]byte(`{"code":353,"message":"csrf mismatch"}`)); code != 353 || msg != "csrf mismatch" {
		t.Fatalf("ProbeErrorCode = %d %q", code, msg)
	}
	if err := ProbeRejection(89, "", 401); err == nil || !strings.Contains(err.Error(), "89") {
		t.Fatalf("ProbeRejection(89) = %v", err)
	}
	userID, res := InterpretProbeUsers([]byte(`{"users":[{"user_id":"1","screen_name":"one","is_auth_valid":true},{"user_id":"2","screen_name":"two","is_auth_valid":true}]}`), "2")
	if res.Err != nil || res.ScreenName != "two" || userID != "2" {
		t.Fatalf("InterpretProbeUsers = %q %+v", userID, res)
	}
	_, missing := InterpretProbeUsers([]byte(`{}`), "")
	if !errors.Is(missing.Err, ErrProbeMissingUsers) {
		t.Fatalf("expected ErrProbeMissingUsers, got %v", missing.Err)
	}
}

func TestLookupUserPayloadRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	_, err := lookupUserPayload(ctx, nil, "/x", nil, func(context.Context, string, url.Values, []byte) ([]byte, bool, error) {
		called = true
		return nil, false, nil
	})
	if !errors.Is(err, context.Canceled) || called {
		t.Fatalf("err=%v called=%v, want context.Canceled without fetch", err, called)
	}
}

func TestGenericTimelineRejectsUnknownInstructionAndGuardsAllFailed(t *testing.T) {
	unknown := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
		return []byte(`{"instructions":[{"__typename":"BrandNewInstruction"}]}`), nil
	})
	err := walkGenericTweetTimeline(context.Background(), unknown, BookmarksPath, BookmarksValues, []string{"instructions"}, TweetTimelineOptions{}, 1, func(TweetTimelinePage) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "无法识别") {
		t.Fatalf("expected unrecognized instruction error, got %v", err)
	}

	allFailed := stubRequester(func(context.Context, string, url.Values) ([]byte, error) {
		return []byte(`{"instructions":[{"__typename":"TimelineAddEntries","entries":[{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"500"}}}}}]}]}`), nil
	})
	err = walkGenericTweetTimeline(context.Background(), allFailed, BookmarksPath, BookmarksValues, []string{"instructions"}, TweetTimelineOptions{}, 1, func(TweetTimelinePage) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "全部解析失败") {
		t.Fatalf("expected all-failed-parse error, got %v", err)
	}
}
