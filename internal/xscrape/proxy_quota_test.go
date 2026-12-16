package xscrape

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestGraphQLWithAccountProxyQuotaLocksAccountAndFailsOver(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "xscrape-quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const quotaProxyURL = "http://quota-proxy:7890"
	now := time.Now().UTC().Truncate(time.Second)
	resetAt := now.Add(2 * time.Hour)

	accA, err := store.CreateXAccount(ctx, storage.XAccount{AuthToken: "tokA", CSRFToken: "ctA", Active: true, IsPrimary: true, Proxy: quotaProxyURL})
	if err != nil {
		t.Fatal(err)
	}
	if accA.ProxyID == 0 {
		t.Fatalf("account A should be bound to proxy row: %+v", accA)
	}
	accB, err := store.CreateXAccount(ctx, storage.XAccount{AuthToken: "tokB", CSRFToken: "ctB", Active: true})
	if err != nil {
		t.Fatal(err)
	}

	var hitsA int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, _ := r.Cookie("auth_token")
		if cookie != nil && cookie.Value == "tokA" {
			hitsA++
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
	}))
	defer srv.Close()

	httpx.SetProxyGate(func(rawURL string) error {
		if strings.TrimSpace(rawURL) != quotaProxyURL {
			return nil
		}
		return &proxy.UnavailableError{
			ProxyID:   accA.ProxyID,
			ProxyName: "配额代理",
			Reason:    "流量已达上限",
			Quota:     true,
			ResetAt:   resetAt,
		}
	})
	defer httpx.SetProxyGate(nil)

	engine := NewEngine(store, Options{
		BaseURL:        srv.URL,
		DisablePacing:  true,
		TransactionIDs: fixedTID{},
	})
	engine.now = func() time.Time { return now }
	rawSrc, err := engine.Source(ctx, config.AppConfig{})
	if err != nil {
		t.Fatal(err)
	}
	src := rawSrc.(*source)
	payload, used, err := src.graphQLWithAccount(ctx, xapi.UserByScreenNamePath, url.Values{}, nil)
	if err != nil {
		t.Fatalf("expected failover to unbound account, got: %v", err)
	}
	if used.ID != accB.ID {
		t.Fatalf("used account = %d, want %d", used.ID, accB.ID)
	}
	if string(payload) != `{"data":{"ok":true}}` {
		t.Fatalf("payload = %s", payload)
	}
	if hitsA != 0 {
		t.Fatalf("quota-blocked account A must not send requests, hitsA=%d", hitsA)
	}

	// 账号 A 被锁定到代理重置时间，原因与错误文案明确且不含代理地址/密码。
	reloadedA, err := store.GetXAccount(ctx, accA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloadedA.Active {
		t.Fatalf("account A should stay active (not deactivated) when proxy is over quota: %+v", reloadedA)
	}
	locks, err := store.ListXAccountLocks(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, lock := range locks {
		if lock.AccountID != accA.ID {
			continue
		}
		found = true
		if lock.Reason != storage.ProxyQuotaLockReason {
			t.Fatalf("lock reason = %q, want %q", lock.Reason, storage.ProxyQuotaLockReason)
		}
		if !lock.Until.Equal(resetAt) {
			t.Fatalf("lock until = %v, want %v", lock.Until, resetAt)
		}
	}
	if !found {
		t.Fatalf("account A should be locked, locks = %+v", locks)
	}
	if !strings.Contains(reloadedA.ErrorMsg, "流量已达上限") {
		t.Fatalf("account A error msg = %q", reloadedA.ErrorMsg)
	}
	if strings.Contains(reloadedA.ErrorMsg, "quota-proxy") {
		t.Fatalf("account A error msg leaks proxy url: %q", reloadedA.ErrorMsg)
	}
}

func TestGraphQLWithAccountAllAccountsProxyQuotaReturnsClearError(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "xscrape-quota-all.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const quotaProxyURL = "http://quota-only:7890"
	acc, err := store.CreateXAccount(ctx, storage.XAccount{AuthToken: "tokOnly", CSRFToken: "ctOnly", Active: true, IsPrimary: true, Proxy: quotaProxyURL})
	if err != nil {
		t.Fatal(err)
	}
	httpx.SetProxyGate(func(rawURL string) error {
		if strings.TrimSpace(rawURL) != quotaProxyURL {
			return nil
		}
		return &proxy.UnavailableError{ProxyID: acc.ProxyID, ProxyName: "唯一代理", Reason: "流量已达上限", Quota: true, ResetAt: time.Now().Add(time.Hour)}
	})
	defer httpx.SetProxyGate(nil)

	engine := NewEngine(store, Options{BaseURL: "http://127.0.0.1:1", DisablePacing: true, TransactionIDs: fixedTID{}})
	rawSrc, err := engine.Source(ctx, config.AppConfig{})
	if err != nil {
		t.Fatal(err)
	}
	src := rawSrc.(*source)
	_, _, err = src.graphQLWithAccount(ctx, xapi.UserByScreenNamePath, url.Values{}, nil)
	if err == nil || !errors.Is(err, httpx.ErrProxyQuotaExceeded) {
		t.Fatalf("err = %v, want proxy quota exceeded", err)
	}
}
