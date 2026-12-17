package storage

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestXAccountDailyBudgetMigratesExistingUsage(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "x-account-budget-v23.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	account, err := store.CreateXAccount(ctx, XAccount{AuthToken: "legacy-token", CSRFToken: "ct0"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if err := store.IncrementXAccountStat(ctx, account.ID, "UserTweets", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
ALTER TABLE x_accounts DROP COLUMN daily_user_tweets_limit;
ALTER TABLE x_accounts DROP COLUMN daily_429_limit;
ALTER TABLE x_account_stats DROP COLUMN attempts;
ALTER TABLE x_account_stats DROP COLUMN rate_limited;
DROP TABLE x_account_daily_limits;
DELETE FROM schema_migrations WHERE name = 'x_account_daily_limits';
PRAGMA user_version = 23;`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	account, err = upgraded.GetXAccount(ctx, account.ID)
	if err != nil || account.DailyUserTweetsLimit != -1 || account.Daily429Limit != -1 {
		t.Fatalf("existing account should inherit both defaults: %+v, %v", account, err)
	}
	stats, err := upgraded.ListXAccountStats(ctx, "2026-12-17")
	if err != nil || len(stats) != 1 || stats[0].Requests != 1 || stats[0].Attempts != 1 || stats[0].RateLimited != 0 {
		t.Fatalf("unexpected migrated stats: %+v, %v", stats, err)
	}
}

func TestXAccountDailyBudgetConcurrentAndPersistent(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "x-account-budget.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	account, err := store.CreateXAccount(ctx, XAccount{AuthToken: "token", CSRFToken: "ct0"})
	if err != nil {
		t.Fatal(err)
	}
	limit := int64(1)
	if _, err := store.UpdateXAccountDailyLimits(ctx, &limit, &limit); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 17, 23, 59, 0, 0, time.UTC)
	midnight := now.Add(time.Minute)
	var wg sync.WaitGroup
	var sent atomic.Int64
	for range 12 {
		wg.Go(func() {
			block, err := store.ReserveXAccountRequest(ctx, account.ID, account.AuthToken, "UserTweets", now)
			if err != nil {
				t.Error(err)
			} else if block.Until.IsZero() {
				sent.Add(1)
			} else if !block.Daily || !block.Until.Equal(midnight) {
				t.Errorf("unexpected daily block: %+v", block)
			}
		})
	}
	wg.Wait()
	if got := sent.Load(); got != 1 {
		t.Fatalf("reserved %d attempts, want 1", got)
	}
	reset := midnight.Add(time.Minute)
	if err := store.RecordXAccount429(ctx, account.ID, "UserMedia", now, reset); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	for _, tc := range []struct {
		queue     string
		at, until time.Time
		daily     bool
	}{
		{"UserTweets", now, midnight, true},
		{"UserMedia", now, reset, true},
		{"UserMedia", midnight, reset, false},
		{"UserTweets", midnight, time.Time{}, false},
	} {
		block, err := reopened.XAccountRequestBlock(ctx, account.ID, tc.queue, tc.at)
		if err != nil || !block.Until.Equal(tc.until) || block.Daily != tc.daily {
			t.Fatalf("%s at %s: block=%+v err=%v", tc.queue, tc.at, block, err)
		}
	}
	if err := reopened.UnlockXAccount(ctx, account.ID, ""); err != nil {
		t.Fatal(err)
	}
	block, err := reopened.XAccountRequestBlock(ctx, account.ID, "UserMedia", now)
	if err != nil || !block.Daily || !block.Until.Equal(midnight) {
		t.Fatalf("after unlock: block=%+v err=%v", block, err)
	}
	zero := int64(0)
	if _, err := reopened.UpdateXAccount(ctx, account.ID, XAccountPatch{Daily429Limit: &zero}); err != nil {
		t.Fatal(err)
	}
	block, err = reopened.XAccountRequestBlock(ctx, account.ID, "UserMedia", now)
	if err != nil || !block.Until.IsZero() {
		t.Fatalf("after override: block=%+v err=%v", block, err)
	}
}
