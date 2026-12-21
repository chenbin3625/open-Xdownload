package storage

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

func openProxyTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func mustCreateProxy(t *testing.T, store *Store, p Proxy) Proxy {
	t.Helper()
	created, err := store.CreateProxy(context.Background(), p)
	if err != nil {
		t.Fatalf("CreateProxy(%+v): %v", p, err)
	}
	return created
}

func TestProxyCRUDValidationAndDefault(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()

	// 用途至少一项；地址必须合法且唯一；重置日 1..28；流量上限不能为负。
	for name, p := range map[string]Proxy{
		"no-purpose": {URL: "http://127.0.0.1:7890"},
		"empty-url":  {URL: " ", API: true},
		"bad-scheme": {URL: "ftp://127.0.0.1:21", API: true},
		"bad-url":    {URL: "http://user:secret@:bad", API: true},
		"bad-day":    {URL: "http://127.0.0.1:7891", API: true, ResetDay: 29},
		"bad-limit":  {URL: "http://127.0.0.1:7892", API: true, TrafficLimitBytes: -1},
	} {
		if _, err := store.CreateProxy(ctx, p); err == nil {
			t.Fatalf("%s: CreateProxy should fail", name)
		}
	}

	p1 := mustCreateProxy(t, store, Proxy{Name: "主代理", URL: "http://u:secret@127.0.0.1:7890", API: true, Media: true, IsDefault: true, Enabled: true})
	if p1.PeriodStart != ProxyPeriodStart(1, time.Now()) || p1.UsedBytes != 0 {
		t.Fatalf("created proxy period = %q used = %d", p1.PeriodStart, p1.UsedBytes)
	}
	if _, err := store.CreateProxy(ctx, Proxy{URL: "http://u:secret@127.0.0.1:7890", API: true, Enabled: true}); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("duplicate URL error = %v", err)
	}

	p2 := mustCreateProxy(t, store, Proxy{Name: "备用", URL: "socks5://127.0.0.1:1080", API: true, IsDefault: true, Enabled: true})
	got1, _ := store.GetProxy(ctx, p1.ID)
	if got1.IsDefault {
		t.Fatalf("p1 should lose default after creating p2 as default")
	}
	if !p2.IsDefault {
		t.Fatalf("p2 should be default")
	}

	// 把 p1 设回默认应清掉 p2。
	yes, no := true, false
	if _, err := store.UpdateProxy(ctx, p1.ID, ProxyPatch{IsDefault: &yes}); err != nil {
		t.Fatal(err)
	}
	got2, _ := store.GetProxy(ctx, p2.ID)
	if got2.IsDefault {
		t.Fatalf("p2 should lose default after p1 set default")
	}
	// 名称为空回退主机名；重置日变更进入新周期清零用量。
	empty := ""
	day := 15
	updated, err := store.UpdateProxy(ctx, p2.ID, ProxyPatch{Name: &empty, ResetDay: &day, Media: &yes, API: &no})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "127.0.0.1:1080" || updated.ResetDay != 15 || !updated.Media || updated.API {
		t.Fatalf("updated = %+v", updated)
	}
	badDay := 0
	if _, err := store.UpdateProxy(ctx, p2.ID, ProxyPatch{ResetDay: &badDay}); err == nil {
		t.Fatalf("reset day 0 should fail update")
	}
	if _, err := store.UpdateProxy(ctx, 9999, ProxyPatch{Name: &empty}); err == nil {
		t.Fatalf("missing proxy should fail")
	}
}

