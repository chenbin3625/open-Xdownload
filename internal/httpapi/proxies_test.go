package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
)

func decodeProxyList(t *testing.T, response *http.Response) proxyListResponse {
	t.Helper()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("list proxies: status %d: %s", response.StatusCode, readBodyString(t, response))
	}
	var payload proxyListResponse
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestProxyCRUDAPIAndRedaction(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()

	empty := decodeProxyList(t, xAccountsRequest(t, httpServer, http.MethodGet, "/api/proxies", nil))
	if len(empty.Proxies) != 0 || empty.EnvOverridden {
		t.Fatalf("initial list = %+v", empty)
	}

	// 创建：响应与列表均脱敏，不含明文密码。
	created := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
		"name":              "主代理",
		"url":               "http://user:supersecret@127.0.0.1:7890",
		"api":               true,
		"media":             true,
		"isDefault":         true,
		"trafficLimitBytes": 1024,
		"resetDay":          15,
	}))
	if created.URL != config.RedactURLUserinfo("http://user:supersecret@127.0.0.1:7890") {
		t.Fatalf("created url = %q", created.URL)
	}
	if strings.Contains(created.URL, "supersecret") {
		t.Fatalf("created url leaks password: %q", created.URL)
	}
	if !created.API || !created.Media || !created.IsDefault || !created.Enabled || created.TrafficLimitBytes != 1024 || created.ResetDay != 15 {
		t.Fatalf("created = %+v", created)
	}
	if created.PeriodStart == "" || created.NextResetAt == "" || created.OverLimit || created.AccountCount != 0 {
		t.Fatalf("created metadata = %+v", created)
	}
	stored, err := server.store.GetProxy(ctx, created.ID)
	if err != nil || stored.URL != "http://user:supersecret@127.0.0.1:7890" {
		t.Fatalf("stored proxy = %+v, %v", stored, err)
	}

	// 编辑：回传脱敏地址不覆盖库内密码；改名称/上限生效。
	updated := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPatch, "/api/proxies/"+itoa(created.ID), map[string]any{
		"name":              "改名",
		"url":               created.URL,
		"api":               true,
		"media":             true,
		"trafficLimitBytes": 2048,
	}))
	if updated.Name != "改名" || updated.TrafficLimitBytes != 2048 {
		t.Fatalf("updated = %+v", updated)
	}
	stored, _ = server.store.GetProxy(ctx, created.ID)
	if stored.URL != "http://user:supersecret@127.0.0.1:7890" {
		t.Fatalf("masked edit overwrote password: %q", stored.URL)
	}

	// 校验错误与脱敏：错误文案不能带出密码。
	for name, body := range map[string]map[string]any{
		"no-purpose": {"url": "http://127.0.0.1:7999", "api": false, "media": false},
		"bad-scheme": {"url": "ftp://127.0.0.1:21", "api": true},
		"bad-url":    {"url": "http://user:supersecret@:bad", "api": true},
		"bad-day":    {"url": "http://127.0.0.1:7998", "api": true, "resetDay": 30},
		"bad-limit":  {"url": "http://127.0.0.1:7997", "api": true, "trafficLimitBytes": -5},
		"duplicate":  {"url": "http://user:supersecret@127.0.0.1:7890", "api": true},
		"empty-url":  {"name": "x", "api": true},
	} {
		resp := xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", body)
		text := readBodyString(t, resp)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status = %d body=%s", name, resp.StatusCode, text)
		}
		if strings.Contains(text, "supersecret") {
			t.Fatalf("%s: error leaks password: %s", name, text)
		}
	}

	// 第二个代理设为默认：原默认被清掉。
	second := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
		"name":      "备用",
		"url":       "socks5://127.0.0.1:1080",
		"api":       true,
		"media":     false,
		"isDefault": true,
	}))
	list := decodeProxyList(t, xAccountsRequest(t, httpServer, http.MethodGet, "/api/proxies", nil))
	if len(list.Proxies) != 2 {
		t.Fatalf("list = %+v", list.Proxies)
	}
	for _, p := range list.Proxies {
		if p.ID == created.ID && p.IsDefault {
			t.Fatalf("old default should be cleared: %+v", p)
		}
		if p.ID == second.ID && !p.IsDefault {
			t.Fatalf("second should be default: %+v", p)
		}
	}

	// 绑定账号：按 proxyId 创建账号，列表显示绑定数。
	account := mustXAccount[xAccountView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/x-accounts", map[string]any{
		"cookie":  cookieLine("proxy-api-token-1", "proxy-api-ct0-1"),
		"proxyId": created.ID,
	}))
	if account.ProxyID != created.ID || account.Proxy != created.URL {
		t.Fatalf("account binding = %+v", account)
	}
	list = decodeProxyList(t, xAccountsRequest(t, httpServer, http.MethodGet, "/api/proxies", nil))
	for _, p := range list.Proxies {
		if p.ID == created.ID && p.AccountCount != 1 {
			t.Fatalf("accountCount = %d, want 1", p.AccountCount)
		}
	}

	// 有账号绑定时：不能删除、不能取消 API 用途。
	resp := xAccountsRequest(t, httpServer, http.MethodDelete, "/api/proxies/"+itoa(created.ID), nil)
	if text := readBodyString(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(text, "绑定") {
		t.Fatalf("delete bound proxy: status=%d body=%s", resp.StatusCode, text)
	}
	resp = xAccountsRequest(t, httpServer, http.MethodPatch, "/api/proxies/"+itoa(created.ID), map[string]any{"api": false, "media": true})
	if text := readBodyString(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(text, "绑定") {
		t.Fatalf("disable api bound proxy: status=%d body=%s", resp.StatusCode, text)
	}

	// 解绑后可以删除；重复删除 404。
	unbound := mustXAccount[xAccountView](t, xAccountsRequest(t, httpServer, http.MethodPatch, "/api/x-accounts/"+itoa(account.ID), map[string]any{"proxyId": 0}))
	if unbound.ProxyID != 0 || unbound.Proxy != "" {
		t.Fatalf("unbound account = %+v", unbound)
	}
	resp = xAccountsRequest(t, httpServer, http.MethodDelete, "/api/proxies/"+itoa(created.ID), nil)
	_ = readBodyString(t, resp)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete proxy status = %d", resp.StatusCode)
	}
	resp = xAccountsRequest(t, httpServer, http.MethodDelete, "/api/proxies/"+itoa(created.ID), nil)
	_ = readBodyString(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete missing proxy status = %d, want 404", resp.StatusCode)
	}
}

