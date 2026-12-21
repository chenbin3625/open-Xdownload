package storage

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestCancelJobDeletesCheckpoints(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "cancel-cp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	job, err := store.CreateJob(ctx, JobKindFollowing, "alice", "following")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveJobCheckpoint(ctx, job.ID, []byte(`{"next":3}`)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveJobCheckpointTasks(ctx, job.ID, []byte(`[{"id":"u1"}]`)); err != nil {
		t.Fatal(err)
	}
	canceled, err := store.CancelJob(ctx, job.ID)
	if err != nil || canceled.Status != JobCanceled {
		t.Fatalf("CancelJob = %+v err=%v", canceled, err)
	}
	if _, ok, err := store.LoadJobCheckpoint(ctx, job.ID); err != nil || ok {
		t.Fatalf("job_checkpoints orphaned after CancelJob: ok=%v err=%v", ok, err)
	}
	if _, ok, err := store.LoadJobCheckpointTasks(ctx, job.ID); err != nil || ok {
		t.Fatalf("job_checkpoint_tasks orphaned after CancelJob: ok=%v err=%v", ok, err)
	}
}

func TestListTweetReplayPendingForJobAndLegacyArchivedAt(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "replay-job.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	jobA, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	jobB, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}

	tw1 := parser.TweetData{
		ID:        "100",
		Text:      "completed by A, pending for B",
		Author:    parser.Author{ID: "u42", ScreenName: "alice"},
		CreatedAt: time.Now().UTC().Add(-2 * time.Hour),
		Media:     []parser.Media{{ID: "m100", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/m100.jpg"}},
	}
	if err := store.ArchiveTweet(ctx, jobA.ID, tw1, "completed"); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, jobB.ID, tw1, "pending"); err != nil {
		t.Fatal(err)
	}

	// Verify archived_at is stored in sortable 30-char UTC format.
	var rawArchivedAt string
	if err := store.reader().GetContext(ctx, &rawArchivedAt, `SELECT '' || archived_at FROM tweets WHERE id = '100'`); err != nil {
		t.Fatal(err)
	}
	if !isSortableTimestamp(rawArchivedAt) {
		t.Fatalf("tweets.archived_at = %q, want sortable 30-char UTC layout", rawArchivedAt)
	}

	boundary := time.Now().UTC().Add(time.Minute)
	// Without jobID (jobID = 0), completed tweet is skipped.
	pendingAny, err := store.ListTweetReplayPending(ctx, "u42", "", boundary, 10)
	if err != nil || len(pendingAny) != 0 {
		t.Fatalf("ListTweetReplayPending = %+v err=%v, want empty", pendingAny, err)
	}
	// With jobID = jobB.ID, tweet with pending status in jobB IS returned.
	pendingB, err := store.ListTweetReplayPendingForJob(ctx, "u42", "", boundary, jobB.ID, 10)
	if err != nil || len(pendingB) != 1 || pendingB[0].ID != "100" {
		t.Fatalf("ListTweetReplayPendingForJob(jobB) = %+v err=%v, want [100]", pendingB, err)
	}

	// Also verify compatibility with legacy space-separated archived_at rows.
	if _, err := store.db.ExecContext(ctx, `UPDATE tweets SET archived_at = '2025-01-01 12:00:00+00:00' WHERE id = '100'`); err != nil {
		t.Fatal(err)
	}
	replay, err := store.ListTweetReplay(ctx, "u42", "", time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC), 10)
	if err != nil || len(replay) != 1 || replay[0].ID != "100" {
		t.Fatalf("ListTweetReplay legacy archived_at = %+v err=%v, want [100]", replay, err)
	}
}

func TestNoteArchivedTweetAuthorsColdCacheIncrementsGeneration(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "authors-cold.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID:        "1",
		Text:      "hello",
		Author:    parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice Old"},
		CreatedAt: time.Now().UTC(),
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}

	// Cold cache (!tweetAuthorsOK): archiving an updated author name with unchanged maxRowID
	// must still bump tweetAuthorsGen so any concurrent ListTweetAuthors cannot cache stale data.
	store.invalidateTweetAuthorsCache()
	genBefore := store.tweetAuthorsGen.Load()
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID:        "1",
		Text:      "hello updated",
		Author:    parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice New"},
		CreatedAt: time.Now().UTC(),
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	if genAfter := store.tweetAuthorsGen.Load(); genAfter <= genBefore {
		t.Fatalf("tweetAuthorsGen did not increment on cold cache update: before=%d after=%d", genBefore, genAfter)
	}
}

