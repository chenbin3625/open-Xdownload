package xscrape

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestProxyLockSecondRequestReturnsProxyErrorWithoutRateLimitWait(t *testing.T) {
	cases := []struct {
		name       string
		quota      bool
		wantErr    error
		wantPhrase string
	}{
		{name: "quota", quota: true, wantErr: httpx.ErrProxyQuotaExceeded, wantPhrase: "流量已达上限"},
		{name: "disabled", quota: false, wantErr: httpx.ErrProxyDisabled, wantPhrase: "已停用"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const lockedProxy = "http://locked-proxy:7890"
			h := newHarness(t, emptyGraphQL)
			account, err := h.store.CreateXAccount(context.Background(), storage.XAccount{
				AuthToken: "tok-locked", CSRFToken: "ct-locked", Proxy: lockedProxy, Active: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			resetAt := h.clock.Now().Add(time.Hour)
			httpx.SetProxyGate(func(rawURL string) error {
				if strings.TrimSpace(rawURL) != lockedProxy {
					return nil
				}
				if tc.quota {
					return &proxy.UnavailableError{
						ProxyID: account.ProxyID, ProxyName: "锁定代理", Reason: "流量已达上限",
						Quota: true, ResetAt: resetAt,
					}
				}
				return &proxy.UnavailableError{
					ProxyID: account.ProxyID, ProxyName: "锁定代理", Reason: "已停用",
				}
			})
			defer httpx.SetProxyGate(nil)

			var sleeps int
			h.engine.sleep = func(ctx context.Context, _ time.Duration) error {
				sleeps++
				return ctx.Err()
			}

			_, _, err = h.source().graphQLWithAccount(context.Background(), xapi.UserByScreenNamePath, url.Values{}, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("first request err = %v, want %v", err, tc.wantErr)
			}

			sleeps = 0
			_, _, err = h.source().graphQLWithAccount(context.Background(), xapi.UserByScreenNamePath, url.Values{}, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("second request err = %v, want %v", err, tc.wantErr)
			}
			if xapi.IsRateLimitError(err) || xapi.IsAllClientsRateLimited(err) {
				t.Fatalf("proxy lock must not be reported as rate limit: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantPhrase) {
				t.Fatalf("error text = %q, want containment of %q", err.Error(), tc.wantPhrase)
			}
			if sleeps != 0 {
				t.Fatalf("proxy-locked pool slept %d times, want 0", sleeps)
			}
		})
	}
}

func TestGraphQL404RetryReloadsAccountStateWithoutHoldingSlotWait(t *testing.T) {
	t.Run("deactivated during rediscovery", func(t *testing.T) {
		var graphqlHits atomic.Int32
		var homeHits atomic.Int32
		var accountID int64
		h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				homeHits.Add(1)
				if err := h.store.DeactivateXAccount(context.Background(), accountID, "停用"); err != nil {
					t.Errorf("DeactivateXAccount: %v", err)
				}
				writeJSON(w, http.StatusOK, "<html></html>")
				return
			}
			graphqlHits.Add(1)
			writeJSON(w, http.StatusNotFound, `{"errors":[{"message":"Not Found"}]}`)
		})
		acc := h.account("tok-404", "ct-404", "")
		accountID = acc.ID

		_, err := h.source().GraphQL(context.Background(), xapi.UserByRestIDPath, url.Values{})
		if !errors.Is(err, xapi.ErrClientDisabled) {
			t.Fatalf("err = %v, want ErrClientDisabled after reload", err)
		}
		if got := graphqlHits.Load(); got != 1 {
			t.Fatalf("graphql hits = %d, want 1 (must not retry with stale account state)", got)
		}
		if homeHits.Load() == 0 {
			t.Fatal("expected queryID rediscovery request on 404")
		}
	})

	t.Run("credentials rotated during rediscovery", func(t *testing.T) {
		var mu sync.Mutex
		var tokens []string
		var accountID int64
		h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				newToken := "tok-rotated"
				if _, err := h.store.UpdateXAccount(context.Background(), accountID, storage.XAccountPatch{AuthToken: &newToken}); err != nil {
					t.Errorf("UpdateXAccount: %v", err)
				}
				writeJSON(w, http.StatusOK, "<html></html>")
				return
			}
			token := requestAuthToken(r)
			mu.Lock()
			tokens = append(tokens, token)
			mu.Unlock()
			if token == "tok-old" {
				writeJSON(w, http.StatusNotFound, `{"errors":[{"message":"Not Found"}]}`)
				return
			}
			writeJSON(w, http.StatusOK, `{"data":{"ok":true}}`)
		})
		acc := h.account("tok-old", "ct-old", "")
		accountID = acc.ID

		payload, err := h.source().GraphQL(context.Background(), xapi.UserByRestIDPath, url.Values{})
		if err != nil {
			t.Fatalf("GraphQL after 404 retry: %v", err)
		}
		if string(payload) != `{"data":{"ok":true}}` {
			t.Fatalf("payload = %s", payload)
		}
		mu.Lock()
		gotTokens := append([]string(nil), tokens...)
		mu.Unlock()
		if len(gotTokens) != 2 || gotTokens[0] != "tok-old" || gotTokens[1] != "tok-rotated" {
			t.Fatalf("tokens = %v, want [tok-old tok-rotated]", gotTokens)
		}
	})
}