func TestXAccountProxyIDBindingAndLegacyProxyString(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	apiProxy := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
		"name": "API 代理", "url": "http://u:p@127.0.0.1:17890", "api": true, "media": false,
	}))
	mediaProxy := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
		"name": "媒体代理", "url": "http://u:p@127.0.0.1:17891", "api": false, "media": true,
	}))

	// 绑定到未勾选 API 用途的代理被拒绝。
	resp := xAccountsRequest(t, httpServer, http.MethodPost, "/api/x-accounts", map[string]any{
		"cookie": cookieLine("proxy-bind-token-media", "ct0"), "proxyId": mediaProxy.ID,
	})
	if text := readBodyString(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(text, "API") {
		t.Fatalf("bind media-only proxy: status=%d body=%s", resp.StatusCode, text)
	}
	resp = xAccountsRequest(t, httpServer, http.MethodPost, "/api/x-accounts", map[string]any{
		"cookie": cookieLine("proxy-bind-token-neg", "ct0"), "proxyId": -1,
	})
	_ = readBodyString(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("negative proxyId status = %d", resp.StatusCode)
	}

	account := mustXAccount[xAccountView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/x-accounts", map[string]any{
		"cookie": cookieLine("proxy-bind-token-api", "ct0"), "proxyId": apiProxy.ID,
	}))
	if account.ProxyID != apiProxy.ID {
		t.Fatalf("account = %+v", account)
	}
	// 编辑切到全局默认。
	account = mustXAccount[xAccountView](t, xAccountsRequest(t, httpServer, http.MethodPatch, "/api/x-accounts/"+itoa(account.ID), map[string]any{"proxyId": 0}))
	if account.ProxyID != 0 || account.Proxy != "" {
		t.Fatalf("after unbind = %+v", account)
	}

	// 旧接口提交代理 URL：自动在代理列表创建 API 用途代理并绑定；再次提交复用同一记录。
	account = mustXAccount[xAccountView](t, xAccountsRequest(t, httpServer, http.MethodPatch, "/api/x-accounts/"+itoa(account.ID), map[string]any{
		"proxy": "http://legacy:secret@127.0.0.1:17892",
	}))
	if account.ProxyID == 0 || account.Proxy != config.RedactURLUserinfo("http://legacy:secret@127.0.0.1:17892") {
		t.Fatalf("legacy proxy patch = %+v", account)
	}
	firstID := account.ProxyID
	proxies, err := server.store.ListProxies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range proxies {
		if p.ID == firstID {
			found = true
			if !p.API || p.Media || p.IsDefault {
				t.Fatalf("legacy-created proxy flags = %+v", p)
			}
		}
	}
	if !found {
		t.Fatalf("legacy proxy not found in list")
	}
	// 回传脱敏地址：仍绑定同一代理（不重复创建、不丢密码）。
	account = mustXAccount[xAccountView](t, xAccountsRequest(t, httpServer, http.MethodPatch, "/api/x-accounts/"+itoa(account.ID), map[string]any{
		"proxy": account.Proxy,
	}))
	if account.ProxyID != firstID {
		t.Fatalf("masked legacy patch changed binding: %+v", account)
	}
	proxies, _ = server.store.ListProxies(ctx)
	if len(proxies) != 3 {
		t.Fatalf("proxy count = %d, want 3", len(proxies))
	}
	stored, _ := server.store.GetXAccount(ctx, account.ID)
	if stored.Proxy != "http://legacy:secret@127.0.0.1:17892" {
		t.Fatalf("legacy proxy password lost: %q", stored.Proxy)
	}
}

