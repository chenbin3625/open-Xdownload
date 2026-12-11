package jobs

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func newDedupTestManager(t *testing.T, root string) (*Manager, *storage.Store, config.AppConfig) {
	t.Helper()
	// 新建库会登记运行时的默认下载目录；把它指向测试根，避免扫描到包目录下
	// 其他测试遗留的 downloads/。
	t.Setenv(config.EnvDownloadDir, root)
	store, err := storage.Open(filepath.Join(t.TempDir(), "dedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	cfg, err := store.UpdateConfig(context.Background(), config.AppConfig{DownloadDir: root, MaxConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	return manager, store, cfg
}

func writeDedupFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMediaDedupScanAndCleanup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	manager, store, _ := newDedupTestManager(t, root)
	data := archiveTestPNG(t)
	keepPath := filepath.Join(root, "author", "a.png")
	victimPath := filepath.Join(root, "author", "b.png")
	uniquePath := filepath.Join(root, "author", "unique.png")
	writeDedupFile(t, keepPath, data)
	writeDedupFile(t, victimPath, data)
	writeDedupFile(t, uniquePath, []byte("different media bytes"))
	// 预览图/临时文件不参与扫描。
	writeDedupFile(t, victimPath+".preview.jpg", []byte("poster"))
	writeDedupFile(t, filepath.Join(root, "author", ".xdl-123.part"), data)

	archiveJob, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "author", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: archiveJob.ID, TweetID: "tweet-1", MediaURL: "https://pbs.twimg.com/media/a.png", FilePath: keepPath, Bytes: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: archiveJob.ID, TweetID: "tweet-2", MediaURL: "https://pbs.twimg.com/media/b.png", FilePath: victimPath, Bytes: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}

	scanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "scan", "scan")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, scanJob)
	scan, err := store.GetDedupScan(ctx, scanJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Status != storage.DedupScanCompleted {
		t.Fatalf("scan status = %q (%s), want completed", scan.Status, scan.Error)
	}
	if scan.Groups != 1 || scan.DuplicateFiles != 2 {
		t.Fatalf("scan summary = %+v, want 1 group / 2 files", scan)
	}
	if scan.ReclaimableBytes != int64(len(data)) {
		t.Fatalf("reclaimable = %d, want %d", scan.ReclaimableBytes, len(data))
	}
	if scan.Files != 3 {
		t.Fatalf("scanned files = %d, want 3 (preview/part files excluded)", scan.Files)
	}

	planned, bytes, err := store.PlanDedupCleanup(ctx, scanJob.ID, nil, "referenced", nil)
	if err != nil {
		t.Fatal(err)
	}
	if planned != 1 || bytes != int64(len(data)) {
		t.Fatalf("plan = %d groups / %d bytes, want 1 / %d", planned, bytes, len(data))
	}
	groups, _, err := store.ListDedupGroups(ctx, scanJob.ID, false, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Status != storage.DedupGroupPlanned || groups[0].KeepPath == "" {
		t.Fatalf("planned group = %+v", groups)
	}
	keptPath := groups[0].KeepPath

	cleanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "clean:"+strconv.FormatInt(scanJob.ID, 10), "clean")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, cleanJob)
	if _, err := os.Stat(keptPath); err != nil {
		t.Fatalf("keeper was removed: %v", err)
	}
	removedPath := victimPath
	if filepath.Clean(keptPath) == filepath.Clean(victimPath) {
		removedPath = keepPath
	}
	if _, err := os.Stat(removedPath); !os.IsNotExist(err) {
		t.Fatalf("victim still exists: %v", err)
	}
	if _, err := os.Stat(uniquePath); err != nil {
		t.Fatalf("unique file was removed: %v", err)
	}
	for _, id := range []int64{first.ID, second.ID} {
		record, err := store.GetDownload(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Clean(record.FilePath) != filepath.Clean(keptPath) {
			t.Fatalf("download %d path = %q, want %q", id, record.FilePath, keptPath)
		}
		if record.Bytes != int64(len(data)) {
			t.Fatalf("download %d bytes = %d, want %d", id, record.Bytes, len(data))
		}
	}
	updated, err := store.GetDedupScan(ctx, scanJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Groups != 0 || updated.ReclaimableBytes != 0 {
		t.Fatalf("scan summary after cleanup = %+v, want no pending groups", updated)
	}
	if updated.FreedBytes != int64(len(data)) {
		t.Fatalf("freed bytes = %d, want %d", updated.FreedBytes, len(data))
	}
	if _, err := os.Stat(removedPath + dedupPreviewSuffix); !os.IsNotExist(err) {
		t.Fatalf("victim poster still exists: %v", err)
	}
}

func TestMediaDedupCollapsesHardLinks(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	manager, store, _ := newDedupTestManager(t, root)
	data := archiveTestPNG(t)
	original := filepath.Join(root, "author", "original.png")
	copyPath := filepath.Join(root, "author", "copy.png")
	alias := filepath.Join(root, "author", "alias.png")
	writeDedupFile(t, original, data)
	writeDedupFile(t, copyPath, data)
	if err := os.Link(original, alias); err != nil {
		t.Skipf("hard links are not supported here: %v", err)
	}
	scanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "scan", "scan")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, scanJob)
	groups, _, err := store.ListDedupGroups(ctx, scanJob.ID, true, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(groups))
	}
	if groups[0].FileCount != 2 {
		t.Fatalf("file count = %d, want 2 after collapsing the hard link", groups[0].FileCount)
	}
	allPaths := map[string]bool{}
	for _, file := range groups[0].Files {
		for _, path := range file.AllPaths() {
			allPaths[filepath.Clean(path)] = true
		}
	}
	for _, path := range []string{original, alias, copyPath} {
		if !allPaths[filepath.Clean(path)] {
			t.Fatalf("path %s missing from dedup group: %+v", path, groups[0].Files)
		}
	}
	if _, _, err := store.PlanDedupCleanup(ctx, scanJob.ID, nil, "shortest", map[int64]string{groups[0].ID: original}); err != nil {
		t.Fatal(err)
	}
	planned, _, err := store.ListDedupGroups(ctx, scanJob.ID, false, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	keeperPath := planned[0].KeepPath
	cleanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "clean:"+strconv.FormatInt(scanJob.ID, 10), "clean")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, cleanJob)
	if _, err := os.Stat(keeperPath); err != nil {
		t.Fatalf("keeper removed: %v", err)
	}
	for _, path := range []string{original, alias, copyPath} {
		if filepath.Clean(path) == filepath.Clean(keeperPath) {
			continue
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("duplicate path %s still exists: %v", path, err)
		}
	}
}

