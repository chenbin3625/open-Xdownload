package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

type cleanupTestEnv struct {
	store       *Store
	root        string
	job         Job
	doc         config.StorageDocument
	localTarget config.StorageTarget
	s3Target    config.StorageTarget
	s3Server    *httptest.Server
	deletedKeys []string
	mu          sync.Mutex
}

func newCleanupTestEnv(t *testing.T) *cleanupTestEnv {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "downloads")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := Open(filepath.Join(base, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	env := &cleanupTestEnv{store: store, root: root}
	env.s3Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete || r.Method == http.MethodPost {
			env.mu.Lock()
			env.deletedKeys = append(env.deletedKeys, r.URL.Path)
			env.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(env.s3Server.Close)
	doc := config.DefaultStorage(root)
	doc.Targets = append(doc.Targets, config.StorageTarget{
		ID:        "s3",
		Name:      "S3 Archive",
		Type:      "s3",
		Endpoint:  env.s3Server.URL,
		Region:    "us-east-1",
		Bucket:    "archive",
		AccessKey: "ak",
		SecretKey: "sk",
	})
	saved, err := store.SaveStorageDocument(ctx, doc)
	if err != nil {
		t.Fatalf("save storage: %v", err)
	}
	env.doc = saved
	for _, target := range saved.Targets {
		switch target.ID {
		case "local":
			env.localTarget = target
		case "s3":
			env.s3Target = target
		}
	}
	job, err := store.CreateJob(ctx, JobKindMediaURL, "https://x.test/media", "cleanup-test")
	if err != nil {
		t.Fatal(err)
	}
	env.job = job
	return env
}

func (e *cleanupTestEnv) writeFile(t *testing.T, rel string, size int) string {
	t.Helper()
	path := filepath.Join(e.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (e *cleanupTestEnv) addTweet(t *testing.T, id, screen string, published time.Time) {
	t.Helper()
	err := e.store.ArchiveTweet(context.Background(), e.job.ID, parser.TweetData{
		ID:        id,
		Text:      "tweet " + id,
		Author:    parser.Author{ID: "u-" + screen, ScreenName: screen, Name: strings.ToUpper(screen)},
		CreatedAt: published,
	}, "completed")
	if err != nil {
		t.Fatalf("archive tweet %s: %v", id, err)
	}
}

func (e *cleanupTestEnv) addDownload(t *testing.T, tweetID, mediaURL, filePath string, bytes int64, hash string) DownloadRecord {
	t.Helper()
	record, err := e.store.CreateDownload(context.Background(), DownloadRecord{
		JobID:       e.job.ID,
		TweetID:     tweetID,
		MediaURL:    mediaURL,
		FilePath:    filePath,
		Bytes:       bytes,
		ContentHash: hash,
	})
	if err != nil {
		t.Fatalf("create download: %v", err)
	}
	return record
}

func (e *cleanupTestEnv) setCreatedAt(t *testing.T, id int64, when time.Time) {
	t.Helper()
	if _, err := e.store.db.Exec(`UPDATE downloads SET created_at=? WHERE id=?`, formatSortableTime(when), id); err != nil {
		t.Fatal(err)
	}
}

func (e *cleanupTestEnv) addAsset(t *testing.T, id string, kind config.AssetKind, target config.StorageTarget, key string, size int64) Asset {
	t.Helper()
	asset, err := e.store.CreateAsset(context.Background(), Asset{
		ID:            id,
		Kind:          kind,
		PolicyVersion: e.doc.Version,
		TargetID:      target.ID,
		TargetVersion: target.Version,
		Key:           key,
		ContentHash:   "hash-" + id,
		Size:          size,
		ContentType:   "image/jpeg",
	})
	if err != nil {
		t.Fatalf("create asset %s: %v", id, err)
	}
	return asset
}

func expectValidation(t *testing.T, err error) {
	t.Helper()
	var uf *UserFacingError
	if !errors.As(err, &uf) || uf.Status != http.StatusBadRequest {
		t.Fatalf("error = %v, want 400 validation", err)
	}
}

func TestCleanupEmptyMediaConditionRejected(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	_, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia})
	expectValidation(t, err)
	_, err = env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia})
	expectValidation(t, err)
	// 仅设置星标与删除推文开关不算实质条件。
	_, err = env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, DeleteTweets: true})
	expectValidation(t, err)
}

