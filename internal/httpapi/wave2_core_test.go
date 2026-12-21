package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestCleanupVacuumMutexIsCaseInsensitive(t *testing.T) {
	base := t.TempDir()
	db, err := storage.Open(filepath.Join(base, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.UpdateConfig(context.Background(), config.AppConfig{DownloadDir: filepath.Join(base, "downloads")}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(db, nil, nil, nil)
	handler := authenticatedRoutes(t, server)

	releaseBackup, msg := server.tryBeginBackup()
	if releaseBackup == nil {
		t.Fatalf("tryBeginBackup failed: %s", msg)
	}
	defer releaseBackup()

	for _, mode := range []string{"CACHE", " cache ", "Cache"} {
		body := fmt.Sprintf(`{"mode":%q,"cacheTargets":["vacuum"],"confirm":true}`, mode)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, cleanupRequest(http.MethodPost, "/api/maintenance/cleanup/execute", body))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "备份") {
			t.Fatalf("mode=%q status=%d body=%s, want 409 backup conflict", mode, rec.Code, rec.Body.String())
		}
	}
}

func TestUpdateConfigProxyURLSentinelsConsistent(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	if _, err := server.store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	put := func(value any) (int, map[string]any) {
		t.Helper()
		resp := xAccountsRequest(t, httpServer, http.MethodPut, "/api/config", map[string]any{"proxyUrl": value})
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode config response: %v", err)
		}
		return resp.StatusCode, body
	}
	const proxyWithSecret = "http://u:secret@127.0.0.1:7890"

	status, body := put(proxyWithSecret)
	if status != http.StatusOK {
		t.Fatalf("set proxyUrl status=%d body=%v", status, body)
	}
	proxies, err := server.store.ListProxies(ctx)
	if err != nil || len(proxies) != 1 || !proxies[0].IsDefault || proxies[0].URL != proxyWithSecret {
		t.Fatalf("proxies after set = %+v, err=%v", proxies, err)
	}
	if body["proxyUrl"] != config.RedactURLUserinfo(proxyWithSecret) {
		t.Fatalf("redacted response proxyUrl = %v", body["proxyUrl"])
	}

	// __CLEAR__ 清空默认代理。
	status, body = put(config.ClearSentinel)
	if status != http.StatusOK || body["proxyUrl"] != "" {
		t.Fatalf("clear sentinel status=%d body=%v", status, body)
	}
	proxies, _ = server.store.ListProxies(ctx)
	if len(proxies) != 1 || proxies[0].IsDefault {
		t.Fatalf("proxy after clear = %+v", proxies)
	}

	// 重新设置后回传占位符应保持不变且不覆盖密码。
	if status, body = put(proxyWithSecret); status != http.StatusOK {
		t.Fatalf("re-set proxyUrl status=%d body=%v", status, body)
	}
	status, body = put(config.SecretPlaceholder)
	if status != http.StatusOK {
		t.Fatalf("placeholder status=%d body=%v", status, body)
	}
	if body["proxyUrl"] != config.RedactURLUserinfo(proxyWithSecret) {
		t.Fatalf("placeholder response proxyUrl = %v", body["proxyUrl"])
	}
	proxies, _ = server.store.ListProxies(ctx)
	if len(proxies) != 1 || proxies[0].URL != proxyWithSecret || !proxies[0].IsDefault {
		t.Fatalf("placeholder changed proxy: %+v", proxies)
	}

	// null 也应清空代理。
	status, body = put(nil)
	if status != http.StatusOK || body["proxyUrl"] != "" {
		t.Fatalf("null proxyUrl status=%d body=%v", status, body)
	}
	proxies, _ = server.store.ListProxies(ctx)
	if len(proxies) != 1 || proxies[0].IsDefault {
		t.Fatalf("proxy after null = %+v", proxies)
	}

	// 无已存代理时回传占位符必须是 400，而不是静默通过或写入坏值。
	fresh, freshHTTP := newXAccountsTestServer(t)
	if _, err := fresh.store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	resp := xAccountsRequest(t, freshHTTP, http.MethodPut, "/api/config", map[string]any{"proxyUrl": config.SecretPlaceholder})
	text := readBodyString(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(text, "脱敏") {
		t.Fatalf("placeholder without stored proxy status=%d body=%s", resp.StatusCode, text)
	}
}

func TestUpdateProxyMaskedURLAtonyAndMismatch(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	created := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
		"name": "p", "url": "http://user:originalpass@127.0.0.1:7890", "api": true, "media": true,
	}))

	// 脱敏地址与当前代理不同源（端口不同）必须报错，不能静默生成无密代理。
	mismatch := "http://" + config.SecretPlaceholder + "@127.0.0.1:7891"
	resp := xAccountsRequest(t, httpServer, http.MethodPatch, "/api/proxies/"+itoa(created.ID), map[string]any{"url": mismatch})
	text := readBodyString(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(text, "脱敏") {
		t.Fatalf("mismatched masked proxy status=%d body=%s", resp.StatusCode, text)
	}

	// 同源脱敏回传保留库内密码。
	resp = xAccountsRequest(t, httpServer, http.MethodPatch, "/api/proxies/"+itoa(created.ID), map[string]any{"url": created.URL, "name": "renamed"})
	if text := readBodyString(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("masked patch status=%d body=%s", resp.StatusCode, text)
	}
	stored, err := server.store.GetProxy(ctx, created.ID)
	if err != nil || stored.URL != "http://user:originalpass@127.0.0.1:7890" || stored.Name != "renamed" {
		t.Fatalf("stored after masked patch = %+v, err=%v", stored, err)
	}

	// 并发轮换密码与脱敏回传：任何顺序下新密码都不能被旧密码覆盖。
	rotated := "http://user:rotatedpass@127.0.0.1:7890"
	patch := func(t *testing.T, body any) int {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPatch, httpServer.URL+"/api/proxies/"+itoa(created.ID), bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := httpServer.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}
	for i := 0; i < 8; i++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		statuses := make([]int, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			statuses[0] = patch(t, map[string]any{"url": rotated})
		}()
		go func() {
			defer wg.Done()
			<-start
			statuses[1] = patch(t, map[string]any{"url": created.URL, "name": fmt.Sprintf("race-%d", i)})
		}()
		close(start)
		wg.Wait()
		for idx, status := range statuses {
			if status != http.StatusOK {
				t.Fatalf("concurrent patch %d status=%d", idx, status)
			}
		}
		stored, err := server.store.GetProxy(ctx, created.ID)
		if err != nil || stored.URL != rotated {
			t.Fatalf("iteration %d: stored proxy = %+v, err=%v; want rotated password preserved", i, stored, err)
		}
	}
}

