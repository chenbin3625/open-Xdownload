package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestTweetsFTSTrigramRowIDAlignmentSearchAndMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fts.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	tweets := []parser.TweetData{
		{
			ID: "tw-1", Text: "Golang #golang introductory concurrency patterns", CreatedAt: t0,
			Author: parser.Author{ID: "u1", Name: "Alice", ScreenName: "alice"},
			Media:  []parser.Media{{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/1.jpg", AltText: "Goroutine scheduler diagram"}},
		},
		{
			ID: "tw-2", Text: "深入理解 Go 并发模式与内存模型 正文内容", CreatedAt: t0.Add(time.Minute),
			Author: parser.Author{ID: "u2", Name: "张三", ScreenName: "zhangsan"},
		},
		{
			ID: "tw-3", Text: "Rust ownership and c++ templates", CreatedAt: t0.Add(2 * time.Minute),
			Author: parser.Author{ID: "u3", Name: "Bob", ScreenName: "bob"},
		},
	}
	for _, tw := range tweets {
		if err := store.ArchiveTweet(ctx, job.ID, tw, "completed"); err != nil {
			t.Fatal(err)
		}
	}

	// 更新指标且没有新 alt text 时，FTS 内容表不应收到插入。
	if _, err := store.db.Exec(`CREATE TRIGGER reject_fts_rewrite BEFORE INSERT ON tweets_fts_content
WHEN NEW.c0 = 'tw-1' BEGIN SELECT RAISE(ABORT, 'unexpected FTS rewrite'); END`); err != nil {
		t.Fatal(err)
	}
	metricsOnly := tweets[0]
	metricsOnly.Media = nil
	metricsOnly.Metrics = &parser.TweetMetrics{Likes: 42}
	if err := store.ArchiveTweet(ctx, job.ID, metricsOnly, "completed"); err != nil {
		t.Fatalf("archive metrics update: %v", err)
	}
	var likes int64
	if err := store.db.Get(&likes, `SELECT like_count FROM tweets WHERE id = 'tw-1'`); err != nil || likes != 42 {
		t.Fatalf("stored likes = %d, want 42, err = %v", likes, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER reject_fts_rewrite`); err != nil {
		t.Fatal(err)
	}

	// Upsert tw-1 (empty alt_texts in update should preserve existing alt_texts in both tweets and tweets_fts).
	updated := metricsOnly
	updated.Text = "Golang #golang updated concurrency patterns"
	if err := store.ArchiveTweet(ctx, job.ID, updated, "completed"); err != nil {
		t.Fatal(err)
	}
	oldPage, err := store.ListTweets(ctx, TweetFilter{Search: "introductory"})
	if err != nil || len(oldPage.Items) != 0 {
		t.Fatalf("replaced body still searchable: %+v err=%v", oldPage.Items, err)
	}

	// 推文内容不变时，重新归档也应补齐缺失的 FTS 行。
	if _, err := store.db.Exec(`DELETE FROM tweets_fts WHERE rowid = (SELECT rowid FROM tweets WHERE id = 'tw-1')`); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, job.ID, updated, "completed"); err != nil {
		t.Fatal(err)
	}

	// Verify tweets_fts.rowid strictly equals tweets.rowid.
	var misaligned int
	if err := store.db.Get(&misaligned, `
		SELECT COUNT(*) FROM tweets t
		WHERE NOT EXISTS (SELECT 1 FROM tweets_fts f WHERE f.rowid = t.rowid AND f.tweet_id = t.id)`); err != nil {
		t.Fatal(err)
	}
	if misaligned != 0 {
		t.Fatalf("misaligned tweets_fts rowids = %d, want 0", misaligned)
	}

	// Verify trigram search cases: case-insensitive ASCII, alt_texts, punctuation, CJK 3+ runes, CJK 2 runes, mixed short+long tokens.
	cases := []struct {
		search string
		wantID string
	}{
		{"GOROUTINE", "tw-1"},
		{"#golang", "tw-1"},
		{"updated", "tw-1"},
		{"concurrency patterns", "tw-1"},
		{"并发模式", "tw-2"},
		{"正文", "tw-2"},
		{"Go 并发模式", "tw-2"},
		{"c++", "tw-3"},
		{"zhangsan", "tw-2"},
	}
	for _, tc := range cases {
		page, err := store.ListTweets(ctx, TweetFilter{Search: tc.search})
		if err != nil {
			t.Fatalf("search %q: %v", tc.search, err)
		}
		if len(page.Items) != 1 || page.Items[0].ID != tc.wantID {
			t.Fatalf("search %q got %v, want [%s]", tc.search, page.Items, tc.wantID)
		}
	}

	// Verify EXPLAIN QUERY PLAN for >= 3-rune search uses tweets_fts without unindexed OR fallback.
	clause, args, _ := store.buildTweetWhere(ctx, TweetFilter{Search: "concurrency"})
	if strings.Contains(clause, "instr(") {
		t.Fatalf("expected sargable FTS5 clause without instr fallback, got %q", clause)
	}
	type planRow struct {
		ID      int    `db:"id"`
		Parent  int    `db:"parent"`
		NotUsed int    `db:"notused"`
		Detail  string `db:"detail"`
	}
	var plan []planRow
	if err := store.db.Select(&plan, `EXPLAIN QUERY PLAN SELECT t.id FROM tweets t WHERE `+clause, args...); err != nil {
		t.Fatalf("explain search plan: %v", err)
	}
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	joinedPlan := strings.Join(details, " | ")
	if !strings.Contains(joinedPlan, "tweets_fts") {
		t.Fatalf("expected query plan to use tweets_fts, got: %s", joinedPlan)
	}

	// Verify DeleteTweets cleans up tweets_fts by rowid.
	if _, err := store.DeleteTweets(ctx, []string{"tw-3"}, false); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListTweets(ctx, TweetFilter{Search: "ownership"})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("deleted tweet still searchable: %+v err=%v", page.Items, err)
	}

	// Simulate legacy unicode61 tweets_fts with misaligned rowids and verify one-time migration rebuilds cleanly.
	if _, err := store.db.Exec(`
		DROP TABLE tweets_fts;
		CREATE VIRTUAL TABLE tweets_fts USING fts5(tweet_id UNINDEXED, screen_name, author_name, body, alt_texts, tokenize='unicode61');
		INSERT INTO tweets_fts(rowid, tweet_id, screen_name, author_name, body, alt_texts)
		SELECT rowid + 1000, id, screen_name, author_name, body, alt_texts FROM tweets;
		DELETE FROM schema_migrations WHERE name = 'rebuild_tweets_fts_trigram_rowid';
	`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen after legacy FTS setup: %v", err)
	}
	defer reopened.Close()

	var ftsSQL string
	if err := reopened.db.Get(&ftsSQL, `SELECT sql FROM sqlite_master WHERE type='table' AND name='tweets_fts'`); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(ftsSQL), "trigram") {
		t.Fatalf("expected tweets_fts rebuilt with trigram tokenizer, got: %s", ftsSQL)
	}
	if err := reopened.db.Get(&misaligned, `
		SELECT COUNT(*) FROM tweets t
		WHERE NOT EXISTS (SELECT 1 FROM tweets_fts f WHERE f.rowid = t.rowid AND f.tweet_id = t.id)`); err != nil {
		t.Fatal(err)
	}
	if misaligned != 0 {
		t.Fatalf("after migration misaligned rowids = %d, want 0", misaligned)
	}
	rePage, err := reopened.ListTweets(ctx, TweetFilter{Search: "并发模式"})
	if err != nil || len(rePage.Items) != 1 || rePage.Items[0].ID != "tw-2" {
		t.Fatalf("post-migration CJK trigram search failed: %+v err=%v", rePage.Items, err)
	}
}

func TestPrepareArchiveTweetsBatchMediaContextAndRollback(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "archive-batch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	photo := parser.Media{Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/photo.jpg", AltText: "Water lily"}
	item := ArchiveTweetBatchItem{
		Tweet: parser.TweetData{
			ID: "root", Text: "parent body", Author: parser.Author{ID: "alice", ScreenName: "alice"},
			Media:         []parser.Media{{ID: "no-video", Type: parser.MediaVideo, URL: photo.URL}, photo},
			QuotedTweetID: "child",
			Related:       []parser.TweetData{{ID: "child", Text: "child body", Related: []parser.TweetData{{ID: "root"}}}},
		},
		BodyStatus: "archived", MediaStatus: "pending",
	}
	for _, tc := range []struct {
		name  string
		tweet parser.TweetData
	}{
		{"marshal error", parser.TweetData{ID: "invalid-time", CreatedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}},
		{"related validation error", parser.TweetData{ID: "invalid-related", Related: []parser.TweetData{{ID: "sibling"}, {}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := ArchiveTweetBatchItem{Tweet: tc.tweet, BodyStatus: "archived", MediaStatus: "pending"}
			if err := store.PrepareArchiveTweetsBatch(ctx, job.ID, []ArchiveTweetBatchItem{item, bad}); err == nil {
				t.Fatal("archive succeeded for invalid batch")
			}
			for _, table := range []string{"media_context", "tweets", "tweets_fts", "tweet_jobs", "tweet_relations", "archive_media", "tweet_media"} {
				var count int
				if err := store.db.Get(&count, `SELECT COUNT(*) FROM `+table); err != nil || count != 0 {
					t.Fatalf("%s rows after failure = %d, want 0, err = %v", table, count, err)
				}
			}
		})
	}
	if err := store.PrepareArchiveTweetsBatch(ctx, job.ID, []ArchiveTweetBatchItem{item}); err != nil {
		t.Fatal(err)
	}
	key := downloader.MediaIdentity(photo.URL)
	var samePayload bool
	if err := store.db.Get(&samePayload, `SELECT t.payload = c.payload FROM tweets t JOIN media_context c ON c.tweet_id = t.id WHERE c.media_key = ?`, key); err != nil || !samePayload {
		t.Fatalf("archive and media context payload match = %v, err = %v", samePayload, err)
	}
	tweet, media, position, err := store.AssetContext(ctx, key)
	if err != nil || tweet.ID != item.Tweet.ID || position != 1 || media.URL != photo.URL || media.ID != photo.ID {
		t.Fatalf("unexpected asset context: tweet=%s media=%+v position=%d err=%v", tweet.ID, media, position, err)
	}
	var childMediaType string
	if err := store.db.Get(&childMediaType, `SELECT json_type(payload, '$.media') FROM tweets WHERE id = 'child'`); err != nil || childMediaType != "array" {
		t.Fatalf("archived child's media JSON type = %q, want array, err = %v", childMediaType, err)
	}
}

func TestPerformanceIndexesPresentAndRedundantDropped(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "indexes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var names []string
	if err := store.db.Select(&names, `SELECT name FROM sqlite_master WHERE type='index'`); err != nil {
		t.Fatal(err)
	}
	have := make(map[string]bool, len(names))
	for _, n := range names {
		have[n] = true
	}
	required := []string{
		"idx_download_assets_asset_id",
		"idx_media_assets_job_id",
		"idx_media_assets_asset_id",
		"idx_assets_policy_version",
		"idx_media_dedup_candidates_unhashed",
		"idx_jobs_kind_status",
		"idx_jobs_kind_input_id",
		"idx_jobs_status_created_at_id",
	}
	for _, idx := range required {
		if !have[idx] {
			t.Errorf("missing expected index %q", idx)
		}
	}
	dropped := []string{"idx_tweet_jobs_job", "idx_tweets_likes"}
	for _, idx := range dropped {
		if have[idx] {
			t.Errorf("redundant index %q should have been dropped", idx)
		}
	}
}

func TestGetDownloadsByIDsOrderDedupeAndChunking(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "batch-dl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	empty, err := store.GetDownloadsByIDs(ctx, nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty input = %#v, err=%v", empty, err)
	}

	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	// Insert 520 records to span >1 chunk of 500.
	createdIDs := make([]int64, 0, 520)
	for i := 0; i < 520; i++ {
		rec, err := store.CreateDownload(ctx, DownloadRecord{
			JobID:    job.ID,
			TweetID:  fmt.Sprintf("tw-%d", i),
			MediaURL: fmt.Sprintf("https://pbs.twimg.com/%d.jpg", i),
			FilePath: fmt.Sprintf("/tmp/dl-%d.jpg", i),
			Bytes:    int64(i + 1),
		})
		if err != nil {
			t.Fatal(err)
		}
		createdIDs = append(createdIDs, rec.ID)
	}

	// Request in reverse order with duplicates, invalid IDs, and missing IDs.
	queryIDs := make([]int64, 0, 530)
	queryIDs = append(queryIDs, 0, -5, 9999999)
	for i := len(createdIDs) - 1; i >= 0; i-- {
		queryIDs = append(queryIDs, createdIDs[i])
	}
	queryIDs = append(queryIDs, createdIDs[0], createdIDs[519]) // duplicates

	got, err := store.GetDownloadsByIDs(ctx, queryIDs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(createdIDs) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(createdIDs))
	}
	for i, rec := range got {
		wantID := createdIDs[len(createdIDs)-1-i]
		if rec.ID != wantID {
			t.Fatalf("index %d: got ID %d, want %d", i, rec.ID, wantID)
		}
	}
}

func TestDownloadRootsCacheAndInvalidation(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "roots-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	dir1 := t.TempDir()
	dir2 := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: dir1}); err != nil {
		t.Fatal(err)
	}
	roots1, err := store.DownloadRoots(ctx)
	if err != nil || !containsString(roots1, filepath.Clean(dir1)) {
		t.Fatalf("roots1 = %v err=%v", roots1, err)
	}
	store.downloadRootsMu.RLock()
	cached := store.downloadRootsOK
	store.downloadRootsMu.RUnlock()
	if !cached {
		t.Fatal("expected DownloadRoots cache to be populated")
	}

	// UpdateConfig must invalidate DownloadRoots cache so dir2 is immediately visible.
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: dir2}); err != nil {
		t.Fatal(err)
	}
	roots2, err := store.DownloadRoots(ctx)
	if err != nil || !containsString(roots2, filepath.Clean(dir2)) || !containsString(roots2, filepath.Clean(dir1)) {
		t.Fatalf("roots2 after UpdateConfig = %v err=%v", roots2, err)
	}

	// SaveStorageDocument must also invalidate DownloadRoots cache.
	dir3 := t.TempDir()
	doc := config.DefaultStorage(dir3)
	if _, err := store.SaveStorageDocument(ctx, doc); err != nil {
		t.Fatal(err)
	}
	roots3, err := store.DownloadRoots(ctx)
	if err != nil || !containsString(roots3, filepath.Clean(dir3)) {
		t.Fatalf("roots3 after SaveStorageDocument = %v err=%v", roots3, err)
	}
}

func TestGetDedupFileHashesBatchAndRewritePathPrefixRange(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "dedup-prefix.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Batched hash cache lookup
	items := []DedupCandidate{
		{Path: "/a/1.jpg", Size: 100, ModNS: 111, Hash: "h1"},
		{Path: "/a/2.jpg", Size: 200, ModNS: 222, Hash: "h2"},
	}
	if err := store.PutDedupFileHashes(ctx, items); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetDedupFileHashes(ctx, []string{"/a/1.jpg", "/a/2.jpg", "/a/missing.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["/a/1.jpg"].Hash != "h1" || got["/a/2.jpg"].Hash != "h2" {
		t.Fatalf("GetDedupFileHashes = %+v", got)
	}

	// RewriteDownloadPathPrefix must handle special chars (% and _) and NOT touch sibling directories (/dir vs /dir2).
	base := t.TempDir()
	oldDir := filepath.Join(base, "user_100%_中文")
	siblingDir := filepath.Join(base, "user_100%_中文2")
	newDir := filepath.Join(base, "user_renamed")
	job, err := store.CreateJob(ctx, JobKindUser, "u", "u")
	if err != nil {
		t.Fatal(err)
	}
	r1, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "1", MediaURL: "https://pbs.twimg.com/1.jpg", FilePath: filepath.Join(oldDir, "a.jpg"), Bytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "2", MediaURL: "https://pbs.twimg.com/2.jpg", FilePath: filepath.Join(siblingDir, "b.jpg"), Bytes: 20})
	if err != nil {
		t.Fatal(err)
	}
	affected, err := store.RewriteDownloadPathPrefix(ctx, oldDir, newDir)
	if err != nil || affected != 1 {
		t.Fatalf("RewriteDownloadPathPrefix affected=%d err=%v, want 1", affected, err)
	}
	got1, _ := store.GetDownload(ctx, r1.ID)
	got2, _ := store.GetDownload(ctx, r2.ID)
	if got1.FilePath != filepath.Join(newDir, "a.jpg") {
		t.Fatalf("r1 path = %q, want %q", got1.FilePath, filepath.Join(newDir, "a.jpg"))
	}
	if got2.FilePath != filepath.Join(siblingDir, "b.jpg") {
		t.Fatalf("sibling r2 path mutated to %q", got2.FilePath)
	}

	// Verify RunMaintenanceCleanup import_orphans batches in one transaction.
	dlRoot := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: dlRoot}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := os.WriteFile(filepath.Join(dlRoot, fmt.Sprintf("orphan-%d.jpg", i)), []byte(fmt.Sprintf("data-%d", i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cleanRes, err := store.RunMaintenanceCleanup(ctx, "import_orphans")
	if err != nil || cleanRes.Affected != 5 {
		t.Fatalf("import_orphans = %+v err=%v, want affected=5", cleanRes, err)
	}
}