func TestProxyUpdateDeleteWithBoundAccounts(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()

	p := mustCreateProxy(t, store, Proxy{Name: "账号代理", URL: "http://u:pass1@127.0.0.1:7890", API: true, Enabled: true})
	account, err := store.CreateXAccount(ctx, XAccount{AuthToken: "token-1", CSRFToken: "ct0-1", ProxyID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	if account.ProxyID != p.ID || account.Proxy != p.URL {
		t.Fatalf("account binding = %+v", account)
	}

	// 修改代理地址：绑定账号的 proxy 冗余列同步更新，旧地址不再可用。
	newURL := "http://u:pass2@127.0.0.1:7891"
	if _, err := store.UpdateProxy(ctx, p.ID, ProxyPatch{URL: &newURL}); err != nil {
		t.Fatal(err)
	}
	latest, _ := store.GetXAccount(ctx, account.ID)
	if latest.Proxy != newURL || latest.ProxyID != p.ID {
		t.Fatalf("account after proxy url update = %+v", latest)
	}

	// 有账号绑定时不能取消 API 用途，也不能删除。
	no, yes := false, true
	if _, err := store.UpdateProxy(ctx, p.ID, ProxyPatch{API: &no, Media: &yes}); err == nil || !strings.Contains(err.Error(), "绑定") {
		t.Fatalf("disable api with bound account error = %v", err)
	}
	if err := store.DeleteProxy(ctx, p.ID); err == nil || !strings.Contains(err.Error(), "绑定") {
		t.Fatalf("delete bound proxy error = %v", err)
	}

	// 不能把账号绑定到未启用 API 用途的代理。
	mediaOnly := mustCreateProxy(t, store, Proxy{URL: "http://127.0.0.1:9000", Media: true, Enabled: true})
	if _, err := store.CreateXAccount(ctx, XAccount{AuthToken: "token-2", CSRFToken: "ct0-2", ProxyID: mediaOnly.ID}); err == nil {
		t.Fatalf("binding media-only proxy should fail")
	}
	zero := int64(0)
	if _, err := store.UpdateXAccount(ctx, account.ID, XAccountPatch{ProxyID: &zero}); err != nil {
		t.Fatal(err)
	}
	latest, _ = store.GetXAccount(ctx, account.ID)
	if latest.ProxyID != 0 || latest.Proxy != "" {
		t.Fatalf("account should be unbound: %+v", latest)
	}
	if _, err := store.UpdateProxy(ctx, p.ID, ProxyPatch{API: &no, Media: &yes}); err != nil {
		t.Fatalf("disable api after unbind: %v", err)
	}
	if err := store.DeleteProxy(ctx, p.ID); err != nil {
		t.Fatalf("delete after unbind: %v", err)
	}
	if _, err := store.GetProxy(ctx, p.ID); err == nil {
		t.Fatalf("deleted proxy should be gone")
	}
}

func TestProxyPeriodHelpers(t *testing.T) {
	loc := time.UTC
	cases := []struct {
		now      time.Time
		resetDay int
		start    string
		next     time.Time
	}{
		{time.Date(2026, 12, 16, 10, 0, 0, 0, loc), 1, "2026-12-01", time.Date(2027, 1, 1, 0, 0, 0, 0, loc)},
		{time.Date(2026, 12, 16, 10, 0, 0, 0, loc), 20, "2026-11-20", time.Date(2026, 12, 20, 0, 0, 0, 0, loc)},
		{time.Date(2026, 12, 20, 0, 0, 0, 0, loc), 20, "2026-12-20", time.Date(2027, 1, 20, 0, 0, 0, 0, loc)},
		{time.Date(2026, 1, 5, 23, 59, 0, 0, loc), 28, "2025-12-28", time.Date(2026, 1, 28, 0, 0, 0, 0, loc)},
	}
	for _, tc := range cases {
		if got := ProxyPeriodStart(tc.resetDay, tc.now); got != tc.start {
			t.Fatalf("ProxyPeriodStart(%d, %v) = %q, want %q", tc.resetDay, tc.now, got, tc.start)
		}
		if got := NextProxyResetAt(tc.resetDay, tc.now); !got.Equal(tc.next) {
			t.Fatalf("NextProxyResetAt(%d, %v) = %v, want %v", tc.resetDay, tc.now, got, tc.next)
		}
	}
}

func TestLegacyProxyMirrorOnConfigUpdate(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()
	root := t.TempDir()

	cfg := config.Default()
	cfg.DownloadDir = root
	cfg.ProxyURL = "http://u:p1@127.0.0.1:7890"
	updated, err := store.UpdateConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ProxyURL != cfg.ProxyURL {
		t.Fatalf("mirror = %q, want %q", updated.ProxyURL, cfg.ProxyURL)
	}
	proxies, _ := store.ListProxies(ctx)
	if len(proxies) != 1 || !proxies[0].IsDefault || !proxies[0].API || !proxies[0].Media || !proxies[0].Enabled {
		t.Fatalf("legacy global proxy import = %+v", proxies)
	}
	defaultID := proxies[0].ID
	account, err := store.CreateXAccount(ctx, XAccount{AuthToken: "legacy-token", CSRFToken: "ct0", ProxyID: defaultID})
	if err != nil {
		t.Fatal(err)
	}

	// 旧接口改地址：更新默认代理 URL，绑定账号同步。
	patch := map[string]json.RawMessage{"proxyUrl": json.RawMessage(`"http://u:p2@127.0.0.1:7891"`)}
	updated, err = store.UpdateConfigPatch(ctx, patch)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ProxyURL != "http://u:p2@127.0.0.1:7891" {
		t.Fatalf("mirror after update = %q", updated.ProxyURL)
	}
	proxies, _ = store.ListProxies(ctx)
	if len(proxies) != 1 || proxies[0].ID != defaultID || proxies[0].URL != "http://u:p2@127.0.0.1:7891" {
		t.Fatalf("proxies after legacy update = %+v", proxies)
	}
	latest, _ := store.GetXAccount(ctx, account.ID)
	if latest.Proxy != "http://u:p2@127.0.0.1:7891" {
		t.Fatalf("bound account proxy = %q", latest.Proxy)
	}

	// 旧接口回传脱敏地址不应改动密码。
	masked := config.RedactURLUserinfo("http://u:p2@127.0.0.1:7891")
	patch = map[string]json.RawMessage{"proxyUrl": json.RawMessage(`"` + masked + `"`)}
	updated, err = store.UpdateConfigPatch(ctx, patch)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetProxy(ctx, defaultID)
	if got.URL != "http://u:p2@127.0.0.1:7891" || updated.ProxyURL != "http://u:p2@127.0.0.1:7891" {
		t.Fatalf("masked legacy update changed url: %q", got.URL)
	}

	// 旧接口清空 proxyUrl：取消默认标记（代理保留在列表），镜像变空（不落到其他 api 代理）。
	other := mustCreateProxy(t, store, Proxy{URL: "http://127.0.0.1:7899", API: true, Enabled: true})
	_ = other
	updated, err = store.UpdateConfigPatch(ctx, map[string]json.RawMessage{"proxyUrl": json.RawMessage(`""`)})
	if err != nil {
		t.Fatal(err)
	}
	if updated.ProxyURL != "" {
		t.Fatalf("mirror after clear = %q, want empty", updated.ProxyURL)
	}
	got, _ = store.GetProxy(ctx, defaultID)
	if got.IsDefault {
		t.Fatalf("default flag should be cleared")
	}
	gotCfg, _ := store.GetConfig(ctx)
	if gotCfg.ProxyURL != "" {
		t.Fatalf("GetConfig mirror = %q, want empty", gotCfg.ProxyURL)
	}

	// 旧接口提交已有代理地址：直接设为默认并打开 API/媒体用途。
	patch = map[string]json.RawMessage{"proxyUrl": json.RawMessage(`"http://127.0.0.1:7899"`)}
	updated, err = store.UpdateConfigPatch(ctx, patch)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ProxyURL != "http://127.0.0.1:7899" {
		t.Fatalf("mirror after reusing existing = %q", updated.ProxyURL)
	}
	got, _ = store.GetProxy(ctx, other.ID)
	if !got.IsDefault || !got.API || !got.Media || !got.Enabled {
		t.Fatalf("existing proxy should become default with both purposes: %+v", got)
	}
}

func TestResolveOrCreateAPIProxyAndLegacyAccountProxy(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()

	first, err := store.ResolveOrCreateAPIProxy(ctx, "http://user:pass@127.0.0.1:7890", "")
	if err != nil {
		t.Fatal(err)
	}
	if !first.API || first.Media || first.IsDefault {
		t.Fatalf("created proxy flags = %+v", first)
	}
	same, err := store.ResolveOrCreateAPIProxy(ctx, "http://user:pass@127.0.0.1:7890", "")
	if err != nil || same.ID != first.ID {
		t.Fatalf("same url should reuse proxy: %+v, %v", same, err)
	}
	masked := config.RedactURLUserinfo(first.URL)
	matched, err := store.ResolveOrCreateAPIProxy(ctx, masked, "")
	if err != nil || matched.ID != first.ID {
		t.Fatalf("masked url should match existing proxy: %+v, %v", matched, err)
	}
	if _, err := store.ResolveOrCreateAPIProxy(ctx, "http://user:pass@", ""); err == nil {
		t.Fatalf("invalid url should fail")
	}

	// 旧方式创建账号直接带代理 URL：自动绑定到代理列表。
	account, err := store.CreateXAccount(ctx, XAccount{AuthToken: "legacy-proxy-token", CSRFToken: "ct0", Proxy: "http://u:p@127.0.0.1:8888"})
	if err != nil {
		t.Fatal(err)
	}
	if account.ProxyID == 0 || account.Proxy != "http://u:p@127.0.0.1:8888" {
		t.Fatalf("legacy account proxy binding = %+v", account)
	}

	// 未勾选 API 用途的已有代理拒绝绑定。
	mediaOnly := mustCreateProxy(t, store, Proxy{URL: "http://127.0.0.1:9999", Media: true, Enabled: true})
	if _, err := store.ResolveOrCreateAPIProxy(ctx, mediaOnly.URL, ""); err == nil || !strings.Contains(err.Error(), "API") {
		t.Fatalf("media-only proxy bind error = %v", err)
	}
	// 通过 ProxyResolver 并发打码回传：在写事务内还原并保持绑定。
	_, err = store.UpdateXAccount(ctx, account.ID, XAccountPatch{ProxyResolver: func(current string) (string, error) {
		return config.RestoreURLUserinfo(config.RedactURLUserinfo("http://u:newpass@127.0.0.1:8888"), current), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	latest, _ := store.GetXAccount(ctx, account.ID)
	// 同主机脱敏回传保留库内密码（旧行为）。
	if latest.Proxy != "http://u:p@127.0.0.1:8888" || latest.ProxyID == 0 {
		t.Fatalf("masked resolver update = %+v", latest)
	}
	_, err = store.UpdateXAccount(ctx, account.ID, XAccountPatch{ProxyResolver: func(current string) (string, error) {
		return "http://u:newpass@127.0.0.1:8888", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	latest, _ = store.GetXAccount(ctx, account.ID)
	if latest.Proxy != "http://u:newpass@127.0.0.1:8888" || latest.ProxyID == 0 {
		t.Fatalf("resolver update = %+v", latest)
	}
	// 绑定到已有代理 ID。
	patchID := first.ID
	if _, err := store.UpdateXAccount(ctx, account.ID, XAccountPatch{ProxyID: &patchID}); err != nil {
		t.Fatal(err)
	}
	latest, _ = store.GetXAccount(ctx, account.ID)
	if latest.ProxyID != first.ID || latest.Proxy != first.URL {
		t.Fatalf("proxyId update = %+v", latest)
	}
}

func TestMigrateProxiesFromLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v18.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const globalURL = "http://g:gp@127.0.0.1:7890"
	const sharedURL = "http://a:ap@127.0.0.1:7891"
	const acctURL = "http://b:bp@127.0.0.1:7892"

	// 用当前 schema 建好数据，再降级模拟 v18：无 proxies 表、无 x_accounts.proxy_id。
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	a1, err := store.CreateXAccount(ctx, XAccount{AuthToken: "mig-a1", CSRFToken: "ct0", Proxy: sharedURL})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := store.CreateXAccount(ctx, XAccount{AuthToken: "mig-a2", CSRFToken: "ct0", Proxy: sharedURL})
	if err != nil {
		t.Fatal(err)
	}
	a3, err := store.CreateXAccount(ctx, XAccount{AuthToken: "mig-a3", CSRFToken: "ct0", Proxy: acctURL})
	if err != nil {
		t.Fatal(err)
	}
	a4, err := store.CreateXAccount(ctx, XAccount{AuthToken: "mig-a4", CSRFToken: "ct0", Proxy: globalURL})
	if err != nil {
		t.Fatal(err)
	}
	a5, err := store.CreateXAccount(ctx, XAccount{AuthToken: "mig-a5", CSRFToken: "ct0"})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE proxies`,
		`DROP INDEX idx_x_accounts_proxy_id`,
		`ALTER TABLE x_accounts DROP COLUMN proxy_id`,
		`DELETE FROM schema_migrations WHERE name = 'migrate_proxies_from_legacy'`,
		`PRAGMA user_version = 18`,
	} {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if _, err := store.db.Exec(`UPDATE app_config SET proxy_url = ? WHERE id = 1`, globalURL); err != nil {
		t.Fatal(err)
	}
	for id, proxyURL := range map[int64]string{a1.ID: sharedURL, a2.ID: sharedURL, a3.ID: acctURL, a4.ID: globalURL, a5.ID: ""} {
		if _, err := store.db.Exec(`UPDATE x_accounts SET proxy = ? WHERE id = ?`, proxyURL, id); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()

	store, err = Open(path)
	if err != nil {
		t.Fatalf("reopen v18 db: %v", err)
	}
	proxies, err := store.ListProxies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(proxies) != 3 {
		t.Fatalf("migrated proxies = %+v, want 3", proxies)
	}
	byURL := map[string]Proxy{}
	for _, p := range proxies {
		byURL[p.URL] = p
	}
	global, ok := byURL[globalURL]
	if !ok || !global.IsDefault || !global.API || !global.Media || !global.Enabled {
		t.Fatalf("global proxy migration = %+v", global)
	}
	shared, ok := byURL[sharedURL]
	if !ok || shared.IsDefault || !shared.API || shared.Media || !shared.Enabled {
		t.Fatalf("shared account proxy migration = %+v", shared)
	}
	acct, ok := byURL[acctURL]
	if !ok || acct.IsDefault || !acct.API || acct.Media {
		t.Fatalf("account proxy migration = %+v", acct)
	}
	for _, tc := range []struct {
		id      int64
		proxyID int64
	}{{a1.ID, shared.ID}, {a2.ID, shared.ID}, {a3.ID, acct.ID}, {a4.ID, global.ID}, {a5.ID, 0}} {
		got, err := store.GetXAccount(ctx, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		if got.ProxyID != tc.proxyID {
			t.Fatalf("account %d proxy_id = %d, want %d", tc.id, got.ProxyID, tc.proxyID)
		}
	}
	cfg, err := store.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProxyURL != globalURL {
		t.Fatalf("mirror after migration = %q, want %q", cfg.ProxyURL, globalURL)
	}
	store.Close()

	// 再次打开幂等：不重复插入代理。
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	proxies, _ = store.ListProxies(ctx)
	if len(proxies) != 3 {
		t.Fatalf("reopen proxies = %d, want 3", len(proxies))
	}
}

func TestProxyUsageRolloverAndQuotaUnlock(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	p := mustCreateProxy(t, store, Proxy{URL: "http://127.0.0.1:7890", API: true, Enabled: true, ResetDay: 20, TrafficLimitBytes: 100})
	account, err := store.CreateXAccount(ctx, XAccount{AuthToken: "lock-token", CSRFToken: "ct0", ProxyID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	period := ProxyPeriodStart(20, now) // 2026-11-20
	if _, err := store.db.ExecContext(ctx, `UPDATE proxies SET period_start = ? WHERE id = ?`, period, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.AddProxyUsage(ctx, p.ID, period, 60, now); err != nil {
		t.Fatal(err)
	}
	// Stale period usage update must be ignored.
	if err := store.AddProxyUsage(ctx, p.ID, "2026-10-20", 999, now); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetProxy(ctx, p.ID)
	if got.UsedBytes != 60 || got.PeriodStart != period {
		t.Fatalf("usage = %+v", got)
	}
	if err := store.LockXAccount(ctx, account.ID, "*", time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC), ProxyQuotaLockReason); err != nil {
		t.Fatal(err)
	}
	if err := store.UnlockProxyQuotaAccounts(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	locks, err := store.ListXAccountLocks(ctx, time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(locks) != 0 {
		t.Fatalf("quota lock should be removed: %+v", locks)
	}
	// Stale or equal period reset must be ignored.
	if err := store.ResetProxyUsage(ctx, p.ID, period, now); err != nil {
		t.Fatal(err)
	}
	got, _ = store.GetProxy(ctx, p.ID)
	if got.UsedBytes != 60 {
		t.Fatalf("equal-period reset should be ignored: %+v", got)
	}
	// 新周期重置用量。
	nextPeriod := ProxyPeriodStart(20, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	if err := store.ResetProxyUsage(ctx, p.ID, nextPeriod, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	got, _ = store.GetProxy(ctx, p.ID)
	if got.UsedBytes != 0 || got.PeriodStart != nextPeriod {
		t.Fatalf("after reset = %+v", got)
	}
	// AddProxyUsage 在库内周期不同时以 delta 作为新周期用量。
	if err := store.AddProxyUsage(ctx, p.ID, "2027-01-20", 30, time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	got, _ = store.GetProxy(ctx, p.ID)
	if got.UsedBytes != 30 || got.PeriodStart != "2027-01-20" {
		t.Fatalf("rollover add = %+v", got)
	}
}

func TestProxyLockLifecycleAndAccountSyncFixes(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()
	future := time.Now().UTC().Add(24 * time.Hour)

	// Unbound account follows the global default proxy.
	unbound, err := store.CreateXAccount(ctx, XAccount{AuthToken: "unbound-tok", CSRFToken: "ct0"})
	if err != nil {
		t.Fatal(err)
	}
	def := mustCreateProxy(t, store, Proxy{URL: "http://127.0.0.1:7100", API: true, IsDefault: true, Enabled: true, TrafficLimitBytes: 100})
	bound, err := store.CreateXAccount(ctx, XAccount{AuthToken: "bound-tok", CSRFToken: "ct0", ProxyID: def.ID})
	if err != nil {
		t.Fatal(err)
	}
	// Exhaust quota and lock both bound and unbound accounts.
	if _, err := store.db.ExecContext(ctx, `UPDATE proxies SET used_bytes = 100 WHERE id = ?`, def.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{unbound.ID, bound.ID} {
		if err := store.LockXAccount(ctx, id, "*", future, ProxyQuotaLockReason); err != nil {
			t.Fatal(err)
		}
	}
	// Renaming an exhausted proxy must NOT unlock accounts.
	renamed := "renamed"
	if _, err := store.UpdateProxy(ctx, def.ID, ProxyPatch{Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	locks, err := store.ListXAccountLocks(ctx, time.Now().UTC())
	if err != nil || len(locks) != 2 {
		t.Fatalf("locks after rename = %+v err=%v, want 2", locks, err)
	}
	// Rollover unlock on default proxy must unlock BOTH bound and unbound accounts.
	if err := store.UnlockProxyQuotaAccounts(ctx, def.ID); err != nil {
		t.Fatal(err)
	}
	locks, err = store.ListXAccountLocks(ctx, time.Now().UTC())
	if err != nil || len(locks) != 0 {
		t.Fatalf("locks after default unlock = %+v err=%v, want 0", locks, err)
	}
	// Creating a new default proxy unlocks unbound accounts.
	if err := store.LockXAccount(ctx, unbound.ID, "*", future, ProxyDisabledLockReason); err != nil {
		t.Fatal(err)
	}
	newDef := mustCreateProxy(t, store, Proxy{URL: "http://127.0.0.1:7101", API: true, IsDefault: true, Enabled: true})
	locks, err = store.ListXAccountLocks(ctx, time.Now().UTC())
	if err != nil || len(locks) != 0 {
		t.Fatalf("locks after new default create = %+v err=%v, want 0", locks, err)
	}
	// Deleting a default proxy unlocks unbound accounts.
	if err := store.LockXAccount(ctx, unbound.ID, "*", future, ProxyQuotaLockReason); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteProxy(ctx, newDef.ID); err != nil {
		t.Fatal(err)
	}
	locks, err = store.ListXAccountLocks(ctx, time.Now().UTC())
	if err != nil || len(locks) != 0 {
		t.Fatalf("locks after default delete = %+v err=%v, want 0", locks, err)
	}
	// Ambiguous redacted match returns validation error.
	mustCreateProxy(t, store, Proxy{URL: "http://u1:p1@ambig.local:8080", API: true, Enabled: true})
	mustCreateProxy(t, store, Proxy{URL: "http://u2:p2@ambig.local:8080", API: true, Enabled: true})
	if _, err := store.ResolveOrCreateAPIProxy(ctx, "http://"+config.SecretPlaceholder+"@ambig.local:8080", ""); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatalf("expected ambiguity validation error, got %v", err)
	}
	// proxyHostLabel clamps long hosts to MaxProxyNameLength.
	longHost := strings.Repeat("a", MaxProxyNameLength+20) + ".example"
	if got := proxyHostLabel("http://" + longHost + ":8080"); len([]rune(got)) != MaxProxyNameLength {
		t.Fatalf("proxyHostLabel len = %d, want %d", len([]rune(got)), MaxProxyNameLength)
	}
	// UpdateXAccount with patch.Proxy syncs proxy_id, unlocks proxy locks, and auth_token change clears stats.
	if err := store.LockXAccount(ctx, bound.ID, "*", future, ProxyQuotaLockReason); err != nil {
		t.Fatal(err)
	}
	if err := store.IncrementXAccountStat(ctx, bound.ID, "UserTweets", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	newProxyURL := "http://127.0.0.1:7199"
	updated, err := store.UpdateXAccount(ctx, bound.ID, XAccountPatch{Proxy: &newProxyURL})
	if err != nil {
		t.Fatal(err)
	}
	if updated.ProxyID == 0 || updated.ProxyID == def.ID || updated.Proxy != newProxyURL {
		t.Fatalf("updated proxy sync = %+v", updated)
	}
	locks, err = store.ListXAccountLocks(ctx, time.Now().UTC())
	if err != nil || len(locks) != 0 {
		t.Fatalf("locks after proxy change = %+v err=%v", locks, err)
	}
	blank := ""
	updated, err = store.UpdateXAccount(ctx, bound.ID, XAccountPatch{Proxy: &blank})
	if err != nil || updated.ProxyID != 0 || updated.Proxy != "" {
		t.Fatalf("blank proxy update = %+v err=%v", updated, err)
	}
	newToken := "bound-tok-2"
	if _, err := store.UpdateXAccount(ctx, bound.ID, XAccountPatch{AuthToken: &newToken}); err != nil {
		t.Fatal(err)
	}
	stats, err := store.ListXAccountStats(ctx, time.Now().UTC().Format("2006-01-02"))
	if err != nil || len(stats) != 0 {
		t.Fatalf("stats after auth_token change = %+v err=%v, want empty", stats, err)
	}
}

func TestDeleteMissingProxyNotFound(t *testing.T) {
	store := openProxyTestStore(t)
	err := store.DeleteProxy(context.Background(), 12345)
	var uf *UserFacingError
	if !errors.As(err, &uf) {
		t.Fatalf("err = %v, want UserFacingError", err)
	}
}

func TestProxyUsageForResetDayGuardsAgainstStaleResetDay(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()

	p := mustCreateProxy(t, store, Proxy{
		Name:     "metered",
		URL:      "http://127.0.0.1:7201",
		API:      true,
		Enabled:  true,
		ResetDay: 5,
	})
	// Move reset_day from 5 -> 20 via UpdateProxy.
	newResetDay := 20
	updated, err := store.UpdateProxy(ctx, p.ID, ProxyPatch{ResetDay: &newResetDay})
	if err != nil {
		t.Fatalf("UpdateProxy ResetDay: %v", err)
	}
	wantPeriod := updated.PeriodStart
	now := time.Now().UTC()

	// Stale in-flight flush from old reset_day=5 with a later periodStart must NOT overwrite period_start or used_bytes.
	if err := store.AddProxyUsageForResetDay(ctx, p.ID, 5, "2099-01-05", 4096, now); err != nil {
		t.Fatalf("AddProxyUsageForResetDay stale: %v", err)
	}
	if err := store.ResetProxyUsageForResetDay(ctx, p.ID, 5, "2099-02-05", now); err != nil {
		t.Fatalf("ResetProxyUsageForResetDay stale: %v", err)
	}
	got, err := store.GetProxy(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ResetDay != 20 || got.PeriodStart != wantPeriod || got.UsedBytes != 0 {
		t.Fatalf("stale reset_day flush corrupted proxy: %+v (want reset_day=20 period=%s used=0)", got, wantPeriod)
	}

	// Matching reset_day=20 MUST record usage and allow rollover reset.
	if err := store.AddProxyUsageForResetDay(ctx, p.ID, 20, wantPeriod, 1234, now); err != nil {
		t.Fatalf("AddProxyUsageForResetDay matching: %v", err)
	}
	got, err = store.GetProxy(ctx, p.ID)
	if err != nil || got.UsedBytes != 1234 || got.PeriodStart != wantPeriod {
		t.Fatalf("matching AddProxyUsageForResetDay = %+v err=%v", got, err)
	}
	if err := store.ResetProxyUsageForResetDay(ctx, p.ID, 20, "2099-03-20", now); err != nil {
		t.Fatalf("ResetProxyUsageForResetDay matching: %v", err)
	}
	got, err = store.GetProxy(ctx, p.ID)
	if err != nil || got.UsedBytes != 0 || got.PeriodStart != "2099-03-20" {
		t.Fatalf("matching ResetProxyUsageForResetDay = %+v err=%v", got, err)
	}
}

func TestUpdateProxyURLResolverAtomicAndRejectsPlaceholder(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()

	// CreateProxy must reject SecretPlaceholder inside URL userinfo.
	for _, bad := range []string{
		"http://" + config.SecretPlaceholder + "@proxy.local:8080",
		"http://alice:" + config.SecretPlaceholder + "@proxy.local:8080",
		"http://" + config.SecretPlaceholder + ":pass@proxy.local:8080",
	} {
		if _, err := store.CreateProxy(ctx, Proxy{URL: bad, API: true, Enabled: true}); !isValidationError(err) {
			t.Fatalf("CreateProxy(%q) err = %v, want validation error", bad, err)
		}
	}

	p := mustCreateProxy(t, store, Proxy{
		Name:    "auth-proxy",
		URL:     "http://alice:s3cret@proxy.local:8080",
		API:     true,
		Enabled: true,
	})

	// UpdateProxy with raw placeholder in patch.URL must be rejected.
	badPatch := "http://alice:" + config.SecretPlaceholder + "@proxy.local:8080"
	if _, err := store.UpdateProxy(ctx, p.ID, ProxyPatch{URL: &badPatch}); !isValidationError(err) {
		t.Fatalf("UpdateProxy raw placeholder err = %v, want validation error", err)
	}

	// UpdateProxy with URLResolver atomically sees current DB URL and restores credentials.
	var seenCurrent string
	updated, err := store.UpdateProxy(ctx, p.ID, ProxyPatch{
		URLResolver: func(currentURL string) (string, error) {
			seenCurrent = currentURL
			return config.RestoreURLUserinfo("http://"+config.SecretPlaceholder+"@proxy.local:8080/path", currentURL), nil
		},
	})
	if err != nil {
		t.Fatalf("UpdateProxy URLResolver: %v", err)
	}
	if seenCurrent != "http://alice:s3cret@proxy.local:8080" || updated.URL != "http://alice:s3cret@proxy.local:8080/path" {
		t.Fatalf("URLResolver seen=%q updated=%q", seenCurrent, updated.URL)
	}
}

func TestResolveOrCreateAPIProxyRedactedMatchingFirst(t *testing.T) {
	store := openProxyTestStore(t)
	ctx := context.Background()

	// Seed an unauthenticated proxy at host.local:8080.
	mustCreateProxy(t, store, Proxy{URL: "http://host.local:8080", API: true, Enabled: true})

	// Submitting a redacted URL with stored == "" must NOT match the unauthenticated proxy
	// or fall through to INSERT; it must return ErrValidation when 0 authenticated proxies match.
	redacted := "http://" + config.SecretPlaceholder + "@host.local:8080"
	if _, err := store.ResolveOrCreateAPIProxy(ctx, redacted, ""); !isValidationError(err) {
		t.Fatalf("ResolveOrCreateAPIProxy(0 redacted matches) err = %v, want validation error", err)
	}
	proxies, err := store.ListProxies(ctx)
	if err != nil || len(proxies) != 1 {
		t.Fatalf("unexpected proxy created on failed redacted match: %+v err=%v", proxies, err)
	}

	// Unmatched redacted URL on brand-new host must also fail validation without INSERT.
	if _, err := store.ResolveOrCreateAPIProxy(ctx, "http://"+config.SecretPlaceholder+"@brandnew.local:8080", ""); !isValidationError(err) {
		t.Fatalf("ResolveOrCreateAPIProxy(brandnew redacted) err = %v, want validation error", err)
	}
	proxies, err = store.ListProxies(ctx)
	if err != nil || len(proxies) != 1 {
		t.Fatalf("brandnew redacted match should not insert proxy: %+v err=%v", proxies, err)
	}

	// Add one authenticated proxy at host.local:8080 -> redacted match now succeeds uniquely.
	authed := mustCreateProxy(t, store, Proxy{URL: "http://user1:pass1@host.local:8080", API: true, Enabled: true})
	resolved, err := store.ResolveOrCreateAPIProxy(ctx, redacted, "")
	if err != nil || resolved.ID != authed.ID {
		t.Fatalf("ResolveOrCreateAPIProxy(unique redacted match) = %+v err=%v, want ID %d", resolved, err, authed.ID)
	}
}