func TestCreateXAccountDoesNotLeaveOrphanProxyOnFailure(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	first := mustXAccount[xAccountView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/x-accounts", map[string]any{
		"cookie": cookieLine("orphan-check-auth-1111", "orphan-check-ct0-1111"),
		"proxy":  "http://legacy:legacy-secret@127.0.0.1:17892",
	}))
	if first.ProxyID == 0 || first.Proxy == "" {
		t.Fatalf("legacy proxy account = %+v", first)
	}
	before, err := server.store.ListProxies(ctx)
	if err != nil || len(before) != 1 {
		t.Fatalf("proxies after first account = %+v, err=%v", before, err)
	}

	// 重复 Cookie 导致账号创建失败：事务应回滚新代理，不能留下孤儿记录。
	resp := xAccountsRequest(t, httpServer, http.MethodPost, "/api/x-accounts", map[string]any{
		"cookie": cookieLine("orphan-check-auth-1111", "orphan-check-ct0-1111"),
		"proxy":  "http://orphan:orphan-secret@127.0.0.1:17893",
	})
	text := readBodyString(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate account status=%d body=%s", resp.StatusCode, text)
	}
	after, err := server.store.ListProxies(ctx)
	if err != nil || len(after) != 1 || after[0].ID != before[0].ID {
		t.Fatalf("orphan proxy created after failed account: %+v, err=%v", after, err)
	}
}

