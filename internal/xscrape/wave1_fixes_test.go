package xscrape

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestParseRateLimitResetStrictAndNoFalseLockOnPastReset(t *testing.T) {
	now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)

	if _, ok := parseRateLimitResetStrict(http.Header{"Retry-After": []string{"120"}}, now); ok {
		t.Fatal("must not fall back to Retry-After")
	}
	if _, ok := parseRateLimitResetStrict(http.Header{"X-Rate-Limit-Reset": []string{"0"}}, now); ok {
		t.Fatal("unix 0 must fail")
	}
	if _, ok := parseRateLimitResetStrict(http.Header{"X-Rate-Limit-Reset": []string{"-5"}}, now); ok {
		t.Fatal("negative unix must fail")
	}
	if _, ok := parseRateLimitResetStrict(http.Header{"X-Rate-Limit-Reset": []string{"not-a-number"}}, now); ok {
		t.Fatal("non-numeric reset must fail")
	}
	if _, ok := parseRateLimitResetStrict(http.Header{"X-Rate-Limit-Reset": []string{"99999999999999999999999999"}}, now); ok {
		t.Fatal("overflow reset must fail")
	}

	past := now.Add(-10 * time.Second)
	got, ok := parseRateLimitResetStrict(http.Header{"X-Rate-Limit-Reset": []string{strconv.FormatInt(past.Unix(), 10)}}, now)
	if !ok || !got.Equal(past) {
		t.Fatalf("past reset = (%v, %v), want (%v, true)", got, ok, past)
	}

	// Past reset with Remaining=0 must not lock the account for 1 minute.
	var tracker rateLimitTracker
	_, shouldLock := tracker.recordHeaders(1, "UserMedia", http.Header{
		"X-Rate-Limit-Limit":     []string{"50"},
		"X-Rate-Limit-Remaining": []string{"0"},
		"X-Rate-Limit-Reset":     []string{strconv.FormatInt(past.Unix(), 10)},
	}, now)
	if shouldLock {
		t.Fatal("past reset must not trigger proactive lock")
	}

	// Far future unix seconds/millis are capped at maxRateLimitWait.
	farFuture := now.Add(72 * time.Hour)
	for _, raw := range []string{
		strconv.FormatInt(farFuture.Unix(), 10),
		strconv.FormatInt(farFuture.UnixMilli(), 10),
	} {
		got, ok := parseRateLimitResetStrict(http.Header{"X-Rate-Limit-Reset": []string{raw}}, now)
		if !ok || !got.Equal(now.Add(maxRateLimitWait)) {
			t.Fatalf("raw=%s got=(%v, %v), want %v", raw, got, ok, now.Add(maxRateLimitWait))
		}
	}
}

func TestRateLimitTrackerSnapshotAllPrunesExpired(t *testing.T) {
	now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	var tracker rateLimitTracker
	tracker.recordHeaders(1, "UserMedia", http.Header{
		"X-Rate-Limit-Limit":     []string{"50"},
		"X-Rate-Limit-Remaining": []string{"10"},
		"X-Rate-Limit-Reset":     []string{strconv.FormatInt(now.Add(-time.Second).Unix(), 10)},
	}, now)
	tracker.recordHeaders(2, "Likes", http.Header{
		"X-Rate-Limit-Limit":     []string{"100"},
		"X-Rate-Limit-Remaining": []string{"80"},
		"X-Rate-Limit-Reset":     []string{strconv.FormatInt(now.Add(5*time.Minute).Unix(), 10)},
	}, now)

	snap := tracker.snapshotAll(now)
	if len(snap) != 1 || snap[2]["Likes"].Remaining != 80 {
		t.Fatalf("snapshotAll = %+v, want only account 2 Likes", snap)
	}
	tracker.mu.Lock()
	entryCount := len(tracker.entries)
	tracker.mu.Unlock()
	if entryCount != 1 {
		t.Fatalf("expected expired entry to be pruned, remaining=%d", entryCount)
	}
}

func TestStaleProbeTOCTOUSkipsCallbacksWhenCredentialsChanged(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == probePath {
			writeJSON(w, http.StatusUnauthorized, `{"errors":[{"code":32}]}`)
			return
		}
		writeJSON(w, http.StatusUnauthorized, `{"errors":[{"code":32}]}`)
	})
	acc := h.account("old-tok", "old-ct0", "")
	h.engine.probes.mark(acc.ID, h.clock.Now())

	var notified atomic.Int32
	h.engine.SetOnAccountDeactivated(func(accountID int64, screenName, reason string) {
		notified.Add(1)
	})

	// Simulate concurrent credential rotation after snapshot was captured.
	newTok := "new-tok"
	if _, err := h.store.UpdateXAccount(ctx, acc.ID, storage.XAccountPatch{AuthToken: &newTok}); err != nil {
		t.Fatal(err)
	}

	h.engine.deactivateAccount(ctx, acc, 32)
	h.source().checkAccount(ctx, acc)
	if !h.engine.probes.recent(acc.ID, h.clock.Now()) {
		t.Fatal("stale deactivateAccount/checkAccount must not forget probe record")
	}
	h.engine.probes.forget(acc.ID)
	h.engine.confirmUnauthorized(ctx, acc, "", nil)

	reloaded, err := h.store.GetXAccount(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Active || reloaded.AuthToken != "new-tok" {
		t.Fatalf("stale probe modified rotated account: %+v", reloaded)
	}
	if notified.Load() != 0 {
		t.Fatalf("expected 0 deactivation notifications for stale snapshot, got %d", notified.Load())
	}
}

