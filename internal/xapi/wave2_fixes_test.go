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

	"github.com/tidwall/gjson"
)

func TestRateLimitedErrorIsNilPacingAndSingleClient(t *testing.T) {
	var nilErr *RateLimitedError
	if nilErr.Is(ErrAllClientsRateLimited) {
		t.Fatal("nil *RateLimitedError must not match ErrAllClientsRateLimited")
	}
	if nilErr.Unwrap() != nil {
		t.Fatal("nil *RateLimitedError.Unwrap() must return nil")
	}

	pacingBare := &RateLimitedError{Path: "/p", RetryAt: time.Now().Add(time.Minute), Pacing: true}
	if IsAllClientsRateLimited(pacingBare) {
		t.Fatalf("pacing error with nil Cause must not match ErrAllClientsRateLimited: %v", pacingBare)
	}
	if !IsPacingRateLimit(pacingBare) {
		t.Fatal("expected IsPacingRateLimit(pacingBare) == true")
	}

	pacingWithPoolFlag := &RateLimitedError{Path: "/p", RetryAt: time.Now().Add(time.Minute), Pacing: true, PoolExhausted: true, Cause: ErrRateLimitBusyWait}
	if IsAllClientsRateLimited(pacingWithPoolFlag) {
		t.Fatalf("pacing error must never match ErrAllClientsRateLimited even if PoolExhausted is set: %v", pacingWithPoolFlag)
	}
	if (&RateLimitedError{Path: "/p", RetryAt: time.Now().Add(time.Minute), Pacing: true, PoolExhausted: true, Cause: ErrAllClientsRateLimited}).Is(ErrAllClientsRateLimited) {
		t.Fatal("RateLimitedError.Is must return false when Pacing is true")
	}

	singleClientLock := &RateLimitedError{Path: "/p", RetryAt: time.Now().Add(time.Minute), Cause: ErrRateLimitBusyWait, PoolExhausted: false}
	if IsAllClientsRateLimited(singleClientLock) {
		t.Fatalf("single-client yield lock must not match ErrAllClientsRateLimited: %v", singleClientLock)
	}

	poolExhausted := &RateLimitedError{Path: "/p", RetryAt: time.Now().Add(time.Minute), Cause: ErrRateLimitBusyWait, PoolExhausted: true}
	if !IsAllClientsRateLimited(poolExhausted) {
		t.Fatalf("PoolExhausted error must match ErrAllClientsRateLimited: %v", poolExhausted)
	}

	legacyBare := &RateLimitedError{Path: "/p", RetryAt: time.Now().Add(time.Minute)}
	if !IsAllClientsRateLimited(legacyBare) {
		t.Fatalf("legacy non-pacing non-daily RateLimitedError with nil Cause should remain classified as pool exhaustion")
	}
}