func TestCheckAllXAccountsRejectsConcurrentRun(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	mustXAccount[xAccountView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/x-accounts", map[string]any{
		"cookie": cookieLine("check-all-auth-aaaa", "check-all-ct0-aaaa"),
	}))
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	setHomeProber(t, server, func(ctx context.Context, _ xapi.AccountCredentials) xapi.HomeProbeResult {
		once.Do(func() { close(started) })
		<-release
		return xapi.HomeProbeResult{ScreenName: "batch"}
	})

	firstDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/x-accounts/check-all", nil)
		if err != nil {
			firstDone <- err
			return
		}
		res, err := httpServer.Client().Do(req)
		if err != nil {
			firstDone <- err
			return
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		if res.StatusCode != http.StatusOK {
			firstDone <- fmt.Errorf("first status=%d", res.StatusCode)
			return
		}
		firstDone <- nil
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first check-all did not start probing")
	}
	second := xAccountsRequest(t, httpServer, http.MethodPost, "/api/x-accounts/check-all", nil)
	secondBody := readBodyString(t, second)
	if second.StatusCode != http.StatusConflict || !strings.Contains(secondBody, "正在进行") {
		t.Fatalf("concurrent check-all status=%d body=%s", second.StatusCode, secondBody)
	}
	close(release)
	released = true
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first check-all did not finish")
	}
}

func TestXAccountProbeMessageRedactsUsernameOnlyProxyToken(t *testing.T) {
	proxy := "socks5://secret-proxy-username@127.0.0.1:1080"
	creds := xapi.AccountCredentials{Proxy: proxy}
	got := xAccountProbeMessage(errors.New("dial "+proxy+" failed: auth rejected secret-proxy-username"), "fallback", creds)
	if strings.Contains(got, "secret-proxy-username") {
		t.Fatalf("probe message leaked username-only proxy token: %q", got)
	}
	if !strings.Contains(got, "127.0.0.1:1080") {
		t.Fatalf("probe message lost host context: %q", got)
	}
}

