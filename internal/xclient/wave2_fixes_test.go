package xclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestSingleClientDBLockYieldIsNotAllClientsRateLimited(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(filepath.Join(t.TempDir(), "lock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	acc, err := store.CreateXAccount(ctx, storage.XAccount{AuthToken: "db-locked-tok", CSRFToken: "ct0"})
	if err != nil {
		t.Fatal(err)
	}
	path := xapi.UserTweetsPath()
	queue := xapi.RequestQueue(path)
	if err := store.LockXAccount(ctx, acc.ID, queue, time.Now().Add(5*time.Minute), "rate limit"); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("locked account must not send HTTP request")
	}))
	defer srv.Close()

	client, err := newAccountClient(Account{ID: acc.ID, AuthToken: "db-locked-tok", CSRFToken: "ct0"}, "", Options{
		AccountStore:  store,
		BaseURL:       srv.URL,
		Transport:     srv.Client().Transport,
		DisablePacing: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Yielding (Pool) call: single-client DB lock must NOT classify as ErrAllClientsRateLimited.
	_, err = client.graphQL(withYieldOnRateLimit(ctx), path, nil)
	if err == nil || !xapi.IsRateLimitError(err) {
		t.Fatalf("err = %v, want RateLimitedError", err)
	}
	if xapi.IsAllClientsRateLimited(err) {
		t.Fatalf("single-client DB lock yield must NOT match ErrAllClientsRateLimited: %v", err)
	}

	// Direct single-client call (non-yielding): still classifies as PoolExhausted/AllClientsRateLimited.
	_, err = client.graphQL(ctx, path, nil)
	if !xapi.IsAllClientsRateLimited(err) {
		t.Fatalf("direct single-client DB lock err = %v, want ErrAllClientsRateLimited", err)
	}
}

func TestPoolGraphQLPacingAfterAccountDBLockIsClean(t *testing.T) {
	ctx := xapi.WithYieldToScheduler(t.Context())
	store, err := storage.Open(filepath.Join(t.TempDir(), "pacing_lock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Set daily limit to 1 so account 1 hits a daily budget lock on ReserveXAccountRequest or 429,
	// while account 2 has quota pacing.
	limit := int64(1)
	if _, err := store.UpdateXAccountDailyLimits(ctx, &limit, &limit); err != nil {
		t.Fatal(err)
	}
	acc1, err := store.CreateXAccount(ctx, storage.XAccount{AuthToken: "acc1-tok", CSRFToken: "ct0"})
	if err != nil {
		t.Fatal(err)
	}
	acc2, err := store.CreateXAccount(ctx, storage.XAccount{AuthToken: "acc2-tok", CSRFToken: "ct0"})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Cookie"), "acc1-tok") {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		t.Error("paced account 2 must not send HTTP request")
	}))
	defer srv.Close()

	pool, err := newPool(config.AppConfig{}, []Account{
		{ID: acc1.ID, AuthToken: "acc1-tok", CSRFToken: "ct0", Primary: true},
		{ID: acc2.ID, AuthToken: "acc2-tok", CSRFToken: "ct0"},
	}, Options{
		AccountStore:  store,
		BaseURL:       srv.URL,
		Transport:     srv.Client().Transport,
		DisablePacing: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	path := xapi.UserTweetsPath()
	pool.clients[1].limiter.limits[path] = rateLimitState{
		remaining:   90,
		limit:       100,
		ready:       true,
		reset:       time.Now().Add(15 * time.Minute),
		nextRequest: time.Now().Add(30 * time.Second),
	}

	_, err = pool.GraphQL(ctx, path, nil)
	if !xapi.IsPacingRateLimit(err) {
		t.Fatalf("err = %v, want pacing rate limit", err)
	}
	if xapi.IsAllClientsRateLimited(err) {
		t.Fatalf("pacing error after another account's lock must NOT match ErrAllClientsRateLimited: %v", err)
	}
	if xapi.IsDailyBudgetRateLimit(err) {
		t.Fatalf("pacing error must NOT be polluted with another account's DailyBudget flag: %v", err)
	}
	retryAt, ok := RateLimitRetryAt(err)
	if wait := time.Until(retryAt); !ok || wait < 28*time.Second || wait > 32*time.Second {
		t.Fatalf("retryAt wait = %s (ok=%v), want ~30s pacing wait", wait, ok)
	}
}

func TestMarkRateLimitedUsesResetHeaderBeforeFallbackAndPrunesNonReady(t *testing.T) {
	t.Run("future X-Rate-Limit-Reset avoids exponential fallback", func(t *testing.T) {
		rl := newRateLimiter()
		rl.limits["/ep"] = rateLimitState{failures: 3}
		rl.lastLimited = time.Now()
		resetAt := time.Now().Add(15 * time.Second).Truncate(time.Second)
		rl.markRateLimited("/ep", http.Header{"X-Rate-Limit-Reset": {fmt.Sprint(resetAt.Unix())}})
		state := rl.limits["/ep"]
		if d := time.Until(state.reset); d < 12*time.Second || d > 17*time.Second {
			t.Fatalf("state.reset in %s, want ~15s from X-Rate-Limit-Reset (not 8m fallback)", d)
		}
	})

	t.Run("takes max of X-Rate-Limit-Reset and Retry-After", func(t *testing.T) {
		rl := newRateLimiter()
		resetAt := time.Now().Add(20 * time.Second).Truncate(time.Second)
		rl.markRateLimited("/ep", http.Header{
			"X-Rate-Limit-Reset": {fmt.Sprint(resetAt.Unix())},
			"Retry-After":        {"45"},
		})
		state := rl.limits["/ep"]
		if d := time.Until(state.reset); d < 43*time.Second || d > 47*time.Second {
			t.Fatalf("state.reset in %s, want ~45s max(reset, retry-after)", d)
		}
	})

	t.Run("past X-Rate-Limit-Reset falls back to exponential backoff", func(t *testing.T) {
		rl := newRateLimiter()
		pastReset := time.Now().Add(-10 * time.Second).Unix()
		rl.markRateLimited("/ep", http.Header{"X-Rate-Limit-Reset": {fmt.Sprint(pastReset)}})
		state := rl.limits["/ep"]
		if d := time.Until(state.reset); d < 55*time.Second || d > 65*time.Second {
			t.Fatalf("state.reset in %s, want ~1m fallback when reset is in the past", d)
		}
	})

	t.Run("prune cleans up non-ready expired retryUntil entries", func(t *testing.T) {
		rl := newRateLimiter()
		rl.lastPrune = time.Now().Add(-10 * time.Minute)
		rl.limits["/expired-retry"] = rateLimitState{ready: false, retryUntil: time.Now().Add(-10 * time.Minute)}
		rl.limits["/active-retry"] = rateLimitState{ready: false, retryUntil: time.Now().Add(time.Minute)}
		rl.prune()
		if _, ok := rl.limits["/expired-retry"]; ok {
			t.Fatal("expired non-ready retryUntil entry was not pruned")
		}
		if _, ok := rl.limits["/active-retry"]; !ok {
			t.Fatal("active non-ready retryUntil entry was prematurely pruned")
		}
	})
}

func TestAccountRequestsPruneRaceReRegistersAndSerializesOnAcquire(t *testing.T) {
	prevTTL := accountRequestLimitTTL
	prevInterval := accountRequestPruneInterval
	accountRequestLimitTTL = 10 * time.Millisecond
	accountRequestPruneInterval = 1 * time.Millisecond
	t.Cleanup(func() {
		accountRequestLimitTTL = prevTTL
		accountRequestPruneInterval = prevInterval
	})

	tok1 := "race-reregister-" + t.Name()
	key1 := sha256.Sum256([]byte(tok1))
	tok2 := "race-replaced-" + t.Name()
	key2 := sha256.Sum256([]byte(tok2))
	t.Cleanup(func() {
		accountRequests.Lock()
		delete(accountRequests.items, key1)
		delete(accountRequests.items, key2)
		accountRequests.Unlock()
	})

	// Case 1: pruned while idle, then acquired by an existing Client -> re-registered in map.
	old1 := requestLimitForAccount(tok1)
	old1.lastAccess.Store(time.Now().Add(-time.Second).UnixNano())
	accountRequests.Lock()
	pruneAccountRequestsLocked(time.Now())
	_, stillPresent := accountRequests.items[key1]
	accountRequests.Unlock()
	if stillPresent {
		t.Fatal("expected idle entry to be pruned")
	}

	got1 := acquireAccountRequestLimit(old1)
	defer got1.inFlight.Add(-1)
	if got1 != old1 {
		t.Fatal("expected acquire to re-register and return old1 when map slot was empty")
	}
	accountRequests.Lock()
	reRegistered := accountRequests.items[key1]
	pruneAccountRequestsLocked(time.Now().Add(time.Hour))
	afterPrune := accountRequests.items[key1]
	accountRequests.Unlock()
	if reRegistered != old1 || afterPrune != old1 {
		t.Fatalf("re-registered=%p afterPrune=%p, want %p kept while inFlight>0", reRegistered, afterPrune, old1)
	}

	// Case 2: pruned and replaced by a new Client -> old Client's acquire attaches to live entry.
	old2 := requestLimitForAccount(tok2)
	old2.lastAccess.Store(time.Now().Add(-time.Second).UnixNano())
	accountRequests.Lock()
	pruneAccountRequestsLocked(time.Now())
	accountRequests.Unlock()
	live2 := requestLimitForAccount(tok2)
	if live2 == old2 {
		t.Fatal("expected a fresh live entry after prune")
	}
	got2 := acquireAccountRequestLimit(old2)
	defer got2.inFlight.Add(-1)
	if got2 != live2 {
		t.Fatal("acquire on stale entry must attach to live replacement entry")
	}

	// Case 3: concurrent acquire/release vs prune under -race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				active := acquireAccountRequestLimit(old1)
				active.inFlight.Add(-1)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 50 {
			accountRequests.Lock()
			pruneAccountRequestsLocked(time.Now().Add(time.Second))
			accountRequests.Unlock()
		}
	}()
	wg.Wait()
}

func TestPoolGraphQLExcludesTimedOutClientAndGuardsNilPool(t *testing.T) {
	var nilPool *Pool
	if _, _, err := nilPool.graphQLWithClient(context.Background(), "/p", nil); err == nil {
		t.Fatal("nil Pool.graphQLWithClient must return an error without panicking")
	}
	if got := nilPool.clientByViewerKey("any"); got != nil {
		t.Fatalf("nil Pool.clientByViewerKey = %v, want nil", got)
	}

	var slowHits, fastHits atomic.Int64
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowHits.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(250 * time.Millisecond):
		}
	}))
	defer slowSrv.Close()

	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fastHits.Add(1)
		_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
	}))
	defer fastSrv.Close()

	slowClient := newHeaderTestClient(slowSrv)
	slowClient.http = &http.Client{Transport: slowSrv.Client().Transport, Timeout: 30 * time.Millisecond}
	fastClient := newHeaderTestClient(fastSrv)

	pool := &Pool{clients: []*Client{slowClient, fastClient}}
	payload, err := pool.GraphQL(context.Background(), "/i/api/graphql/x/Test", nil)
	if err != nil || string(payload) != `{"data":{"ok":true}}` {
		t.Fatalf("payload=%s err=%v, want failover to fastClient", payload, err)
	}
	if slowHits.Load() != 1 || fastHits.Load() != 1 {
		t.Fatalf("slowHits=%d fastHits=%d, want 1 and 1", slowHits.Load(), fastHits.Load())
	}

	// Single-client pool where the only client times out must exclude it and not immediately re-select it.
	slowHits.Store(0)
	singlePool := &Pool{clients: []*Client{slowClient}}
	_, err = singlePool.GraphQL(context.Background(), "/i/api/graphql/x/Test", nil)
	if err == nil || slowHits.Load() != 1 {
		t.Fatalf("single timed-out client: err=%v slowHits=%d, want error after 1 attempt", err, slowHits.Load())
	}
}