func TestCleanupMediaFiltersStarredAndTweets(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "t1", "alice", time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "t2", "bob", time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "t3", "alice", time.Date(2024, 2, 10, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "t4", "alice", time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "t5", "alice", time.Date(2024, 1, 12, 0, 0, 0, 0, time.UTC))

	p1 := env.writeFile(t, "a1.jpg", 120)
	p2 := env.writeFile(t, "v2.mp4", 640)
	p3 := env.writeFile(t, "starred.jpg", 80)
	p4a := env.writeFile(t, "t4a.jpg", 90)
	p4b := env.writeFile(t, "t4b.mp4", 1000)
	p5 := env.writeFile(t, "t5.jpg", 70)

	d1 := env.addDownload(t, "t1", "https://x.test/1.jpg", p1, 120, "h1")
	d2 := env.addDownload(t, "t2", "https://x.test/2.mp4", p2, 640, "h2")
	d3 := env.addDownload(t, "t3", "https://x.test/3.jpg", p3, 80, "h3")
	_ = d3
	d4a := env.addDownload(t, "t4", "https://x.test/4a.jpg", p4a, 90, "h4a")
	d4b := env.addDownload(t, "t4", "https://x.test/4b.mp4", p4b, 1000, "h4b")
	_ = env.addDownload(t, "t5", "https://x.test/5.jpg", p5, 70, "h5")
	env.setCreatedAt(t, d1.ID, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, d2.ID, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, d3.ID, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, d4a.ID, time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, d4b.ID, time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC))
	if err := env.store.SetTweetStarred(ctx, "t3", true); err != nil {
		t.Fatal(err)
	}

	// 按发布时间筛选图片，早于 2024-03-01：命中 t1 与星标 t3；t5 命中条件但推文仍有未删媒体？t5 只有一张图也会命中，先限定作者 bob 验证作者筛选。
	preview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode:           CleanupModeMedia,
		Kinds:          []string{"images"},
		DateField:      "published_at",
		BeforeDate:     "2024-03-01",
		ExcludeStarred: boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	// 命中：t1(120), t5(70) 两张图片；t3 为星标被跳过。
	if preview.RecordCount != 2 || preview.ExcludedStarredCount != 1 || preview.FileCount != 2 || preview.ReclaimableBytes != 190 {
		t.Fatalf("preview = %+v, want 2 records, 1 excluded, 190 bytes", preview)
	}
	if preview.ByKind["images"].Count != 2 || len(preview.Samples) != 2 {
		t.Fatalf("preview kind/samples = %+v %+v", preview.ByKind, preview.Samples)
	}

	// 作者筛选 + 发布时间：仅 alice + 早于 2024-03-01 -> t1/t3/t5；t3 星标被跳过。
	preview, err = env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode: CleanupModeMedia, Users: []string{"@alice"}, DateField: "published_at", BeforeDate: "2024-03-20",
	})
	if err != nil {
		t.Fatal(err)
	}
	if preview.RecordCount != 2 || preview.ExcludedStarredCount != 1 {
		t.Fatalf("alice preview = %+v", preview)
	}

	// 类型 + 大小 + 创建时间：视频且 > 500 字节，创建时间早于 2024-07-01 -> d2, d4b。
	preview, err = env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode: CleanupModeMedia, Kinds: []string{"videos"}, MinBytes: int64Ptr(500), DateField: "created_at", BeforeDate: "2024-07-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if preview.RecordCount != 2 || preview.ReclaimableBytes != 1640 || preview.ByKind["videos"].Count != 2 {
		t.Fatalf("video preview = %+v", preview)
	}

	// 开启同时删除推文：删除 t1（仅 d1）、t5（仅一张）、d2（t2 仅一张）；d4a/d4b 中只选 d4b，则 t4 仍保留 d4a。
	// 选中所有图片 -> t1, t3(跳星标), t4a, t5；t4 仍有 d4b 保留。
	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{
		Mode:           CleanupModeMedia,
		Kinds:          []string{"images"},
		DeleteTweets:   true,
		ExcludeStarred: boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedRecords != 3 || res.DeletedTweets != 2 || res.DeletedFiles != 3 || res.ReclaimedBytes != 280 {
		t.Fatalf("execute = %+v, want 3 records, 2 tweets, 3 files, 280 bytes", res)
	}
	for _, path := range []string{p1, p4a, p5} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, err=%v", path, err)
		}
	}
	if _, err := os.Stat(p3); err != nil {
		t.Fatalf("starred file removed: %v", err)
	}
	for _, tweetID := range []string{"t1", "t5"} {
		if _, err := env.store.GetTweet(ctx, tweetID); err == nil {
			t.Fatalf("tweet %s should be deleted", tweetID)
		}
	}
	for _, tweetID := range []string{"t3", "t4", "t2"} {
		if _, err := env.store.GetTweet(ctx, tweetID); err != nil {
			t.Fatalf("tweet %s should remain: %v", tweetID, err)
		}
	}
	if got, err := env.store.GetDownload(ctx, d4b.ID); err != nil || got == nil {
		t.Fatalf("unmatched media d4b should remain: %v %v", got, err)
	}
	_ = d2
}

func boolPtr(v bool) *bool    { return &v }
func int64Ptr(v int64) *int64 { return &v }

func TestCleanupMediaSharedReferenceAndTargets(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "s1", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "s2", "alice", time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "s3", "bob", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))

	shared := env.writeFile(t, "shared.jpg", 150)
	dOld := env.addDownload(t, "s1", "https://x.test/shared-old.jpg", shared, 150, "shared-hash")
	dNew := env.addDownload(t, "s2", "https://x.test/shared-new.jpg", shared, 150, "shared-hash-2")
	env.setCreatedAt(t, dOld.ID, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, dNew.ID, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))

	// 仅清理旧记录：物理文件仍被新记录引用，不得删除。
	preview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode: CleanupModeMedia, BeforeDate: "2024-03-01", DateField: "created_at",
	})
	if err != nil {
		t.Fatal(err)
	}
	if preview.RecordCount != 1 || preview.FileCount != 0 || preview.ReclaimableBytes != 0 {
		t.Fatalf("shared preview = %+v, want record 1 but no reclaimable file", preview)
	}
	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{
		Mode: CleanupModeMedia, BeforeDate: "2024-03-01", DateField: "created_at",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedRecords != 1 || res.DeletedFiles != 0 || res.SkippedFiles != 0 {
		t.Fatalf("shared execute = %+v", res)
	}
	if _, err := os.Stat(shared); err != nil {
		t.Fatalf("shared file deleted: %v", err)
	}
	if got, err := env.store.GetDownload(ctx, dNew.ID); err != nil || got == nil {
		t.Fatalf("new record missing: %v %v", got, err)
	}

	// 本地资产目标：写入主文件 + sidecar + poster。
	assetPath := env.writeFile(t, "videos/v.mp4", 300)
	sidecar := assetPath + ".json"
	poster := assetPath + videoPosterSuffix
	if err := os.WriteFile(sidecar, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poster, []byte("poster"), 0o600); err != nil {
		t.Fatal(err)
	}
	localAsset := env.addAsset(t, "a-local", config.AssetVideo, env.localTarget, "videos/v.mp4", 300)
	env.addTweet(t, "s4", "bob", time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))
	dLocal := env.addDownload(t, "s4", "https://x.test/local-video.mp4", assetPath, 300, "local-hash")
	// 两条记录共享同一资产：删除一条时资产与文件必须保留。
	env.addTweet(t, "s5", "bob", time.Date(2024, 6, 2, 0, 0, 0, 0, time.UTC))
	dLocal2 := env.addDownload(t, "s5", "https://x.test/local-video-2.mp4", assetPath, 300, "local-hash")
	if err := env.store.LinkDownloadAsset(ctx, dLocal.ID, config.AssetVideo, localAsset.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.LinkDownloadAsset(ctx, dLocal2.ID, config.AssetVideo, localAsset.ID); err != nil {
		t.Fatal(err)
	}
	env.setCreatedAt(t, dLocal.ID, time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, dLocal2.ID, time.Date(2024, 6, 2, 0, 0, 0, 0, time.UTC))

	preview, err = env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, TargetIDs: []string{"local"}})
	if err != nil {
		t.Fatal(err)
	}
	if preview.RecordCount != 2 || preview.ByTarget["local"].Count != 1 || preview.ReclaimableBytes != 300 {
		t.Fatalf("local asset preview = %+v", preview)
	}
	res, err = env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, TargetIDs: []string{"local"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedRecords != 2 || res.DeletedFiles != 1 || res.ReclaimedBytes != 300 {
		t.Fatalf("local asset execute = %+v", res)
	}
	for _, path := range []string{assetPath, sidecar, poster} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed: %v", path, err)
		}
	}
	if asset, err := env.store.GetAsset(ctx, localAsset.ID); err == nil {
		t.Fatalf("asset row should be deleted: %+v", asset)
	}

	// S3 目标：mock DeleteObject。
	s3Tweet := "s6"
	env.addTweet(t, s3Tweet, "bob", time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC))
	s3Asset := env.addAsset(t, "a-s3", config.AssetImage, env.s3Target, "s3/pic.jpg", 900)
	dS3 := env.addDownload(t, s3Tweet, "https://x.test/s3.jpg", "asset:"+s3Asset.ID+"/pic.jpg", 900, "s3-hash")
	if err := env.store.LinkDownloadAsset(ctx, dS3.ID, config.AssetImage, s3Asset.ID); err != nil {
		t.Fatal(err)
	}
	preview, err = env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, TargetIDs: []string{"s3"}})
	if err != nil {
		t.Fatal(err)
	}
	if preview.RecordCount != 1 || preview.FileCount != 1 || preview.ReclaimableBytes != 900 || preview.ByTarget["s3"].Bytes != 900 {
		t.Fatalf("s3 preview = %+v", preview)
	}
	if len(preview.Warnings) == 0 {
		t.Fatalf("expected S3 warning, got %+v", preview.Warnings)
	}
	res, err = env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, TargetIDs: []string{"s3"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedRecords != 1 || res.DeletedFiles != 1 || res.ReclaimedBytes != 900 {
		t.Fatalf("s3 execute = %+v", res)
	}
	env.mu.Lock()
	deleted := append([]string(nil), env.deletedKeys...)
	env.mu.Unlock()
	if len(deleted) == 0 {
		t.Fatal("expected S3 DELETE request")
	}
	foundS3Key := false
	for _, key := range deleted {
		if strings.Contains(key, "s3/pic.jpg") {
			foundS3Key = true
		}
	}
	if !foundS3Key {
		t.Fatalf("S3 key not deleted, got %v", deleted)
	}
	if _, err := env.store.GetAsset(ctx, s3Asset.ID); err == nil {
		t.Fatal("s3 asset row should be deleted")
	}
}

