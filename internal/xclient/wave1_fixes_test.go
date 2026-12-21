package xclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestGuestFallbackIgnoresAccountStore(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "TweetDetail") {
			_, _ = w.Write([]byte(`{"data":{"threaded_conversation_with_injections_v2":{"instructions":[{"__typename":"TimelineAddEntries","entries":[{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"42","core":{"user_results":{"result":{"rest_id":"u1","core":{"screen_name":"alice"}}}},"legacy":{"full_text":"hi","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}}]}]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"tweet_result_by_rest_id":{"result":{"rest_id":"42","core":{"user_results":{"result":{"rest_id":"u1","core":{"screen_name":"alice"}}}},"legacy":{"full_text":"hi","created_at":"Tue Nov 10 12:00:00 +0000 2026"}}}}}`))
	}))
	defer srv.Close()

	// Non-nil store pointer proves guest fallback never touches AccountStore when accountID == 0.
	var dummyStore storage.Store
	opts := Options{AccountStore: &dummyStore, BaseURL: srv.URL, Transport: srv.Client().Transport, DisablePacing: true}
	if _, err := fetchGuestTweet(context.Background(), config.AppConfig{}, opts, "42", parser.ParseOptions{}); err != nil {
		t.Fatalf("fetchGuestTweet: %v", err)
	}
	guest := &guestSource{opts: opts}
	if _, err := guest.FetchTweetThread(context.Background(), "42", false, parser.ParseOptions{}); err != nil {
		t.Fatalf("guestSource.FetchTweetThread: %v", err)
	}
	client, err := newAccountClient(Account{ID: 0, AuthToken: "tok", CSRFToken: "ct0"}, "", opts)
	if err != nil {
		t.Fatal(err)
	}
	if client.accountStore != nil {
		t.Fatal("newAccountClient must not attach accountStore when account.ID <= 0")
	}
}

func TestRequestBudgetAlignedAndDecoupledFromYields(t *testing.T) {
	if requestTotalBudget < maxPoolSelectWait {
		t.Fatalf("requestTotalBudget=%s < maxPoolSelectWait=%s", requestTotalBudget, maxPoolSelectWait)
	}
	b := newRequestBudget(2, time.Second)
	before := b.deadline
	b.extend(5 * time.Second)
	if !b.deadline.After(before.Add(4 * time.Second)) {
		t.Fatalf("extend did not move deadline: before=%v after=%v", before, b.deadline)
	}
	if !b.allow() {
		t.Fatal("expected allow before consume")
	}
	b.consume()
	b.consume()
	if b.allow() {
		t.Fatal("expected allow=false after exhausting remaining")
	}
}

func TestMarkWAFCooldownAndAfterRetryAfterPreserveQuota(t *testing.T) {
	rl := newRateLimiter()
	resetAt := time.Now().Add(15 * time.Minute)
	rl.limits["/p"] = rateLimitState{remaining: 42, limit: 100, reset: resetAt, ready: true, failures: 1}
	rl.markWAFCooldown("/p", 60*time.Second)
	state := rl.limits["/p"]
	if state.remaining != 42 || !state.reset.Equal(resetAt) {
		t.Fatalf("markWAFCooldown mutated endpoint quota: %+v", state)
	}
	if !rl.wouldBlock("/p") || !rl.isWAFBlocked() {
		t.Fatal("expected WAF account cooldown to block endpoint")
	}

	rl2 := newRateLimiter()
	rl2.limits["/p"] = rateLimitState{remaining: 42, limit: 100, reset: resetAt, ready: true, failures: 2}
	rl2.after("/p", http.Header{"Retry-After": {"20"}})
	state2 := rl2.limits["/p"]
	if state2.remaining != 42 || !state2.reset.Equal(resetAt) || !state2.retryUntil.After(time.Now().Add(18*time.Second)) {
		t.Fatalf("after(Retry-After) mutated quota instead of setting retryUntil: %+v", state2)
	}
	reset, blocked, pacing := rl2.blockState("/p")
	if !blocked || pacing || reset.Before(time.Now().Add(18*time.Second)) {
		t.Fatalf("blockState = %v %v %v", reset, blocked, pacing)
	}
}