func TestTweetRelationsIndexConversationOrderAndLinkRelatedMedia(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "tweets-misc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. idx_tweet_relations_related_id must exist.
	var idxCount int
	if err := store.reader().GetContext(ctx, &idxCount, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_tweet_relations_related_id'`); err != nil || idxCount != 1 {
		t.Fatalf("idx_tweet_relations_related_id count = %d err=%v, want 1", idxCount, err)
	}

	// 2. ListConversationTweets with >100 tweets keeps chronological order when anchor is #105.
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindThread, Input: "1", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	items := make([]ArchiveTweetBatchItem, 0, 105)
	for i := 1; i <= 105; i++ {
		items = append(items, ArchiveTweetBatchItem{
			Tweet: parser.TweetData{
				ID:             fmt.Sprintf("%04d", i),
				ConversationID: "0001",
				Text:           fmt.Sprintf("msg %d", i),
				Author:         parser.Author{ID: "u1", ScreenName: "alice"},
				CreatedAt:      baseTime.Add(time.Duration(i) * time.Minute),
			},
			BodyStatus:  "archived",
			MediaStatus: "not_requested",
		})
	}
	if err := store.PrepareArchiveTweetsBatch(ctx, job.ID, items); err != nil {
		t.Fatal(err)
	}
	conv, err := store.ListConversationTweets(ctx, "0105")
	if err != nil {
		t.Fatal(err)
	}
	if len(conv) != 101 || conv[len(conv)-1].ID != "0105" {
		t.Fatalf("ListConversationTweets len=%d last=%q, want 101 ending with 0105", len(conv), conv[len(conv)-1].ID)
	}
	for i := 1; i < len(conv); i++ {
		if conv[i].CreatedAt.Before(conv[i-1].CreatedAt) {
			t.Fatalf("conversation not chronologically ordered at %d: %v < %v", i, conv[i].CreatedAt, conv[i-1].CreatedAt)
		}
	}

	// 3. LinkRelatedTweetMedia must not overwrite relatedMediaURL with "" when related item URL is empty.
	mediaURL := "https://pbs.twimg.com/media/shared.jpg"
	related := parser.TweetData{
		ID:        "rel-1",
		Author:    parser.Author{ID: "u2", ScreenName: "bob"},
		CreatedAt: baseTime,
		Media:     []parser.Media{{ID: "m-shared", Type: parser.MediaPhoto, URL: ""}},
	}
	root := parser.TweetData{
		ID:            "root-1",
		Author:        parser.Author{ID: "u1", ScreenName: "alice"},
		CreatedAt:     baseTime.Add(time.Minute),
		QuotedTweetID: related.ID,
		Media:         []parser.Media{{ID: "m-shared", Type: parser.MediaPhoto, URL: mediaURL}},
		Related:       []parser.TweetData{related},
	}
	if err := store.ArchiveTweet(ctx, job.ID, root, "pending"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID:    job.ID,
		TweetID:  root.ID,
		MediaURL: mediaURL,
		FilePath: filepath.Join(t.TempDir(), "shared.jpg"),
		Bytes:    10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.LinkRelatedTweetMedia(ctx, job.ID, root, root.Media[0]); err != nil {
		t.Fatal(err)
	}
	relTweet, err := store.GetTweet(ctx, related.ID)
	if err != nil || len(relTweet.Downloads) != 1 || relTweet.Downloads[0].MediaURL != mediaURL {
		t.Fatalf("related downloads = %+v err=%v, want MediaURL=%q", relTweet.Downloads, err, mediaURL)
	}
}

func TestDecodeHexMonthRejectsYear0001AndHasAnyFilterWhitespace(t *testing.T) {
	if _, ok := decodeHexMonth(hex.EncodeToString([]byte("0001-01"))); ok {
		t.Fatal("decodeHexMonth accepted 0001-01")
	}
	if m, ok := decodeHexMonth(hex.EncodeToString([]byte("2026-05"))); !ok || m != "2026-05" {
		t.Fatalf("decodeHexMonth(2026-05) = %q, %v", m, ok)
	}

	// Whitespace-only or invalid Retweets filters must match buildTweetWhereWithLegacy ("1=1").
	f := TweetFilter{Author: " @ ", From: "   ", To: "\t", MediaType: " ", Retweets: "all"}
	if f.HasAnyFilter() {
		t.Fatal("HasAnyFilter should be false for whitespace/no-op filter")
	}
	clause, args := buildTweetWhereWithLegacy(f, false)
	if clause != "1=1" || len(args) != 0 {
		t.Fatalf("buildTweetWhereWithLegacy = %q %v, want 1=1 []", clause, args)
	}
}

func TestPathStillReferencedWithReverseSymlinkAliases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires unix permissions")
	}
	ctx := t.Context()
	base := t.TempDir()
	realRoot := filepath.Join(base, "real")
	linkRoot := filepath.Join(base, "link")
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvDownloadDir, linkRoot)
	store, err := Open(filepath.Join(t.TempDir(), "rev-sym.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	realFile := filepath.Join(realRoot, "photo.jpg")
	linkFile := filepath.Join(linkRoot, "photo.jpg")
	if err := os.WriteFile(realFile, []byte("img"), 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindMediaURL, "u", "t")
	if err != nil {
		t.Fatal(err)
	}
	// Record DB row via SYMLINK path; check canonical REAL path -> must be recognized as referenced!
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID:    job.ID,
		TweetID:  "tw1",
		MediaURL: "https://pbs.twimg.com/media/sym.jpg",
		FilePath: linkFile,
		Bytes:    3,
	}); err != nil {
		t.Fatal(err)
	}
	docs, err := loadStorageDocumentsWith(ctx, store.reader())
	if err != nil {
		t.Fatal(err)
	}
	if ref, err := pathStillReferencedWith(ctx, store.reader(), docs, realFile); err != nil || !ref {
		t.Fatalf("pathStillReferencedWith(canonical realFile) = %v err=%v, want true", ref, err)
	}
	// Sidecars of referenced media must also report referenced.
	if ref, err := pathStillReferencedWith(ctx, store.reader(), docs, realFile+".json"); err != nil || !ref {
		t.Fatalf("pathStillReferencedWith(realFile.json) = %v err=%v, want true", ref, err)
	}
	if ref, err := pathStillReferencedWith(ctx, store.reader(), docs, realFile+videoPosterSuffix); err != nil || !ref {
		t.Fatalf("pathStillReferencedWith(realFile.preview.jpg) = %v err=%v, want true", ref, err)
	}
}