func TestMediaDedupLegacyHashCacheAndUnreadableFiles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	manager, store, _ := newDedupTestManager(t, root)
	data := archiveTestPNG(t)
	one := filepath.Join(root, "one.png")
	two := filepath.Join(root, "two.png")
	writeDedupFile(t, one, data)
	writeDedupFile(t, two, data)
	// 预置哈希缓存后，扫描仍然按 size+mod_ns 校验缓存。
	info, err := os.Stat(one)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := hashDedupFile(ctx, one)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutDedupFileHash(ctx, storage.DedupCandidate{Path: one, Size: info.Size(), ModNS: info.ModTime().UnixNano(), Hash: cached}); err != nil {
		t.Fatal(err)
	}
	scanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "scan", "scan")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, scanJob)
	scan, err := store.GetDedupScan(ctx, scanJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Groups != 1 {
		t.Fatalf("groups = %d, want 1 (cached hash must not break content grouping)", scan.Groups)
	}
	if err := os.Remove(two); err != nil {
		t.Fatal(err)
	}
	// 新扫描会跳过已消失的文件，不把不存在的路径当成重复项。
	nextJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "scan", "scan")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, nextJob)
	next, err := store.GetDedupScan(ctx, nextJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if next.Groups != 0 {
		t.Fatalf("groups after deleting a copy = %d, want 0", next.Groups)
	}
}