func TestSourcePreservesStickyTidProxyAndMetaProxyChecksHealth(t *testing.T) {
	const stickyProxy = "http://sticky-proxy:7890"
	const fallbackProxy = "http://fallback-proxy:7890"

	// Calling Source with empty global proxy must not wipe sticky tidProxy.
	h := newHarness(t, emptyGraphQL)
	e := h.engine
	e.tidMu.Lock()
	e.tidProxy = stickyProxy
	e.tid = fixedTID{}
	e.tidMu.Unlock()

	if _, err := e.Source(context.Background(), config.AppConfig{}); err != nil {
		t.Fatal(err)
	}
	e.tidMu.Lock()
	gotSticky := e.tidProxy
	e.tidMu.Unlock()
	if gotSticky != stickyProxy {
		t.Fatalf("tidProxy = %q, want %q", gotSticky, stickyProxy)
	}

	httpx.SetProxyGate(func(rawURL string) error {
		if strings.TrimSpace(rawURL) == stickyProxy {
			return &proxy.UnavailableError{ProxyName: "sticky", Reason: "disabled"}
		}
		return nil
	})
	defer httpx.SetProxyGate(nil)

	if got := e.metaProxyFor(fallbackProxy); got != fallbackProxy {
		t.Fatalf("metaProxyFor with unhealthy sticky = %q, want %q", got, fallbackProxy)
	}

	// currentGeneratorFor must not return a direct-connection generator when proxy != "".
	e2 := NewEngine(nil, Options{})
	e2.tidMu.Lock()
	e2.tid = fixedTID{}
	e2.tidProxy = ""
	e2.tidMu.Unlock()
	if got := e2.currentGeneratorFor(fallbackProxy); got != nil {
		t.Fatalf("expected nil generator for proxied probe when tidProxy is direct, got %v", got)
	}
	if got := e2.currentGeneratorFor(""); got == nil {
		t.Fatal("expected generator for direct probe when tidProxy is direct")
	}
}

func TestAssetCacheTotalBytesCapUpdateNoEvictAndClear(t *testing.T) {
	now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	var c assetCache
	big := make([]byte, maxAssetCacheEntryBytes)
	for i := 0; i < 4; i++ {
		if !c.putIfGen("k"+strconv.Itoa(i), http.StatusOK, nil, big, now.Add(time.Duration(i)*time.Second), c.gen) {
			t.Fatalf("putIfGen k%d failed", i)
		}
	}
	if c.totalBytes != 4*maxAssetCacheEntryBytes {
		t.Fatalf("totalBytes = %d, want %d", c.totalBytes, 4*maxAssetCacheEntryBytes)
	}

	// Updating existing k0 must not evict k1..k3.
	if !c.putIfGen("k0", http.StatusOK, nil, big, now.Add(5*time.Second), c.gen) {
		t.Fatal("updating existing k0 failed")
	}
	if len(c.entries) != 4 || c.totalBytes != 4*maxAssetCacheEntryBytes {
		t.Fatalf("updating k0 evicted entries: len=%d totalBytes=%d", len(c.entries), c.totalBytes)
	}

	// Adding k4 exceeds maxAssetCacheTotalBytes (64 MiB), evicting oldest (k1).
	if !c.putIfGen("k4", http.StatusOK, nil, make([]byte, 1024), now.Add(6*time.Second), c.gen) {
		t.Fatal("putIfGen k4 failed")
	}
	if _, ok := c.entries["k1"]; ok {
		t.Fatal("expected oldest entry k1 to be evicted for totalBytes cap")
	}

	prevGen := c.gen
	c.inflight = map[string]*assetInflightCall{"x": {}}
	c.clear()
	if c.inflight != nil || c.totalBytes != 0 {
		t.Fatalf("clear did not reset inflight/totalBytes: inflight=%v totalBytes=%d", c.inflight, c.totalBytes)
	}
	if c.putIfGen("stale", http.StatusOK, nil, []byte("ok"), now, prevGen) {
		t.Fatal("putIfGen with stale generation must return false")
	}
}

func TestGraphQLWithAccountTransientBudgetCapsAmplification(t *testing.T) {
	var hits atomic.Int32
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("server error"))
	})
	for i := 1; i <= 5; i++ {
		h.account("tok-"+strconv.Itoa(i), "ct-"+strconv.Itoa(i), "")
	}
	_, _, err := h.source().graphQLWithAccount(context.Background(), xapi.UserMediaPath, url.Values{}, nil)
	if err == nil {
		t.Fatal("expected HTTP 500 error")
	}
	if got := int(hits.Load()); got != maxTotalTransientAttempts {
		t.Fatalf("total 500 attempts = %d, want capped at %d", got, maxTotalTransientAttempts)
	}
}