func TestGuestClientUnauthorizedSkipsHomeProbeAndOmitsCSRF(t *testing.T) {
	var probeHits atomic.Int64
	var sawCSRF atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["X-Csrf-Token"]; ok {
			sawCSRF.Store(true)
		}
		if r.URL.Path == homeCheckPath {
			probeHits.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	guest := &Client{
		http:         srv.Client(),
		baseURL:      srv.URL,
		limiter:      newRateLimiter(),
		retryBackoff: func(int) time.Duration { return 0 },
	}
	_, err := guest.graphQL(context.Background(), "/i/api/graphql/x/TweetResultByRestId", nil)
	if !IsUnauthorized(err) {
		t.Fatalf("err = %v, want 401", err)
	}
	if probeHits.Load() != 0 {
		t.Fatalf("guest client triggered %d homeCheckPath probes on 401, want 0", probeHits.Load())
	}
	if sawCSRF.Load() {
		t.Fatal("guest client sent X-Csrf-Token header when csrfToken is empty")
	}

	// Also verify GetSelfScreenName omits X-Csrf-Token when csrfToken == "".
	sawCSRF.Store(false)
	_, _ = guest.GetSelfScreenName(context.Background())
	if sawCSRF.Load() {
		t.Fatal("GetSelfScreenName sent X-Csrf-Token header when csrfToken is empty")
	}
}

func TestPoolFollowUserYieldsOnRateLimitAndFailsOverOnTransient(t *testing.T) {
	t.Run("yields immediately when primary is locally rate-limited", func(t *testing.T) {
		var backupHits atomic.Int64
		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupHits.Add(1)
			_, _ = w.Write([]byte(`{"id_str":"42"}`))
		}))
		defer backupSrv.Close()

		primary := newHeaderTestClient(backupSrv)
		primary.limiter.markRateLimitedFor("/i/api/1.1/friendships/create.json", 5*time.Minute)
		backup := newHeaderTestClient(backupSrv)
		pool := &Pool{clients: []*Client{primary, backup}, hasPrimary: true}

		started := time.Now()
		if err := pool.FollowUser(context.Background(), User{ID: "42"}); err != nil {
			t.Fatalf("Pool.FollowUser: %v", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second || backupHits.Load() != 1 {
			t.Fatalf("elapsed=%s backupHits=%d, want fast failover to backup", elapsed, backupHits.Load())
		}
	})

	t.Run("fails over to backup on transient 503", func(t *testing.T) {
		var primaryHits, backupHits atomic.Int64
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			primaryHits.Add(1)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		defer primarySrv.Close()
		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupHits.Add(1)
			_, _ = w.Write([]byte(`{"id_str":"42"}`))
		}))
		defer backupSrv.Close()

		pool := &Pool{clients: []*Client{newHeaderTestClient(primarySrv), newHeaderTestClient(backupSrv)}, hasPrimary: true}
		if err := pool.FollowUser(context.Background(), User{ID: "42"}); err != nil {
			t.Fatalf("Pool.FollowUser failed on transient primary error: %v", err)
		}
		if primaryHits.Load() == 0 || backupHits.Load() != 1 {
			t.Fatalf("primaryHits=%d backupHits=%d, want failover to backup", primaryHits.Load(), backupHits.Load())
		}
	})
}