func TestArchiveMediaDownloadDoesNotBroadcastHiddenJobs(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "media-sse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	source, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindTweetLink, Input: "https://x.com/alice/status/177", ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, source.ID, parser.TweetData{
		ID: "177", Author: parser.Author{ScreenName: "alice"},
		Media: []parser.Media{{ID: "photo-177", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/177.jpg"}},
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	bus := jobs.NewEventBus()
	events, ok := bus.Subscribe()
	if !ok {
		t.Fatal("subscribe failed")
	}
	defer bus.Unsubscribe(events)
	handler := authenticatedRoutes(t, NewServer(store, nil, nil, bus))
	resp := doRequest(t, handler, http.MethodPost, "/api/archive/media/download",
		`{"items":[{"tweetId":"177","mediaId":"photo-177"}]}`, map[string]string{"Content-Type": "application/json"})
	if resp.Code != http.StatusCreated {
		t.Fatalf("queue status=%d body=%s", resp.Code, resp.Body.String())
	}
	select {
	case ev := <-events:
		t.Fatalf("hidden media_library job event broadcast: %+v", ev)
	case <-time.After(150 * time.Millisecond):
	}
	visible := visibleJobsForEvent([]storage.Job{
		{ID: 1},
		{ID: 2, HistoryCleared: true, Source: storage.JobSourceMediaLibrary},
	})
	if len(visible) != 1 || visible[0].ID != 1 {
		t.Fatalf("visibleJobsForEvent = %+v", visible)
	}
}

func TestMaintenanceBackupAndConfigImportLimits(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	ctx := context.Background()
	if _, err := server.store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}

	resp := xAccountsRequest(t, httpServer, http.MethodGet, "/api/maintenance/backup", nil)
	body := readBodyString(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(body, "SQLite format 3\x00") {
		t.Fatalf("backup status=%d prefix=%q", resp.StatusCode, body[:min(len(body), 32)])
	}
	entries, err := os.ReadDir(server.store.DataDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "open-xdownload-backup-") {
			t.Fatalf("backup temp dir left behind: %s", entry.Name())
		}
	}

	manySchedules := make([]map[string]any, maxConfigImportSchedules+1)
	for i := range manySchedules {
		manySchedules[i] = map[string]any{"name": fmt.Sprintf("s%d", i)}
	}
	resp = xAccountsRequest(t, httpServer, http.MethodPost, "/api/maintenance/import-config", map[string]any{
		"schedules": manySchedules,
	})
	text := readBodyString(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(text, "最多") {
		t.Fatalf("too many schedules status=%d body=%s", resp.StatusCode, text)
	}
	manyProxies := make([]map[string]any, maxConfigImportProxies+1)
	for i := range manyProxies {
		manyProxies[i] = map[string]any{"url": fmt.Sprintf("http://127.0.0.1:%d", 10000+i), "api": true}
	}
	resp = xAccountsRequest(t, httpServer, http.MethodPost, "/api/maintenance/import-config", map[string]any{
		"proxies": manyProxies,
	})
	text = readBodyString(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(text, "最多") {
		t.Fatalf("too many proxies status=%d body=%s", resp.StatusCode, text)
	}
}

func TestImportProxiesResetDayDefaultAndAmbiguousRedactedMatch(t *testing.T) {
	t.Run("zero_reset_day_defaults", func(t *testing.T) {
		server, httpServer := newXAccountsTestServer(t)
		ctx := context.Background()
		if _, err := server.store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		created := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
			"name": "before", "url": "http://user:pw@127.0.0.1:7890", "api": true, "media": false, "resetDay": 15,
		}))
		resp := xAccountsRequest(t, httpServer, http.MethodPost, "/api/maintenance/import-config", map[string]any{
			"version": 2,
			"proxies": []map[string]any{{
				"name": "after", "url": created.URL, "api": true, "media": true, "enabled": true,
			}},
		})
		result := mustXAccount[map[string]any](t, resp)
		if result["updatedProxies"] != float64(1) || result["skippedProxies"] != float64(0) {
			t.Fatalf("import result = %v", result)
		}
		stored, err := server.store.GetProxy(ctx, created.ID)
		if err != nil || stored.Name != "after" || stored.ResetDay != storage.ProxyMinResetDay || stored.URL != "http://user:pw@127.0.0.1:7890" {
			t.Fatalf("updated proxy = %+v, err=%v", stored, err)
		}
	})

	t.Run("ambiguous_redacted_match_skipped", func(t *testing.T) {
		server, httpServer := newXAccountsTestServer(t)
		ctx := context.Background()
		if _, err := server.store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		first := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
			"name": "first", "url": "http://a:p1@127.0.0.1:7890", "api": true, "media": false,
		}))
		second := mustXAccount[proxyView](t, xAccountsRequest(t, httpServer, http.MethodPost, "/api/proxies", map[string]any{
			"name": "second", "url": "http://b:p2@127.0.0.1:7890", "api": true, "media": false,
		}))
		redacted := config.RedactURLUserinfo("http://a:p1@127.0.0.1:7890")
		resp := xAccountsRequest(t, httpServer, http.MethodPost, "/api/maintenance/import-config", map[string]any{
			"version": 2,
			"proxies": []map[string]any{{
				"name": "overwrite", "url": redacted, "api": true, "media": true, "enabled": true,
			}},
		})
		result := mustXAccount[map[string]any](t, resp)
		if result["updatedProxies"] != float64(0) || result["skippedProxies"] != float64(1) {
			t.Fatalf("ambiguous import result = %v", result)
		}
		for _, id := range []int64{first.ID, second.ID} {
			stored, err := server.store.GetProxy(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Name == "overwrite" || stored.Media {
				t.Fatalf("ambiguous match overwrote proxy: %+v", stored)
			}
		}
	})
}