func TestDoOnceErrorPayloadCode88AndFatalCodes(t *testing.T) {
	srv88 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":[{"code":88,"message":"Rate limit exceeded"}]}`))
	}))
	defer srv88.Close()
	c88 := newHeaderTestClient(srv88)
	_, err := c88.graphQL(context.Background(), "/test", nil)
	var limited *RateLimitedError
	if !errors.As(err, &limited) || !limited.PoolExhausted {
		t.Fatalf("expected PoolExhausted RateLimitedError on HTTP 400 code 88, got %T %v", err, err)
	}

	srv353 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":353,"message":"csrf mismatch"}`))
	}))
	defer srv353.Close()
	c353 := newHeaderTestClient(srv353)
	_, err = c353.graphQL(context.Background(), "/test", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 353 || !c353.isDisabled() {
		t.Fatalf("expected APIError 353 and disabled client, got %T %v disabled=%v", err, err, c353.isDisabled())
	}
}

func TestGetSelfScreenNameIgnoresPacingAndCachesUserID(t *testing.T) {
	var userLookupCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == homeCheckPath:
			_, _ = w.Write([]byte(`{"users":[{"user_id":"777","screen_name":"alice","is_auth_valid":true}]}`))
		case strings.Contains(r.URL.Path, "UserByScreenName"):
			userLookupCalls.Add(1)
			t.Error("WalkLikes should reuse cached selfUserID instead of calling UserByScreenName")
		case strings.Contains(r.URL.Path, "Likes"):
			_, _ = w.Write([]byte(`{"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[]}]}}}}}}`))
		}
	}))
	defer srv.Close()
	client := newHeaderTestClient(srv)
	client.limiter.limits[homeCheckPath] = rateLimitState{
		remaining:   90,
		limit:       100,
		reset:       time.Now().Add(15 * time.Minute),
		ready:       true,
		nextRequest: time.Now().Add(20 * time.Millisecond),
	}
	name, err := client.GetSelfScreenName(context.Background())
	if err != nil || name != "alice" || client.cachedSelfUserID() != "777" {
		t.Fatalf("GetSelfScreenName = %q id=%q err=%v", name, client.cachedSelfUserID(), err)
	}
	// Clear cached ID only to simulate cold WalkLikes using GetSelfScreenName -> cachedSelfUserID.
	client.mu.Lock()
	client.selfUserID = ""
	client.mu.Unlock()
	pool := &Pool{clients: []*Client{client}, hasPrimary: true}
	if err := pool.WalkLikes(context.Background(), xapi.User{}, xapi.TweetTimelineOptions{}, func(xapi.TweetTimelinePage) error { return nil }); err != nil {
		t.Fatalf("WalkLikes: %v", err)
	}
	if userLookupCalls.Load() != 0 {
		t.Fatalf("expected 0 UserByScreenName calls, got %d", userLookupCalls.Load())
	}
}

func TestPoolCapsConfirmed401FailoversAtTwo(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == homeCheckPath {
			_, _ = w.Write([]byte(`{"users":[{"user_id":"1","screen_name":"ok","is_auth_valid":true}]}`))
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	clients := []*Client{newHeaderTestClient(srv), newHeaderTestClient(srv), newHeaderTestClient(srv), newHeaderTestClient(srv)}
	pool := &Pool{clients: clients}
	_, err := pool.GraphQL(context.Background(), "/target", nil)
	if !IsUnauthorized(err) || calls.Load() != 2 {
		t.Fatalf("err=%v calls=%d, want 401 capped at 2 confirmed failovers", err, calls.Load())
	}
}

func TestRecheckDisabledClientsStopsOnCanceledContext(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"users":[{"user_id":"1","screen_name":"ok","is_auth_valid":true}]}`))
	}))
	defer srv.Close()
	c1 := newHeaderTestClient(srv)
	c1.disable(errors.New("down"))
	pool := &Pool{clients: []*Client{c1}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if pool.RecheckDisabledClients(ctx) || calls.Load() != 0 {
		t.Fatalf("expected immediate break on canceled ctx, calls=%d", calls.Load())
	}
}

func TestDoOnceErrorBodyTruncatedAtMaxErrorPayloadBytes(t *testing.T) {
	large := strings.Repeat("x", xapi.MaxErrorPayloadBytes+1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, large)
	}))
	defer srv.Close()
	client := newHeaderTestClient(srv)
	_, err := client.graphQL(context.Background(), "/bigerr", nil)
	if err == nil || errors.Is(err, httpx.ErrBodyTooLarge) || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("expected truncated HTTP error, got %v", err)
	}
}