func TestCleanupMediaSharedAssetProtectedWhenOneRecordDeleted(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "sa1", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "sa2", "alice", time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))
	assetPath := env.writeFile(t, "shared/video.mp4", 200)
	asset := env.addAsset(t, "shared-asset", config.AssetVideo, env.localTarget, "shared/video.mp4", 200)
	oldDownload := env.addDownload(t, "sa1", "https://x.test/shared-old.mp4", assetPath, 200, "shared-asset-hash-a")
	newDownload := env.addDownload(t, "sa2", "https://x.test/shared-new.mp4", assetPath, 200, "shared-asset-hash-b")
	for _, id := range []int64{oldDownload.ID, newDownload.ID} {
		if err := env.store.LinkDownloadAsset(ctx, id, config.AssetVideo, asset.ID); err != nil {
			t.Fatal(err)
		}
	}
	env.setCreatedAt(t, oldDownload.ID, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, newDownload.ID, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))

	preview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, TargetIDs: []string{"local"}, BeforeDate: "2024-03-01"})
	if err != nil {
		t.Fatal(err)
	}
	if preview.RecordCount != 1 || preview.FileCount != 0 || preview.ReclaimableBytes != 0 {
		t.Fatalf("shared asset preview = %+v", preview)
	}
	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, TargetIDs: []string{"local"}, BeforeDate: "2024-03-01"})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedRecords != 1 || res.DeletedFiles != 0 {
		t.Fatalf("shared asset execute = %+v", res)
	}
	if _, err := os.Stat(assetPath); err != nil {
		t.Fatalf("shared asset file removed: %v", err)
	}
	if _, err := env.store.GetAsset(ctx, asset.ID); err != nil {
		t.Fatalf("shared asset row removed: %v", err)
	}
}