func TestProbeVerificationRecordIsScopedToCredentials(t *testing.T) {
	var probeHits atomic.Int32
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == probePath {
			probeHits.Add(1)
			writeJSON(w, http.StatusUnauthorized, `{"errors":[{"code":32}]}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/i/api/graphql/") {
			writeJSON(w, http.StatusUnauthorized, `{"errors":[{"code":32}]}`)
			return
		}
		writeJSON(w, http.StatusOK, "<html></html>")
	})
	acc := h.account("old-tok", "old-ct", "")
	h.engine.probes.markFor(acc.ID, accountCredentialKey(acc), h.clock.Now())

	newToken := "bad-new-tok"
	updated, err := h.store.UpdateXAccount(context.Background(), acc.ID, storage.XAccountPatch{AuthToken: &newToken})
	if err != nil {
		t.Fatal(err)
	}
	if accountCredentialKey(updated) == accountCredentialKey(acc) {
		t.Fatal("credential fingerprint did not change after token rotation")
	}

	_, err = h.source().GraphQL(context.Background(), xapi.UserByRestIDPath, url.Values{})
	if err == nil {
		t.Fatal("expected 401 error for rotated bad cookie")
	}
	if probeHits.Load() != 1 {
		t.Fatalf("probe hits after credential rotation = %d, want 1", probeHits.Load())
	}
	current, err := h.store.GetXAccount(context.Background(), acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Active {
		t.Fatalf("rotated bad cookie must be deactivated, account = %+v", current)
	}
}

func TestConfirmUnauthorizedDefaultBranchSkipsStaleCredentials(t *testing.T) {
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == probePath {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"boom"}`)
			return
		}
		writeJSON(w, http.StatusNotFound, `{}`)
	})
	ctx := context.Background()
	acc := h.account("old-tok", "old-ct", "")
	newToken := "new-tok"
	if _, err := h.store.UpdateXAccount(ctx, acc.ID, storage.XAccountPatch{AuthToken: &newToken}); err != nil {
		t.Fatal(err)
	}

	h.engine.confirmUnauthorized(ctx, acc, "", nil)
	current, err := h.store.GetXAccount(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.ErrorMsg != "" {
		t.Fatalf("stale default probe wrote error message: %q", current.ErrorMsg)
	}
	locks, err := h.store.ListXAccountLocks(ctx, h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(locks) != 0 {
		t.Fatalf("stale default probe created locks: %+v", locks)
	}

	// Matching credentials still record the undecided-401 error and short cooldown.
	h.engine.confirmUnauthorized(ctx, current, "", nil)
	current, err = h.store.GetXAccount(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(current.ErrorMsg, "401 无法确认") {
		t.Fatalf("current account error = %q, want 401 无法确认", current.ErrorMsg)
	}
	locks, err = h.store.ListXAccountLocks(ctx, h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(locks) != 1 || locks[0].Queue != "*" {
		t.Fatalf("locks = %+v, want one wildcard cooldown lock", locks)
	}
}

func TestRateLimitTrackerZeroResetEntryExpires(t *testing.T) {
	now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	var tracker rateLimitTracker
	header := http.Header{
		"X-Rate-Limit-Limit":     []string{"50"},
		"X-Rate-Limit-Remaining": []string{"2"},
	}
	tracker.recordHeaders(1, "UserMedia", header, now)
	if !tracker.isLowQuota(1, "UserMedia", now) {
		t.Fatal("expected low quota right after recording")
	}
	if snap := tracker.snapshot(1, now); len(snap) != 1 || snap["UserMedia"].Remaining != 2 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !tracker.isLowQuota(1, "UserMedia", now.Add(rateLimitEntryTTL-time.Second)) {
		t.Fatal("entry expired before TTL")
	}
	later := now.Add(rateLimitEntryTTL)
	if tracker.isLowQuota(1, "UserMedia", later) {
		t.Fatal("zero-reset low quota entry must expire after TTL")
	}

	tracker.recordHeaders(2, "Likes", header, now)
	if snap := tracker.snapshotAll(later); len(snap) != 0 {
		t.Fatalf("snapshotAll = %+v, want no stale zero-reset entries", snap)
	}
	tracker.mu.Lock()
	remaining := len(tracker.entries)
	tracker.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("entries after snapshotAll = %d, want 0", remaining)
	}
}

func TestMetaProxyReusesOnlyActiveAccountProxy(t *testing.T) {
	const stickyProxy = "http://sticky-active:7890"
	const fallbackProxy = "http://fallback:7890"
	httpx.SetProxyGate(nil)
	defer httpx.SetProxyGate(nil)

	h := newHarness(t, emptyGraphQL)
	h.engine.tidMu.Lock()
	h.engine.tidProxy = stickyProxy
	h.engine.tidMu.Unlock()

	if got := h.engine.metaProxyFor(fallbackProxy); got != fallbackProxy {
		t.Fatalf("metaProxyFor without active account = %q, want fallback %q", got, fallbackProxy)
	}
	acc, err := h.store.CreateXAccount(context.Background(), storage.XAccount{
		AuthToken: "active-tok", CSRFToken: "active-ct", Proxy: stickyProxy, Active: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.engine.metaProxyFor(fallbackProxy); got != stickyProxy {
		t.Fatalf("metaProxyFor with active account using sticky = %q, want %q", got, stickyProxy)
	}
	inactive := false
	if _, err := h.store.UpdateXAccount(context.Background(), acc.ID, storage.XAccountPatch{Active: &inactive}); err != nil {
		t.Fatal(err)
	}
	if got := h.engine.metaProxyFor(fallbackProxy); got != fallbackProxy {
		t.Fatalf("metaProxyFor after account deactivated = %q, want fallback %q", got, fallbackProxy)
	}
}

func TestTransportErrorEvictsStickyTidProxy(t *testing.T) {
	prevDial := proxyDialTimeout
	proxyDialTimeout = 50 * time.Millisecond
	t.Cleanup(func() { proxyDialTimeout = prevDial })

	const badProxy = "http://127.0.0.1:19995"
	h := newHarness(t, emptyGraphQL)
	h.engine.opts.TransactionIDs = nil
	h.engine.opts.Transport = nil
	old := &fakeGenerator{}
	h.engine.tidMu.Lock()
	h.engine.tid = old
	h.engine.tidProxy = badProxy
	h.engine.tidMu.Unlock()

	badTransport := wrapDialTimeout(&http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	h.engine.transportMu.Lock()
	h.engine.transports = map[string]*http.Transport{badProxy: badTransport}
	h.engine.transportOrder = []string{badProxy}
	h.engine.transportMu.Unlock()

	if _, err := h.store.CreateXAccount(context.Background(), storage.XAccount{
		AuthToken: "tok-badproxy", CSRFToken: "ct-badproxy", Proxy: badProxy, Active: true,
	}); err != nil {
		t.Fatal(err)
	}
	httpx.SetProxyGate(nil)
	defer httpx.SetProxyGate(nil)

	if _, _, err := h.source().graphQLWithAccount(context.Background(), xapi.UserByScreenNamePath, url.Values{}, nil); err == nil {
		t.Fatal("expected transport error from dead proxy")
	}
	h.engine.tidMu.Lock()
	gotProxy := h.engine.tidProxy
	gotTid := h.engine.tid
	h.engine.tidMu.Unlock()
	if gotProxy != "" || gotTid != nil {
		t.Fatalf("dead proxy tid state not evicted: proxy=%q tid=%v", gotProxy, gotTid)
	}
	if _, invalidates := old.counts(); invalidates != 1 {
		t.Fatalf("old generator invalidates = %d, want 1", invalidates)
	}
}

func TestGeneratorForInvalidatesOldAndDoesNotFallbackOnFailure(t *testing.T) {
	h := newHarness(t, emptyGraphQL)
	h.engine.opts.TransactionIDs = nil
	h.engine.opts.Transport = nil
	t.Cleanup(func() { httpx.PruneProxies(nil) })

	old := &fakeGenerator{}
	const oldProxy = "http://127.0.0.1:19991"
	newProxy := "http://127.0.0.1:19992"
	h.engine.tidMu.Lock()
	h.engine.tid = old
	h.engine.tidProxy = oldProxy
	h.engine.tidMu.Unlock()

	if got := h.engine.generatorFor("ftp://invalid-proxy"); got != nil {
		t.Fatalf("generatorFor with failing transport = %v, want nil (no old-generator fallback)", got)
	}
	if _, invalidates := old.counts(); invalidates != 0 {
		t.Fatalf("failed replacement invalidated old generator %d times, want 0", invalidates)
	}

	next := h.engine.generatorFor(newProxy)
	if next == nil || next == old {
		t.Fatalf("generatorFor valid proxy did not replace old generator (next=%v old=%v)", next, old)
	}
	if _, invalidates := old.counts(); invalidates != 1 {
		t.Fatalf("old generator invalidates = %d, want 1 before replacement", invalidates)
	}
	h.engine.tidMu.Lock()
	gotProxy := h.engine.tidProxy
	h.engine.tidMu.Unlock()
	if gotProxy != newProxy {
		t.Fatalf("tidProxy = %q, want %q", gotProxy, newProxy)
	}
}

func TestProxyPruneInvalidatesCachedTransportsAndStickyProxy(t *testing.T) {
	const payload = "ok-after-prune"
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, payload)
	}))
	defer proxyServer.Close()
	proxyURL := proxyServer.URL
	httpx.TakeTraffic()
	t.Cleanup(func() {
		httpx.PruneProxies(nil)
		httpx.SetProxyGate(nil)
	})

	h := newHarness(t, emptyGraphQL)
	h.engine.opts.TransactionIDs = nil
	h.engine.opts.Transport = nil

	roundTripper, err := h.engine.transport(proxyURL)
	if err != nil {
		t.Fatalf("engine.transport: %v", err)
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: roundTripper}
	resp, err := client.Get("http://example.invalid/before-prune")
	if err != nil {
		t.Fatalf("request through proxy before prune: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if rx, tx := httpx.PeekTraffic(proxyURL); rx < int64(len(payload)) || tx <= 0 {
		t.Fatalf("traffic before prune = (rx=%d tx=%d), want rx>=%d tx>0", rx, tx, len(payload))
	}

	fake := &fakeGenerator{}
	h.engine.tidMu.Lock()
	h.engine.tid = fake
	h.engine.tidProxy = proxyURL
	h.engine.tidMu.Unlock()

	httpx.PruneProxies([]string{"http://other-proxy.invalid:1"})

	h.engine.transportMu.Lock()
	_, cached := h.engine.transports[proxyURL]
	orderLen := len(h.engine.transportOrder)
	h.engine.transportMu.Unlock()
	if cached || orderLen != 0 {
		t.Fatalf("pruned transport still cached: cached=%v orderLen=%d", cached, orderLen)
	}
	h.engine.tidMu.Lock()
	gotProxy := h.engine.tidProxy
	gotTid := h.engine.tid
	h.engine.tidMu.Unlock()
	if gotProxy != "" || gotTid != nil {
		t.Fatalf("pruned sticky tid not cleared: proxy=%q tid=%v", gotProxy, gotTid)
	}
	if _, invalidates := fake.counts(); invalidates != 1 {
		t.Fatalf("pruned generator invalidates = %d, want 1", invalidates)
	}

	// A fresh transport must dial and meter into the new live counter, not an orphan.
	roundTripper, err = h.engine.transport(proxyURL)
	if err != nil {
		t.Fatalf("engine.transport after prune: %v", err)
	}
	client = &http.Client{Timeout: 3 * time.Second, Transport: roundTripper}
	resp, err = client.Get("http://example.invalid/after-prune")
	if err != nil {
		t.Fatalf("request through proxy after prune: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if rx, tx := httpx.PeekTraffic(proxyURL); rx < int64(len(payload)) || tx <= 0 {
		t.Fatalf("traffic after prune = (rx=%d tx=%d), want rx>=%d tx>0", rx, tx, len(payload))
	}
}

func TestDoPinnedMapsMissingAccountToClientDisabled(t *testing.T) {
	h := newHarness(t, emptyGraphQL)
	acc := h.account("tok-deleted", "ct-deleted", "")
	if err := h.store.DeleteXAccount(context.Background(), acc.ID); err != nil {
		t.Fatal(err)
	}
	_, err := h.source().doPinned(context.Background(), acc, http.MethodGet, xapi.UserByRestIDPath, url.Values{}, nil)
	if !errors.Is(err, xapi.ErrClientDisabled) {
		t.Fatalf("doPinned deleted account error = %v, want ErrClientDisabled", err)
	}
}
