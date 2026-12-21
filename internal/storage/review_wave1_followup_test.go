package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

func TestWebhookURLTokenRedactionRestoreAndErrorScrub(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "webhooks-token.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cases := []struct {
		name           string
		kind           string
		url            string
		secretToken    string
		mustContainURL string
		mustNotContain []string
	}{
		{
			name:           "telegram",
			kind:           "telegram",
			url:            "https://api.telegram.org/bot123456:TELEGRAM_SECRET_TOKEN/sendMessage",
			secretToken:    "TELEGRAM_SECRET_TOKEN",
			mustContainURL: "bot123456:" + config.SecretPlaceholder,
			mustNotContain: []string{"TELEGRAM_SECRET_TOKEN"},
		},
		{
			name:           "discord",
			kind:           "discord",
			url:            "https://discord.com/api/webhooks/111222333/DISCORD_SECRET_TOKEN",
			secretToken:    "DISCORD_SECRET_TOKEN",
			mustContainURL: "/webhooks/111222333/" + config.SecretPlaceholder,
			mustNotContain: []string{"DISCORD_SECRET_TOKEN"},
		},
		{
			name:           "feishu",
			kind:           "feishu",
			url:            "https://open.feishu.cn/open-apis/bot/v2/hook/FEISHU_SECRET_TOKEN",
			secretToken:    "FEISHU_SECRET_TOKEN",
			mustContainURL: "/hook/" + config.SecretPlaceholder,
			mustNotContain: []string{"FEISHU_SECRET_TOKEN"},
		},
		{
			name:           "bark",
			kind:           "bark",
			url:            "https://api.day.app/BARK_DEVICE_KEY/title/body",
			secretToken:    "BARK_DEVICE_KEY",
			mustContainURL: "/" + config.SecretPlaceholder + "/title/body",
			mustNotContain: []string{"BARK_DEVICE_KEY"},
		},
		{
			name:           "dingtalk query",
			kind:           "dingtalk",
			url:            "https://oapi.dingtalk.com/robot/send?access_token=DING_ACCESS&sign=DING_SIGN&timestamp=123456",
			secretToken:    "DING_ACCESS",
			mustContainURL: "timestamp=123456",
			mustNotContain: []string{"DING_ACCESS", "DING_SIGN"},
		},
		{
			name:           "wecom query",
			kind:           "wecom",
			url:            "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=WECOM_KEY&debug=1",
			secretToken:    "WECOM_KEY",
			mustContainURL: "debug=1",
			mustNotContain: []string{"WECOM_KEY"},
		},
		{
			name:           "generic query keeps path",
			kind:           "generic",
			url:            "https://example.com/hook/path123?token=GENERIC_TOKEN&foo=bar",
			secretToken:    "GENERIC_TOKEN",
			mustContainURL: "/hook/path123",
			mustNotContain: []string{"GENERIC_TOKEN"},
		},
	}

	for _, tc := range cases {
		wh, err := store.CreateWebhook(ctx, Webhook{Name: tc.name, Kind: tc.kind, URL: tc.url, Secret: "hmac-secret"})
		if err != nil {
			t.Fatalf("%s: CreateWebhook: %v", tc.name, err)
		}
		redacted := wh.Redacted()
		if !strings.Contains(redacted.URL, tc.mustContainURL) {
			t.Fatalf("%s: redacted URL = %q, want contains %q", tc.name, redacted.URL, tc.mustContainURL)
		}
		for _, leak := range append(tc.mustNotContain, tc.secretToken) {
			if strings.Contains(redacted.URL, leak) {
				t.Fatalf("%s: redacted URL leaked %q: %q", tc.name, leak, redacted.URL)
			}
		}
		if !strings.Contains(redacted.URL, "foo=bar") && tc.kind == "generic" && !strings.Contains(redacted.URL, "debug=1") {
			// generic 的非敏感 query 参数应保留
			t.Fatalf("%s: non-sensitive query param dropped: %q", tc.name, redacted.URL)
		}
		if tc.kind == "generic" && !strings.Contains(redacted.URL, "foo=bar") {
			t.Fatalf("generic query param dropped: %q", redacted.URL)
		}

		// 错误信息里的 token 和完整 URL 都必须脱敏，且入库时已清理。
		errText := "Post " + tc.url + " failed token=" + tc.secretToken
		if err := store.RecordWebhookDelivery(ctx, wh.ID, "failed", errText, time.Now().UTC()); err != nil {
			t.Fatalf("%s: RecordWebhookDelivery: %v", tc.name, err)
		}
		loaded, err := store.GetWebhook(ctx, wh.ID)
		if err != nil {
			t.Fatalf("%s: GetWebhook: %v", tc.name, err)
		}
		if strings.Contains(loaded.LastError, tc.secretToken) {
			t.Fatalf("%s: stored LastError leaked token: %q", tc.name, loaded.LastError)
		}
		if strings.Contains(loaded.Redacted().LastError, tc.secretToken) {
			t.Fatalf("%s: redacted LastError leaked token: %q", tc.name, loaded.Redacted().LastError)
		}

		// 前端原样回传脱敏 URL（只改名称）必须恢复完整原始 URL。
		updated, err := store.UpdateWebhook(ctx, wh.ID, Webhook{
			Name:    tc.name + " renamed",
			Kind:    tc.kind,
			URL:     redacted.URL,
			Secret:  config.SecretPlaceholder,
			Events:  wh.Events,
			Enabled: wh.Enabled,
		})
		if err != nil {
			t.Fatalf("%s: UpdateWebhook restore: %v", tc.name, err)
		}
		if updated.URL != tc.url {
			t.Fatalf("%s: restored URL = %q, want %q", tc.name, updated.URL, tc.url)
		}
		if updated.Secret != "hmac-secret" {
			t.Fatalf("%s: secret not preserved: %q", tc.name, updated.Secret)
		}

		// 编辑了脱敏 URL 但未填回真实 token 时必须拒绝，不能存下占位符。
		if _, err := store.UpdateWebhook(ctx, wh.ID, Webhook{
			Name:    tc.name,
			Kind:    tc.kind,
			URL:     redacted.URL + "/edited",
			Secret:  config.SecretPlaceholder,
			Events:  wh.Events,
			Enabled: wh.Enabled,
		}); !isValidationError(err) {
			t.Fatalf("%s: UpdateWebhook with placeholder err = %v, want validation error", tc.name, err)
		}
	}

	if _, err := store.CreateWebhook(ctx, Webhook{
		Name: "placeholder-url",
		Kind: "telegram",
		URL:  "https://api.telegram.org/bot123:********/sendMessage",
	}); !isValidationError(err) {
		t.Fatalf("CreateWebhook with placeholder URL err = %v, want validation error", err)
	}
}