func TestCleanupMediaUnpublishedAuthorFromUserEntity(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := env.store.db.Exec(`INSERT INTO users (id, screen_name, name, avatar_url, updated_at) VALUES ('u1','entityuser','Entity','',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.db.Exec(`INSERT INTO user_entities (user_id, name, parent_dir, updated_at) VALUES ('u1','entityuser',?,?)`, env.root, now); err != nil {
		t.Fatal(err)
	}
	path := env.writeFile(t, "entityuser/pic.jpg", 50)
	env.addDownload(t, "", "https://x.test/entity.jpg", path, 50, "entity-hash")
	preview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, Users: []string{"entityuser"}})
	if err != nil {
		t.Fatal(err)
	}
	if preview.RecordCount != 1 || preview.Samples[0].User != "entityuser" || preview.ReclaimableBytes != 50 {
		t.Fatalf("entity user preview = %+v", preview)
	}
	unknownPreview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeMedia, Users: []string{"unknown"}})
	if err != nil {
		t.Fatal(err)
	}
	if unknownPreview.RecordCount != 0 {
		t.Fatalf("unexpected unknown preview = %+v", unknownPreview)
	}
}

func TestCleanupDuplicatesMergesWithoutDeletingRecords(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "d1", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "d2", "alice", time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC))
	dupA := env.writeFile(t, "dup-a.jpg", 200)
	dupB := env.writeFile(t, "dup-b.jpg", 200)
	dA := env.addDownload(t, "d1", "https://x.test/dup-a.jpg", dupA, 200, "same-hash")
	dB := env.addDownload(t, "d2", "https://x.test/dup-b.jpg", dupB, 200, "same-hash")
	env.setCreatedAt(t, dA.ID, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, dB.ID, time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC))

	// 默认保留最早（dA）。
	preview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates})
	if err != nil {
		t.Fatal(err)
	}
	if preview.DedupedRecords != 1 || preview.FileCount != 1 || preview.ReclaimableBytes != 200 || preview.DuplicateGroups != 1 {
		t.Fatalf("duplicate preview = %+v", preview)
	}
	if _, ok := preview.ByKind["images"]; !ok {
		t.Fatalf("missing byKind images: %+v", preview.ByKind)
	}
	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates})
	if err != nil {
		t.Fatal(err)
	}
	if res.DedupedRecords != 1 || res.DeletedRecords != 0 || res.DeletedFiles != 1 || res.ReclaimedBytes != 200 {
		t.Fatalf("duplicate execute = %+v", res)
	}
	if _, err := os.Stat(dupA); err != nil {
		t.Fatalf("kept file missing: %v", err)
	}
	if _, err := os.Stat(dupB); !os.IsNotExist(err) {
		t.Fatalf("redundant file still exists: %v", err)
	}
	gotA, _ := env.store.GetDownload(ctx, dA.ID)
	gotB, _ := env.store.GetDownload(ctx, dB.ID)
	if gotA == nil || gotB == nil {
		t.Fatalf("download records must be preserved: %+v %+v", gotA, gotB)
	}
	if gotB.FilePath != dupA || gotA.FilePath != dupA {
		t.Fatalf("paths not redirected: A=%q B=%q", gotA.FilePath, gotB.FilePath)
	}

	// 星标优先与 newest 策略：重新构造一对重复文件。
	env.addTweet(t, "d3", "bob", time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "d4", "bob", time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC))
	dupC := env.writeFile(t, "dup-c.jpg", 120)
	dupD := env.writeFile(t, "dup-d.jpg", 120)
	dC := env.addDownload(t, "d3", "https://x.test/dup-c.jpg", dupC, 120, "same-hash-2")
	dD := env.addDownload(t, "d4", "https://x.test/dup-d.jpg", dupD, 120, "same-hash-2")
	env.setCreatedAt(t, dC.ID, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, dD.ID, time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC))
	if err := env.store.SetDownloadStarred(ctx, dC.ID, true); err != nil {
		t.Fatal(err)
	}
	res, err = env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates, KeepStrategy: "newest"})
	if err != nil {
		t.Fatal(err)
	}
	if res.DedupedRecords != 1 || res.DeletedFiles != 1 {
		t.Fatalf("starred duplicate execute = %+v", res)
	}
	if _, err := os.Stat(dupC); err != nil {
		t.Fatalf("starred copy should be kept: %v", err)
	}
	if _, err := os.Stat(dupD); !os.IsNotExist(err) {
		t.Fatalf("unstarred copy should be removed: %v", err)
	}
	if got, _ := env.store.GetDownload(ctx, dD.ID); got == nil || got.FilePath != dupC {
		t.Fatalf("redirected record = %+v", got)
	}
}

func TestCleanupDuplicatesMergesAssets(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "a1t", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "a2t", "alice", time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC))
	fileA := env.writeFile(t, "assets/one.jpg", 111)
	fileB := env.writeFile(t, "assets/two.jpg", 111)
	assetA := env.addAsset(t, "asset-a", config.AssetImage, env.localTarget, "assets/one.jpg", 111)
	assetB := env.addAsset(t, "asset-b", config.AssetImage, env.localTarget, "assets/two.jpg", 111)
	dA := env.addDownload(t, "a1t", "https://x.test/a1.jpg", fileA, 111, "asset-dup-hash")
	dB := env.addDownload(t, "a2t", "https://x.test/a2.jpg", fileB, 111, "asset-dup-hash")
	if err := env.store.LinkDownloadAsset(ctx, dA.ID, config.AssetImage, assetA.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.LinkDownloadAsset(ctx, dB.ID, config.AssetImage, assetB.ID); err != nil {
		t.Fatal(err)
	}
	env.setCreatedAt(t, dA.ID, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, dB.ID, time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC))

	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates})
	if err != nil {
		t.Fatal(err)
	}
	if res.DedupedRecords != 1 || res.DeletedFiles != 1 || res.ReclaimedBytes != 111 {
		t.Fatalf("asset duplicate execute = %+v", res)
	}
	if _, err := os.Stat(fileA); err != nil {
		t.Fatalf("kept asset file missing: %v", err)
	}
	if _, err := os.Stat(fileB); !os.IsNotExist(err) {
		t.Fatalf("redundant asset file should be removed: %v", err)
	}
	if _, err := env.store.GetAsset(ctx, assetB.ID); err == nil {
		t.Fatal("redundant asset row should be deleted")
	}
	if _, err := env.store.GetAsset(ctx, assetA.ID); err != nil {
		t.Fatalf("kept asset row missing: %v", err)
	}
	links, err := env.store.DownloadAssets(ctx, dB.ID)
	if err != nil || links[config.AssetImage] != assetA.ID {
		t.Fatalf("asset link not redirected: %+v %v", links, err)
	}
}

func TestCleanupOrphansSafetyAndTemporaryFiltering(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "o1", "alice", time.Now().UTC())
	known := env.writeFile(t, "known.jpg", 40)
	env.addDownload(t, "o1", "https://x.test/known.jpg", known, 40, "known-hash")

	assetKey := "assets/known-asset.jpg"
	assetPath := env.writeFile(t, assetKey, 60)
	env.addAsset(t, "orphan-known-asset", config.AssetImage, env.localTarget, assetKey, 60)

	orphanImage := env.writeFile(t, "orphan.jpg", 100)
	if err := os.WriteFile(orphanImage+".json", []byte("meta"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphanImage+".preview.jpg", []byte("poster"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanVideo := env.writeFile(t, "sub/orphan.mp4", 300)
	// 临时文件与隐藏目录必须跳过。
	env.writeFile(t, "skip.tmp", 10)
	env.writeFile(t, "skip.part", 10)
	env.writeFile(t, "skip.download", 10)
	env.writeFile(t, "tmp-video.mp4", 10)
	env.writeFile(t, ".preview-temp.jpg", 10)
	env.writeFile(t, ".hidden/secret.jpg", 10)

	// 符号链接文件名指向外部文件，不能被识别为孤儿或删除外部文件。
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.jpg")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(env.root, "linked.jpg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(env.root, "linked-dir")); err != nil {
		t.Fatal(err)
	}

	preview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeOrphans})
	if err != nil {
		t.Fatal(err)
	}
	if preview.FileCount != 2 || preview.ReclaimableBytes != 400 {
		t.Fatalf("orphan preview = %+v, want 2 files 400 bytes", preview)
	}
	paths := []string{}
	for _, sample := range preview.Samples {
		paths = append(paths, sample.Path)
		if strings.Contains(sample.Path, "skip") || strings.Contains(sample.Path, "linked") || strings.Contains(sample.Path, ".hidden") || strings.Contains(sample.Path, "known") {
			t.Fatalf("unexpected orphan sample %q", sample.Path)
		}
	}
	if len(paths) != 2 {
		t.Fatalf("samples = %v", paths)
	}
	// 过滤：仅视频。
	videoPreview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeOrphans, Kinds: []string{"videos"}, MinBytes: int64Ptr(200)})
	if err != nil {
		t.Fatal(err)
	}
	if videoPreview.FileCount != 1 || videoPreview.Samples[0].Path != orphanVideo {
		t.Fatalf("video orphan preview = %+v", videoPreview)
	}
	// 早于 N 天：将文件修改时间设为 10 天前，5 天阈值应排除。
	old := time.Now().Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(orphanImage, old, old); err != nil {
		t.Fatal(err)
	}
	oldPreview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeOrphans, OlderThanDays: 5})
	if err != nil || oldPreview.FileCount != 1 || oldPreview.Samples[0].Path != orphanImage {
		t.Fatalf("older than preview = %+v err=%v", oldPreview, err)
	}

	// TOCTOU：预览后为新文件登记下载记录，执行时不得删除。
	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeOrphans, OlderThanDays: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedFiles != 1 || res.ReclaimedBytes != 100 {
		t.Fatalf("orphan execute (filtered) = %+v", res)
	}
	if _, err := os.Stat(orphanImage); !os.IsNotExist(err) {
		t.Fatalf("orphan image should be deleted: %v", err)
	}
	for _, side := range []string{orphanImage + ".json", orphanImage + ".preview.jpg"} {
		if _, err := os.Stat(side); !os.IsNotExist(err) {
			t.Fatalf("sidecar %s should be deleted: %v", side, err)
		}
	}
	if _, err := os.Stat(orphanVideo); err != nil {
		t.Fatalf("newer orphan should be preserved by OlderThanDays: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside file removed: %v", err)
	}

	// 全量孤儿清理前，给 orphanVideo 新登记下载记录。
	env.addTweet(t, "o2", "alice", time.Now().UTC())
	env.addDownload(t, "o2", "https://x.test/orphan-new.jpg", orphanVideo, 300, "newly-referenced")
	res, err = env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeOrphans})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedFiles != 0 {
		t.Fatalf("newly referenced file should not be deleted: %+v", res)
	}
	if _, err := os.Stat(orphanVideo); err != nil {
		t.Fatalf("referenced orphan video removed: %v", err)
	}
	if _, err := os.Stat(known); err != nil {
		t.Fatalf("known file removed: %v", err)
	}
	if _, err := os.Stat(assetPath); err != nil {
		t.Fatalf("registered asset file removed: %v", err)
	}
}

func TestCleanupCacheAndVacuum(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	thumbDir := env.store.ThumbnailDir()
	avatarDir := env.store.AvatarDir()
	if err := os.MkdirAll(filepath.Join(thumbDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(avatarDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(thumbDir, "t1.jpg"), []byte(strings.Repeat("t", 30)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(thumbDir, "nested", "t2.jpg"), []byte(strings.Repeat("t", 20)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(avatarDir, "a1.jpg"), []byte(strings.Repeat("a", 15)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.store.UpsertAvatarCache(ctx, AvatarCache{ScreenName: "alice", SourceURL: "https://x.test/a.jpg", FilePath: filepath.Join(avatarDir, "a1.jpg"), ContentType: "image/jpeg"}); err != nil {
		t.Fatal(err)
	}
	// 制造一些已删除数据以产生空闲页。
	now := time.Now().UTC()
	for i := 0; i < 200; i++ {
		if _, err := env.store.db.Exec(`INSERT INTO unavailable_media(media_url, tweet_id, error, created_at, updated_at) VALUES (?, '', 'x', ?, ?)`,
			"https://x.test/vac/"+strings.Repeat("p", 120)+strconv.Itoa(i), now, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.store.db.Exec(`DELETE FROM unavailable_media`); err != nil {
		t.Fatal(err)
	}

	options, err := env.store.GetCleanupOptions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if options.Cache.ThumbnailsCount != 2 || options.Cache.ThumbnailsBytes != 50 || options.Cache.AvatarsCount != 1 || options.Cache.AvatarsBytes != 15 {
		t.Fatalf("options cache = %+v", options.Cache)
	}
	if options.Cache.DatabaseBytes <= 0 || options.Cache.ReclaimableDatabaseBytes < 0 {
		t.Fatalf("options db = %+v", options.Cache)
	}

	preview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeCache, CacheTargets: []string{"thumbnails", "avatars", "vacuum"}})
	if err != nil {
		t.Fatal(err)
	}
	if preview.FileCount != 3 || preview.ReclaimableBytes < 65 {
		t.Fatalf("cache preview = %+v", preview)
	}
	if preview.ByKind["thumbnails"].Bytes != 50 || preview.ByKind["avatars"].Bytes != 15 {
		t.Fatalf("cache breakdown = %+v", preview.ByKind)
	}
	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeCache, CacheTargets: []string{"thumbnails", "avatars", "vacuum"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedFiles != 3 || res.DeletedRecords != 1 || res.ReclaimedBytes < 65 {
		t.Fatalf("cache execute = %+v", res)
	}
	if res.DatabaseBeforeBytes <= 0 || res.DatabaseAfterBytes > res.DatabaseBeforeBytes {
		t.Fatalf("vacuum metrics = %+v", res)
	}
	var remaining int
	if err := env.store.reader().GetContext(ctx, &remaining, `SELECT COUNT(*) FROM avatar_cache`); err != nil || remaining != 0 {
		t.Fatalf("avatar_cache rows = %d err=%v", remaining, err)
	}
	if _, err := os.Stat(thumbDir); err != nil {
		t.Fatalf("thumbnail directory should be kept: %v", err)
	}
	entries, err := os.ReadDir(thumbDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("thumbnail dir contents = %v err=%v, directory should remain", entries, err)
	}
}

func TestCleanupOptionsTargetsUsersAndDuplicates(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "opt1", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "opt2", "bob", time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))
	legacyPath := env.writeFile(t, "legacy.jpg", 10)
	env.addDownload(t, "opt1", "https://x.test/legacy.jpg", legacyPath, 10, "")
	// 两个不同路径重复 legacy 记录 + 1 个 S3 资产记录。
	dup1 := env.writeFile(t, "d1.jpg", 20)
	dup2 := env.writeFile(t, "d2.jpg", 20)
	env.addDownload(t, "opt1", "https://x.test/d1.jpg", dup1, 20, "dup-hash")
	env.addDownload(t, "opt1", "https://x.test/d2.jpg", dup2, 20, "dup-hash")
	env.addTweet(t, "opt3", "bob", time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC))
	s3Asset := env.addAsset(t, "opt-s3", config.AssetImage, env.s3Target, "s3/opt.jpg", 777)
	dS3 := env.addDownload(t, "opt3", "https://x.test/opt-s3.jpg", "asset:"+s3Asset.ID+"/opt.jpg", 777, "opt-s3-hash")
	if err := env.store.LinkDownloadAsset(ctx, dS3.ID, config.AssetImage, s3Asset.ID); err != nil {
		t.Fatal(err)
	}
	options, err := env.store.GetCleanupOptions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]CleanupTargetStat{}
	for _, target := range options.Targets {
		byID[target.ID] = target
	}
	if legacy, ok := byID[LegacyLocalTargetID]; !ok || legacy.Count != 3 || legacy.Bytes != 50 {
		t.Fatalf("legacy target = %+v (all=%+v)", legacy, options.Targets)
	}
	if local, ok := byID["local"]; !ok || local.Type != "local" {
		t.Fatalf("local target missing: %+v", options.Targets)
	}
	if s3, ok := byID["s3"]; !ok || s3.Type != "s3" || s3.Count != 1 || s3.Bytes != 777 {
		t.Fatalf("s3 target = %+v", s3)
	}
	if len(options.Users) < 2 || options.Users[0].ScreenName != "bob" || options.Users[1].ScreenName != "alice" {
		t.Fatalf("users should be sorted by bytes desc: %+v", options.Users)
	}
	if options.DuplicateGroups != 1 || options.DuplicateBytes != 20 {
		t.Fatalf("duplicate overview = %d/%d", options.DuplicateGroups, options.DuplicateBytes)
	}
}

func TestCleanupDuplicateLegacyIntoAssetKeeper(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "lk1", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "lk2", "bob", time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))

	keeperPath := env.writeFile(t, "assets/keeper.jpg", 222)
	legacyPath := env.writeFile(t, "legacy/dup.jpg", 222)
	keeperAsset := env.addAsset(t, "asset-keeper", config.AssetImage, env.localTarget, "assets/keeper.jpg", 222)

	dlKeeper := env.addDownload(t, "lk1", "https://x.test/keeper.jpg", "asset:"+keeperAsset.ID+"/keeper.jpg", 222, "legacy-asset-dup")
	if err := env.store.LinkDownloadAsset(ctx, dlKeeper.ID, config.AssetImage, keeperAsset.ID); err != nil {
		t.Fatal(err)
	}
	// Legacy download has no download_assets rows.
	dlLegacy := env.addDownload(t, "lk2", "https://x.test/legacy.jpg", legacyPath, 222, "legacy-asset-dup")
	env.setCreatedAt(t, dlKeeper.ID, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, dlLegacy.ID, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))

	preview, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates})
	if err != nil {
		t.Fatal(err)
	}
	if preview.DedupedRecords != 1 || preview.FileCount != 1 || preview.ReclaimableBytes != 222 {
		t.Fatalf("legacy-into-asset preview = %+v", preview)
	}

	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates})
	if err != nil {
		t.Fatal(err)
	}
	if res.DedupedRecords != 1 || res.DeletedFiles != 1 || res.ReclaimedBytes != 222 {
		t.Fatalf("legacy-into-asset execute = %+v", res)
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("duplicate local file should be removed: %v", err)
	}
	if _, err := os.Stat(keeperPath); err != nil {
		t.Fatalf("keeper asset file missing: %v", err)
	}
	links, err := env.store.DownloadAssets(ctx, dlLegacy.ID)
	if err != nil || links[config.AssetImage] != keeperAsset.ID {
		t.Fatalf("legacy download missing inserted link to keeper asset: %+v err=%v", links, err)
	}

	// Deleting the keeper download later must keep the keeper asset and file alive via dlLegacy's link.
	delRes, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{
		Mode:       CleanupModeMedia,
		BeforeDate: "2024-02-01",
		DateField:  "created_at",
	})
	if err != nil {
		t.Fatal(err)
	}
	if delRes.DeletedRecords != 1 || delRes.DeletedFiles != 0 {
		t.Fatalf("deleting keeper should not remove shared asset: %+v", delRes)
	}
	if _, err := env.store.GetAsset(ctx, keeperAsset.ID); err != nil {
		t.Fatalf("keeper asset row deleted despite legacy redirect link: %v", err)
	}
	if _, err := os.Stat(keeperPath); err != nil {
		t.Fatalf("keeper asset file deleted despite legacy redirect link: %v", err)
	}
}

func TestCleanupCacheVacuumTruncatesWAL(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()

	var journalMode string
	if err := env.store.reader().GetContext(ctx, &journalMode, `PRAGMA journal_mode`); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	now := time.Now().UTC()
	payload := strings.Repeat("w", 1024)
	tx, err := env.store.db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600; i++ {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO unavailable_media(media_url, tweet_id, error, created_at, updated_at) VALUES (?, '', ?, ?, ?)`,
			"https://x.test/wal/"+strconv.Itoa(i), payload, now, now); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.db.ExecContext(ctx, `DELETE FROM unavailable_media`); err != nil {
		t.Fatal(err)
	}

	dbPath := env.store.databaseFilePath(ctx)
	walInfo, err := os.Stat(dbPath + "-wal")
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("expected non-empty WAL file before vacuum, err=%v info=%v", err, walInfo)
	}

	res, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{
		Mode:         CleanupModeCache,
		CacheTargets: []string{"vacuum"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if walAfter, err := os.Stat(dbPath + "-wal"); err == nil && walAfter.Size() != 0 {
		t.Fatalf("WAL file not truncated: size=%d", walAfter.Size())
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatalf("stat WAL after vacuum: %v", err)
	}
	if res.DatabaseAfterBytes >= res.DatabaseBeforeBytes {
		t.Fatalf("expected DatabaseAfterBytes < DatabaseBeforeBytes, got %+v", res)
	}
	if res.ReclaimedBytes <= 0 {
		t.Fatalf("expected ReclaimedBytes > 0, got %+v", res)
	}
}

func TestCleanupMediaPreviewDeletedTweetCount(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "tw-exists", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	p1 := env.writeFile(t, "exists.jpg", 64)
	p2 := env.writeFile(t, "missing.jpg", 64)
	env.addDownload(t, "tw-exists", "https://x.test/exists.jpg", p1, 64, "h-exists")
	env.addDownload(t, "tw-missing", "https://x.test/missing.jpg", p2, 64, "h-missing")

	previewNoDelete, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode:         CleanupModeMedia,
		Kinds:        []string{"images"},
		DeleteTweets: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if previewNoDelete.RecordCount != 2 || previewNoDelete.DeletedTweetCount != 0 {
		t.Fatalf("DeleteTweets=false preview = %+v, want 2 records and 0 deleted tweets", previewNoDelete)
	}

	previewDelete, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode:         CleanupModeMedia,
		Kinds:        []string{"images"},
		DeleteTweets: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if previewDelete.RecordCount != 2 || previewDelete.DeletedTweetCount != 1 {
		t.Fatalf("DeleteTweets=true preview = %+v, want 2 records and 1 deleted tweet", previewDelete)
	}
}

func TestCleanupOptionsDoesNotDoubleCountTargetBytes(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()
	env.addTweet(t, "dc1", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "dc2", "alice", time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "dc3", "alice", time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "dc4", "alice", time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC))

	aImg := env.addAsset(t, "dc-img", config.AssetImage, env.localTarget, "dc/img.jpg", 100)
	aVid := env.addAsset(t, "dc-vid", config.AssetVideo, env.localTarget, "dc/vid.mp4", 300)
	aZero := env.addAsset(t, "dc-zero", config.AssetImage, env.localTarget, "dc/zero.jpg", 0)

	// d1 links 2 assets on the same target ("local").
	d1 := env.addDownload(t, "dc1", "https://x.test/dc1.mp4", "asset:"+aVid.ID+"/vid.mp4", 400, "dc-h1")
	if err := env.store.LinkDownloadAsset(ctx, d1.ID, config.AssetImage, aImg.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.LinkDownloadAsset(ctx, d1.ID, config.AssetVideo, aVid.ID); err != nil {
		t.Fatal(err)
	}
	// d2 shares aImg with d1.
	d2 := env.addDownload(t, "dc2", "https://x.test/dc2.jpg", "asset:"+aImg.ID+"/img.jpg", 100, "dc-h2")
	if err := env.store.LinkDownloadAsset(ctx, d2.ID, config.AssetImage, aImg.ID); err != nil {
		t.Fatal(err)
	}
	// d3 and d4 share aZero (size=0 -> falls back to MAX(d.bytes) once = 250).
	d3 := env.addDownload(t, "dc3", "https://x.test/dc3.jpg", "asset:"+aZero.ID+"/zero.jpg", 200, "dc-h3")
	d4 := env.addDownload(t, "dc4", "https://x.test/dc4.jpg", "asset:"+aZero.ID+"/zero.jpg", 250, "dc-h4")
	if err := env.store.LinkDownloadAsset(ctx, d3.ID, config.AssetImage, aZero.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.LinkDownloadAsset(ctx, d4.ID, config.AssetImage, aZero.ID); err != nil {
		t.Fatal(err)
	}

	options, err := env.store.GetCleanupOptions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var localStat CleanupTargetStat
	found := false
	for _, target := range options.Targets {
		if target.ID == "local" {
			localStat = target
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("local target missing: %+v", options.Targets)
	}
	if localStat.Count != 4 || localStat.Bytes != 650 {
		t.Fatalf("local target = %+v, want count=4 bytes=650", localStat)
	}
}

func TestCleanupOrphansSymlinkedRootPreservesKnownFiles(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	realBase := filepath.Join(base, "real-parent")
	realRoot := filepath.Join(realBase, "downloads")
	if err := os.MkdirAll(realRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	linkBase := filepath.Join(base, "link-parent")
	if err := os.Symlink(realBase, linkBase); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(linkBase, "downloads")

	store, err := Open(filepath.Join(base, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: linkRoot}); err != nil {
		t.Fatal(err)
	}
	doc := config.DefaultStorage(linkRoot)
	savedDoc, err := store.SaveStorageDocument(ctx, doc)
	if err != nil {
		t.Fatal(err)
	}
	var localTarget config.StorageTarget
	for _, target := range savedDoc.Targets {
		if target.ID == "local" {
			localTarget = target
			break
		}
	}
	job, err := store.CreateJob(ctx, JobKindMediaURL, "https://x.test/media", "symlink-orphan-test")
	if err != nil {
		t.Fatal(err)
	}

	knownReal := filepath.Join(realRoot, "known-real.jpg")
	knownLink := filepath.Join(realRoot, "known-link.jpg")
	knownAsset := filepath.Join(realRoot, "known-asset.jpg")
	orphanFile := filepath.Join(realRoot, "orphan.jpg")
	for _, p := range []string{knownReal, knownLink, knownAsset, orphanFile} {
		if err := os.WriteFile(p, []byte(strings.Repeat("s", 80)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID: job.ID, MediaURL: "https://x.test/1.jpg", FilePath: knownReal, Bytes: 80, ContentHash: "sr1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID: job.ID, MediaURL: "https://x.test/2.jpg", FilePath: filepath.Join(linkRoot, "known-link.jpg"), Bytes: 80, ContentHash: "sr2",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateAsset(ctx, Asset{
		ID:            "sym-asset",
		Kind:          config.AssetImage,
		PolicyVersion: savedDoc.Version,
		TargetID:      localTarget.ID,
		TargetVersion: localTarget.Version,
		Key:           "known-asset.jpg",
		ContentHash:   "sr3",
		Size:          80,
		ContentType:   "image/jpeg",
	}); err != nil {
		t.Fatal(err)
	}

	docs, _, err := loadCleanupDocuments(ctx, store.reader())
	if err != nil {
		t.Fatal(err)
	}
	if ref, err := pathStillReferencedWith(ctx, store.reader(), docs, filepath.Join(linkRoot, "known-real.jpg")); err != nil || !ref {
		t.Fatalf("pathStillReferencedWith(link known-real) = %v, err=%v; want true", ref, err)
	}
	if ref, err := pathStillReferencedWith(ctx, store.reader(), docs, knownAsset); err != nil || !ref {
		t.Fatalf("pathStillReferencedWith(real known-asset) = %v, err=%v; want true", ref, err)
	}

	preview, err := store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeOrphans})
	if err != nil {
		t.Fatal(err)
	}
	if preview.FileCount != 1 || len(preview.Samples) != 1 || filepath.Base(preview.Samples[0].Path) != "orphan.jpg" {
		t.Fatalf("symlink root orphan preview = %+v, want only orphan.jpg", preview)
	}

	res, err := store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeOrphans})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedFiles != 1 {
		t.Fatalf("symlink root orphan execute = %+v, want 1 deleted file", res)
	}
	for _, keep := range []string{knownReal, knownLink, knownAsset} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("known file under symlinked root was deleted: %s (%v)", keep, err)
		}
	}
	if _, err := os.Stat(orphanFile); !os.IsNotExist(err) {
		t.Fatalf("orphan file should be deleted: %v", err)
	}
}