func TestCreateOnlineBackupValidationsAndPermissions(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, bad := range []string{"", "   ", filepath.Join(dir, "bad\x00.db"), dbPath, dbPath + "-wal"} {
		if err := store.CreateOnlineBackup(ctx, bad); !isValidationError(err) {
			t.Fatalf("CreateOnlineBackup(%q) err = %v, want validation error", bad, err)
		}
	}

	// Backup path with single quote works safely via parameterized VACUUM INTO ? and gets 0600 mode.
	dest := filepath.Join(dir, "backup'quote.db")
	if err := store.CreateOnlineBackup(ctx, dest); err != nil {
		t.Fatalf("CreateOnlineBackup: %v", err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Size() == 0 {
		t.Fatalf("backup file stat = %v err=%v", info, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("backup perms = %o, want 0600", info.Mode().Perm())
	}
}

func TestDeleteDownloadsAssetsSidecarsAndDeletedDownloadIDs(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv(config.EnvDownloadDir, root)
	store, err := Open(filepath.Join(t.TempDir(), "del-assets.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	doc, err := store.SaveStorageDocument(ctx, config.DefaultStorage(root))
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}

	// Create download linked to local asset + media_assets + sidecars.
	f1 := filepath.Join(root, "one.jpg")
	if err := os.WriteFile(f1, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f1+".json", []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, dl1, err := store.RecordDownloadedAsset(ctx, RecordDownloadedAssetInput{
		Asset: Asset{
			ID:            "asset-one",
			Kind:          config.AssetImage,
			PolicyVersion: doc.Version,
			TargetID:      doc.Targets[0].ID,
			TargetVersion: doc.Targets[0].Version,
			Key:           "one.jpg",
			Size:          5,
		},
		CreateAsset: true,
		MediaKey:    "mk-one",
		Kind:        config.AssetImage,
		JobID:       job.ID,
		TweetID:     "tw-1",
		MediaURL:    "https://pbs.twimg.com/media/one.jpg",
		FilePath:    f1,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := store.DeleteDownloads(ctx, []int64{dl1.ID, 999999}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedRecords != 1 || len(res.DeletedDownloadIDs) != 1 || res.DeletedDownloadIDs[0] != dl1.ID {
		t.Fatalf("DeletedDownloadIDs = %+v (records=%d), want [%d]", res.DeletedDownloadIDs, res.DeletedRecords, dl1.ID)
	}
	var assetCount, mediaAssetCount int
	if err := store.reader().GetContext(ctx, &assetCount, `SELECT COUNT(*) FROM assets WHERE id = 'asset-one'`); err != nil || assetCount != 0 {
		t.Fatalf("unreferenced asset not deleted: count=%d err=%v", assetCount, err)
	}
	if err := store.reader().GetContext(ctx, &mediaAssetCount, `SELECT COUNT(*) FROM media_assets WHERE asset_id = 'asset-one'`); err != nil || mediaAssetCount != 0 {
		t.Fatalf("unreferenced media_assets not deleted: count=%d err=%v", mediaAssetCount, err)
	}

	// DeleteLibraryItems(..., deleteFiles=false) on an asset:... download must NOT insert <cwd>/asset:... into library_hidden_files.
	dlAsset, err := store.CreateDownload(ctx, DownloadRecord{
		JobID:    job.ID,
		TweetID:  "tw-2",
		MediaURL: "https://pbs.twimg.com/media/remote.jpg",
		FilePath: "asset:s3-asset-1/remote.jpg",
		Bytes:    10,
	})
	if err != nil {
		t.Fatal(err)
	}
	delLibRes, err := store.DeleteLibraryItems(ctx, []int64{dlAsset.ID}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(delLibRes.DeletedDownloadIDs) != 1 || delLibRes.DeletedDownloadIDs[0] != dlAsset.ID {
		t.Fatalf("DeleteLibraryItems DeletedDownloadIDs = %+v, want [%d]", delLibRes.DeletedDownloadIDs, dlAsset.ID)
	}
	var hidden []string
	if err := store.reader().SelectContext(ctx, &hidden, `SELECT file_path FROM library_hidden_files`); err != nil {
		t.Fatal(err)
	}
	for _, h := range hidden {
		if strings.Contains(h, "asset:") {
			t.Fatalf("library_hidden_files polluted with asset path: %q", h)
		}
	}

	// removeFileWithinRoots must NOT remove symlinks.
	if runtime.GOOS != "windows" {
		target := filepath.Join(root, "real-target.jpg")
		sym := filepath.Join(root, "sym-link.jpg")
		if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, sym); err != nil {
			t.Fatal(err)
		}
		if removeFileWithinRoots(sym, []string{root}) {
			t.Fatal("removeFileWithinRoots removed a symlink")
		}
		if _, err := os.Lstat(sym); err != nil {
			t.Fatalf("symlink should still exist: %v", err)
		}
	}
}

func TestBuildDuplicatePlanLegacyKeeperAndMissingFileBytes(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv(config.EnvDownloadDir, root)
	store, err := Open(filepath.Join(t.TempDir(), "dup-legacy-keeper.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	doc, err := store.SaveStorageDocument(ctx, config.DefaultStorage(root))
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}

	legacyPath := filepath.Join(root, "legacy-keeper.jpg")
	assetPath := filepath.Join(root, "asset-dup.jpg")
	if err := os.WriteFile(legacyPath, []byte("1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(assetPath, []byte("1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Older legacy keeper (no assets).
	keeper, err := store.CreateDownload(ctx, DownloadRecord{
		JobID:       job.ID,
		TweetID:     "t1",
		MediaURL:    "https://pbs.twimg.com/media/k1.jpg",
		FilePath:    legacyPath,
		Bytes:       10,
		ContentHash: "hash-split",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Newer asset-backed duplicate with primary AssetImage.
	asset, err := store.CreateAsset(ctx, Asset{
		ID:            "dup-img-1",
		Kind:          config.AssetImage,
		PolicyVersion: doc.Version,
		TargetID:      doc.Targets[0].ID,
		TargetVersion: doc.Targets[0].Version,
		Key:           "asset-dup.jpg",
		ContentHash:   "hash-split",
		Size:          10,
	})
	if err != nil {
		t.Fatal(err)
	}
	dup, err := store.CreateDownload(ctx, DownloadRecord{
		JobID:       job.ID,
		TweetID:     "t2",
		MediaURL:    "https://pbs.twimg.com/media/d2.jpg",
		FilePath:    assetPath,
		Bytes:       10,
		ContentHash: "hash-split",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LinkDownloadAsset(ctx, dup.ID, config.AssetImage, asset.ID); err != nil {
		t.Fatal(err)
	}

	// Also create a second duplicate group whose duplicate local file is missing on disk.
	existKeep := filepath.Join(root, "keep-exist.jpg")
	if err := os.WriteFile(existKeep, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID:       job.ID,
		TweetID:     "t3",
		MediaURL:    "https://pbs.twimg.com/media/m1.jpg",
		FilePath:    existKeep,
		Bytes:       5,
		ContentHash: "hash-missing",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID:       job.ID,
		TweetID:     "t4",
		MediaURL:    "https://pbs.twimg.com/media/m2.jpg",
		FilePath:    filepath.Join(root, "missing-dup.jpg"),
		Bytes:       9999,
		ContentHash: "hash-missing",
	}); err != nil {
		t.Fatal(err)
	}

	// Preview: missing duplicate must contribute 0 reclaimable bytes (total = 10 from asset-dup.jpg only).
	preview, err := store.PreviewStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates, KeepStrategy: "oldest"})
	if err != nil {
		t.Fatal(err)
	}
	if preview.ReclaimableBytes != 10 {
		t.Fatalf("preview.ReclaimableBytes = %d, want 10 (missing file must report 0)", preview.ReclaimableBytes)
	}

	res, err := store.ExecuteStorageCleanup(ctx, CleanupRequest{Mode: CleanupModeDuplicates, KeepStrategy: "oldest", Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedFiles != 1 || res.ReclaimedBytes != 10 {
		t.Fatalf("ExecuteStorageCleanup(duplicates) = %+v, want 1 deleted file, 10 bytes", res)
	}
	// Legacy keeper must NOT have adopted primary AssetImage; dup's link and asset row must be gone.
	if keeperLinks, err := store.DownloadAssets(ctx, keeper.ID); err != nil || len(keeperLinks) != 0 {
		t.Fatalf("legacy keeper split-brain links = %+v err=%v, want empty", keeperLinks, err)
	}
	if dupLinks, err := store.DownloadAssets(ctx, dup.ID); err != nil || len(dupLinks) != 0 {
		t.Fatalf("dup links not unlinked = %+v err=%v, want empty", dupLinks, err)
	}
	if _, err := os.Stat(assetPath); !os.IsNotExist(err) {
		t.Fatalf("duplicate asset file should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(legacyPath); err != nil {
		t.Fatalf("legacy keeper file should remain: %v", err)
	}
}

func TestPruneNestedWalkRootsSymlinkedSubdirAndCacheContextErrors(t *testing.T) {
	if runtime.GOOS != "windows" {
		base := t.TempDir()
		realLong := filepath.Join(base, "very-long-real-root-directory")
		subDir := filepath.Join(realLong, "sub")
		shortLink := filepath.Join(base, "s")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(subDir, shortLink); err != nil {
			t.Fatal(err)
		}
		pruned := pruneNestedWalkRoots([]string{shortLink, realLong})
		if len(pruned) != 1 || pruned[0] != realLong {
			t.Fatalf("pruneNestedWalkRoots = %v, want [%s]", pruned, realLong)
		}
	}

	store, err := Open(filepath.Join(t.TempDir(), "cache-ctx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.GetCleanupOptions(canceledCtx); err == nil {
		t.Fatal("GetCleanupOptions(canceled) should return error")
	}
	if _, err := store.PreviewStorageCleanup(canceledCtx, CleanupRequest{Mode: CleanupModeCache, CacheTargets: []string{"thumbnails", "vacuum"}}); err == nil {
		t.Fatal("PreviewStorageCleanup(cache, canceled) should return error")
	}
	if _, err := store.ExecuteStorageCleanup(canceledCtx, CleanupRequest{Mode: CleanupModeCache, CacheTargets: []string{"avatars"}}); err == nil {
		t.Fatal("ExecuteStorageCleanup(cache, canceled) should return error")
	}
}

func TestArchivedMediaMultiWordFTSAndPageOverflow(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "media-fts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindTweetLink, ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID:     "500",
		Text:   "beautiful golden mountain sunrise ok",
		Author: parser.Author{ScreenName: "alice"},
		Media:  []parser.Media{{ID: "m500", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/m500.jpg"}},
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}

	// Non-adjacent multi-word search (long + short tokens) must match via splitTweetSearchTokens.
	page, err := store.ListArchivedMedia(ctx, "", 0, "", "beautiful sunrise ok", "", 1, 20)
	if err != nil || page.Pagination.Total != 1 || len(page.Items) != 1 || page.Items[0].TweetID != "500" {
		t.Fatalf("multi-word search = %+v err=%v, want tweet 500", page, err)
	}

	// Huge page number must not overflow (page-1)*pageSize.
	overflow, err := store.ListArchivedMedia(ctx, "", 0, "", "", "", math.MaxInt, 60)
	if err != nil || len(overflow.Items) != 0 || overflow.Pagination.Total != 1 {
		t.Fatalf("overflow page = %+v err=%v, want 0 items and total=1", overflow, err)
	}
}

func TestLibraryPageSymlinkedDownloadDirAndReservedUsernames(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-dl")
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	dlRoot := realRoot
	if runtime.GOOS != "windows" {
		dlRoot = filepath.Join(base, "link-dl")
		if err := os.Symlink(realRoot, dlRoot); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(config.EnvDownloadDir, dlRoot)
	store, err := Open(filepath.Join(t.TempDir(), "lib-sym.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Save storage target pointing to canonical realRoot while DownloadDir is symlinked dlRoot.
	doc, err := store.SaveStorageDocument(ctx, config.DefaultStorage(realRoot))
	if err != nil {
		t.Fatal(err)
	}
	assetFile := filepath.Join(realRoot, "asset-pic.jpg")
	if err := os.WriteFile(assetFile, []byte("img"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateAsset(ctx, Asset{
		ID:            "sym-asset-1",
		Kind:          config.AssetImage,
		PolicyVersion: doc.Version,
		TargetID:      doc.Targets[0].ID,
		TargetVersion: doc.Targets[0].Version,
		Key:           "asset-pic.jpg",
		Size:          3,
	}); err != nil {
		t.Fatal(err)
	}
	known := store.loadAssetKnownPaths(ctx, dlRoot)
	wantPath := filepath.Clean(filepath.Join(dlRoot, "asset-pic.jpg"))
	if _, ok := known[wantPath]; !ok {
		t.Fatalf("loadAssetKnownPaths missed symlinked DownloadDir asset %q: %+v", wantPath, known)
	}

	// Capitalized reserved usernames ("All", "Unknown") must be prefixed with "@" and not collide with "unknown".
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "All", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, sn, file string }{
		{"t-all", "All", "all.jpg"},
		{"t-unk", "Unknown", "unk.jpg"},
	} {
		p := filepath.Join(dlRoot, tc.file)
		if err := os.WriteFile(p, []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
			ID: tc.id, Author: parser.Author{ID: tc.id, ScreenName: tc.sn, Name: tc.sn}, CreatedAt: time.Now().UTC(),
		}, "completed"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateDownload(ctx, DownloadRecord{
			JobID: job.ID, TweetID: tc.id, MediaURL: "https://pbs.twimg.com/media/" + tc.file, FilePath: p, Bytes: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Add an unattributed orphan and an attributed orphan.
	unattrOrphan := filepath.Join(dlRoot, "orphan-no-user.jpg")
	if err := os.WriteFile(unattrOrphan, []byte("o"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.invalidateLibraryDownloadsCache()
	page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatal(err)
	}
	userValues := map[string]bool{}
	for _, u := range page.Users {
		userValues[u.Value] = true
	}
	if !userValues["@All"] || !userValues["@Unknown"] || !userValues["unknown"] {
		t.Fatalf("reserved username options = %+v, want @All, @Unknown, and unknown", page.Users)
	}

	// Consistency of filterLibraryOrphans when filter.User == "@": must NOT match attributed orphans.
	orphans := []DownloadRecord{
		{FilePath: filepath.Join(dlRoot, "alice/a.jpg"), UserScreenName: "alice"},
		{FilePath: filepath.Join(dlRoot, "none.jpg"), UserScreenName: ""},
	}
	gotOrphans := filterLibraryOrphans(orphans, normalizeLibraryFilter(LibraryFilter{User: "@"}))
	if len(gotOrphans) != 1 || gotOrphans[0].UserScreenName != "" {
		t.Fatalf("filterLibraryOrphans(User='@') = %+v, want only unattributed orphan", gotOrphans)
	}
}

func TestPreV20MigrationOrderingBackfillsIsRootBeforeScheduleRuns(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "pre-v20.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sched, err := store.CreateArchiveSchedule(ctx, ArchiveSchedule{
		Name:            "s1",
		Enabled:         true,
		IntervalMinutes: 60,
		Items:           []ArchiveScheduleItem{{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveTweets}},
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveTweets, Source: JobSourceSchedule})
	if err != nil {
		t.Fatal(err)
	}
	related := parser.TweetData{
		ID:        "rel-900",
		Text:      "quoted tweet",
		Author:    parser.Author{ID: "u-bob", ScreenName: "bob"},
		CreatedAt: time.Now().UTC().Add(-time.Hour),
	}
	root := parser.TweetData{
		ID:            "root-901",
		Text:          "alice quoting bob",
		Author:        parser.Author{ID: "u-alice", ScreenName: "alice"},
		CreatedAt:     time.Now().UTC(),
		QuotedTweetID: related.ID,
		Related:       []parser.TweetData{related},
	}
	if err := store.ArchiveTweet(ctx, job.ID, root, "not_requested"); err != nil {
		t.Fatal(err)
	}

	// Simulate pre-v20 state: all tweets default to is_root=1, schedule has last_job_ids,
	// and neither backfill_tweets_is_root nor backfill_archive_schedule_runs has run yet.
	if _, err := store.db.Exec(`
UPDATE tweets SET is_root = 1;
UPDATE archive_schedules SET last_job_ids = ?, last_run_at = ? WHERE id = ?;
DELETE FROM archive_schedule_runs;
DELETE FROM archive_schedule_run_jobs;
DELETE FROM archive_schedule_stats;
DELETE FROM schema_migrations WHERE name IN ('backfill_tweets_is_root', 'backfill_archive_schedule_runs');
PRAGMA user_version = 19;`, fmt.Sprintf("[%d]", job.ID), formatSortableTime(time.Now().UTC()), sched.ID); err != nil {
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

	runs, err := reopened.ListArchiveScheduleRuns(ctx, sched.ID, 1, 10)
	if err != nil || len(runs.Items) != 1 {
		t.Fatalf("ListArchiveScheduleRuns = %+v err=%v", runs, err)
	}
	// Only the 1 root tweet (NOT the related quoted tweet) must be counted!
	if runs.Items[0].Tweets != 1 || runs.Stats.Tweets != 1 {
		t.Fatalf("backfilled schedule tweets = run:%d stats:%d, want 1 (backfill_tweets_is_root must run first)", runs.Items[0].Tweets, runs.Stats.Tweets)
	}
}

func TestUpdateConfigProxyNullSentinelsScheduleEnrichAndJobFiles(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "config-misc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Seed proxy URL.
	if _, err := store.UpdateConfig(ctx, config.AppConfig{
		DownloadDir: t.TempDir(),
		ProxyURL:    "http://alice:pass@proxy.local:8080",
	}); err != nil {
		t.Fatal(err)
	}
	// SecretPlaceholder preserves existing ProxyURL.
	got, err := store.UpdateConfigPatch(ctx, map[string]json.RawMessage{
		"proxyUrl": json.RawMessage(`"` + config.SecretPlaceholder + `"`),
	})
	if err != nil || got.ProxyURL != "http://alice:pass@proxy.local:8080" {
		t.Fatalf("SecretPlaceholder patch = %q err=%v", got.ProxyURL, err)
	}
	// JSON null clears ProxyURL.
	got, err = store.UpdateConfigPatch(ctx, map[string]json.RawMessage{
		"proxyUrl": json.RawMessage(`null`),
	})
	if err != nil || got.ProxyURL != "" {
		t.Fatalf("null proxyUrl patch = %q err=%v, want empty", got.ProxyURL, err)
	}
	// Re-seed and clear via ClearSentinel.
	if _, err := store.UpdateConfigPatch(ctx, map[string]json.RawMessage{
		"proxyUrl": json.RawMessage(`"http://127.0.0.1:7890"`),
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.UpdateConfigPatch(ctx, map[string]json.RawMessage{
		"proxyUrl": json.RawMessage(`"` + config.ClearSentinel + `"`),
	})
	if err != nil || got.ProxyURL != "" {
		t.Fatalf("ClearSentinel proxyUrl patch = %q err=%v, want empty", got.ProxyURL, err)
	}

	// UpdateArchiveSchedule returns enriched run status/stats.
	sched, err := store.CreateArchiveSchedule(ctx, ArchiveSchedule{
		Name:            "enrich-test",
		Enabled:         true,
		IntervalMinutes: 60,
		Items:           []ArchiveScheduleItem{{Kind: JobKindUser, Input: "alice"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.CreateJobsForArchiveSchedule(ctx, sched, time.Now().UTC())
	if err != nil || len(jobs) != 1 {
		t.Fatalf("CreateJobsForArchiveSchedule = %+v err=%v", jobs, err)
	}
	sched.Name = "enrich-test-renamed"
	updatedSched, err := store.UpdateArchiveSchedule(ctx, sched)
	if err != nil {
		t.Fatal(err)
	}
	if updatedSched.Stats.Runs != 1 || updatedSched.LastRunStatus != "running" {
		t.Fatalf("UpdateArchiveSchedule did not enrich run status: status=%q stats=%+v", updatedSched.LastRunStatus, updatedSched.Stats)
	}

	// JobFiles selects starred and orders legacy timestamps properly.
	j := jobs[0]
	dOld, err := store.CreateDownload(ctx, DownloadRecord{JobID: j.ID, TweetID: "1", MediaURL: "https://pbs.twimg.com/media/a.jpg", FilePath: filepath.Join(t.TempDir(), "a.jpg")})
	if err != nil {
		t.Fatal(err)
	}
	dNew, err := store.CreateDownload(ctx, DownloadRecord{JobID: j.ID, TweetID: "2", MediaURL: "https://pbs.twimg.com/media/b.jpg", FilePath: filepath.Join(t.TempDir(), "b.jpg")})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetDownloadStarred(ctx, dNew.ID, true); err != nil {
		t.Fatal(err)
	}
	// Inject legacy space-separated timestamp on dNew that is actually NEWER than dOld's ISO T timestamp.
	if _, err := store.db.ExecContext(ctx, `UPDATE downloads SET created_at = '2026-01-01T10:00:00.000000000Z' WHERE id = ?`, dOld.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE downloads SET created_at = '2026-01-01 12:00:00+00:00' WHERE id = ?`, dNew.ID); err != nil {
		t.Fatal(err)
	}
	dls, _, _, err := store.JobFiles(ctx, j.ID)
	if err != nil || len(dls) != 2 {
		t.Fatalf("JobFiles = %+v err=%v", dls, err)
	}
	if dls[0].ID != dNew.ID || !dls[0].Starred || dls[1].ID != dOld.ID || dls[1].Starred {
		t.Fatalf("JobFiles ordering/starred wrong: %+v", dls)
	}
}

func TestNormalizeParentDirS3AndEnsureRetryEntityAndChunkedJobLists(t *testing.T) {
	ctx := t.Context()
	// s3: prefix must never be passed through filepath.Abs / CWD-prefixed.
	got, err := normalizeParentDir("s3:my-target/users/")
	if err != nil || got != "s3:my-target/users" {
		t.Fatalf("normalizeParentDir(s3:) = %q err=%v", got, err)
	}
	got2, err := normalizeParentDir("s3://bucket/prefix/")
	if err != nil || got2 != "s3://bucket/prefix" {
		t.Fatalf("normalizeParentDir(s3://) = %q err=%v", got2, err)
	}

	store, err := Open(filepath.Join(t.TempDir(), "s3-retry-chunk.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	store.libraryStale.Store(false)
	entID, err := store.EnsureRetryEntity(ctx, "u-s3", "s3user", "S3 User", "s3:target1/path/")
	if err != nil || entID == 0 {
		t.Fatalf("EnsureRetryEntity = %d err=%v", entID, err)
	}
	if !store.libraryStale.Load() {
		t.Fatal("EnsureRetryEntity should mark library cache stale on new user/entity insert")
	}
	var parentDir string
	if err := store.reader().GetContext(ctx, &parentDir, `SELECT parent_dir FROM user_entities WHERE id = ?`, entID); err != nil || parentDir != "s3:target1/path" {
		t.Fatalf("user_entities.parent_dir = %q err=%v, want s3:target1/path", parentDir, err)
	}

	// Chunked ListDownloadsForJobs and ListFailedMediaForJobs with >1000 job IDs.
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "1", MediaURL: "https://pbs.twimg.com/media/c1.jpg", FilePath: filepath.Join(t.TempDir(), "c1.jpg")}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateFailedMedia(ctx, FailedMedia{JobID: job.ID, MediaURL: "https://pbs.twimg.com/media/f1.jpg", Error: "500"}); err != nil {
		t.Fatal(err)
	}
	manyIDs := make([]int64, 1200)
	for i := range manyIDs {
		manyIDs[i] = int64(10000 + i)
	}
	manyIDs[1100] = job.ID
	dls, err := store.ListDownloadsForJobs(ctx, manyIDs)
	if err != nil || len(dls) != 1 {
		t.Fatalf("ListDownloadsForJobs(>1000) = %d err=%v, want 1", len(dls), err)
	}
	fms, err := store.ListFailedMediaForJobs(ctx, manyIDs)
	if err != nil || len(fms) != 1 {
		t.Fatalf("ListFailedMediaForJobs(>1000) = %d err=%v, want 1", len(fms), err)
	}
}

func TestXAccountRequestBlockReasonAndManualDeactivatedEnvAccount(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "xacc-reason.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc, err := store.CreateXAccount(ctx, XAccount{AuthToken: "t-reason", CSRFToken: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	until := now.Add(30 * time.Minute)
	if err := store.LockXAccount(ctx, acc.ID, "*", until, ProxyQuotaLockReason); err != nil {
		t.Fatal(err)
	}
	block, err := store.XAccountRequestBlock(ctx, acc.ID, "UserTweets", now)
	if err != nil || block.Reason != ProxyQuotaLockReason {
		t.Fatalf("XAccountRequestBlock = %+v err=%v, want Reason=%q", block, err, ProxyQuotaLockReason)
	}
	blocks, err := store.XAccountRequestBlocks(ctx, "UserTweets", now)
	if err != nil || blocks[acc.ID].Reason != ProxyQuotaLockReason {
		t.Fatalf("XAccountRequestBlocks = %+v err=%v, want Reason=%q", blocks, err, ProxyQuotaLockReason)
	}

	// Manually deactivated env account must NOT reclaim primary on restart when credentials are unchanged.
	if err := store.SyncEnvXAccounts(ctx, []EnvXAccount{{AuthToken: "env-a", CSRFToken: "env-c", Primary: true}}); err != nil {
		t.Fatal(err)
	}
	accounts, err := store.ListXAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var envID int64
	for _, a := range accounts {
		if a.AuthToken == "env-a" {
			envID = a.ID
		}
	}
	inactive := false
	if _, err := store.UpdateXAccount(ctx, envID, XAccountPatch{Active: &inactive}); err != nil {
		t.Fatal(err)
	}
	makePrimary := true
	if _, err := store.UpdateXAccount(ctx, acc.ID, XAccountPatch{IsPrimary: &makePrimary}); err != nil {
		t.Fatal(err)
	}
	// Simulate restart with unchanged env credentials.
	if err := store.SyncEnvXAccounts(ctx, []EnvXAccount{{AuthToken: "env-a", CSRFToken: "env-c", Primary: true}}); err != nil {
		t.Fatal(err)
	}
	envAfter, err := store.GetXAccount(ctx, envID)
	if err != nil || envAfter.Active || envAfter.IsPrimary {
		t.Fatalf("manually deactivated env account stole primary: %+v err=%v", envAfter, err)
	}
	dbAfter, err := store.GetXAccount(ctx, acc.ID)
	if err != nil || !dbAfter.IsPrimary {
		t.Fatalf("active db primary was displaced: %+v err=%v", dbAfter, err)
	}
}

func TestWebhooksBlockedHostSentinelsAndErrorRedaction(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "webhooks-sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Blocked hosts (IMDS / unspecified / link-local) must be rejected.
	for _, blocked := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://0.0.0.0/hook",
		"http://metadata.google.internal/computeMetadata/v1/",
	} {
		if _, err := store.CreateWebhook(ctx, Webhook{Name: "bad", URL: blocked}); !isValidationError(err) {
			t.Fatalf("CreateWebhook(%q) err = %v, want validation error", blocked, err)
		}
	}

	// Sentinel secrets rejected on CreateWebhook.
	for _, badSecret := range []string{config.SecretPlaceholder, config.ClearSentinel} {
		if _, err := store.CreateWebhook(ctx, Webhook{Name: "s", URL: "https://example.com/hook", Secret: badSecret}); !isValidationError(err) {
			t.Fatalf("CreateWebhook(secret=%q) err = %v, want validation error", badSecret, err)
		}
	}

	// Secret trimmed on create; LastError scrubbed of credentials & secret on Redacted() / RecordWebhookDelivery().
	wh, err := store.CreateWebhook(ctx, Webhook{
		Name:   "ok",
		URL:    "https://botuser:botpass@example.com/hook/path123",
		Secret: "  my-hmac-secret  ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if wh.Secret != "my-hmac-secret" {
		t.Fatalf("secret not trimmed: %q", wh.Secret)
	}
	if err := store.RecordWebhookDelivery(ctx, wh.ID, "failed",
		"Post https://botuser:botpass@example.com/hook/path123 failed with my-hmac-secret", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.GetWebhook(ctx, wh.ID)
	if err != nil {
		t.Fatal(err)
	}
	redacted := loaded.Redacted()
	if strings.Contains(redacted.LastError, "botpass") || strings.Contains(redacted.LastError, "my-hmac-secret") {
		t.Fatalf("LastError leaked secret/userinfo: %q", redacted.LastError)
	}
	// Path token preserved in URL (only userinfo masked).
	if !strings.Contains(redacted.URL, "/hook/path123") || strings.Contains(redacted.URL, "botpass") {
		t.Fatalf("Redacted URL = %q, want userinfo masked and path preserved", redacted.URL)
	}
}

func TestScheduleRunMessageFilterBackfillConflictAndStorageVerCacheBound(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "sched-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. syncArchiveScheduleRunJobTx skips empty error/message on earlier job and picks non-empty from later job.
	sched, err := store.CreateArchiveSchedule(ctx, ArchiveSchedule{
		Name:            "multi-item",
		Enabled:         true,
		IntervalMinutes: 60,
		Items: []ArchiveScheduleItem{
			{Kind: JobKindUser, Input: "alice"},
			{Kind: JobKindUser, Input: "bob"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.CreateJobsForArchiveSchedule(ctx, sched, time.Now().UTC())
	if err != nil || len(jobs) != 2 {
		t.Fatalf("CreateJobsForArchiveSchedule = %+v err=%v", jobs, err)
	}
	jobs[0].Status = JobFailed
	jobs[0].Message = ""
	jobs[0].Error = ""
	if err := store.UpdateJob(ctx, jobs[0]); err != nil {
		t.Fatal(err)
	}
	jobs[1].Status = JobCompleted
	jobs[1].Message = "完成 3 条"
	jobs[1].Error = ""
	if err := store.UpdateJob(ctx, jobs[1]); err != nil {
		t.Fatal(err)
	}
	runs, err := store.ListArchiveScheduleRuns(ctx, sched.ID, 1, 10)
	if err != nil || len(runs.Items) != 1 || runs.Items[0].Message != "完成 3 条" {
		t.Fatalf("run message = %q (runs=%+v err=%v), want '完成 3 条'", runs.Items[0].Message, runs.Items, err)
	}

	// 2. storageVerCache stays bounded at maxStorageVerCacheEntries (256).
	store.storageVerMu.Lock()
	for v := int64(1); v <= maxStorageVerCacheEntries+50; v++ {
		store.cacheStorageVersionLocked(config.StorageDocument{Version: v})
	}
	cacheLen := len(store.storageVerCache)
	_, hasOldest := store.storageVerCache[1]
	_, hasNewest := store.storageVerCache[maxStorageVerCacheEntries+50]
	store.storageVerMu.Unlock()
	if cacheLen != maxStorageVerCacheEntries || hasOldest || !hasNewest {
		t.Fatalf("storageVerCache len=%d hasOldest=%v hasNewest=%v, want len=%d oldest evicted newest kept",
			cacheLen, hasOldest, hasNewest, maxStorageVerCacheEntries)
	}
}