func TestConfigProxyURLCompatAPI(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	if _, err := server.store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}

	putConfig := func(body map[string]any) (int, map[string]any) {
		raw, _ := json.Marshal(body)
		req, err := http.NewRequest(http.MethodPut, httpServer.URL+"/api/config", strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpServer.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var decoded map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&decoded)
		return resp.StatusCode, decoded
	}

	status, body := putConfig(map[string]any{"proxyUrl": "http://u:secret@127.0.0.1:7890"})
	if status != http.StatusOK {
		t.Fatalf("PUT proxyUrl status=%d body=%v", status, body)
	}
	if body["proxyUrl"] != config.RedactURLUserinfo("http://u:secret@127.0.0.1:7890") {
		t.Fatalf("PUT response proxyUrl = %v", body["proxyUrl"])
	}
	proxies, _ := server.store.ListProxies(ctx)
	if len(proxies) != 1 || !proxies[0].IsDefault || !proxies[0].API || !proxies[0].Media || proxies[0].URL != "http://u:secret@127.0.0.1:7890" {
		t.Fatalf("legacy proxyUrl should create default proxy: %+v", proxies)
	}

	// 回传脱敏值不覆盖密码。
	masked := config.RedactURLUserinfo("http://u:secret@127.0.0.1:7890")
	status, body = putConfig(map[string]any{"proxyUrl": masked})
	if status != http.StatusOK {
		t.Fatalf("PUT masked proxyUrl status=%d body=%v", status, body)
	}
	proxies, _ = server.store.ListProxies(ctx)
	if len(proxies) != 1 || proxies[0].URL != "http://u:secret@127.0.0.1:7890" {
		t.Fatalf("masked legacy update changed proxy: %+v", proxies)
	}

	// 清空 proxyUrl：取消默认标记，响应与镜像为空。
	status, body = putConfig(map[string]any{"proxyUrl": ""})
	if status != http.StatusOK {
		t.Fatalf("PUT clear proxyUrl status=%d body=%v", status, body)
	}
	if body["proxyUrl"] != "" {
		t.Fatalf("cleared proxyUrl = %v", body["proxyUrl"])
	}
	proxies, _ = server.store.ListProxies(ctx)
	if len(proxies) != 1 || proxies[0].IsDefault {
		t.Fatalf("proxy after clear = %+v", proxies)
	}
}

