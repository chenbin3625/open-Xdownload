package jobs

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// 真实的历史资源迁移只更新 download_assets。迁移后的新文件不能被维护扫描列为孤儿或被
// delete_orphans 删除；旧文件移走后，资产仍可读的记录也不能被判为断链。
func TestMaintenanceKeepsFilesFromHistoricalAssetMigration(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "review.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root, MaxConcurrency: 1}); err != nil {
		t.Fatal(err)
	}
	source, err := store.CreateJob(ctx, storage.JobKindMediaURL, "legacy", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(root, "old.png")
	if err := os.WriteFile(old, archiveTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	record, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: source.ID, TweetID: "10", MediaURL: "https://pbs.twimg.com/media/old.png", FilePath: old})
	if err != nil {
		t.Fatal(err)
	}
	doc := config.DefaultStorage(filepath.Join(root, "migrated"))
	doc.Enabled = true
	doc, err = store.SaveStorageDocument(ctx, doc)
	if err != nil {
		t.Fatal(err)
	}
	migration, err := store.CreateJob(ctx, storage.JobKindAssetMigration, "historical-assets", "migration")
	if err != nil {
		t.Fatal(err)
	}
	NewManager(store, parser.NewService(), NewEventBus()).processAssetMigration(ctx, ctx, migration)
	links, err := store.DownloadAssets(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	asset, err := store.GetAsset(ctx, links[config.AssetImage])
	if err != nil {
		t.Fatal(err)
	}
	_, target, err := doc.Rule(config.AssetImage)
	if err != nil {
		t.Fatal(err)
	}
	newPath := filepath.Join(target.Root, filepath.FromSlash(asset.Key))
	if _, err := os.Stat(newPath); err != nil {
		t.Fatal(err)
	}

	scan, err := store.ScanMaintenance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, orphan := range scan.OrphanFiles {
		if orphan.FilePath == newPath {
			t.Fatalf("migrated asset %s listed as orphan", newPath)
		}
	}

	if err := os.Rename(old, old+".bak"); err != nil {
		t.Fatal(err)
	}
	scan, err = store.ScanMaintenance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if scan.BrokenCount != 0 {
		t.Fatalf("broken = %d, want 0 while migrated asset is readable", scan.BrokenCount)
	}
	if err := os.Rename(old+".bak", old); err != nil {
		t.Fatal(err)
	}

	if _, err := store.RunMaintenanceCleanup(ctx, "delete_orphans"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("delete_orphans removed migrated asset: %v", err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("delete_orphans removed tracked legacy file: %v", err)
	}
}

// 孤儿导入计算哈希期间，调度器不能领取到导入任务；最终任务应为已完成。
func TestImportOrphansJobNotClaimedByScheduler(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	m, s, _ := newDedupTestManager(t, root)
	path := filepath.Join(root, "clip.mp4")
	if err := os.WriteFile(path, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 稀疏大文件让哈希阶段持续一段时间，覆盖调度器在此期间轮询的窗口。
	if err := os.Truncate(path, 256<<20); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		res storage.MaintenanceCleanupResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := s.RunMaintenanceCleanup(ctx, "import_orphans")
		done <- outcome{res, err}
	}()
	var claimed []int64
	var result outcome
poll:
	for {
		select {
		case result = <-done:
			break poll
		default:
		}
		jobs, err := s.ClaimPendingJobs(ctx, 4)
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs {
			claimed = append(claimed, job.ID)
			m.process(ctx, ctx, job)
		}
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.res.Affected != 1 || result.res.CreatedBackupJob == 0 {
		t.Fatalf("import result = %+v", result.res)
	}
	if slices.Contains(claimed, result.res.CreatedBackupJob) {
		t.Errorf("scheduler claimed import job %d", result.res.CreatedBackupJob)
	}
	job, err := s.GetJob(ctx, result.res.CreatedBackupJob)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != storage.JobCompleted {
		t.Fatalf("import job status = %s error = %q, want completed", job.Status, job.Error)
	}
	if more, err := s.ClaimPendingJobs(ctx, 4); err != nil || len(more) != 0 {
		t.Fatalf("pending jobs after import = %v %v", more, err)
	}
}
