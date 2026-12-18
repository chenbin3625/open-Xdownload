package storage

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func openFileSafetyStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv(config.EnvDownloadDir, root)
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, root
}

func writeFileSafetyFile(t *testing.T, path string, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// 两条下载记录通过 download_assets 共享同一资产文件；删除其中一条不能删掉物理文件。
func TestDeleteDownloadsKeepsAssetSharedViaLinks(t *testing.T) {
	ctx := t.Context()
	s, root := openFileSafetyStore(t)
	doc, err := s.SaveStorageDocument(ctx, config.DefaultStorage(root))
	if err != nil {
		t.Fatal(err)
	}
	job, err := s.CreateJob(ctx, JobKindMediaURL, "x", "x")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "shared.jpg")
	writeFileSafetyFile(t, file, "photo")
	a, err := s.CreateAsset(ctx, Asset{ID: "a1", Kind: config.AssetImage, PolicyVersion: doc.Version, TargetID: doc.Targets[0].ID, TargetVersion: doc.Targets[0].Version, Key: "shared.jpg", Size: 5})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i, p := range []string{file, filepath.Join(root, "legacy.jpg")} {
		d, err := s.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: []string{"1", "2"}[i], MediaURL: "https://pbs.twimg.com/media/301.jpg", FilePath: p, Bytes: 5})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.LinkDownloadAsset(ctx, d.ID, config.AssetImage, a.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
	}
	res, err := s.DeleteDownloads(ctx, ids[:1], true)
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedRecords != 1 || res.DeletedFiles != 0 || res.SkippedFiles != 1 {
		t.Fatalf("result = %+v, want 1 record deleted and shared file skipped", res)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("shared asset file removed: %v", err)
	}

	// 最后一条关联也删除后，文件不再被引用，可以删除。
	writeFileSafetyFile(t, filepath.Join(root, "legacy.jpg"), "photo")
	res, err = s.DeleteDownloads(ctx, ids[1:], true)
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedFiles != 1 {
		t.Fatalf("final delete = %+v, want legacy file removed", res)
	}
}

// DeleteTweets 失败回滚时，下载记录与本地文件都必须保留。
func TestDeleteTweetsRollbackKeepsDownloadsAndFiles(t *testing.T) {
	ctx := t.Context()
	s, root := openFileSafetyStore(t)
	job, err := s.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	tw := parser.TweetData{ID: "301", Text: "example", Author: parser.Author{ID: "u1", ScreenName: "alice"}, CreatedAt: time.Now()}
	if err := s.ArchiveTweet(ctx, job.ID, tw, "completed"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file.jpg")
	writeFileSafetyFile(t, file, "photo")
	d, err := s.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: tw.ID, MediaURL: "https://pbs.twimg.com/media/301.jpg", FilePath: file, Bytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER review_abort BEFORE DELETE ON tweets BEGIN SELECT RAISE(ABORT, 'test failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteLibraryDownload(ctx, d.ID, true, true); err == nil {
		t.Fatal("expected combined download and tweet deletion to fail")
	}
	if _, err := s.DeleteTweets(ctx, []string{tw.ID}, true); err == nil {
		t.Fatal("expected tweet deletion to fail")
	}
	if _, err := s.GetTweet(ctx, tw.ID); err != nil {
		t.Fatalf("tweet missing after rollback: %v", err)
	}
	if got, err := s.GetDownload(ctx, d.ID); err != nil || got == nil {
		t.Fatalf("download missing after rollback: %v %v", got, err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("file removed although deletion rolled back: %v", err)
	}

	if _, err := s.db.Exec(`DROP TRIGGER review_abort`); err != nil {
		t.Fatal(err)
	}
	res, err := s.DeleteTweets(ctx, []string{tw.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedRecords != 1 || res.DeletedFiles != 1 {
		t.Fatalf("result = %+v, want tweet and file deleted", res)
	}
	if got, err := s.GetDownload(ctx, d.ID); err != nil || got != nil {
		t.Fatalf("download should be deleted with its tweet: %v %v", got, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("file should be removed after commit, stat err = %v", err)
	}
}