type errReadCloser struct {
	err error
}

func (e errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e errReadCloser) Close() error             { return nil }

func TestGetSelfScreenNameReadErrAndOversizedBody(t *testing.T) {
	t.Run("HTTP 403 read error does not disable client", func(t *testing.T) {
		readBoom := errors.New("connection reset mid-body")
		client := &Client{
			http: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       errReadCloser{err: readBoom},
					}, nil
				}),
			},
			baseURL:      "https://x.com",
			authToken:    "tok",
			csrfToken:    "ct0",
			limiter:      newRateLimiter(),
			retryBackoff: func(int) time.Duration { return 0 },
		}
		_, err := client.GetSelfScreenName(context.Background())
		if !errors.Is(err, readBoom) {
			t.Fatalf("err = %v, want %v", err, readBoom)
		}
		if client.isDisabled() {
			t.Fatal("HTTP 403 with body read error must NOT disable client")
		}
	})

	t.Run("oversized HTTP 200 and 403 bodies return ErrBodyTooLarge without disabling", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), (4<<20)+16)
		for _, status := range []int{http.StatusOK, http.StatusForbidden} {
			client := &Client{
				http: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: status,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(bytes.NewReader(oversized)),
						}, nil
					}),
				},
				baseURL:      "https://x.com",
				authToken:    "tok",
				csrfToken:    "ct0",
				limiter:      newRateLimiter(),
				retryBackoff: func(int) time.Duration { return 0 },
			}
			_, err := client.GetSelfScreenName(context.Background())
			if !errors.Is(err, httpx.ErrBodyTooLarge) {
				t.Fatalf("status=%d err = %v, want ErrBodyTooLarge", status, err)
			}
			if client.isDisabled() {
				t.Fatalf("status=%d oversized body must NOT disable client", status)
			}
		}
	})
}