func TestMediaDedupHandlesSymlinkedDownloadRoot(t *testing.T) {
	ctx := context.Background()
	realRoot := t.TempDir()
	linkParent := t.TempDir()
	linkedRoot := filepath.Join(linkParent, "library")
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Skipf("symlinks are not supported here: %v", err)
	}
	manager, store, _ := newDedupTestManager(t, linkedRoot)
	data := archiveTestPNG(t)
	realA := filepath.Join(realRoot, "author", "a.png")
	realB := filepath.Join(realRoot, "author", "b.png")
	writeDedupFile(t, realA, data)
	writeDedupFile(t, realB, data)
	aliasA := filepath.Join(linkedRoot, "author", "a.png")
	aliasB := filepath.Join(linkedRoot, "author", "b.png")

	archiveJob, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "author", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: archiveJob.ID, TweetID: "tweet-a", MediaURL: "https://pbs.twimg.com/media/a.png", FilePath: aliasA, Bytes: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: archiveJob.ID, TweetID: "tweet-b", MediaURL: "https://pbs.twimg.com/media/b.png", FilePath: aliasB, Bytes: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	scanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "scan", "scan")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, scanJob)
	groups, _, err := store.ListDedupGroups(ctx, scanJob.ID, true, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].FileCount != 2 {
		t.Fatalf("groups = %+v, want one group with two members", groups)
	}
	// 每个成员都应同时记录真实路径与符号链接拼写。
	for _, file := range groups[0].Files {
		if len(file.AllPaths()) < 2 {
			t.Fatalf("member paths = %v, want real and symlinked spellings", file.AllPaths())
		}
	}
	if _, _, err := store.PlanDedupCleanup(ctx, scanJob.ID, nil, "referenced", nil); err != nil {
		t.Fatal(err)
	}
	planned, _, err := store.ListDedupGroups(ctx, scanJob.ID, false, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	keepPath := planned[0].KeepPath
	cleanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "clean:"+strconv.FormatInt(scanJob.ID, 10), "clean")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, cleanJob)
	if _, err := os.Stat(keepPath); err != nil {
		t.Fatalf("keeper path %q missing: %v", keepPath, err)
	}
	for _, file := range planned[0].Files {
		if filepath.Clean(file.Path) == filepath.Clean(keepPath) {
			// 保留成员的符号链接拼写仍然是同一个目录项，必须继续可用。
			for _, path := range file.AllPaths() {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("keeper spelling %q missing: %v", path, err)
				}
			}
			continue
		}
		for _, path := range file.AllPaths() {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("victim path %q still exists after cleanup: %v", path, err)
			}
		}
	}
	for _, id := range []int64{first.ID, second.ID} {
		record, err := store.GetDownload(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Clean(record.FilePath) != filepath.Clean(keepPath) {
			t.Fatalf("download %d path = %q, want %q", id, record.FilePath, keepPath)
		}
	}
}