func TestGraphQLWithAccountProxyQuotaPlus429ReturnsPoolExhausted(t *testing.T) {
	const quotaProxyURL = "http://quota-peer:7890"
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Rate-Limit-Reset", strconv.FormatInt(h.clock.Now().Add(5*time.Minute).Unix(), 10))
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"errors":[{"code":88}]}`))
	})
	accA, err := h.store.CreateXAccount(context.Background(), storage.XAccount{AuthToken: "tokA", CSRFToken: "ctA", Active: true, IsPrimary: true, Proxy: quotaProxyURL})
	if err != nil {
		t.Fatal(err)
	}
	h.account("tokB", "ctB", "")

	httpx.SetProxyGate(func(rawURL string) error {
		if strings.TrimSpace(rawURL) == quotaProxyURL {
			return &proxy.UnavailableError{ProxyID: accA.ProxyID, ProxyName: "quota", Reason: "流量已达上限", Quota: true, ResetAt: h.clock.Now().Add(time.Hour)}
		}
		return nil
	})
	defer httpx.SetProxyGate(nil)

	_, _, err = h.source().graphQLWithAccount(xapi.WithYieldToScheduler(context.Background()), xapi.UserMediaPath, url.Values{}, nil)
	if !xapi.IsAllClientsRateLimited(err) {
		t.Fatalf("err = %v, want PoolExhausted when peer is proxy-quota-locked and other account is 429", err)
	}
}

func TestDiscoverQueryIDsReturnsErrorWhenAllScriptsFail(t *testing.T) {
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			writeJSON(w, http.StatusOK, `<html><script src="/a.js"></script><script src="/b.js"></script></html>`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	ids, err := discoverQueryIDs(context.Background(), h.engine, "")
	if len(ids) != 0 || err == nil {
		t.Fatalf("discoverQueryIDs = (%v, %v), want empty ids and non-nil error", ids, err)
	}
	if cd := queryIDRefreshCooldown(ids, err); cd != queryIDErrorTTL {
		t.Fatalf("cooldown = %v, want %v", cd, queryIDErrorTTL)
	}
}

func TestGuestWAF403And404Rewrite(t *testing.T) {
	var guestActivations atomic.Int32
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.1/guest/activate.json" {
			guestActivations.Add(1)
			writeJSON(w, http.StatusOK, `{"guest_token":"gt-1"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><title>Just a moment...</title>cf-challenge</html>`))
	})
	_, err := h.source().guestGraphQL(context.Background(), xapi.TweetResultPath(), url.Values{})
	if !errors.Is(err, xapi.ErrWAFChallenge) {
		t.Fatalf("err = %v, want ErrWAFChallenge", err)
	}
	if guestActivations.Load() != 1 {
		t.Fatalf("guest activations = %d, want 1 (no token refresh retry on WAF 403)", guestActivations.Load())
	}

	// Guest 404 retries when queryIDs.rewrite changes even if invalidation & refreshFor404 are throttled.
	var hits atomic.Int32
	h2 := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.1/guest/activate.json" {
			writeJSON(w, http.StatusOK, `{"guest_token":"gt-2"}`)
			return
		}
		if hits.Add(1) == 1 {
			h.engine.queryIDs.merge(map[string]string{"UserByRestId": "newDiscoveredQID123"})
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`not found`))
			return
		}
		writeJSON(w, http.StatusOK, `{"data":{"ok":true}}`)
	})
	h2.engine.invalidateTransactionIDs()
	h2.engine.queryIDs.mu.Lock()
	h2.engine.queryIDs.last404At = h2.clock.Now()
	h2.engine.queryIDs.mu.Unlock()

	if _, err := h2.source().guestGraphQL(context.Background(), xapi.UserByRestIDPath, url.Values{}); err != nil {
		t.Fatalf("expected guest 404 retry after rewrite changed, got: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", hits.Load())
	}
}

func TestProbeRecordsPruneExpired(t *testing.T) {
	now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	var p probeRecords
	p.mark(1, now)
	p.markRechecked(2, now)
	p.mark(3, now.Add(probeVerifiedTTL+time.Second))

	p.mu.Lock()
	_, has1 := p.verified[1]
	_, has2 := p.recheckedAt[2]
	_, has3 := p.verified[3]
	p.mu.Unlock()
	if has1 || has2 || !has3 {
		t.Fatalf("prune failed: has1=%v has2=%v has3=%v", has1, has2, has3)
	}
}

func TestHTTPCheckRedirectCaseInsensitiveDowngrade(t *testing.T) {
	from, _ := http.NewRequest(http.MethodGet, "HTTPS://x.com/a", nil)
	to, _ := http.NewRequest(http.MethodGet, "http://x.com/a", nil)
	err := checkRedirect(to, []*http.Request{from})
	if err == nil || !strings.Contains(err.Error(), "HTTPS 降级") {
		t.Fatalf("err = %v, want HTTPS downgrade error", err)
	}
}
