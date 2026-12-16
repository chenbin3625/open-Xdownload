package jobs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// 迁移按历史哈希命中已有资产时，必须校验目标内容；内容已损坏（同大小不同内容）
// 的资产不能被复用，应重新写入并关联到内容正确的资产。
func TestAssetMigrationDoesNotReuseCorruptedHashMatch(t *testing.T) {
	root := t.TempDir()
	m, s, _ := newDedupTestManager(t, root)
	ctx := t.Context()
	doc, err := s.SaveStorageDocument(ctx, config.DefaultStorage(root))
	if err != nil {
		t.Fatal(err)
	}
	target := doc.Targets[0]
	source, err := s.CreateJob(ctx, storage.JobKindMediaURL, "legacy", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(root, "old.jpg")
	if err := os.WriteFile(legacy, []byte("valid"), 0o600); err != nil {
		t.Fatal(err)
	}
	hash, err := hashDedupFile(ctx, legacy)
	if err != nil {
		t.Fatal(err)
	}
	// 目标资产文件大小相同但内容已损坏。
	if err := os.WriteFile(filepath.Join(root, "target.jpg"), []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt, err := s.CreateAsset(ctx, storage.Asset{ID: "a1", Kind: config.AssetImage, PolicyVersion: doc.Version, TargetID: target.ID, TargetVersion: target.Version, Key: "target.jpg", Size: 5, ContentHash: hash})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := verifyStoredAsset(ctx, target, corrupt); err != nil || ok {
		t.Fatalf("前置条件：资产应校验失败, ok=%v err=%v", ok, err)
	}
	record, err := s.CreateDownload(ctx, storage.DownloadRecord{JobID: source.ID, TweetID: "10", MediaURL: "https://pbs.twimg.com/media/old.jpg", FilePath: legacy, Bytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	migration, err := s.CreateJob(ctx, storage.JobKindAssetMigration, "historical-assets", "migration")
	if err != nil {
		t.Fatal(err)
	}
	m.processAssetMigration(ctx, ctx, migration)

	job, err := s.GetJob(ctx, migration.ID)
	if err != nil {
		t.Fatal(err)
	}
	links, err := s.DownloadAssets(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	linkedID := links[config.AssetImage]
	if linkedID == "" {
		t.Fatalf("迁移后没有关联资产, status=%s error=%s", job.Status, job.Error)
	}
	linked, err := s.GetAsset(ctx, linkedID)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := verifyStoredAsset(ctx, target, linked)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("迁移关联了内容损坏的资产 %s (key=%s), status=%s", linked.ID, linked.Key, job.Status)
	}
	data, err := os.ReadFile(filepath.Join(target.Root, filepath.FromSlash(linked.Key)))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "valid" {
		t.Fatalf("关联资产内容=%q, 期望 valid", data)
	}
}