func TestCleanPollutedS3ParentDirAndMigration(t *testing.T) {
	if got, ok := cleanPollutedS3ParentDir(`C:\work\s3:target1\image`); !ok || got != "s3:target1/image" {
		t.Fatalf("windows polluted clean = %q ok=%v", got, ok)
	}
	if got, ok := cleanPollutedS3ParentDir("/app/s3:target1/video/"); !ok || got != "s3:target1/video" {
		t.Fatalf("unix polluted clean = %q ok=%v", got, ok)
	}
	if _, ok := cleanPollutedS3ParentDir("s3:target1/image"); ok {
		t.Fatal("clean s3 path must not be marked dirty")
	}
	if _, ok := cleanPollutedS3ParentDir("/data/users/alice"); ok {
		t.Fatal("local path must not be marked dirty")
	}

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "s3-parent-cleanup.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice", Name: "Alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, User{ID: "u2", ScreenName: "bob", Name: "Bob"}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	oldTS := "2026-01-01T00:00:00.000000000Z"
	newTS := "2026-01-02T00:00:00.000000000Z"
	if _, err := store.db.Exec(`INSERT INTO user_entities(user_id,name,parent_dir,last_seen_tweet_id,updated_at) VALUES
		('u1','alice-clean','s3:target1/image','clean-old',?),
		('u1','alice-polluted','/app/s3:target1/image','polluted-new',?),
		('u2','bob','/work/s3:target1/video','bob-1',?)`, oldTS, newTS, newTS); err != nil {
		t.Fatal(err)
	}
	var cleanID, pollutedID int64
	if err := store.db.Get(&cleanID, `SELECT id FROM user_entities WHERE user_id='u1' AND parent_dir='s3:target1/image'`); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Get(&pollutedID, `SELECT id FROM user_entities WHERE user_id='u1' AND parent_dir='/app/s3:target1/image'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO failed_tweets(job_id,entity_id,tweet_id,payload,error,created_at,updated_at) VALUES
		(?,?,'dup','{}','clean-err',?,?),
		(?,?,'dup','{}','polluted-err',?,?),
		(?,?,'only-polluted','{}','old-err',?,?)`,
		job.ID, cleanID, oldTS, oldTS,
		job.ID, pollutedID, oldTS, oldTS,
		job.ID, pollutedID, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}

	if _, err := store.db.Exec(`INSERT INTO list_entities(list_id,name,parent_dir,updated_at) VALUES
		('l1','clean-list','s3:target1/following',?),
		('l1','polluted-list','C:\app\s3:target1\following',?),
		('l2','only-list','/app/s3:target1/following',?)`, oldTS, newTS, newTS); err != nil {
		t.Fatal(err)
	}
	var cleanListID, pollutedListID int64
	if err := store.db.Get(&cleanListID, `SELECT id FROM list_entities WHERE list_id='l1' AND name='clean-list'`); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Get(&pollutedListID, `SELECT id FROM list_entities WHERE list_id='l1' AND name='polluted-list'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO user_links(user_id,name,list_entity_id,updated_at) VALUES('u1','alice',?,?)`, pollutedListID, oldTS); err != nil {
		t.Fatal(err)
	}

	// 模拟升级前已落库的污染记录：重新打开时迁移必须执行。
	if _, err := store.db.Exec(`DELETE FROM schema_migrations WHERE name = 'normalize_legacy_s3_parent_dirs'`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	var u1Entities []UserEntity
	if err := reopened.db.Select(&u1Entities, `SELECT * FROM user_entities WHERE user_id='u1' ORDER BY id`); err != nil {
		t.Fatal(err)
	}
	if len(u1Entities) != 1 || u1Entities[0].ID != cleanID || u1Entities[0].ParentDir != "s3:target1/image" {
		t.Fatalf("u1 entities after merge = %+v", u1Entities)
	}
	if u1Entities[0].LastSeenTweetID != "polluted-new" || u1Entities[0].Name != "alice-polluted" {
		t.Fatalf("u1 newer polluted state not merged: %+v", u1Entities[0])
	}
	var u2Entities []UserEntity
	if err := reopened.db.Select(&u2Entities, `SELECT * FROM user_entities WHERE user_id='u2'`); err != nil {
		t.Fatal(err)
	}
	if len(u2Entities) != 1 || u2Entities[0].ParentDir != "s3:target1/video" || u2Entities[0].LastSeenTweetID != "bob-1" {
		t.Fatalf("u2 renamed entity = %+v", u2Entities)
	}
	var failed []FailedTweet
	if err := reopened.db.Select(&failed, `SELECT * FROM failed_tweets WHERE entity_id=? ORDER BY tweet_id`, cleanID); err != nil {
		t.Fatal(err)
	}
	if len(failed) != 2 || failed[0].TweetID != "dup" || failed[0].Error != "clean-err" || failed[1].TweetID != "only-polluted" || failed[1].Error != "old-err" {
		t.Fatalf("failed tweets after merge = %+v", failed)
	}

	var cleanList ListEntity
	if err := reopened.db.Get(&cleanList, `SELECT * FROM list_entities WHERE id=?`, cleanListID); err != nil {
		t.Fatal(err)
	}
	if cleanList.ParentDir != "s3:target1/following" || cleanList.Name != "polluted-list" {
		t.Fatalf("merged list = %+v", cleanList)
	}
	var listCount int
	if err := reopened.db.Get(&listCount, `SELECT COUNT(*) FROM list_entities WHERE list_id='l1'`); err != nil || listCount != 1 {
		t.Fatalf("l1 list count=%d err=%v", listCount, err)
	}
	var l2 ListEntity
	if err := reopened.db.Get(&l2, `SELECT * FROM list_entities WHERE list_id='l2'`); err != nil || l2.ParentDir != "s3:target1/following" {
		t.Fatalf("l2 list = %+v err=%v", l2, err)
	}
	var linkTarget int64
	if err := reopened.db.Get(&linkTarget, `SELECT list_entity_id FROM user_links WHERE user_id='u1'`); err != nil || linkTarget != cleanListID {
		t.Fatalf("user_links target = %d err=%v, want %d", linkTarget, err, cleanListID)
	}
}

func withPathCaseInsensitive(t *testing.T, value bool) {
	t.Helper()
	old := pathCaseInsensitiveProbe
	pathCaseInsensitiveProbe = func(string) bool { return value }
	t.Cleanup(func() { pathCaseInsensitiveProbe = old })
}

func TestCaseInsensitivePrefixHelpers(t *testing.T) {
	lo, hi := pathPrefixRangeFor(`/Data/Media`, true)
	if lo != "/data/media/" || hi != "/data/media0" {
		t.Fatalf("folded prefix range = %q %q", lo, hi)
	}
	lo2, hi2 := pathPrefixRangeFor(`/Data/Media`, false)
	if lo2 != "/Data/Media/" || hi2 != "/Data/Media0" {
		t.Fatalf("binary prefix range = %q %q", lo2, hi2)
	}
	if got := pathPrefixMatchSQL("file_path", true); got != "lower(file_path) >= ? AND lower(file_path) < ?" {
		t.Fatalf("folded predicate = %q", got)
	}
	if got := pathPrefixMatchSQL("file_path", false); got != "file_path >= ? AND file_path < ?" {
		t.Fatalf("binary predicate = %q", got)
	}
}

func TestCaseInsensitiveDownloadPathPruneRewriteReferenceAndHidden(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "case-insensitive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	withPathCaseInsensitive(t, true)

	base := t.TempDir()
	root := filepath.Join(base, "MediaRoot")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root, StorageType: config.StorageLocal}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	lowerFile := strings.ToLower(filepath.Join(root, "image", "A.JPG"))
	if _, err := store.db.Exec(`INSERT INTO downloads(job_id,tweet_id,media_url,file_path,bytes,created_at) VALUES(?,?,?,?,?,?)`,
		job.ID, "t1", "https://pbs.twimg.com/media/a.jpg", lowerFile, 1, "2026-01-01T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO download_roots(path,last_seen_at) VALUES(?,?)
		ON CONFLICT(path) DO UPDATE SET last_seen_at=excluded.last_seen_at`,
		root, "2020-01-01T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	// 构造超过 MaxDownloadRoots 的更新未引用根，若大小写不同的下载记录未被识别，root 会被误删。
	for i := 0; i < MaxDownloadRoots+1; i++ {
		extra := filepath.Join(base, "extra_"+strings.Repeat("x", i+1))
		if _, err := store.db.Exec(`INSERT INTO download_roots(path,last_seen_at) VALUES(?,?)`,
			extra, "2030-01-01T00:00:00.000000000Z"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.PruneDownloadRoots(ctx, nil); err != nil {
		t.Fatal(err)
	}
	var rootCount int
	if err := store.db.Get(&rootCount, `SELECT COUNT(*) FROM download_roots WHERE path = ?`, root); err != nil || rootCount != 1 {
		t.Fatalf("referenced root pruned despite case-mismatched download: count=%d err=%v", rootCount, err)
	}

	// 引用检查同样要识别大小写不同的下载路径。
	referenced, err := pathStillReferencedWith(ctx, store.db, map[int64]config.StorageDocument{}, strings.ToUpper(root)+"/image/a.jpg")
	if err != nil || !referenced {
		t.Fatalf("pathStillReferencedWith case variant = %v err=%v", referenced, err)
	}

	// 目录重命名改写必须匹配根路径大小写不同的下载记录。
	oldDir := filepath.Join(base, "mediaRoot") // 与 DB 中 root 大小写不同
	newDir := filepath.Join(base, "RenamedRoot")
	moved, err := store.RewriteDownloadPathPrefix(ctx, oldDir, newDir)
	if err != nil || moved != 1 {
		t.Fatalf("RewriteDownloadPathPrefix = %d err=%v, want 1", moved, err)
	}
	var rewritten string
	if err := store.db.Get(&rewritten, `SELECT file_path FROM downloads WHERE id=(SELECT MAX(id) FROM downloads)`); err != nil {
		t.Fatal(err)
	}
	wantPrefix := filepath.Join(newDir, "image")
	if !strings.EqualFold(filepath.Dir(rewritten), wantPrefix) {
		t.Fatalf("rewritten file_path = %q, want under %q", rewritten, wantPrefix)
	}

	// 隐藏路径与磁盘孤儿路径大小写不同时也必须命中。
	orphanDir := filepath.Join(root, "Orphans")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orphanPath := filepath.Join(orphanDir, "B.JPG")
	if err := os.WriteFile(orphanPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO library_hidden_files(file_path) VALUES(?)`,
		strings.ToLower(orphanPath)); err != nil {
		t.Fatal(err)
	}
	items, _, err := store.ListLibraryDownloadsWithStatus(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if strings.EqualFold(filepath.Base(item.FilePath), "B.JPG") {
			t.Fatalf("hidden orphan leaked with differing case: %+v", item)
		}
	}
}