func TestCleanupValidationOrphanFiltersAuxAssetAndSafetyFixes(t *testing.T) {
	env := newCleanupTestEnv(t)
	ctx := context.Background()

	// AfterDate > BeforeDate rejected.
	_, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode: CleanupModeMedia, AfterDate: "2024-05-02", BeforeDate: "2024-05-01",
	})
	expectValidation(t, err)

	// Unsupported filters rejected in duplicates mode.
	for _, req := range []CleanupRequest{
		{Mode: CleanupModeDuplicates, ExcludeStarred: boolPtr(true)},
		{Mode: CleanupModeDuplicates, OlderThanDays: 5},
		{Mode: CleanupModeDuplicates, BeforeDate: "2024-05-01"},
		{Mode: CleanupModeDuplicates, AfterDate: "2024-05-01"},
		{Mode: CleanupModeDuplicates, TargetIDs: []string{"local"}},
		{Mode: CleanupModeDuplicates, Users: []string{"alice"}},
		{Mode: CleanupModeDuplicates, MaxBytes: int64Ptr(100)},
		{Mode: CleanupModeDuplicates, DeleteTweets: true},
	} {
		_, err := env.store.PreviewStorageCleanup(ctx, req)
		expectValidation(t, err)
	}

	// cleanupAsset.localPath blocks '..' traversal.
	evil := &cleanupAsset{HasTarget: true, Target: env.localTarget, Key: "../escape.jpg"}
	if got := evil.localPath(); got != "" {
		t.Fatalf("expected traversal localPath blocked, got %q", got)
	}

	// Media sample populates Starred; execute with only starred matches keeps warning.
	env.addTweet(t, "st1", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	starredPath := env.writeFile(t, "st1.jpg", 99)
	dStar := env.addDownload(t, "st1", "https://x.test/st1.jpg", starredPath, 99, "st-hash")
	if err := env.store.SetDownloadStarred(ctx, dStar.ID, true); err != nil {
		t.Fatal(err)
	}
	prev, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode: CleanupModeMedia, Users: []string{"alice"}, ExcludeStarred: boolPtr(false),
	})
	if err != nil || len(prev.Samples) != 1 || !prev.Samples[0].Starred {
		t.Fatalf("expected starred sample flag, got %+v err=%v", prev.Samples, err)
	}
	execRes, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{
		Mode: CleanupModeMedia, Users: []string{"alice"}, ExcludeStarred: boolPtr(true),
	})
	if err != nil || execRes.ExcludedStarredCount != 1 || len(execRes.Warnings) == 0 {
		t.Fatalf("expected skipped-starred warning when 0 candidates, got %+v err=%v", execRes, err)
	}

	// Orphan filters enforce BeforeDate, AfterDate, TargetIDs, Users.
	now := time.Now().UTC()
	if _, err := env.store.db.Exec(`INSERT INTO users (id, screen_name, name, avatar_url, updated_at) VALUES ('uo1','orphanuser','Orphan','',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.db.Exec(`INSERT INTO user_entities (user_id, name, parent_dir, updated_at) VALUES ('uo1','orphanuser',?,?)`, env.root+"/", now); err != nil {
		t.Fatal(err)
	}
	oldOrphan := env.writeFile(t, "orphanuser/old.jpg", 50)
	newOrphan := env.writeFile(t, "other/new.jpg", 50)
	oldTime := time.Date(2024, 2, 10, 12, 0, 0, 0, time.UTC)
	newTime := time.Date(2024, 8, 10, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(oldOrphan, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newOrphan, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	oPrev, err := env.store.PreviewStorageCleanup(ctx, CleanupRequest{
		Mode: CleanupModeOrphans, AfterDate: "2024-02-01", BeforeDate: "2024-02-28", Users: []string{"orphanuser"}, TargetIDs: []string{"local"},
	})
	if err != nil || oPrev.FileCount != 1 || oPrev.Samples[0].Path != oldOrphan {
		t.Fatalf("filtered orphan preview = %+v err=%v", oPrev, err)
	}

	// Canceled context in executeOrphanCleanup returns context.Canceled instead of swallowing as SkippedFiles.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := env.store.ExecuteStorageCleanup(canceledCtx, CleanupRequest{Mode: CleanupModeOrphans}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Duplicate cleanup adopts auxiliary asset (poster) that keeper lacks rather than unlinking/deleting it.
	env.addTweet(t, "aux1", "alice", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.addTweet(t, "aux2", "alice", time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC))
	vidA := env.writeFile(t, "aux/a.mp4", 300)
	vidB := env.writeFile(t, "aux/b.mp4", 300)
	posterB := env.writeFile(t, "aux/b.preview.jpg", 40)
	assetVA := env.addAsset(t, "aux-va", config.AssetVideo, env.localTarget, "aux/a.mp4", 300)
	assetVB := env.addAsset(t, "aux-vb", config.AssetVideo, env.localTarget, "aux/b.mp4", 300)
	assetPB := env.addAsset(t, "aux-pb", config.AssetKind("poster"), env.localTarget, "aux/b.preview.jpg", 40)
	dlAuxA := env.addDownload(t, "aux1", "https://x.test/aux1.mp4", vidA, 300, "aux-dup-hash")
	dlAuxB := env.addDownload(t, "aux2", "https://x.test/aux2.mp4", vidB, 300, "aux-dup-hash")
	if err := env.store.LinkDownloadAsset(ctx, dlAuxA.ID, config.AssetVideo, assetVA.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.LinkDownloadAsset(ctx, dlAuxB.ID, config.AssetVideo, assetVB.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.LinkDownloadAsset(ctx, dlAuxB.ID, config.AssetKind("poster"), assetPB.ID); err != nil {
		t.Fatal(err)
	}
	env.setCreatedAt(t, dlAuxA.ID, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	env.setCreatedAt(t, dlAuxB.ID, time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC))
	dupRes, err := env.store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates})
	if err != nil {
		t.Fatal(err)
	}
	if dupRes.DeletedFiles != 1 {
		t.Fatalf("expected only duplicate video deleted, got %+v", dupRes)
	}
	if _, err := os.Stat(vidB); !os.IsNotExist(err) {
		t.Fatalf("duplicate video should be removed: %v", err)
	}
	if _, err := os.Stat(posterB); err != nil {
		t.Fatalf("auxiliary poster must be preserved: %v", err)
	}
	if _, err := env.store.GetAsset(ctx, assetPB.ID); err != nil {
		t.Fatalf("auxiliary poster asset row must be preserved: %v", err)
	}
	keeperLinks, err := env.store.DownloadAssets(ctx, dlAuxA.ID)
	if err != nil || keeperLinks[config.AssetKind("poster")] != assetPB.ID {
		t.Fatalf("keeper should adopt auxiliary poster link: %+v err=%v", keeperLinks, err)
	}
	_ = newOrphan
}