func TestConfigBundleExportImportProxiesCompat(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	if _, err := server.store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	created := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
		"name": "主代理", "url": "http://user:bundle-secret@127.0.0.1:7890", "api": true, "media": true, "isDefault": true,
	}))

	// 导出：包含脱敏代理，不含密码。
	resp := xAccountsRequest(t, httpServer, http.MethodGet, "/api/maintenance/export-config", nil)
	exportBody := readBodyString(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d body=%s", resp.StatusCode, exportBody)
	}
	if strings.Contains(exportBody, "bundle-secret") {
		t.Fatalf("export leaks proxy password: %s", exportBody)
	}
	var bundle struct {
		Version int                 `json:"version"`
		Proxies []configExportProxy `json:"proxies"`
	}
	if err := json.Unmarshal([]byte(exportBody), &bundle); err != nil {
		t.Fatal(err)
	}
	if bundle.Version != 2 || len(bundle.Proxies) != 1 || bundle.Proxies[0].URL != created.URL {
		t.Fatalf("export bundle = %+v", bundle)
	}

	// 旧版导出（无 proxies 字段，且仍含已移除的 tags/collections 字段）仍可导入，且不影响已有代理。
	oldBundle := `{"version":1,"writeMetadataSidecar":true,"offlineThumbnails":false,"schedules":[],"tags":[],"collections":[]}`
	req, _ := http.NewRequest(http.MethodPost, httpServer.URL+"/api/maintenance/import-config", strings.NewReader(oldBundle))
	req.Header.Set("Content-Type", "application/json")
	resp2, err := httpServer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	oldResult := readBodyString(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("import old bundle status=%d body=%s", resp2.StatusCode, oldResult)
	}
	proxies, _ := server.store.ListProxies(ctx)
	if len(proxies) != 1 || proxies[0].URL != "http://user:bundle-secret@127.0.0.1:7890" {
		t.Fatalf("old bundle import touched proxies: %+v", proxies)
	}

	// 新版导出导入：匹配已有代理（保留密码、更新配置）；新脱敏代理跳过；新明文代理创建。
	importBody := map[string]any{
		"version": 2,
		"proxies": []map[string]any{
			{"name": "改名", "url": created.URL, "api": true, "media": false, "isDefault": true, "enabled": true, "trafficLimitBytes": 500, "resetDay": 5},
			{"name": "新脱敏", "url": "http://user:********@10.0.0.1:8080", "api": true, "media": false, "isDefault": false, "enabled": true},
			{"name": "新明文", "url": "http://10.0.0.2:8080", "api": true, "media": false, "isDefault": false, "enabled": true},
		},
	}
	raw, _ := json.Marshal(importBody)
	req, _ = http.NewRequest(http.MethodPost, httpServer.URL+"/api/maintenance/import-config", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	resp3, err := httpServer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	_ = json.NewDecoder(resp3.Body).Decode(&result)
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("import new bundle status=%d result=%v", resp3.StatusCode, result)
	}
	if result["createdProxies"] != float64(1) || result["updatedProxies"] != float64(1) || result["skippedProxies"] != float64(1) {
		t.Fatalf("import counts = %v", result)
	}
	proxies, _ = server.store.ListProxies(ctx)
	if len(proxies) != 2 {
		t.Fatalf("proxies after import = %+v", proxies)
	}
	for _, p := range proxies {
		if p.ID == created.ID {
			if p.Name != "改名" || p.URL != "http://user:bundle-secret@127.0.0.1:7890" || p.TrafficLimitBytes != 500 || p.ResetDay != 5 || p.Media {
				t.Fatalf("updated proxy = %+v", p)
			}
		}
	}
}

func TestProxyPoolRefreshedAfterProxyAPIChange(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	pool := proxy.NewManager(server.store)
	if err := pool.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	server.SetProxyPool(pool)

	if url, err := pool.SelectMedia(); err != nil || url != "" {
		t.Fatalf("initial media selection = %q, %v", url, err)
	}
	media := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
		"name": "媒体", "url": "http://127.0.0.1:27999", "api": false, "media": true, "isDefault": true,
	}))
	if url, err := pool.SelectMedia(); err != nil || url != "http://127.0.0.1:27999" {
		t.Fatalf("media selection after create = %q, %v", url, err)
	}
	// 设为非默认后仍按 media 用途选中（默认优先但唯一候选）。
	no := false
	mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPatch, "/api/proxies/"+itoa(media.ID), map[string]any{"isDefault": no, "enabled": no}))
	_, err := pool.SelectMedia()
	if err == nil || !strings.Contains(err.Error(), "媒体下载") {
		t.Fatalf("disabled media proxy selection err = %v", err)
	}
}