func TestBatchDeleteDownloadsByPathRemovesSiblingThumbnails(t *testing.T) {
	ctx := context.Background()
	store, handler, root := newLibraryTestServer(t)
	sharedPath := filepath.Join(root, "shared.jpg")
	if err := os.WriteFile(sharedPath, []byte("photo"), 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, storage.JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	thumbDir := store.ThumbnailDir()
	if err := os.MkdirAll(thumbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i := 0; i < 2; i++ {
		rec, err := store.CreateDownload(ctx, storage.DownloadRecord{
			JobID: job.ID, TweetID: fmt.Sprintf("9%d", i), MediaURL: fmt.Sprintf("https://pbs.twimg.com/media/%d.jpg", i), FilePath: sharedPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.ID)
		if err := os.WriteFile(filepath.Join(thumbDir, fmt.Sprintf("%d.jpg", rec.ID)), []byte("thumb"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resp := doRequest(t, handler, http.MethodPost, "/api/library/downloads/batch-delete",
		fmt.Sprintf(`{"ids":[%d],"byPath":true,"deleteFiles":false}`, ids[0]), map[string]string{"Content-Type": "application/json"})
	if resp.Code != http.StatusOK {
		t.Fatalf("batch delete status=%d body=%s", resp.Code, resp.Body.String())
	}
	for _, id := range ids {
		if _, err := os.Stat(filepath.Join(thumbDir, fmt.Sprintf("%d.jpg", id))); !os.IsNotExist(err) {
			t.Fatalf("sibling thumbnail %d still exists (err=%v)", id, err)
		}
	}
}

func TestBatchDeleteTweetsRemovesAffectedThumbnailsOnly(t *testing.T) {
	ctx := context.Background()
	store, handler, root := newLibraryTestServer(t)
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	thumbDir := store.ThumbnailDir()
	if err := os.MkdirAll(thumbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	thumbIDs := map[string]int64{}
	for i, tweetID := range []string{"601", "602"} {
		if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
			ID: tweetID, Author: parser.Author{ScreenName: "alice"}, CreatedAt: time.Now().UTC().Add(-time.Duration(i) * time.Hour),
		}, "completed"); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "tweet-"+tweetID+".jpg")
		if err := os.WriteFile(path, []byte("photo"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec, err := store.CreateDownload(ctx, storage.DownloadRecord{
			JobID: job.ID, TweetID: tweetID, MediaURL: "https://pbs.twimg.com/media/" + tweetID + ".jpg", FilePath: path,
		})
		if err != nil {
			t.Fatal(err)
		}
		thumbIDs[tweetID] = rec.ID
		if err := os.WriteFile(filepath.Join(thumbDir, fmt.Sprintf("%d.jpg", rec.ID)), []byte("thumb"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resp := doRequest(t, handler, http.MethodPost, "/api/archive/tweets/batch-delete",
		`{"ids":["601"],"deleteFiles":true}`, map[string]string{"Content-Type": "application/json"})
	if resp.Code != http.StatusOK {
		t.Fatalf("batch delete tweets status=%d body=%s", resp.Code, resp.Body.String())
	}
	if _, err := os.Stat(filepath.Join(thumbDir, fmt.Sprintf("%d.jpg", thumbIDs["601"]))); !os.IsNotExist(err) {
		t.Fatalf("deleted tweet thumbnail still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(thumbDir, fmt.Sprintf("%d.jpg", thumbIDs["602"]))); err != nil {
		t.Fatalf("unrelated tweet thumbnail removed: %v", err)
	}
}

func TestLowRiskHTTPAPIFixes(t *testing.T) {
	t.Run("parse_tweet_link_without_parser_returns_503", func(t *testing.T) {
		db := openConfigStore(t)
		server := NewServer(db, nil, nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/parse/tweet-link", strings.NewReader(`{"url":"https://x.com/alice/status/1"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.parseTweetLink(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("parseTweetLink without parser status = %d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("prepare_job_rejects_oversized_input_and_title", func(t *testing.T) {
		server := NewServer(nil, nil, nil, nil)
		if _, _, _, err := server.prepareJob(jobRequest{Kind: storage.JobKindUser, Input: strings.Repeat("a", maxJobInputBytes+1)}); err == nil {
			t.Fatal("oversized job input accepted")
		}
		if _, _, _, err := server.prepareJob(jobRequest{Kind: storage.JobKindUser, Input: "alice", Title: strings.Repeat("t", maxJobTitleRunes+1)}); err == nil {
			t.Fatal("oversized job title accepted")
		}
	})

	t.Run("batch_create_keeps_case_distinct_media_urls", func(t *testing.T) {
		_, handler, _ := newLibraryTestServer(t)
		body := `{"items":[
			{"kind":"media_url","input":"https://pbs.twimg.com/media/Case.jpg","archiveMode":"media"},
			{"kind":"media_url","input":"https://pbs.twimg.com/media/case.jpg","archiveMode":"media"}
		]}`
		resp := doRequest(t, handler, http.MethodPost, "/api/jobs/batch", body, map[string]string{"Content-Type": "application/json"})
		if resp.Code != http.StatusCreated {
			t.Fatalf("batch create status=%d body=%s", resp.Code, resp.Body.String())
		}
		var created []storage.Job
		if err := json.Unmarshal(resp.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if len(created) != 2 {
			t.Fatalf("created jobs = %d, want 2 distinct media URLs", len(created))
		}
	})

	t.Run("archive_user_history_rejects_hidden_job", func(t *testing.T) {
		ctx := context.Background()
		store, handler, _ := newLibraryTestServer(t)
		jobsCreated, err := store.CreateJobs(ctx, []storage.JobDraft{{
			Kind: storage.JobKindMediaURL, Input: "https://pbs.twimg.com/media/x.jpg", Title: "hidden",
			Source: storage.JobSourceMediaLibrary, HistoryCleared: true,
		}})
		if err != nil || len(jobsCreated) != 1 {
			t.Fatalf("create hidden job: %+v err=%v", jobsCreated, err)
		}
		if err := store.RecordArchiveRun(ctx, storage.ArchiveRunUpdate{
			JobID: jobsCreated[0].ID, UserID: "1", ScreenName: "alice", Pipeline: "media", Status: storage.ArchiveRunCompleted,
		}); err != nil {
			t.Fatal(err)
		}
		path := fmt.Sprintf("/api/jobs/%d/archive-runs/1", jobsCreated[0].ID)
		resp := doRequest(t, handler, http.MethodGet, path, "", nil)
		if resp.Code != http.StatusNotFound {
			t.Fatalf("hidden job history status=%d body=%s", resp.Code, resp.Body.String())
		}
	})

	t.Run("author_search_strips_at_prefix", func(t *testing.T) {
		ctx := context.Background()
		store, handler, _ := newLibraryTestServer(t)
		job, err := store.CreateJob(ctx, storage.JobKindUser, "owner", "owner")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
			ID: "701", Text: "hi", Author: parser.Author{ID: "u1", ScreenName: "owner", Name: "Owner"}, CreatedAt: time.Now().UTC(),
		}, "completed"); err != nil {
			t.Fatal(err)
		}
		resp := doRequest(t, handler, http.MethodGet, "/api/archive/authors?q=@owner", "", nil)
		var authors []storage.TweetAuthor
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &authors) != nil || len(authors) != 1 || authors[0].Value != "owner" {
			t.Fatalf("authors q=@owner status=%d body=%s", resp.Code, resp.Body.String())
		}
	})

	t.Run("zip_segment_sanitizes_windows_chars", func(t *testing.T) {
		if got := sanitizeZIPPathSegment(`a:b*c?d"e<f>g|h`); strings.ContainsAny(got, `:*?"<>|`) {
			t.Fatalf("windows-invalid chars remained: %q", got)
		}
		if got := sanitizeZIPPathSegment("name. "); got != "name" {
			t.Fatalf("trailing dot/space not trimmed: %q", got)
		}
	})
}
