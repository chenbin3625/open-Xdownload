package httpx

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestWaitXRequestForScopeIsolatesIndependentScopes(t *testing.T) {
	scopeA := "test-scope-a-" + t.Name()
	scopeB := "test-scope-b-" + t.Name()
	t.Cleanup(func() {
		scopedXRequests.Lock()
		delete(scopedXRequests.items, scopeA)
		delete(scopedXRequests.items, scopeB)
		scopedXRequests.Unlock()
	})

	if err := WaitXRequestForScope(context.Background(), scopeA); err != nil {
		t.Fatalf("first scopeA wait: %v", err)
	}
	SlowXRequestsForScope(scopeA)

	// Slowing scopeA must not delay or block scopeB.
	start := time.Now()
	if err := WaitXRequestForScope(context.Background(), scopeB); err != nil {
		t.Fatalf("first scopeB wait: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("scopeB was unexpectedly delayed by scopeA slow mode: %v", elapsed)
	}

	// Second request in scopeA with a short deadline should fail due to scopeA's 3s slow interval.
	ctxA, cancelA := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelA()
	if err := WaitXRequestForScope(ctxA, scopeA); err == nil {
		t.Fatal("expected scopeA slow mode to reject short-deadline second request")
	}
}

func TestScopedLimiterEvictionSkipsRecentlyUsedEntries(t *testing.T) {
	prefix := "evict-test-" + t.Name() + "-"
	recentKey := prefix + "recent"
	staleKey := prefix + "stale-oldest"
	newKey := prefix + "new"
	t.Cleanup(func() {
		scopedXRequests.Lock()
		for k := range scopedXRequests.items {
			if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
				delete(scopedXRequests.items, k)
			}
		}
		scopedXRequests.Unlock()
	})

	now := time.Now()
	scopedXRequests.Lock()
	// Put recentKey with the OLDEST lastUsed timestamp, but last within <1s so it must not be evicted.
	recent := &xRequestLimiter{last: now}
	recent.lastUsed.Store(1)
	scopedXRequests.items[recentKey] = recent

	staleOldest := &xRequestLimiter{last: now.Add(-5 * time.Second)}
	staleOldest.lastUsed.Store(2)
	scopedXRequests.items[staleKey] = staleOldest

	for i := 0; len(scopedXRequests.items) < maxScopedXRequestLimiters; i++ {
		k := fmt.Sprintf("%sfiller-%d", prefix, i)
		item := &xRequestLimiter{last: now.Add(-5 * time.Second)}
		item.lastUsed.Store(int64(100 + i))
		scopedXRequests.items[k] = item
	}
	scopedXRequests.Unlock()

	_ = xLimiterForScope(newKey)

	scopedXRequests.RLock()
	_, recentKept := scopedXRequests.items[recentKey]
	_, staleStillPresent := scopedXRequests.items[staleKey]
	scopedXRequests.RUnlock()

	if !recentKept {
		t.Fatal("recently active scope (last < 1s ago) was evicted")
	}
	if staleStillPresent {
		t.Fatal("expected oldest stale scope to be evicted instead of recent scope")
	}
}
