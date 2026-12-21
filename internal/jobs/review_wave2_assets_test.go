package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// M17: same-policy migration fast path must verify SHA-256, not only size.
func TestVerifyMigrationStoredAssetRejectsSameSizeCorruption(t *testing.T) {
	root := t.TempDir()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m17-verify.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	doc := saveAuditTestStorageDoc(t, store, root, "{kind}/{username}")
	target := doc.Targets[0]
	valid := []byte("valid")
	corrupt := []byte("wrong") // same 5-byte length
	writeDedupFile(t, filepath.Join(root, "target.png"), corrupt)
	asset := storage.Asset{
		ID: "a-corrupt", Kind: config.AssetImage, PolicyVersion: doc.Version,
		TargetID: target.ID, TargetVersion: target.Version, Key: "target.png",
		Size: int64(len(valid)), ContentHash: sha256HexBytes(valid),
	}
	ok, err := verifyMigrationStoredAsset(ctx, target, asset)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("same-size corrupted same-policy asset passed migration verification")
	}
}

// M17: if the oldest same-hash asset row is corrupted, migration must scan other healthy
// candidates and reuse them instead of copying a duplicate.
func TestMigrationReusesHealthyAlternateHashAsset(t *testing.T) {
	root := t.TempDir()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m17-alt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	doc := saveAuditTestStorageDoc(t, store, root, "{kind}/{username}")
	target := doc.Targets[0]
	valid := []byte("valid")
	hash := sha256HexBytes(valid)
	writeDedupFile(t, filepath.Join(root, "corrupt.png"), []byte("wrong"))
	writeDedupFile(t, filepath.Join(root, "healthy.png"), valid)
	if _, err := store.CreateAsset(ctx, storage.Asset{
		ID: "a-corrupt", Kind: config.AssetImage, PolicyVersion: doc.Version,
		TargetID: target.ID, TargetVersion: target.Version, Key: "corrupt.png",
		Size: int64(len(valid)), ContentHash: hash,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateAsset(ctx, storage.Asset{
		ID: "b-healthy", Kind: config.AssetImage, PolicyVersion: doc.Version,
		TargetID: target.ID, TargetVersion: target.Version, Key: "healthy.png",
		Size: int64(len(valid)), ContentHash: hash,
	}); err != nil {
		t.Fatal(err)
	}
	sourceJob, err := store.CreateJob(ctx, storage.JobKindMediaURL, "legacy", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(root, "legacy.png")
	writeDedupFile(t, legacy, valid)
	record, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID: sourceJob.ID, TweetID: "10", MediaURL: "https://pbs.twimg.com/media/old.png",
		FilePath: legacy, Bytes: int64(len(valid)),
	})
	if err != nil {
		t.Fatal(err)
	}
	migration, err := store.CreateJob(ctx, storage.JobKindAssetMigration, "historical-assets", "migration")
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	manager.processAssetMigration(ctx, ctx, migration)
	links, err := store.DownloadAssets(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if links[config.AssetImage] != "b-healthy" {
		t.Fatalf("migration linked %q, want healthy alternate b-healthy", links[config.AssetImage])
	}
	job, err := store.GetJob(ctx, migration.ID)
	if err != nil || job.Status != storage.JobCompleted {
		t.Fatalf("migration job = %+v err=%v", job, err)
	}
}

// M18(1): findReusableMedia must verify asset.Kind for both link and asset:path lookups.
func TestFindReusableMediaChecksAssetKind(t *testing.T) {
	root := t.TempDir()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m18-kind.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	doc := saveAuditTestStorageDoc(t, store, root, "{kind}/{username}")
	target := doc.Targets[0]
	content := []byte("image-bytes")
	hash := sha256HexBytes(content)
	key := "asset.png"
	writeDedupFile(t, filepath.Join(root, key), content)
	imageAsset, err := store.CreateAsset(ctx, storage.Asset{
		ID: "img-asset", Kind: config.AssetImage, PolicyVersion: doc.Version,
		TargetID: target.ID, TargetVersion: target.Version, Key: key,
		Size: int64(len(content)), ContentHash: hash, ContentType: "image/png",
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "legacy", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	mediaURL := "https://pbs.twimg.com/media/same.jpg"
	mediaKey := downloader.MediaIdentity(mediaURL)
	download, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID: job.ID, TweetID: "1", MediaURL: mediaURL, ContentHash: hash,
		FilePath: "asset:" + imageAsset.ID + "/" + key, Bytes: int64(len(content)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LinkDownloadAsset(ctx, download.ID, config.AssetVideo, imageAsset.ID); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	reuse, err := manager.findReusableMedia(ctx, ctx, mediaKey, config.AssetVideo)
	if err != nil {
		t.Fatal(err)
	}
	if reuse != nil {
		t.Fatalf("findReusableMedia returned image asset for video lookup: %+v", reuse)
	}
	reuse, err = manager.findReusableMedia(ctx, ctx, mediaKey, config.AssetImage)
	if err != nil {
		t.Fatal(err)
	}
	if reuse == nil || reuse.asset == nil || reuse.asset.ID != imageAsset.ID {
		t.Fatalf("findReusableMedia image lookup = %+v, want image asset", reuse)
	}
}

// M18(2): asset download path must honor skipForbiddenRefresh.
func TestAssetDownloadPassesSkipForbiddenRefresh(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m18-forbidden.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	root := t.TempDir()
	doc := saveAuditTestStorageDoc(t, store, root, "{kind}/{username}")
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer server.Close()
	var sourceCalls atomic.Int64
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useTestDownloader(t, manager)
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) {
		sourceCalls.Add(1)
		return nil, errors.New("no auth source")
	})
	job, err := store.CreateJob(ctx, storage.JobKindTweetLink, "https://x.com/alice/status/1", "tweet")
	if err != nil {
		t.Fatal(err)
	}
	mediaURL := server.URL + "/forbidden.png"
	key := downloader.MediaIdentity(mediaURL)
	if _, err := manager.downloadAssetMediaWithTweet(ctx, ctx, job, cfg, doc, nil, nil, mediaDownloadResult{}, false, key, mediaURL, "tweet-1", true, time.Time{}); err == nil {
		t.Fatal("expected 403 error without skip")
	}
	if sourceCalls.Load() != 1 {
		t.Fatalf("refresh source calls=%d, want 1 without skip", sourceCalls.Load())
	}
	if _, err := manager.downloadAssetMediaWithTweet(ctx, ctx, job, cfg, doc, nil, nil, mediaDownloadResult{}, true, key, mediaURL, "tweet-1", true, time.Time{}); err == nil {
		t.Fatal("expected 403 error with skip")
	}
	if sourceCalls.Load() != 1 {
		t.Fatalf("skipForbiddenRefresh still triggered auth refresh: calls=%d", sourceCalls.Load())
	}
}

// M18(3): cancellation must not break content-hash dedupe (AssetHash uses saveCtx).
func TestSkipSameContentMediaDedupesWithCanceledJobContext(t *testing.T) {
	root := t.TempDir()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m18-dedupe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	cfg := config.AppConfig{DownloadDir: root, StorageType: config.StorageLocal}
	content := []byte("same-content")
	hash := sha256HexBytes(content)
	oldPath := filepath.Join(t.TempDir(), "old.png")
	newPath := filepath.Join(t.TempDir(), "new.png")
	writeDedupFile(t, oldPath, content)
	writeDedupFile(t, newPath, content)
	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "legacy", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID: job.ID, TweetID: "old", MediaURL: "https://pbs.twimg.com/media/old.png",
		ContentHash: hash, FilePath: oldPath, Bytes: int64(len(content)),
	}); err != nil {
		t.Fatal(err)
	}
	target, err := filestore.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	manager := NewManager(store, parser.NewService(), NewEventBus())
	skipped, err := manager.skipSameContentMedia(canceledCtx, ctx, job, cfg, target, downloader.Result{
		Path: newPath, ContentHash: hash, Bytes: int64(len(content)),
	}, "https://pbs.twimg.com/media/new.png", "new", "")
	if err != nil {
		t.Fatalf("skipSameContentMedia: %v", err)
	}
	if !skipped {
		t.Fatal("dedupe failed when job ctx canceled (AssetHash received canceled ctx)")
	}
	if _, err := os.Stat(newPath); !os.IsNotExist(err) {
		t.Fatalf("duplicate file was not removed: %v", err)
	}
}

// M18(3): a canceled asset download must not publish a new permanent asset after waiting
// on the content lock; existing copies can still be reused without writing new files.
func TestCanceledAssetDownloadDoesNotPublishNewFileAfterLockWait(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "m18-cancel-asset.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	assetRoot := t.TempDir()
	doc := saveAuditTestStorageDoc(t, store, assetRoot, "{kind}/{username}")
	png := archiveTestPNG(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, server.URL+"/a.png", "asset")
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	useTestDownloader(t, manager)
	contentKey := "sha256:" + sha256HexBytes(png)
	release, err := manager.lockMedia(ctx, contentKey)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := manager.downloadAssetMedia(dlCtx, ctx, job, cfg, doc, server.URL+"/a.png", "tweet-1", true, time.Time{})
		done <- err
	}()
	eventually(t, func() bool {
		manager.mediaMu.Lock()
		defer manager.mediaMu.Unlock()
		lk := manager.mediaLocks[contentKey]
		return lk != nil && lk.waiters == 2
	})
	cancel()
	release()
	release = nil
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled asset download err=%v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("asset download did not return after cancel and lock release")
	}
	downloads, err := store.ListDownloads(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(downloads) != 0 {
		t.Fatalf("canceled asset download persisted records: %+v", downloads)
	}
	var published []string
	_ = filepath.WalkDir(assetRoot, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if strings.HasPrefix(filepath.Base(p), ".") {
			return nil
		}
		published = append(published, p)
		return nil
	})
	if len(published) != 0 {
		t.Fatalf("canceled asset download published files: %v", published)
	}
}