func TestRecordErrorSkipsCanceledAndClientDisabled(t *testing.T) {
	c := &Client{}
	c.disable(errors.New("账号已锁定（code 326）"))
	c.recordError(ErrClientDisabled)
	c.recordError(fmt.Errorf("wrapped: %w", ErrClientDisabled))
	c.recordError(context.Canceled)
	c.recordError(fmt.Errorf("wrapped: %w", context.Canceled))

	c.mu.Lock()
	got := c.lastError
	c.mu.Unlock()
	if got != "账号已锁定（code 326）" {
		t.Fatalf("lastError = %q, want original root cause preserved", got)
	}
}

func TestAccountTransportEvictionPreservesDirectKeyAndEvictsOldestProxy(t *testing.T) {
	accountTransports.Lock()
	saved := accountTransports.items
	accountTransports.items = make(map[string]*cachedAccountTransport)
	now := time.Now()
	// Put direct key "" with the OLDEST timestamp so it would have broken the old oldestKey == "" logic.
	accountTransports.items[""] = &cachedAccountTransport{
		transport: &http.Transport{},
		lastUsed:  now.Add(-2 * time.Hour),
	}
	oldestProxy := "http://127.0.0.1:10000"
	for i := 0; i < maxAccountTransports-1; i++ {
		proxyKey := fmt.Sprintf("http://127.0.0.1:%d", 10000+i)
		accountTransports.items[proxyKey] = &cachedAccountTransport{
			transport: &http.Transport{},
			lastUsed:  now.Add(-time.Hour + time.Duration(i)*time.Second),
		}
	}
	accountTransports.Unlock()
	t.Cleanup(func() {
		accountTransports.Lock()
		accountTransports.items = saved
		accountTransports.Unlock()
	})

	newProxy := "http://127.0.0.1:29999"
	if _, err := accountTransportForProxy(newProxy); err != nil {
		t.Fatalf("accountTransportForProxy: %v", err)
	}

	accountTransports.Lock()
	defer accountTransports.Unlock()
	if len(accountTransports.items) > maxAccountTransports {
		t.Fatalf("cache size = %d, exceeded maxAccountTransports=%d", len(accountTransports.items), maxAccountTransports)
	}
	if _, ok := accountTransports.items[""]; !ok {
		t.Fatal("direct transport key \"\" must not be evicted")
	}
	if _, ok := accountTransports.items[oldestProxy]; ok {
		t.Fatalf("oldest proxy %q should have been evicted", oldestProxy)
	}
	if _, ok := accountTransports.items[newProxy]; !ok {
		t.Fatalf("newly inserted proxy %q missing from cache", newProxy)
	}
}