func TestIsInvalidCursorErrorExcludesRateLimitPermanentWAFTransient(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"api 88 rate limit with cursor message", &APIError{Code: APIErrRateLimit, Raw: `{"errors":[{"message":"Invalid cursor","code":88}]}`}, false},
		{"api 32 permanent auth with cursor message", &APIError{Code: 32, Raw: `{"errors":[{"message":"Invalid cursor","code":32}]}`}, false},
		{"api 130 transient with cursor message", &APIError{Code: APIErrOverCapacity, Raw: `{"errors":[{"message":"Invalid cursor","code":130}]}`}, false},
		{"api 0 dependency transient with cursor message", &APIError{Code: APIErrDependency, Raw: `{"errors":[{"message":"Invalid cursor","code":0}]}`}, false},
		{"http 403 WAF with cursor message", &HTTPError{StatusCode: http.StatusForbidden, Payload: "Invalid cursor", WAFChallenge: true}, false},
		{"wrapped ErrWAFChallenge with cursor message", fmt.Errorf("%w: %w", ErrWAFChallenge, &HTTPError{StatusCode: http.StatusBadRequest, Payload: "Invalid cursor"}), false},
		{"http 400 invalid cursor", &HTTPError{StatusCode: http.StatusBadRequest, Payload: "Invalid cursor"}, true},
		{"api -1 invalid cursor", &APIError{Code: -1, Raw: `{"errors":[{"message":"Invalid cursor"}]}`}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isInvalidCursorError(tc.err); got != tc.want {
				t.Fatalf("isInvalidCursorError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestParseAPIErrorNullErrorsNullCodeAndRecursiveHasUsableData(t *testing.T) {
	if err := ParseAPIError([]byte(`{"data":{"ok":1},"errors":null}`)); err != nil {
		t.Fatalf("errors:null should return nil, got %v", err)
	}

	// Non-numeric "code": null or string must stay -1 (NOT become 0 / APIErrDependency transient).
	if err := ParseAPIError([]byte(`{"data":{"user":{"rest_id":"1"}},"errors":[{"code":null,"message":"missing"}]}`)); err != nil {
		t.Fatalf("partial error with code:null should be tolerated (code=-1), got %v", err)
	}
	for _, payload := range []string{
		`{"data":{},"errors":[{"code":null,"message":"bad"}]}`,
		`{"data":{},"errors":[{"code":"BAD_REQUEST","message":"bad"}]}`,
		`{"errors":{"code":null,"message":"bad"}}`,
	} {
		err := ParseAPIError([]byte(payload))
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != -1 {
			t.Fatalf("ParseAPIError(%s) = %v, want *APIError with Code=-1", payload, err)
		}
		if IsTransientError(err) {
			t.Fatalf("ParseAPIError(%s) must not be classified as transient (Code=0): %v", payload, err)
		}
	}

	// Recursive hasUsableData rejects nested null/empty objects/arrays.
	for _, payload := range []string{
		`{"data":{"user":{"result":null}},"errors":[{"message":"missing"}]}`,
		`{"data":{"user":{"result":{}}},"errors":[{"message":"missing"}]}`,
		`{"data":{"items":[null,{},""]},"errors":[{"message":"missing"}]}`,
	} {
		if err := ParseAPIError([]byte(payload)); err == nil {
			t.Fatalf("ParseAPIError(%s) = nil, want error because nested data has no usable values", payload)
		}
	}

	// Nested array with an actual usable object is accepted.
	if err := ParseAPIError([]byte(`{"data":{"items":[null,{"id":"1"}]},"errors":[{"message":"missing"}]}`)); err != nil {
		t.Fatalf("nested array containing usable object should tolerate partial error, got %v", err)
	}
}

func TestWalkUserTweetsInvisibleUserEmptyIDAndLegacyIDStr(t *testing.T) {
	t.Run("invisible protected user makes zero requests", func(t *testing.T) {
		req := &fakeRequester{pages: []string{fullTweetPage(`[]`)}}
		err := WalkUserTweets(context.Background(), req, User{ID: "42", ScreenName: "priv", Protected: true, Following: false}, TweetTimelineOptions{}, func(TweetTimelinePage) error {
			t.Fatal("save should not be called for invisible user")
			return nil
		})
		if err != nil || req.calls != 0 {
			t.Fatalf("err=%v calls=%d, want nil and 0 calls", err, req.calls)
		}
	})

	t.Run("empty tweet ID is skipped safely", func(t *testing.T) {
		emptyIDEntry := `{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","legacy":{"full_text":"no id","created_at":"Tue Nov 10 12:00:00 +0000 2026"},"core":{"user_results":{"result":{"rest_id":"42","core":{"screen_name":"author","name":"Author"}}}}}}}}}`
		payload := fullTweetPage(`[{"__typename":"TimelineAddEntries","entries":[` + emptyIDEntry + `,` + fullTweetEntry("205", "42") + `]}]`)
		req := &fakeRequester{pages: []string{payload}}
		var got []string
		err := WalkUserTweets(context.Background(), req, User{ID: "42", ScreenName: "author"}, TweetTimelineOptions{}, func(p TweetTimelinePage) error {
			for _, tw := range p.Tweets {
				got = append(got, tw.ID)
			}
			return nil
		})
		if err != nil || len(got) != 1 || got[0] != "205" {
			t.Fatalf("got=%v err=%v, want [205]", got, err)
		}
	})

	t.Run("TweetResultID falls back to legacy.id_str", func(t *testing.T) {
		plain := gjson.Parse(`{"legacy":{"id_str":"987654"}}`)
		if got := TweetResultID(plain); got != "987654" {
			t.Fatalf("TweetResultID(plain) = %q, want 987654", got)
		}
		wrapped := gjson.Parse(`{"__typename":"TweetWithVisibilityResults","tweet":{"legacy":{"id_str":"555"}}}`)
		if got := TweetResultID(wrapped); got != "555" {
			t.Fatalf("TweetResultID(wrapped) = %q, want 555", got)
		}
	})

	t.Run("FetchUserPage does not mutate caller variables map and accepts nil", func(t *testing.T) {
		payload := `{"data":{"list":{"members_timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[]}]}}}}}`
		orig := map[string]any{"listId": "l1", "count": 200}
		req := &fakeRequester{pages: []string{payload, payload}}
		if _, err := FetchUserPage(context.Background(), req, ListMembersPath, "data.list.members_timeline.timeline.instructions", orig, "cur-1"); err != nil {
			t.Fatalf("FetchUserPage: %v", err)
		}
		if _, mutated := orig["cursor"]; mutated {
			t.Fatalf("FetchUserPage mutated caller variables map: %+v", orig)
		}
		if _, err := FetchUserPage(context.Background(), req, ListMembersPath, "data.list.members_timeline.timeline.instructions", nil, "cur-2"); err != nil {
			t.Fatalf("FetchUserPage(nil vars): %v", err)
		}
		if !strings.Contains(req.values.Get("variables"), `"cursor":"cur-2"`) {
			t.Fatalf("variables = %s, want cursor cur-2", req.values.Get("variables"))
		}
	})
}

func TestParseTwidValueQuotesAndRedirectBlockedNonTransient(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{`"u=123456"`, "123456"},
		{`'u=123456'`, "123456"},
		{`"u%3D123456"`, "123456"},
		{`%22u%3D123456%22`, "123456"},
		{`  'u%3D789'  `, "789"},
		{`u=12"34`, ""},
	} {
		if got := ParseTwidValue(tc.in); got != tc.want {
			t.Errorf("ParseTwidValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	origHTTPS, _ := url.Parse("https://x.com/start")
	httpTarget, _ := url.Parse("http://x.com/down")
	otherOrigin, _ := url.Parse("https://evil.example/x")

	for _, tc := range []struct {
		name string
		req  *http.Request
		via  []*http.Request
	}{
		{"too many hops", &http.Request{URL: origHTTPS}, make([]*http.Request, 10)},
		{"https downgrade", &http.Request{URL: httpTarget}, []*http.Request{{URL: origHTTPS}}},
		{"cross origin", &http.Request{URL: otherOrigin}, []*http.Request{{URL: origHTTPS}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckRedirect(tc.req, tc.via)
			if !errors.Is(err, ErrRedirectBlocked) {
				t.Fatalf("CheckRedirect err = %v, want ErrRedirectBlocked", err)
			}
			if IsTransientError(err) {
				t.Fatalf("CheckRedirect err must not be transient: %v", err)
			}
			wrapped := &url.Error{Op: "Get", URL: tc.req.URL.String(), Err: err}
			if !errors.Is(wrapped, ErrRedirectBlocked) || IsTransientError(wrapped) {
				t.Fatalf("url.Error wrapping CheckRedirect must match ErrRedirectBlocked and not be transient: %v", wrapped)
			}
		})
	}
}

func TestGetUserByInputTrimsWhitespaceBeforeAtSign(t *testing.T) {
	userPayload := `{"data":{"user":{"result":{"rest_id":"42","legacy":{"screen_name":"alice","name":"Alice"}}}}}`
	t.Run("screen name with leading spaces and @", func(t *testing.T) {
		req := &fakeRequester{pages: []string{userPayload}}
		user, err := GetUserByInput(context.Background(), req, "  @alice  ", nil)
		if err != nil || user.ID != "42" {
			t.Fatalf("GetUserByInput = %+v, %v", user, err)
		}
		if got := gjson.Get(req.values.Get("variables"), "screen_name").String(); got != "alice" {
			t.Fatalf("screen_name variable = %q, want alice", got)
		}
	})
	t.Run("numeric ID with leading spaces and @", func(t *testing.T) {
		req := &fakeRequester{pages: []string{userPayload}}
		user, err := GetUserByInput(context.Background(), req, "  @42  ", nil)
		if err != nil || user.ID != "42" {
			t.Fatalf("GetUserByInput = %+v, %v", user, err)
		}
		if got := gjson.Get(req.values.Get("variables"), "userId").String(); got != "42" {
			t.Fatalf("userId variable = %q, want 42", got)
		}
	})
}
