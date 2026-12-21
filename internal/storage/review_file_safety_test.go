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

func TestCloneStorageDocumentDeepCopiesSeparateFolderAndBatchHide(t *testing.T) {
	ctx := t.Context()
	s, root := openFileSafetyStore(t)

	// cloneStorageDocument deep-copies SeparateFolder pointers.
	defFlag := true
	ruleFlag := false
	src := config.StorageDocument{
		Default: config.AssetRule{SeparateFolder: &defFlag},
		Rules:   map[config.AssetKind]config.AssetRule{config.AssetImage: {SeparateFolder: &ruleFlag}},
	}
	cloned := cloneStorageDocument(src)
	*src.Default.SeparateFolder = false
	r := src.Rules[config.AssetImage]
	*r.SeparateFolder = true
	if cloned.Default.SeparateFolder == nil || !*cloned.Default.SeparateFolder {
		t.Fatalf("cloned default SeparateFolder mutated: %+v", cloned.Default.SeparateFolder)
	}
	if cloned.Rules[config.AssetImage].SeparateFolder == nil || *cloned.Rules[config.AssetImage].SeparateFolder {
		t.Fatalf("cloned rule SeparateFolder mutated: %+v", cloned.Rules[config.AssetImage].SeparateFolder)
	}

	// deleteTweetsTx cleans up media_context and tweet_relations.related_id.
	job, err := s.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	tw1 := parser.TweetData{ID: "901", Text: "parent", Author: parser.Author{ID: "u1", ScreenName: "alice"}, CreatedAt: time.Now()}
	tw2 := parser.TweetData{ID: "902", Text: "target", Author: parser.Author{ID: "u1", ScreenName: "alice"}, CreatedAt: time.Now(),
		Media: []parser.Media{{ID: "m902", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/m902.jpg"}}}
	if err := s.ArchiveTweet(ctx, job.ID, tw1, "not_requested"); err != nil {
		t.Fatal(err)
	}
	if err := s.ArchiveTweet(ctx, job.ID, tw2, "not_requested"); err != nil {
		t.Fatal(err)
	}
	if err := s.RememberMediaContext(ctx, tw2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO tweet_relations(tweet_id, related_id, relation) VALUES ('901', '902', 'reply')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteTweets(ctx, []string{"902"}, false); err != nil {
		t.Fatal(err)
	}
	var ctxCount, relCount int
	if err := s.reader().GetContext(ctx, &ctxCount, `SELECT COUNT(*) FROM media_context WHERE tweet_id = '902'`); err != nil || ctxCount != 0 {
		t.Fatalf("media_context not cleaned: %d err=%v", ctxCount, err)
	}
	if err := s.reader().GetContext(ctx, &relCount, `SELECT COUNT(*) FROM tweet_relations WHERE related_id = '902'`); err != nil || relCount != 0 {
		t.Fatalf("tweet_relations.related_id not cleaned: %d err=%v", relCount, err)
	}

	// Batch DeleteDownloads(..., false) hides unreferenced absolute paths, skips shared/asset/relative paths.
	unshared := filepath.Join(root, "hide-me.jpg")
	shared := filepath.Join(root, "keep-visible.jpg")
	d1, err := s.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "901", MediaURL: "https://pbs.twimg.com/media/h1.jpg", FilePath: unshared, Bytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := s.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "901", MediaURL: "https://pbs.twimg.com/media/h2.jpg", FilePath: shared, Bytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "901", MediaURL: "https://pbs.twimg.com/media/h3.jpg", FilePath: shared, Bytes: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteDownloads(ctx, []int64{d1.ID, d2.ID}, false); err != nil {
		t.Fatal(err)
	}
	var hidden []string
	if err := s.reader().SelectContext(ctx, &hidden, `SELECT file_path FROM library_hidden_files`); err != nil {
		t.Fatal(err)
	}
	if len(hidden) != 1 || hidden[0] != unshared {
		t.Fatalf("library_hidden_files = %v, want [%s]", hidden, unshared)
	}

	// removeDeletedDownloadFiles deletes sidecars even when primary file is already missing.
	gone := filepath.Join(root, "already-gone.mp4")
	writeFileSafetyFile(t, gone+".json", "{}")
	writeFileSafetyFile(t, gone+videoPosterSuffix, "poster")
	delRes := DeleteResult{}
	s.removeDeletedDownloadFiles(ctx, []string{gone}, &delRes)
	for _, side := range []string{gone + ".json", gone + videoPosterSuffix} {
		if _, err := os.Stat(side); !os.IsNotExist(err) {
			t.Fatalf("sidecar %s should be removed when primary missing, err=%v", side, err)
		}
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
