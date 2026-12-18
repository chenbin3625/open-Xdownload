package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

type boundedMigrationExecutor struct {
	migrationExecutor
}

func (exec boundedMigrationExecutor) Select(dest any, query string, args ...any) error {
	if err := exec.migrationExecutor.Select(dest, query, args...); err != nil {
		return err
	}
	if count := reflect.ValueOf(dest).Elem().Len(); count > 1000 {
		return fmt.Errorf("migration loaded %d records in one batch, limit 1000", count)
	}
	return nil
}

func TestDownloadMigrationsBoundReadBatches(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	job, err := store.CreateJob(context.Background(), JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < 1201; i++ {
		if _, err := tx.Exec(`INSERT INTO downloads(job_id,tweet_id,media_url,file_path,media_key,preview_url,bytes,created_at) VALUES(?, ?, ?, '', '', 'https://video.twimg.com/vid/a.jpg?name=small', 1, ?)`, job.ID, fmt.Sprint(i), fmt.Sprintf("https://video.twimg.com/ext_tw_video/123/pu/vid/720x720/%d.mp4?tag=12", i), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for name, migration := range map[string]func(migrationExecutor) error{
		"normalize":        store.normalizeDownloadsMediaURL,
		"backfill_key":     store.backfillDownloadsMediaKey,
		"rekey":            store.rekeyDownloadsMediaFormats,
		"backfill_preview": store.backfillDownloadPreviewURLs,
		"rederive_preview": store.rederiveDownloadPreviewURLs,
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := store.db.Beginx()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if name == "backfill_preview" {
				if _, err := tx.Exec(`UPDATE downloads SET preview_url = ''`); err != nil {
					t.Fatal(err)
				}
			}
			if err := migration(boundedMigrationExecutor{tx}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestMigrateNormalizesAndDeduplicatesDownloadsMediaURL 验证历史 downloads 记录中
// 因 ?tag= 不同而重复的同一条视频，经规范化与去重后合并为一行。直接调用迁移函数
// （与 migrate 中的调用一致），因为一次性迁移在 Open 后已登记、不会自动重跑。
func TestMigrateNormalizesAndDeduplicatesDownloadsMediaURL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindMediaURL, "one", "one")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	// 直接写入未规范化的历史记录（绕过 CreateDownload 的去重与 manager 的 NormalizeMediaURL），
	// 模拟升级前遗留的数据。先去掉 (tweet_id, media_url) 唯一索引，否则两条 ?tag= 不同的记录插不进去。
	if _, err := store.db.Exec(`DROP INDEX IF EXISTS idx_downloads_tweet_media_unique`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	for _, u := range []string{
		"https://video.twimg.com/ext_tw_video/123/pu/vid/1280x720/abc.mp4?tag=12",
		"https://video.twimg.com/ext_tw_video/123/pu/vid/1280x720/abc.mp4?tag=14",
	} {
		if _, err := store.db.Exec(`INSERT INTO downloads (job_id, tweet_id, media_url, file_path, bytes, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			job.ID, "tweet-1", u, "/tmp/abc.mp4", 100, time.Now().UTC()); err != nil {
			t.Fatalf("insert download %q: %v", u, err)
		}
	}

	if err := store.normalizeDownloadsMediaURL(store.db); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := store.deduplicateDownloads(store.db); err != nil {
		t.Fatalf("dedup: %v", err)
	}
	if err := store.backfillDownloadPreviewURLs(store.db); err != nil {
		t.Fatalf("backfill previews: %v", err)
	}
	if err := store.addMissingIndexes(); err != nil {
		t.Fatalf("add indexes: %v", err)
	}

	items, err := store.ListDownloads(ctx, 10)
	if err != nil {
		t.Fatalf("list downloads: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("after migrate: download count = %d, want 1", len(items))
	}
	want := "https://video.twimg.com/ext_tw_video/123/pu/vid/1280x720/abc.mp4"
	if items[0].MediaURL != want {
		t.Fatalf("media_url = %q, want %q", items[0].MediaURL, want)
	}
	if got, wantPreview := items[0].PreviewURL, "https://pbs.twimg.com/ext_tw_video_thumb/123/pu/img/abc.jpg?name=small"; got != wantPreview {
		t.Fatalf("preview_url = %q, want %q", got, wantPreview)
	}
}

func TestDeriveVideoPreviewURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "extended video",
			in:   "https://video.twimg.com/ext_tw_video/123/pu/vid/1280x720/abc.mp4?tag=12",
			want: "https://pbs.twimg.com/ext_tw_video_thumb/123/pu/img/abc.jpg?name=small",
		},
		{
			name: "amplify video",
			in:   "https://video.twimg.com/amplify_video/456/vid/640x360/clip.mp4",
			want: "https://pbs.twimg.com/amplify_video_thumb/456/img/clip.jpg?name=small",
		},
		{
			name: "animated gif",
			in:   "https://video.twimg.com/tweet_video/789/pu/vid/320x180/anim.mp4",
			want: "https://pbs.twimg.com/tweet_video_thumb/789/pu/img/anim.png?name=small",
		},
		{name: "non Twitter", in: "https://example.com/video.mp4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveVideoPreviewURL(tt.in); got != tt.want {
				t.Fatalf("deriveVideoPreviewURL(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestRederiveDownloadPreviewURLs(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindMediaURL, "one", "one")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	rows := []struct {
		tweetID    string
		mediaURL   string
		previewURL string
	}{
		// 旧版推导写入的死链（/vid/ 段 + name=small 特征）：应被重写为 /img/ 推导。
		{"t1", "https://video.twimg.com/ext_tw_video/123/pu/vid/avc1/1280x720/abc.mp4",
			"https://pbs.twimg.com/ext_tw_video_thumb/123/pu/vid/avc1/1280x720/abc.jpg?name=small"},
		// API 解析得到的真实海报（无 name=small 查询串）：保持不动。
		{"t2", "https://video.twimg.com/ext_tw_video/456/pu/vid/avc1/720x1280/def.mp4",
			"https://pbs.twimg.com/ext_tw_video_thumb/456/pu/img/def.jpg"},
		// 无预览地址的历史记录：由 backfill_download_preview_urls 迁移负责，此处不动。
		{"t3", "https://video.twimg.com/ext_tw_video/789/pu/vid/avc1/1280x720/ghi.mp4", ""},
	}
	for _, row := range rows {
		if _, err := store.db.Exec(`INSERT INTO downloads (job_id, tweet_id, media_url, preview_url, file_path, bytes, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			job.ID, row.tweetID, row.mediaURL, row.previewURL, "/tmp/x.mp4", 100, time.Now().UTC()); err != nil {
			t.Fatalf("insert download %s: %v", row.tweetID, err)
		}
	}
	if err := store.rederiveDownloadPreviewURLs(store.db); err != nil {
		t.Fatalf("rederive: %v", err)
	}
	items, err := store.ListDownloads(ctx, 10)
	if err != nil {
		t.Fatalf("list downloads: %v", err)
	}
	byTweet := map[string]DownloadRecord{}
	for _, item := range items {
		byTweet[item.TweetID] = item
	}
	if got := byTweet["t1"].PreviewURL; got != "https://pbs.twimg.com/ext_tw_video_thumb/123/pu/img/abc.jpg?name=small" {
		t.Fatalf("stale derived preview_url = %q, want re-derived /img/ URL", got)
	}
	if got := byTweet["t2"].PreviewURL; got != "https://pbs.twimg.com/ext_tw_video_thumb/456/pu/img/def.jpg" {
		t.Fatalf("parsed poster preview_url changed: %q", got)
	}
	if got := byTweet["t3"].PreviewURL; got != "" {
		t.Fatalf("empty preview_url unexpectedly filled: %q", got)
	}
}

func TestListLibraryDownloadsIncludesUnrecordedLocalMedia(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "untracked.mp4"), []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "untracked.jpg"), []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	if _, err := store.UpdateConfig(context.Background(), config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatalf("update config: %v", err)
	}
	items, err := store.ListLibraryDownloads(context.Background(), 20)
	if err != nil {
		t.Fatalf("list library: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("library count = %d, want 2", len(items))
	}
	for _, item := range items {
		if item.ID != 0 {
			t.Fatalf("untracked item has database id %d", item.ID)
		}
	}
}

// TestMigrationsRunOnceAfterOpen 验证一次性数据迁移在 Open 后被登记，
// 后续启动不会重跑（避免每次冷启动全表扫描）。
func TestMigrationsRunOnceAfterOpen(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	// dashboard_counters_v1 已改为每次 Open 都对账（RecountDashboardCounters），不再登记为一次性迁移。
	for _, name := range []string{"normalize_downloads_media_url", "deduplicate_downloads", "deduplicate_downloads_media_url_only"} {
		var count int
		if err := store.db.Get(&count, `SELECT COUNT(*) FROM schema_migrations WHERE name = ?`, name); err != nil {
			t.Fatalf("check %s: %v", name, err)
		}
		if count != 1 {
			t.Fatalf("%s recorded %d times, want 1", name, count)
		}
	}

	// 再次调用 runMigrationOnce 应直接跳过（不重复执行 fn）。fn 里用 t.Fatal 断言，
	// 不再用墙钟阈值判断"是否很快"——负载高的 CI 上 100ms 断言会偶发失败，而且真正要
	// 验证的是"不重跑"，不是速度。
	if err := store.runMigrationOnce("deduplicate_downloads", func(migrationExecutor) error {
		t.Fatal("already-applied migration must not re-run")
		return nil
	}); err != nil {
		t.Fatalf("runMigrationOnce on applied migration: %v", err)
	}
}

// TestDropSMBWebDAVConfigColumnsMigration 覆盖唯一会 DROP COLUMN 的破坏性迁移：
// 旧库遗留的 SMB/WebDAV 列（含明文密码）必须被删除，且重复执行幂等。
func TestDropSMBWebDAVConfigColumnsMigration(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// 构造 "升级前" 的 app_config：把历史 SMB/WebDAV 列加回来并写入明文密码。
	for _, column := range []string{
		"smb_host", "smb_port", "smb_share", "smb_path", "smb_domain",
		"smb_username", "smb_password", "webdav_url", "webdav_path",
		"webdav_username", "webdav_password",
	} {
		if _, err := store.db.Exec(`ALTER TABLE app_config ADD COLUMN ` + column + ` TEXT NOT NULL DEFAULT ''`); err != nil {
			t.Fatalf("add legacy column %s: %v", column, err)
		}
	}
	if _, err := store.db.Exec(`UPDATE app_config SET smb_password = 'plaintext-secret', webdav_password = 'dav-secret' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM schema_migrations WHERE name = 'drop_smb_webdav_config_columns'`); err != nil {
		t.Fatal(err)
	}
	if err := store.runMigrationOnce("drop_smb_webdav_config_columns", store.dropSMBWebDAVConfigColumns); err != nil {
		t.Fatalf("run migration: %v", err)
	}
	for _, column := range []string{"smb_password", "smb_host", "webdav_url", "webdav_password"} {
		var exists int
		if err := store.db.Get(&exists, `SELECT COUNT(*) FROM pragma_table_info('app_config') WHERE name = ?`, column); err != nil {
			t.Fatal(err)
		}
		if exists != 0 {
			t.Fatalf("legacy column %s was not dropped", column)
		}
	}
	// 幂等：再次执行不报错、不改动。
	if err := store.runMigrationOnce("drop_smb_webdav_config_columns", store.dropSMBWebDAVConfigColumns); err != nil {
		t.Fatalf("re-run migration: %v", err)
	}
	var downloadDir string
	if err := store.db.Get(&downloadDir, `SELECT download_dir FROM app_config WHERE id = 1`); err != nil {
		t.Fatalf("config row unreadable after migration: %v", err)
	}
}

// TestAutomaticRetryIndexesAndRetryBackoff 验证新增索引存在，且失败推文的指数退避
// 由 Go 计算后以驱动时间格式写入（不再与 SQL datetime() 的文本格式混用）。
func TestAutomaticRetryIndexesAndRetryBackoff(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	for _, index := range []string{"idx_failed_tweets_next_retry_at", "idx_failed_media_created_at", "idx_unavailable_media_updated_at"} {
		var count int
		if err := store.db.Get(&count, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, index); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("%s exists = %d, want 1", index, count)
		}
	}
	cases := []struct {
		retryCount int
		want       time.Duration
	}{
		{0, 10 * time.Minute},
		{1, 20 * time.Minute},
		{2, 40 * time.Minute},
		{8, 24 * time.Hour},
		{99, 24 * time.Hour},
		{-3, 10 * time.Minute},
	}
	for _, tc := range cases {
		if got := failedTweetRetryBackoff(tc.retryCount); got != tc.want {
			t.Fatalf("failedTweetRetryBackoff(%d) = %v, want %v", tc.retryCount, got, tc.want)
		}
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", t.TempDir(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	failed, err := store.CreateFailedTweet(ctx, FailedTweet{JobID: job.ID, EntityID: entity.ID, TweetID: "1", Payload: "{}", Error: "boom"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TouchFailedTweet(ctx, failed.ID, "boom again"); err != nil {
		t.Fatal(err)
	}
	// 格式统一：created_at 与 next_retry_at 必须使用同一种文本布局。启用
	// _texttotime 后，驱动把 DATETIME 扫描成 time.Time，再 CAST 到 TEXT 时统一
	// 输出 RFC3339Nano；不能混入 SQL datetime() 写出的"无时区"格式。
	var createdAtText, nextRetryAtText string
	if err := store.db.QueryRow(`SELECT CAST(created_at AS TEXT), CAST(next_retry_at AS TEXT) FROM failed_tweets WHERE id = ?`, failed.ID).
		Scan(&createdAtText, &nextRetryAtText); err != nil {
		t.Fatal(err)
	}
	const driverLayout = time.RFC3339Nano
	createdAtParsed, err := time.Parse(driverLayout, createdAtText)
	if err != nil {
		t.Fatalf("created_at %q does not use the driver time layout: %v", createdAtText, err)
	}
	nextRetryParsed, err := time.Parse(driverLayout, nextRetryAtText)
	if err != nil {
		t.Fatalf("next_retry_at %q does not use the driver time layout (mixed formats): %v", nextRetryAtText, err)
	}
	if delta := nextRetryParsed.Sub(createdAtParsed); delta < 9*time.Minute || delta > 11*time.Minute {
		t.Fatalf("next_retry_at - created_at = %v, want ~10m", delta)
	}
	stored := FailedTweet{}
	if err := store.db.GetContext(ctx, &stored, `SELECT * FROM failed_tweets WHERE id = ?`, failed.ID); err != nil {
		t.Fatal(err)
	}
	if stored.RetryCount != 1 || stored.NextRetryAt == nil {
		t.Fatalf("retry state = %+v, want retryCount=1 with nextRetryAt", stored)
	}
	if delta := time.Until(*stored.NextRetryAt); delta < 9*time.Minute || delta > 11*time.Minute {
		t.Fatalf("first backoff = %v, want ~10m", delta)
	}
}

// TestCreateDownloadDeduplicatesMediaURLJobs 验证 tweet_id 为空的直接媒体 URL 任务
// 按 media_url 去重：同一 URL 多次记录只保留一行（更新为最新 file_path），不产生重复行。
func TestCreateDownloadDeduplicatesMediaURLJobs(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindMediaURL, "https://video.twimg.com/x.mp4", "media")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	url := "https://video.twimg.com/ext_tw_video/123/pu/vid/1280x720/abc.mp4"
	for i := 0; i < 3; i++ {
		if _, err := store.CreateDownload(ctx, DownloadRecord{
			JobID:    job.ID,
			TweetID:  "",
			MediaURL: url,
			FilePath: fmt.Sprintf("/tmp/abc-%d.mp4", i),
			Bytes:    100,
		}); err != nil {
			t.Fatalf("create download %d: %v", i, err)
		}
	}
	items, err := store.ListDownloads(ctx, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("download count = %d, want 1 (media_url jobs dedup by media_url)", len(items))
	}
	if items[0].FilePath != "/tmp/abc-2.mp4" {
		t.Fatalf("file_path = %q, want last write /tmp/abc-2.mp4", items[0].FilePath)
	}
}

// TestListLibraryDownloadsAttributesUsersByExactPrefix 验证用户归属按路径前缀精确
// 匹配（不区分大小写）：目录名中的 `_` 不再被当作 LIKE 通配符导致误归属。
func TestListLibraryDownloadsAttributesUsersByExactPrefix(t *testing.T) {
	root := t.TempDir()
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root, StorageType: config.StorageLocal}); err != nil {
		t.Fatalf("save config: %v", err)
	}
	if _, err := store.db.Exec(`INSERT INTO users (id, screen_name, name, updated_at) VALUES ('u1', 'john_smith', 'John Smith', ?)`, time.Now().UTC()); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	// EnsureUserEntity 会把 parent_dir 规范化为绝对路径（与 manager 的调用方式一致）。
	if _, err := store.EnsureUserEntity(ctx, "u1", filepath.Join(root, "users"), "john_smith"); err != nil {
		t.Fatalf("seed entity: %v", err)
	}

	job, err := store.CreateJob(ctx, JobKindMediaURL, "one", "one")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	// 直接落盘两个文件：一个在实体目录内，一个在名字相近（含 X）但无实体的目录内。
	inside := filepath.Join(root, "users", "john_smith", "a.mp4")
	confusable := filepath.Join(root, "users", "johnXsmith", "b.mp4")
	for _, dir := range []string{filepath.Dir(inside), filepath.Dir(confusable)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	for _, item := range []struct{ url, path string }{
		{"https://video.twimg.com/a.mp4", inside},
		{"https://video.twimg.com/b.mp4", confusable},
	} {
		if _, err := store.CreateDownload(ctx, DownloadRecord{
			JobID: job.ID, MediaURL: item.url, FilePath: item.path, Bytes: 1,
		}); err != nil {
			t.Fatalf("create download %s: %v", item.path, err)
		}
	}

	items, err := store.ListLibraryDownloads(ctx, 100)
	if err != nil {
		t.Fatalf("list library: %v", err)
	}
	byPath := map[string]DownloadRecord{}
	for _, item := range items {
		byPath[item.FilePath] = item
	}
	if got := byPath[inside]; got.UserScreenName != "john_smith" || got.UserName != "John Smith" {
		t.Fatalf("inside record user = %q/%q, want john_smith/John Smith", got.UserScreenName, got.UserName)
	}
	if got := byPath[confusable]; got.UserScreenName != "" || got.UserName != "" {
		t.Fatalf("confusable record user = %q/%q, want empty (old LIKE matched `_` as wildcard)", got.UserScreenName, got.UserName)
	}
}

// TestBackfillDownloadsMediaKeyFillsHistoricalRows 验证升级后的历史 downloads 记录会被
// 补上媒体身份键：旧记录没有 media_key，只有回填后才能参与"同一媒体只下载一次"的复用判定。
func TestBackfillDownloadsMediaKeyFillsHistoricalRows(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindMediaURL, "one", "one")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	// 直接写入 media_key 为空的历史记录，模拟升级前遗留的数据。
	rows := []struct {
		tweetID  string
		mediaURL string
		want     string
	}{
		{"tweet-1", "https://video.twimg.com/ext_tw_video/123/pu/vid/1280x720/abc.mp4?tag=12", "https://video.twimg.com/ext_tw_video/123"},
		{"tweet-2", "https://pbs.twimg.com/media/abc.jpg", "https://pbs.twimg.com/media/abc?format=jpg"},
		{"", "https://pbs.twimg.com/media/xyz?format=png", "https://pbs.twimg.com/media/xyz?format=png"},
	}
	for _, row := range rows {
		if _, err := store.db.Exec(`INSERT INTO downloads (job_id, tweet_id, media_url, media_key, file_path, bytes, created_at) VALUES (?, ?, ?, '', ?, ?, ?)`,
			job.ID, row.tweetID, row.mediaURL, "/tmp/"+row.tweetID+".bin", 100, time.Now().UTC()); err != nil {
			t.Fatalf("insert download %q: %v", row.mediaURL, err)
		}
	}

	if err := store.backfillDownloadsMediaKey(store.db); err != nil {
		t.Fatalf("backfill media key: %v", err)
	}
	items, err := store.ListDownloads(ctx, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != len(rows) {
		t.Fatalf("download count = %d, want %d", len(items), len(rows))
	}
	byTweet := map[string]DownloadRecord{}
	for _, item := range items {
		byTweet[item.TweetID] = item
	}
	for _, row := range rows {
		if got := byTweet[row.tweetID].MediaKey; got != row.want {
			t.Fatalf("media_key for tweet %q = %q, want %q", row.tweetID, got, row.want)
		}
	}

	// 幂等：再次执行不会产生新的变更（没有待回填的行）。
	var pending int
	if err := store.db.Get(&pending, `SELECT COUNT(*) FROM downloads WHERE media_key = ''`); err != nil {
		t.Fatalf("count pending: %v", err)
	}
	if pending != 0 {
		t.Fatalf("pending media_key rows = %d, want 0", pending)
	}
	var applied int
	if err := store.db.Get(&applied, `SELECT COUNT(*) FROM schema_migrations WHERE name = 'backfill_downloads_media_key'`); err != nil {
		t.Fatalf("check migration record: %v", err)
	}
	if applied != 1 {
		t.Fatalf("migration recorded %d times, want 1", applied)
	}
}

func TestUpgradeRekeysExistingDownloadFormats(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindList, "list", "list")
	if err != nil {
		t.Fatal(err)
	}
	for _, rawURL := range []string{
		"https://pbs.twimg.com/media/shared.jpg",
		"https://pbs.twimg.com/media/shared?format=png",
	} {
		if _, err := store.CreateDownload(ctx, DownloadRecord{
			JobID: job.ID, TweetID: rawURL, MediaURL: rawURL, FilePath: "/archive/shared",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`UPDATE downloads SET media_key = 'https://pbs.twimg.com/media/shared'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM schema_migrations WHERE name = 'rekey_downloads_media_formats'`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	items, err := store.ListDownloads(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].MediaKey == items[1].MediaKey {
		t.Fatalf("upgraded identities must distinguish formats: %+v", items)
	}
}

// TestUpgradeRekeysVideoVariantsToMediaID 验证升级前写入的视频 media_key（含清晰度与
// 文件名）会被重算为媒体 ID 键：否则旧库里已下载的视频遇到另一个变体 URL 时查不到副本，
// 会被再下载一份。
func TestUpgradeRekeysVideoVariantsToMediaID(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindList, "list", "list")
	if err != nil {
		t.Fatal(err)
	}
	const mediaURL = "https://video.twimg.com/ext_tw_video/123/pu/vid/avc1/1280x720/abc.mp4"
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID: job.ID, TweetID: "tweet-1", MediaURL: mediaURL, FilePath: "/archive/abc.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	// 模拟旧版本按完整 URL 计算的键，并让本次新增的迁移看起来尚未执行。
	if _, err := store.db.Exec(`UPDATE downloads SET media_key = 'https://video.twimg.com/ext_tw_video/123/pu/vid/avc1/1280x720/abc?format=mp4'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM schema_migrations WHERE name = 'rekey_downloads_video_media_id'`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	copies, err := store.FindDownloadsByMediaKey(ctx, "https://video.twimg.com/ext_tw_video/123", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 1 || copies[0].TweetID != "tweet-1" {
		t.Fatalf("copies by media id = %+v, want the upgraded tweet-1 record", copies)
	}
}

// schemaColumnsForVersion 记录每个 schemaVersion 对应的表/列集合。给表加列或新增表而
// 不递增 schemaVersion 时，回滚到旧二进制会通过版本闸门，随后在 SELECT * 上报
// "missing destination name"：本测试让这种遗漏在 CI 里直接失败。结构变更时：递增
// schemaVersion，并在这里登记新版本的完整列集合。
var schemaColumnsForVersion = map[int]string{
	7: "app_account(id,password_hash,session_key,username);" +
		"app_config(additional_cookies,auth_token,auto_follow_protected,auto_retry_failed,csrf_token,download_dir,file_naming_mode,id,include_nested_tweet_media,incremental_archive,max_concurrency,max_filename_length,proxy_url,storage_type,updated_at);" +
		"archive_media(id,media_type,payload,source_url);" +
		"archive_schedules(claim_version,created_at,enabled,id,interval_minutes,items_json,last_job_ids,last_run_at,name,next_run_at,updated_at);" +
		"asset_migration_progress(failed,job_id,last_id,max_id,processed,total);" +
		"assets(content_hash,content_type,created_at,id,kind,object_key,policy_version,size,target_id,target_version);" +
		"dashboard_counters(active,completed,failed,failed_tweet_count,id,total);" +
		"download_assets(asset_id,download_id,kind);download_roots(last_seen_at,path);" +
		"downloads(bytes,content_hash,created_at,file_path,id,job_id,media_key,media_url,preview_url,tweet_id);" +
		"failed_media(created_at,error,id,job_id,media_url);failed_tweets(created_at,entity_id,error,id,job_id,next_retry_at,payload,retry_count,tweet_id,updated_at);" +
		"job_storage(job_id,policy_version);jobs(archive_mode,backfill,created_at,error,id,input,kind,message,progress,status,title,updated_at);" +
		"list_entities(id,list_id,name,parent_dir,updated_at);media_assets(asset_id,error,job_id,kind,media_key,status,updated_at);" +
		"media_context(media_key,payload,position,tweet_id);schema_migrations(applied_at,name);storage_versions(created_at,document,version);" +
		"tweet_jobs(body_status,job_id,media_error,media_status,tweet_id);tweet_media(media_id,position,tweet_id);tweet_relations(related_id,relation,tweet_id);" +
		"tweet_sync(count,cursor,error,head_id,last_id,status,updated_at,user_id);tweets(archived_at,author_id,author_name,body,id,payload,published_at,screen_name,updated_at);" +
		"twitter_lists(id,name,owner_user_id,updated_at);unavailable_media(created_at,error,media_url,tweet_id,updated_at);" +
		"user_entities(id,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id);user_links(id,list_entity_id,name,updated_at,user_id);" +
		"users(friends_count,id,media_count,name,protected,screen_name,updated_at)",
	6: "app_account(id,password_hash,session_key,username);" +
		"app_config(additional_cookies,auth_token,auto_follow_protected,auto_retry_failed,csrf_token,download_dir,file_naming_mode,id,include_nested_tweet_media,incremental_archive,max_concurrency,max_filename_length,proxy_url,storage_type,updated_at);" +
		"archive_schedules(claim_version,created_at,enabled,id,interval_minutes,items_json,last_job_ids,last_run_at,name,next_run_at,updated_at);" +
		"dashboard_counters(active,completed,failed,failed_tweet_count,id,total);" +
		"download_roots(last_seen_at,path);" +
		"downloads(bytes,content_hash,created_at,file_path,id,job_id,media_key,media_url,preview_url,tweet_id);" +
		"failed_media(created_at,error,id,job_id,media_url);" +
		"failed_tweets(created_at,entity_id,error,id,job_id,next_retry_at,payload,retry_count,tweet_id,updated_at);" +
		"jobs(created_at,error,id,input,kind,message,progress,status,title,updated_at);" +
		"list_entities(id,list_id,name,parent_dir,updated_at);" +
		"schema_migrations(applied_at,name);" +
		"twitter_lists(id,name,owner_user_id,updated_at);" +
		"unavailable_media(created_at,error,media_url,tweet_id,updated_at);" +
		"user_entities(id,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id);" +
		"user_links(id,list_entity_id,name,updated_at,user_id);" +
		"users(friends_count,id,media_count,name,protected,screen_name,updated_at)",
	// v5：archive_schedules.claim_version、download_roots.last_seen_at；
	// 删除只写不读的 user_previous_names（表与触发器）。
	5: "app_config(additional_cookies,auth_token,auto_follow_protected,auto_retry_failed,csrf_token,download_dir,file_naming_mode,id,include_nested_tweet_media,incremental_archive,max_concurrency,max_filename_length,proxy_url,storage_type,updated_at);" +
		"archive_schedules(claim_version,created_at,enabled,id,interval_minutes,items_json,last_job_ids,last_run_at,name,next_run_at,updated_at);" +
		"dashboard_counters(active,completed,failed,failed_tweet_count,id,total);" +
		"download_roots(last_seen_at,path);" +
		"downloads(bytes,content_hash,created_at,file_path,id,job_id,media_key,media_url,preview_url,tweet_id);" +
		"failed_media(created_at,error,id,job_id,media_url);" +
		"failed_tweets(created_at,entity_id,error,id,job_id,next_retry_at,payload,retry_count,tweet_id,updated_at);" +
		"jobs(created_at,error,id,input,kind,message,progress,status,title,updated_at);" +
		"list_entities(id,list_id,name,parent_dir,updated_at);" +
		"schema_migrations(applied_at,name);" +
		"twitter_lists(id,name,owner_user_id,updated_at);" +
		"unavailable_media(created_at,error,media_url,tweet_id,updated_at);" +
		"user_entities(id,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id);" +
		"user_links(id,list_entity_id,name,updated_at,user_id);" +
		"users(friends_count,id,media_count,name,protected,screen_name,updated_at)",
	4: "app_config(additional_cookies,auth_token,auto_follow_protected,auto_retry_failed,csrf_token,download_dir,file_naming_mode,id,include_nested_tweet_media,incremental_archive,max_concurrency,max_filename_length,proxy_url,storage_type,updated_at);" +
		"archive_schedules(created_at,enabled,id,interval_minutes,items_json,last_job_ids,last_run_at,name,next_run_at,updated_at);" +
		"dashboard_counters(active,completed,failed,failed_tweet_count,id,total);" +
		"download_roots(path);" +
		"downloads(bytes,content_hash,created_at,file_path,id,job_id,media_key,media_url,preview_url,tweet_id);" +
		"failed_media(created_at,error,id,job_id,media_url);" +
		"failed_tweets(created_at,entity_id,error,id,job_id,next_retry_at,payload,retry_count,tweet_id,updated_at);" +
		"jobs(created_at,error,id,input,kind,message,progress,status,title,updated_at);" +
		"list_entities(id,list_id,name,parent_dir,updated_at);" +
		"schema_migrations(applied_at,name);" +
		"twitter_lists(id,name,owner_user_id,updated_at);" +
		"unavailable_media(created_at,error,media_url,tweet_id,updated_at);" +
		"user_entities(id,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id);" +
		"user_links(id,list_entity_id,name,updated_at,user_id);" +
		"user_previous_names(id,name,recorded_at,screen_name,user_id);" +
		"users(friends_count,id,media_count,name,protected,screen_name,updated_at)",
	// v2（v0.8.3 起）：downloads 新增 content_hash。
	2: "app_config(additional_cookies,auth_token,auto_follow_protected,auto_retry_failed,csrf_token,download_dir,file_naming_mode,id,include_nested_tweet_media,incremental_archive,max_concurrency,max_filename_length,proxy_url,storage_type,updated_at);" +
		"archive_schedules(created_at,enabled,id,interval_minutes,items_json,last_job_ids,last_run_at,name,next_run_at,updated_at);" +
		"dashboard_counters(active,completed,failed,failed_tweet_count,id,total);" +
		"downloads(bytes,content_hash,created_at,file_path,id,job_id,media_key,media_url,preview_url,tweet_id);" +
		"failed_media(created_at,error,id,job_id,media_url);" +
		"failed_tweets(created_at,entity_id,error,id,job_id,payload,tweet_id,updated_at);" +
		"jobs(created_at,error,id,input,kind,message,progress,status,title,updated_at);" +
		"list_entities(id,list_id,name,parent_dir,updated_at);" +
		"schema_migrations(applied_at,name);" +
		"twitter_lists(id,name,owner_user_id,updated_at);" +
		"unavailable_media(created_at,error,media_url,tweet_id,updated_at);" +
		"user_entities(id,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id);" +
		"user_links(id,list_entity_id,name,updated_at,user_id);" +
		"user_previous_names(id,name,recorded_at,screen_name,user_id);" +
		"users(friends_count,id,media_count,name,protected,screen_name,updated_at)",
	// v3：failed_tweets 新增 retry_count、next_retry_at（P1-8 指数退避重试）。
	3: "app_config(additional_cookies,auth_token,auto_follow_protected,auto_retry_failed,csrf_token,download_dir,file_naming_mode,id,include_nested_tweet_media,incremental_archive,max_concurrency,max_filename_length,proxy_url,storage_type,updated_at);" +
		"archive_schedules(created_at,enabled,id,interval_minutes,items_json,last_job_ids,last_run_at,name,next_run_at,updated_at);" +
		"dashboard_counters(active,completed,failed,failed_tweet_count,id,total);" +
		"downloads(bytes,content_hash,created_at,file_path,id,job_id,media_key,media_url,preview_url,tweet_id);" +
		"failed_media(created_at,error,id,job_id,media_url);" +
		"failed_tweets(created_at,entity_id,error,id,job_id,next_retry_at,payload,retry_count,tweet_id,updated_at);" +
		"jobs(created_at,error,id,input,kind,message,progress,status,title,updated_at);" +
		"list_entities(id,list_id,name,parent_dir,updated_at);" +
		"schema_migrations(applied_at,name);" +
		"twitter_lists(id,name,owner_user_id,updated_at);" +
		"unavailable_media(created_at,error,media_url,tweet_id,updated_at);" +
		"user_entities(id,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id);" +
		"user_links(id,list_entity_id,name,updated_at,user_id);" +
		"user_previous_names(id,name,recorded_at,screen_name,user_id);" +
		"users(friends_count,id,media_count,name,protected,screen_name,updated_at)",
}

// v8 在 v7 基础上：jobs 增加 enqueued_at / available_at / source，新增 job_checkpoints。
// 直接从 v7 派生，避免手工复制整段列集合时漏改某个未受影响的表。
func init() {
	v8 := strings.Replace(schemaColumnsForVersion[7],
		"jobs(archive_mode,backfill,created_at,error,id,input,kind,message,progress,status,title,updated_at)",
		"jobs(archive_mode,available_at,available_ns,backfill,created_at,enqueue_ns,enqueued_at,error,id,input,kind,message,progress,source,status,title,updated_at)", 1)
	v8 = strings.Replace(v8, "job_storage(", "job_checkpoints(job_id,payload,updated_at);job_storage(", 1)
	schemaColumnsForVersion[8] = v8

	// v9 在 v8 基础上：jobs 增加 deferred_seconds、user_entities 增加
	// last_full_scan_at，新增 media_sync（媒体时间线逐页游标）。
	v9 := strings.Replace(v8,
		"jobs(archive_mode,available_at,available_ns,backfill,created_at,enqueue_ns,enqueued_at,error,id,input,kind,message,progress,source,status,title,updated_at)",
		"jobs(archive_mode,available_at,available_ns,backfill,created_at,deferred_seconds,enqueue_ns,enqueued_at,error,id,input,kind,message,progress,source,status,title,updated_at)", 1)
	v9 = strings.Replace(v9,
		"user_entities(id,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id)",
		"user_entities(id,last_full_scan_at,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id)", 1)
	v9 = strings.Replace(v9,
		"media_context(media_key,payload,position,tweet_id);",
		"media_context(media_key,payload,position,tweet_id);media_sync(count,cursor,error,last_seen_tweet_id,status,stop_id,updated_at,user_id);", 1)
	schemaColumnsForVersion[9] = v9

	// v10 在 v9 基础上新增 twscrape 风格账号池的三张表。
	v10 := v9 + ";x_account_locks(account_id,queue,reason,until);" +
		"x_account_stats(account_id,day,queue,requests);" +
		"x_accounts(active,auth_token,created_at,ct0,error_msg,extra_cookies,id,is_primary,last_used,proxy,screen_name,source,updated_at,user_agent,verified_at)"
	schemaColumnsForVersion[10] = v10

	// v11 在 v10 基础上给 jobs 增加 batch_size（定时全文归档每轮用户上限）。
	v11 := strings.Replace(v10,
		"jobs(archive_mode,available_at,available_ns,backfill,created_at,",
		"jobs(archive_mode,available_at,available_ns,backfill,batch_size,created_at,", 1)
	schemaColumnsForVersion[11] = v11

	// v12 在 v11 基础上：users 增加 avatar_url（归档库按用户浏览时显示头像）。
	v12 := strings.Replace(v11,
		"users(friends_count,id,media_count,name,protected,screen_name,updated_at)",
		"users(avatar_url,friends_count,id,media_count,name,protected,screen_name,updated_at)", 1)
	schemaColumnsForVersion[12] = v12
	schemaColumnsForVersion[13] = strings.Replace(v12, ";archive_media(", ";app_sessions(created_at,expires_at,last_seen_at,token_hash);archive_media(", 1)

	// v14 在 v13 基础上新增 job_checkpoint_tasks：检查点的任务快照与逐用户进度分表，
	// 避免每完成一个用户就重写整张任务表。
	schemaColumnsForVersion[14] = strings.Replace(schemaColumnsForVersion[13],
		";job_checkpoints(", ";job_checkpoint_tasks(job_id,payload,updated_at);job_checkpoints(", 1)

	// v15 新增 FTS5、互动指标与星标、过滤规则、Cron 定时、个人 API Token、Webhook、标签/合集与头像缓存。
	v15 := "api_tokens(created_at,expires_at,id,last_used_at,name,scopes,token_hash,token_prefix);" +
		"app_account(id,password_hash,session_key,username);" +
		"app_config(additional_cookies,archive_filter_json,auth_token,auto_follow_protected,auto_retry_failed,csrf_token,download_dir,file_naming_mode,id,include_nested_tweet_media,incremental_archive,max_concurrency,max_filename_length,offline_thumbnails,proxy_url,storage_type,updated_at,write_metadata_sidecar);" +
		"app_sessions(created_at,expires_at,last_seen_at,token_hash);" +
		"archive_media(id,media_type,payload,source_url);" +
		"archive_schedules(claim_version,created_at,cron_expr,enabled,id,interval_minutes,items_json,last_job_ids,last_run_at,name,next_run_at,timezone,updated_at);" +
		"asset_migration_progress(failed,job_id,last_id,max_id,processed,total);" +
		"assets(content_hash,content_type,created_at,id,kind,object_key,policy_version,size,target_id,target_version);" +
		"avatar_cache(content_type,file_path,screen_name,source_url,updated_at,user_id);" +
		"collection_items(collection_id,created_at,item_id,item_type);" +
		"collections(created_at,description,id,name,updated_at);" +
		"dashboard_counters(active,completed,failed,failed_tweet_count,id,total);" +
		"download_assets(asset_id,download_id,kind);" +
		"download_roots(last_seen_at,path);" +
		"download_tags(created_at,download_id,tag_id);" +
		"downloads(bytes,content_hash,created_at,file_path,id,job_id,media_key,media_url,preview_url,starred,tweet_id);" +
		"failed_media(created_at,error,id,job_id,media_url);" +
		"failed_tweets(created_at,entity_id,error,id,job_id,next_retry_at,payload,retry_count,tweet_id,updated_at);" +
		"job_checkpoint_tasks(job_id,payload,updated_at);" +
		"job_checkpoints(job_id,payload,updated_at);" +
		"job_storage(job_id,policy_version);" +
		"jobs(archive_mode,available_at,available_ns,backfill,batch_size,created_at,deferred_seconds,enqueue_ns,enqueued_at,error,filter_json,id,input,kind,message,progress,source,status,title,updated_at);" +
		"list_entities(id,list_id,name,parent_dir,updated_at);" +
		"media_assets(asset_id,error,job_id,kind,media_key,status,updated_at);" +
		"media_context(media_key,payload,position,tweet_id);" +
		"media_sync(count,cursor,error,last_seen_tweet_id,status,stop_id,updated_at,user_id);" +
		"schema_migrations(applied_at,name);" +
		"storage_versions(created_at,document,version);" +
		"tags(color,created_at,id,name);" +
		"tweet_jobs(body_status,job_id,media_error,media_status,tweet_id);" +
		"tweet_media(media_id,position,tweet_id);" +
		"tweet_relations(related_id,relation,tweet_id);" +
		"tweet_sync(count,cursor,error,head_id,last_id,status,updated_at,user_id);" +
		"tweet_tags(created_at,tag_id,tweet_id);" +
		"tweets(alt_texts,archived_at,author_id,author_name,body,bookmark_count,conversation_id,id,like_count,payload,published_at,reply_count,retweet_count,screen_name,starred,updated_at,view_count);" +
		"tweets_fts(alt_texts,author_name,body,screen_name,tweet_id);" +
		"tweets_fts_config(k,v);" +
		"tweets_fts_content(c0,c1,c2,c3,c4,id);" +
		"tweets_fts_data(block,id);" +
		"tweets_fts_docsize(id,sz);" +
		"tweets_fts_idx(pgno,segid,term);" +
		"twitter_lists(id,name,owner_user_id,updated_at);" +
		"unavailable_media(created_at,error,media_url,tweet_id,updated_at);" +
		"user_entities(id,last_full_scan_at,last_seen_tweet_id,latest_release_time,media_count,name,parent_dir,updated_at,user_id);" +
		"user_links(id,list_entity_id,name,updated_at,user_id);" +
		"users(avatar_url,friends_count,id,media_count,name,protected,screen_name,updated_at);" +
		"webhooks(created_at,enabled,events_json,id,kind,last_error,last_sent_at,last_status,name,secret,updated_at,url);" +
		"x_account_locks(account_id,queue,reason,until);" +
		"x_account_stats(account_id,day,queue,requests);" +
		"x_accounts(active,auth_token,created_at,ct0,error_msg,extra_cookies,id,is_primary,last_used,proxy,screen_name,source,updated_at,user_agent,verified_at)"
	schemaColumnsForVersion[15] = v15

	// v16 在 v15 基础上新增媒体库去重的扫描、候选、分组、成员与哈希缓存表。
	schemaColumnsForVersion[16] = strings.Replace(v15,
		"media_context(media_key,payload,position,tweet_id);",
		"media_context(media_key,payload,position,tweet_id);"+
			"media_dedup_candidates(hash,job_id,mod_ns,path,size);"+
			"media_dedup_files(aliases,asset_refs,download_refs,group_id,id,mod_ns,path,sample_download_id,sample_tweet_id,sample_username,size,spellings,status);"+
			"media_dedup_groups(created_at,error,file_count,freed_bytes,hash,id,job_id,keep_path,kind,reclaimable_bytes,size,status);"+
			"media_dedup_scans(candidates,duplicate_files,error,files,finished_at,freed_bytes,groups,job_id,phase,reclaimable_bytes,roots,started_at,status);"+
			"media_file_hashes(checked_at,hash,mod_ns,path,size);", 1)
	schemaColumnsForVersion[17] = strings.NewReplacer(
		"progress,source,status,title,", "progress,source,sqlite_busy_seconds,status,target_status,title,",
		";tags(", ";suspended_targets(screen_name,user_id);tags(",
	).Replace(schemaColumnsForVersion[16])
	schemaColumnsForVersion[18] = strings.Replace(schemaColumnsForVersion[17], "media_dedup_groups(created_at,", "media_dedup_groups(cleanup_job_id,created_at,", 1)
	// v19 新增逐用户归档运行记录与首次归档记录。
	schemaColumnsForVersion[19] = strings.Replace(schemaColumnsForVersion[18], ";asset_migration_progress(",
		";archive_user_firsts(completed_at,existing,job_id,media,pipeline,tweets,user_id)"+
			";archive_user_runs(error,existing,failed,finished_at,id,incremental,job_id,media,name,pipeline,prior,screen_name,started_at,status,tweets,user_id)"+
			";asset_migration_progress(", 1)
	// v20 新增 tweets.is_root。
	schemaColumnsForVersion[20] = strings.Replace(schemaColumnsForVersion[19], "conversation_id,id,like_count,", "conversation_id,id,is_root,like_count,", 1)
	// v21 新增代理列表 proxies 与 x_accounts.proxy_id。
	schemaColumnsForVersion[21] = strings.NewReplacer(
		"x_accounts(active,auth_token,created_at,ct0,error_msg,extra_cookies,id,is_primary,last_used,proxy,screen_name,source,updated_at,user_agent,verified_at)",
		"x_accounts(active,auth_token,created_at,ct0,error_msg,extra_cookies,id,is_primary,last_used,proxy,proxy_id,screen_name,source,updated_at,user_agent,verified_at)",
		"media_sync(count,cursor,error,last_seen_tweet_id,status,stop_id,updated_at,user_id);",
		"media_sync(count,cursor,error,last_seen_tweet_id,status,stop_id,updated_at,user_id);"+
			"proxies(api,created_at,enabled,id,is_default,media,name,period_start,reset_day,traffic_limit_bytes,updated_at,url,used_bytes);",
	).Replace(schemaColumnsForVersion[20])
	// v22 新增定时归档计划的执行记录、任务明细与独立保留的累计统计。
	schemaColumnsForVersion[22] = strings.Replace(schemaColumnsForVersion[21],
		"archive_media(id,media_type,payload,source_url);",
		"archive_media(id,media_type,payload,source_url);"+
			"archive_schedule_run_jobs(archive_mode,created_at,error,finished_at,id,input,job_id,kind,media,message,position,run_id,schedule_id,status,title,tweets,updated_at);"+
			"archive_schedule_runs(canceled_jobs,error,failed_jobs,finished_at,id,job_count,media,message,running_jobs,schedule_id,schedule_name,started_at,status,success_jobs,trigger_source,tweets,updated_at);"+
			"archive_schedule_stats(canceled_jobs,canceled_runs,failed_jobs,failed_runs,jobs,last_finished_at,last_run_at,media,runs,schedule_id,success_jobs,success_runs,tweets,updated_at);", 1)
	// v23 新增任务检索 FTS5 虚拟表及其影子表。
	schemaColumnsForVersion[23] = strings.Replace(schemaColumnsForVersion[22], ";list_entities(",
		";jobs_fts(search_text);jobs_fts_config(k,v);jobs_fts_data(block,id);jobs_fts_docsize(id,origin,sz);jobs_fts_idx(pgno,segid,term);list_entities(", 1)
	schemaColumnsForVersion[24] = strings.Replace(schemaColumnsForVersion[23], "filter_json,id,input,kind,", "filter_json,history_cleared,id,input,kind,", 1)
	schemaColumnsForVersion[25] = strings.NewReplacer(
		"x_account_locks(", "x_account_daily_limits(http_429,id,user_tweets);x_account_locks(",
		"x_account_stats(account_id,day,queue,requests)", "x_account_stats(account_id,attempts,day,queue,rate_limited,requests)",
		"x_accounts(active,auth_token,created_at,ct0,error_msg", "x_accounts(active,auth_token,created_at,ct0,daily_429_limit,daily_user_tweets_limit,error_msg",
	).Replace(schemaColumnsForVersion[24])
	schemaColumnsForVersion[26] = strings.Replace(schemaColumnsForVersion[25], ";list_entities(", ";library_hidden_files(file_path);list_entities(", 1)
	schemaColumnsForVersion[27] = strings.Replace(schemaColumnsForVersion[26], "dashboard_counters(active,completed,failed,failed_tweet_count,id,total)", "dashboard_counters(active,completed,failed,failed_tweet_count,id,total,with_errors)", 1)
	schemaColumnsForVersion[28] = strings.Replace(schemaColumnsForVersion[27],
		"archive_user_runs(error,existing,failed,finished_at,id,incremental,job_id,media,name,pipeline,prior,screen_name,started_at,status,tweets,user_id)",
		"archive_user_runs(error,existing,failed,finished_at,id,incremental,job_id,media,media_stage,name,phase,pipeline,prior,screen_name,started_at,status,tweet_stage,tweets,user_id)", 1)
}

func TestMigrationFromV16PreservesJobAndCheckpoint(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v16.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindFollowing, "alice", "following")
	if err != nil {
		t.Fatal(err)
	}
	const checkpoint = `{"members":{"cursor":"next"}}`
	if err := store.SaveJobCheckpoint(ctx, job.ID, []byte(checkpoint)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DROP TABLE suspended_targets;
		ALTER TABLE jobs DROP COLUMN sqlite_busy_seconds;
		ALTER TABLE jobs DROP COLUMN target_status;
		UPDATE jobs SET deferred_seconds = 900;
		PRAGMA user_version = 16;`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var version int
	if err := store.db.Get(&version, "PRAGMA user_version"); err != nil || version != schemaVersion {
		t.Fatalf("user_version = %d, %v", version, err)
	}
	got, err := store.GetJob(ctx, job.ID)
	if err != nil || got.DeferredSeconds != 900 || got.SQLiteBusySeconds != 0 || got.TargetStatus != "" {
		t.Fatalf("migrated job = %+v, %v", got, err)
	}
	if data, ok, err := store.LoadJobCheckpoint(ctx, job.ID); err != nil || !ok || string(data) != checkpoint {
		t.Fatalf("checkpoint = %s, %v, %v", data, ok, err)
	}
	if err := store.MarkTargetSuspended(ctx, "42", "bob"); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationFromV17ResetsUnownedCleanupPlans(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v17.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	job, err := store.CreateJob(ctx, JobKind("media_dedup"), "scan", "scan")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`ALTER TABLE media_dedup_groups DROP COLUMN cleanup_job_id;
INSERT INTO media_dedup_groups(job_id,hash,size,kind,file_count,reclaimable_bytes,status,keep_path,created_at)
VALUES(?, 'hash', 1, 'image', 2, 1, 'planned', 'a.png', CURRENT_TIMESTAMP);
PRAGMA user_version = 17;`, job.ID); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var hasCleanupJobID int
	if err := store.db.Get(&hasCleanupJobID, `SELECT COUNT(*) FROM pragma_table_info('media_dedup_groups') WHERE name = 'cleanup_job_id'`); err != nil || hasCleanupJobID != 1 {
		t.Fatalf("cleanup_job_id column missing: %d, %v", hasCleanupJobID, err)
	}
	var group struct {
		Status       string `db:"status"`
		KeepPath     string `db:"keep_path"`
		CleanupJobID int64  `db:"cleanup_job_id"`
	}
	if err := store.db.Get(&group, `SELECT status, keep_path, cleanup_job_id FROM media_dedup_groups WHERE job_id = ?`, job.ID); err != nil {
		t.Fatalf("migrated plan: %v", err)
	}
	if group.Status != "pending" || group.KeepPath != "" || group.CleanupJobID != 0 {
		t.Fatalf("migrated plan: %+v", group)
	}
}

func TestSchemaVersionMatchesTableColumns(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	var tables []string
	if err := store.db.Select(&tables, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`); err != nil {
		t.Fatalf("list tables: %v", err)
	}
	parts := make([]string, 0, len(tables))
	for _, table := range tables {
		var columns []string
		if err := store.db.Select(&columns, `SELECT name FROM pragma_table_info(?) ORDER BY name`, table); err != nil {
			t.Fatalf("columns of %s: %v", table, err)
		}
		parts = append(parts, table+"("+strings.Join(columns, ",")+")")
	}
	got := strings.Join(parts, ";")

	want, ok := schemaColumnsForVersion[schemaVersion]
	if !ok {
		t.Fatalf("schemaVersion %d has no registered column set; add it to schemaColumnsForVersion:\n%s", schemaVersion, got)
	}
	if got != want {
		t.Fatalf("table columns changed without bumping schemaVersion (%d).\nBump schemaVersion and register the new set.\ngot:  %s\nwant: %s", schemaVersion, got, want)
	}
}