func TestMediaDedupConsolidatesAssetReferences(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	manager, store, _ := newDedupTestManager(t, root)
	document := config.DefaultStorage(root)
	document.Enabled = true
	document, err := store.SaveStorageDocument(ctx, document)
	if err != nil {
		t.Fatal(err)
	}
	target := document.Targets[0]
	rule, _, err := document.Rule(config.AssetImage)
	if err != nil {
		t.Fatal(err)
	}
	data := archiveTestPNG(t)
	tweet := parser.TweetData{ID: "tweet-1", Author: parser.Author{ID: "author", ScreenName: "author"}}
	mediaA := parser.Media{ID: "media-a", Type: parser.MediaPhoto}
	mediaB := parser.Media{ID: "media-b", Type: parser.MediaPhoto}
	keyA, err := filestore.TemplatePath(rule, config.AssetImage, tweet, mediaA, 0, "png")
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := filestore.TemplatePath(rule, config.AssetImage, tweet, mediaB, 1, "png")
	if err != nil {
		t.Fatal(err)
	}
	pathA := filepath.Join(root, filepath.FromSlash(keyA))
	pathB := filepath.Join(root, filepath.FromSlash(keyB))
	writeDedupFile(t, pathA, data)
	writeDedupFile(t, pathB, data)
	assetA, err := store.CreateAsset(ctx, storage.Asset{ID: "asset-a", Kind: config.AssetImage, PolicyVersion: document.Version, TargetID: target.ID, TargetVersion: target.Version, Key: keyA, ContentHash: "hash-a", Size: int64(len(data)), ContentType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	assetB, err := store.CreateAsset(ctx, storage.Asset{ID: "asset-b", Kind: config.AssetImage, PolicyVersion: document.Version, TargetID: target.ID, TargetVersion: target.Version, Key: keyB, ContentHash: "hash-b", Size: int64(len(data)), ContentType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	archiveJob, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "author", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	mediaURLB := "https://pbs.twimg.com/media/media-b.png"
	recordB, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: archiveJob.ID, TweetID: "tweet-b", MediaURL: mediaURLB, FilePath: pathB, Bytes: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LinkDownloadAsset(ctx, recordB.ID, config.AssetImage, assetB.ID); err != nil {
		t.Fatal(err)
	}
	mediaKeyB := downloader.MediaIdentity(mediaURLB)
	if err := store.SetMediaAsset(ctx, storage.MediaAsset{MediaKey: mediaKeyB, Kind: config.AssetImage, AssetID: assetB.ID, Status: "ready", JobID: archiveJob.ID}); err != nil {
		t.Fatal(err)
	}
	recordA, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: archiveJob.ID, TweetID: "tweet-a", MediaURL: "https://pbs.twimg.com/media/media-a.png", FilePath: pathA, Bytes: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LinkDownloadAsset(ctx, recordA.ID, config.AssetImage, assetA.ID); err != nil {
		t.Fatal(err)
	}

	scanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "scan", "scan")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, scanJob)
	if _, _, err := store.PlanDedupCleanup(ctx, scanJob.ID, nil, "manual", map[int64]string{}); err == nil {
		// 没有手动保留路径时回退到引用策略，仍然可以规划。
		t.Log("manual plan without overrides fell back to referenced strategy")
	} else {
		t.Fatalf("plan failed: %v", err)
	}
	groups, _, err := store.ListDedupGroups(ctx, scanJob.ID, false, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 改为显式保留 a。
	if _, _, err := store.PlanDedupCleanup(ctx, scanJob.ID, nil, "manual", map[int64]string{groups[0].ID: pathA}); err != nil {
		t.Fatal(err)
	}
	cleanJob, err := store.CreateJob(ctx, storage.JobKindMediaDedup, "clean:"+strconv.FormatInt(scanJob.ID, 10), "clean")
	if err != nil {
		t.Fatal(err)
	}
	manager.processMediaDedup(ctx, ctx, cleanJob)
	if _, err := store.GetAsset(ctx, assetB.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("victim asset still exists: %v", err)
	}
	links, err := store.DownloadAssets(ctx, recordB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if links[config.AssetImage] != assetA.ID {
		t.Fatalf("download asset = %q, want %q", links[config.AssetImage], assetA.ID)
	}
	reused, err := store.GetMediaAsset(ctx, mediaKeyB, config.AssetImage)
	if err != nil {
		t.Fatal(err)
	}
	if reused == nil || reused.ID != assetA.ID {
		t.Fatalf("media asset = %+v, want %q", reused, assetA.ID)
	}
	record, err := store.GetDownload(ctx, recordB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(record.FilePath) != filepath.Clean(pathA) {
		t.Fatalf("record path = %q, want %q", record.FilePath, pathA)
	}
	if _, err := os.Stat(pathB); !os.IsNotExist(err) {
		t.Fatalf("victim file still exists: %v", err)
	}
}
