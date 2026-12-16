package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestNormalizeSortableTimestampsMigrationAndIndexedFastPath(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "normalize-ts.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	// Seed mixed legacy timestamps directly and clear the migration marker to simulate upgrading an existing NAS DB.
	if _, err := store.db.Exec(`
		INSERT INTO tweets(id, author_id, screen_name, author_name, body, published_at, payload, archived_at, updated_at, like_count)
		VALUES
		('t-old', 'u1', 'alice', 'Alice', 'old', '2026-05-01T10:00:00Z', '{}', '2026-05-01T10:00:00Z', '2026-05-01 10:00:00 +0000 UTC', 5),
		('t-mid', 'u1', 'alice', 'Alice', 'mid', '2026-05-01 10:00:00.25 +0000 UTC', '{}', '2026-05-01T10:00:00Z', '2026-05-01T10:00:00Z', 50),
		('t-new', 'u1', 'alice_new', 'Alice New', 'new', '2026-05-01T10:00:00.75Z', '{}', '2026-05-01T10:00:00Z', '2026-05-01T10:00:01Z', 20)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO downloads(job_id, tweet_id, media_url, file_path, bytes, created_at)
		VALUES
		(?, 't-old', 'https://pbs.twimg.com/a.jpg', '/tmp/a.jpg', 100, '2026-05-01T10:00:00Z'),
		(?, 't-new', 'https://pbs.twimg.com/b.jpg', '/tmp/b.jpg', 200, '2026-05-01 10:00:00.5 +0000 UTC')`,
		job.ID, job.ID); err != nil {
		t.Fatal(err)
	}
	if !store.hasLegacyTweetPublishedAt(ctx) || !store.hasLegacyTweetTimestamps(ctx) || !store.hasLegacyDownloadCreatedAt(ctx) {
		t.Fatalf("expected legacy timestamp detection before migration")
	}
	if _, err := store.db.Exec(`DELETE FROM schema_migrations WHERE name = 'normalize_sortable_timestamps'`); err != nil {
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

	if reopened.hasLegacyTweetPublishedAt(ctx) {
		t.Fatalf("expected tweets.published_at to be normalized")
	}
	if reopened.hasLegacyTweetTimestamps(ctx) {
		t.Fatalf("expected tweets.updated_at to be normalized")
	}
	if reopened.hasLegacyDownloadCreatedAt(ctx) {
		t.Fatalf("expected downloads.created_at to be normalized")
	}

	// Verify normalized ordering in ListTweets (desc, likes_desc, sub-second From) and ListDownloads.
	descPage, err := reopened.ListTweets(ctx, TweetFilter{Sort: "desc", PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(descPage.Items) != 3 || descPage.Items[0].ID != "t-new" || descPage.Items[1].ID != "t-mid" || descPage.Items[2].ID != "t-old" {
		t.Fatalf("desc order = %+v", descPage.Items)
	}
	likesPage, err := reopened.ListTweets(ctx, TweetFilter{Sort: "likes_desc", PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(likesPage.Items) != 3 || likesPage.Items[0].ID != "t-mid" || likesPage.Items[1].ID != "t-new" {
		t.Fatalf("likes_desc order = %+v", likesPage.Items)
	}
	subSecPage, err := reopened.ListTweets(ctx, TweetFilter{From: "2026-05-01T10:00:00.5Z", PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(subSecPage.Items) != 1 || subSecPage.Items[0].ID != "t-new" {
		t.Fatalf("sub-second From = %+v, want only t-new", subSecPage.Items)
	}
	dlItems, err := reopened.ListDownloads(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(dlItems) != 2 || dlItems[0].TweetID != "t-new" {
		t.Fatalf("ListDownloads order = %+v, want t-new first", dlItems)
	}

	// Verify EXPLAIN QUERY PLAN uses indexes without TEMP B-TREE for ORDER BY.
	assertPlan := func(query, wantSubstr, forbidSubstr string) {
		t.Helper()
		type planRow struct {
			ID      int    `db:"id"`
			Parent  int    `db:"parent"`
			NotUsed int    `db:"notused"`
			Detail  string `db:"detail"`
		}
		var rows []planRow
		if err := reopened.db.Select(&rows, `EXPLAIN QUERY PLAN `+query); err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		var details []string
		for _, r := range rows {
			details = append(details, r.Detail)
		}
		joined := strings.Join(details, " | ")
		if wantSubstr != "" && !strings.Contains(joined, wantSubstr) {
			t.Fatalf("plan %q missing %q: %s", query, wantSubstr, joined)
		}
		if forbidSubstr != "" && strings.Contains(joined, forbidSubstr) {
			t.Fatalf("plan %q unexpectedly contains %q: %s", query, forbidSubstr, joined)
		}
	}
	assertPlan(
		`SELECT t.id FROM tweets t ORDER BY t.published_at DESC, t.id DESC LIMIT 20`,
		"idx_tweets_date",
		"USE TEMP B-TREE FOR ORDER BY",
	)
	assertPlan(
		`SELECT t.id FROM tweets t ORDER BY t.like_count DESC, t.published_at DESC, t.id DESC LIMIT 20`,
		"idx_tweets_likes_date",
		"USE TEMP B-TREE FOR ORDER BY",
	)
	assertPlan(
		`SELECT author_id, screen_name, author_name, ROW_NUMBER() OVER (PARTITION BY author_id ORDER BY published_at DESC, updated_at DESC, id DESC) AS rn FROM tweets WHERE screen_name <> '' AND author_id <> ''`,
		"idx_tweets_authors_cover",
		"USE TEMP B-TREE",
	)
}

func TestTweetAuthorsCacheAndInvalidationOnArchiveAndDelete(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "authors-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "tw-1", Text: "first", CreatedAt: t0,
		Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
	}, "completed"); err != nil {
		t.Fatal(err)
	}

	authors, err := store.ListTweetAuthors(ctx)
	if err != nil || len(authors) != 1 || authors[0].Value != "alice" {
		t.Fatalf("initial authors = %+v err=%v", authors, err)
	}
	if !store.tweetAuthorsOK {
		t.Fatalf("expected tweetAuthorsCache to be populated")
	}
	genBefore := store.tweetAuthorsGen.Load()

	// Archiving another tweet from the same unchanged author should keep the cache warm.
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "tw-2", Text: "second", CreatedAt: t0.Add(time.Minute),
		Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
	}, "completed"); err != nil {
		t.Fatal(err)
	}
	if !store.tweetAuthorsOK || store.tweetAuthorsGen.Load() != genBefore {
		t.Fatalf("expected unchanged author archive to keep tweetAuthorsCache warm")
	}

	// Author rename must invalidate cache and reflect latest screen_name.
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "tw-3", Text: "renamed", CreatedAt: t0.Add(2 * time.Minute),
		Author: parser.Author{ID: "u1", ScreenName: "alice_v2", Name: "Alice V2"},
	}, "completed"); err != nil {
		t.Fatal(err)
	}
	authors, err = store.ListTweetAuthors(ctx)
	if err != nil || len(authors) != 1 || authors[0].Value != "alice_v2" || authors[0].Label != "Alice V2" {
		t.Fatalf("renamed authors = %+v err=%v", authors, err)
	}

	// New author must invalidate cache and appear.
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "tw-4", Text: "bob post", CreatedAt: t0.Add(3 * time.Minute),
		Author: parser.Author{ID: "u2", ScreenName: "bob", Name: "Bob"},
	}, "completed"); err != nil {
		t.Fatal(err)
	}
	authors, err = store.ListTweetAuthors(ctx)
	if err != nil || len(authors) != 2 || authors[0].Value != "alice_v2" || authors[1].Value != "bob" {
		t.Fatalf("two authors = %+v err=%v", authors, err)
	}

	// Deleting bob's only tweet must invalidate cache and remove bob.
	if _, err := store.DeleteTweets(ctx, []string{"tw-4"}, false); err != nil {
		t.Fatal(err)
	}
	authors, err = store.ListTweetAuthors(ctx)
	if err != nil || len(authors) != 1 || authors[0].Value != "alice_v2" {
		t.Fatalf("after delete authors = %+v err=%v", authors, err)
	}
}

func TestFullInvalidationDiscardsBaselineWithGeneration(t *testing.T) {
	store := &Store{librarySnap: &librarySnapshot{maxDownloadID: 1}}
	store.noteLibraryDownloadWrite(2)
	gen := store.libraryCacheGen.Load()
	// 阻塞普通缓存的清理，验证新代数对读者可见时，旧快照已经不可复用。
	store.libraryCacheMu.Lock()
	done := make(chan struct{})
	go func() {
		store.clearLibraryCachesOnly()
		close(done)
	}()
	defer func() {
		store.libraryCacheMu.Unlock()
		<-done
	}()
	deadline := time.Now().Add(3 * time.Second)
	for store.libraryCacheGen.Load() == gen {
		if time.Now().After(deadline) {
			t.Fatal("cache generation did not advance")
		}
		time.Sleep(time.Millisecond)
	}
	store.librarySnapMu.RLock()
	defer store.librarySnapMu.RUnlock()
	if store.librarySnap != nil || store.libraryMinChangedID != -1 {
		t.Fatal("old baseline still visible after full invalidation")
	}
}

func TestLibrarySearchAfterAppendAndUpsert(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	save := func(id, path string) {
		t.Helper()
		if _, err := store.CreateDownload(ctx, DownloadRecord{
			JobID: job.ID, TweetID: id, FilePath: filepath.Join(root, path), MediaURL: "https://pbs.twimg.com/" + id + ".jpg",
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(search, wantID string, all int) {
		t.Helper()
		p, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Filter: LibraryFilter{Search: search}})
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if wantID != "" {
			want = 1
		}
		if p.Counts["all"] != all || p.Pagination.Total != want || len(p.Items) != want || (want == 1 && p.Items[0].TweetID != wantID) {
			t.Fatalf("search %q: got %+v, want %q out of %d", search, p, wantID, all)
		}
	}
	save("original", "shared.jpg")
	check("original", "original", 1)
	base := store.librarySnap
	save("replacement", "shared.jpg")
	save("extra", "风景.jpg")
	check("original", "", 2)
	check("SHARED", "replacement", 2)
	check("风景", "extra", 2)
	if store.librarySnap == base || !store.librarySnap.at.Equal(base.at) || base.entries[0].TweetID != "original" {
		t.Fatal("appends must reuse the baseline without mutating it or extending its TTL")
	}

	// 更新已缓存的记录并追加新记录，旧路径的上一条下载应重新可见。
	save("replacement", "moved.jpg")
	save("latest", "latest.jpg")
	check("shared", "original", 4)
	check("moved", "replacement", 4)

	// 超过阈值时的 SQL 路径也必须先去重再搜索。
	old := librarySnapshotMaxEntries
	librarySnapshotMaxEntries = 2
	t.Cleanup(func() { librarySnapshotMaxEntries = old })
	store.invalidateLibraryDownloadsCache()
	save("newest", "shared.jpg")
	check("original", "", 4)
	check("shared", "newest", 4)
	check("风景", "extra", 4)
}

func TestLibrarySnapshotOrphanCacheOmitUsersAndNoChurn(t *testing.T) {
	root := t.TempDir()
	store, err := Open(filepath.Join(t.TempDir(), "snap-opt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice", Name: "Alice", FriendsCount: 10}); err != nil {
		t.Fatal(err)
	}
	aliceDir := filepath.Join(root, "image", "alice")
	if err := os.MkdirAll(aliceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureUserEntity(ctx, "u1", filepath.Join(root, "image"), "alice"); err != nil {
		t.Fatal(err)
	}

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(aliceDir, "small.jpg")
	p2 := filepath.Join(aliceDir, "large.jpg")
	orphanPath := filepath.Join(aliceDir, "orphan.jpg")
	for p, size := range map[string]int{p1: 100, p2: 500, orphanPath: 300} {
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "tw-1", MediaURL: "https://pbs.twimg.com/1.jpg", FilePath: p1, Bytes: 100}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "tw-2", MediaURL: "https://pbs.twimg.com/2.jpg", FilePath: p2, Bytes: 500}); err != nil {
		t.Fatal(err)
	}

	// Prime snapshot and orphan cache.
	page1, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 2, Sort: "size_desc"})
	if err != nil {
		t.Fatal(err)
	}
	if page1.Pagination.Total != 3 || len(page1.Users) == 0 {
		t.Fatalf("page1 = %+v", page1)
	}
	if filepath.Base(page1.Items[0].FilePath) != "large.jpg" || filepath.Base(page1.Items[1].FilePath) != "orphan.jpg" {
		t.Fatalf("size_desc page 1 = %+v", page1.Items)
	}
	page2, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 2, PageSize: 2, Sort: "size_desc", OmitUsers: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Items) != 1 || filepath.Base(page2.Items[0].FilePath) != "small.jpg" {
		t.Fatalf("size_desc page 2 = %+v", page2.Items)
	}
	if len(page2.Users) != 0 {
		t.Fatalf("OmitUsers=true returned %d users, want 0", len(page2.Users))
	}

	// No-op user/entity updates and archiving a tweet without downloads must not churn libraryCacheGen.
	genBefore := store.libraryCacheGen.Load()
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice", Name: "Alice", FriendsCount: 99, MediaCount: 42}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureUserEntity(ctx, "u1", filepath.Join(root, "image"), "alice"); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "tw-text-only", Text: "no media", CreatedAt: time.Now().UTC(),
		Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	if store.libraryCacheGen.Load() != genBefore || store.libraryStale.Load() {
		t.Fatalf("expected no cache churn for unchanged metadata / text-only tweet")
	}

	// Recording the former orphan in downloads marks cache stale but preserves orphanCache while deduplicating on read.
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "tw-3", MediaURL: "https://pbs.twimg.com/3.jpg", FilePath: orphanPath, Bytes: 300}); err != nil {
		t.Fatal(err)
	}
	afterPage, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if afterPage.Pagination.Total != 3 {
		t.Fatalf("expected orphan promoted to recorded download without duplication, total=%d", afterPage.Pagination.Total)
	}
	store.orphanCacheMu.RLock()
	orphanCached := store.orphanCacheOK
	store.orphanCacheMu.RUnlock()
	if !orphanCached {
		t.Fatalf("expected markLibraryDownloadsCacheStale to preserve orphanCache")
	}
	store.invalidateLibraryDownloadsCache()
	store.orphanCacheMu.RLock()
	orphanCachedAfterFull := store.orphanCacheOK
	store.orphanCacheMu.RUnlock()
	if orphanCachedAfterFull {
		t.Fatalf("expected full invalidateLibraryDownloadsCache to clear orphanCache")
	}
}

func TestListTweetAuthorsLooseIndexScanPlanAndCorrectness(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "authors-loose-scan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "1", Text: "old name", CreatedAt: base,
		Author: parser.Author{ID: "u1", ScreenName: "alice_old", Name: "Alice Old"},
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "2", Text: "new name", CreatedAt: base.Add(time.Hour),
		Author: parser.Author{ID: "u1", ScreenName: "alice_new", Name: "Alice New"},
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	// 无 author_id 的历史记录仍应正确归入作者列表。
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "3", Text: "no author id", CreatedAt: base.Add(2 * time.Hour),
		Author: parser.Author{ID: "", ScreenName: "legacy_user", Name: "Legacy"},
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	// 仅作为关联推文出现的作者不进入作者列表。
	related := parser.TweetData{
		ID: "4", Text: "related", CreatedAt: base,
		Author: parser.Author{ID: "u9", ScreenName: "related_only", Name: "Related"},
	}
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "5", Text: "rt", CreatedAt: base.Add(3 * time.Hour),
		Author:           parser.Author{ID: "u2", ScreenName: "bob", Name: "Bob"},
		RetweetedTweetID: related.ID, Related: []parser.TweetData{related},
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}

	authors, err := store.ListTweetAuthors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []TweetAuthor{
		{Value: "alice_new", Label: "Alice New"},
		{Value: "bob", Label: "Bob"},
		{Value: "legacy_user", Label: "Legacy"},
	}
	if fmt.Sprint(authors) != fmt.Sprint(want) {
		t.Fatalf("authors = %+v, want %+v", authors, want)
	}

	// 验证核心递归跳跃查询走覆盖索引而非扫描主表。
	var plan []struct {
		ID      int    `db:"id"`
		Parent  int    `db:"parent"`
		NotUsed int    `db:"notused"`
		Detail  string `db:"detail"`
	}
	planQuery := `
EXPLAIN QUERY PLAN
WITH RECURSIVE root_author_ids(author_id) AS (
	SELECT MIN(author_id) FROM tweets WHERE is_root = 1 AND author_id > ''
	UNION ALL
	SELECT (
		SELECT MIN(t.author_id) FROM tweets t
		WHERE t.is_root = 1 AND t.author_id > root_author_ids.author_id
	)
	FROM root_author_ids
	WHERE root_author_ids.author_id IS NOT NULL
)
SELECT r.author_id,
	(
		SELECT t.screen_name FROM tweets t
		WHERE t.author_id = r.author_id AND t.screen_name <> ''
		ORDER BY t.published_at DESC, t.updated_at DESC, t.id DESC
		LIMIT 1
	)
FROM root_author_ids r WHERE r.author_id IS NOT NULL`
	if err := store.reader().SelectContext(ctx, &plan, planQuery); err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, r := range plan {
		details = append(details, r.Detail)
	}
	joined := strings.Join(details, " | ")
	if !strings.Contains(joined, "idx_tweets_root_author") || !strings.Contains(joined, "idx_tweets_authors_cover") {
		t.Fatalf("expected covering index seeks, plan = %s", joined)
	}
	if strings.Contains(joined, "SCAN tweets") {
		t.Fatalf("unexpected full table scan in loose index scan plan: %s", joined)
	}
}

func TestTweetSummaryCacheWarmAndInvalidation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tweet-summary-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
		ID: "tw-1", Text: "m1", CreatedAt: time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC),
		Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
	}, "not_requested"); err != nil {
		t.Fatal(err)
	}

	// WarmLibrarySnapshot 同时预热作者列表、推文汇总缓存与媒体库快照。
	store.WarmLibrarySnapshot(ctx)
	store.tweetSummaryMu.RLock()
	summaryOK := store.tweetSummaryOK
	summaryTotal := store.tweetSummaryTotal
	store.tweetSummaryMu.RUnlock()
	if !summaryOK || summaryTotal != 1 {
		t.Fatalf("expected WarmLibrarySnapshot to warm tweetSummaryCache, ok=%v total=%d", summaryOK, summaryTotal)
	}
	store.tweetAuthorsMu.RLock()
	authorsOK := store.tweetAuthorsOK
	store.tweetAuthorsMu.RUnlock()
	if !authorsOK {
		t.Fatalf("expected WarmLibrarySnapshot to warm tweetAuthorsCache")
	}

	// 新增推文后缓存失效并反映最新总数与月份分布。
	if err := store.PrepareArchiveTweetsBatch(ctx, job.ID, []ArchiveTweetBatchItem{
		{
			Tweet: parser.TweetData{
				ID: "tw-2", Text: "m2", CreatedAt: time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC),
				Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
			},
			BodyStatus: "archived", MediaStatus: "not_requested",
		},
	}); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListTweets(ctx, TweetFilter{CursorMode: true, PageSize: 10})
	if err != nil || page.Pagination.Total != 2 {
		t.Fatalf("after batch insert: total=%d err=%v", page.Pagination.Total, err)
	}
	months, err := store.ListTweetMonths(ctx, TweetFilter{})
	if err != nil || fmt.Sprint(months) != fmt.Sprint([]TweetMonth{{"2026-02", 1}, {"2026-01", 1}}) {
		t.Fatalf("months after batch insert = %+v err=%v", months, err)
	}

	// 删除推文后缓存失效并同步扣减。
	if _, err := store.DeleteTweets(ctx, []string{"tw-1"}, false); err != nil {
		t.Fatal(err)
	}
	page, err = store.ListTweets(ctx, TweetFilter{CursorMode: true, PageSize: 10})
	if err != nil || page.Pagination.Total != 1 {
		t.Fatalf("after delete: total=%d err=%v", page.Pagination.Total, err)
	}
	months, err = store.ListTweetMonths(ctx, TweetFilter{})
	if err != nil || fmt.Sprint(months) != fmt.Sprint([]TweetMonth{{"2026-02", 1}}) {
		t.Fatalf("months after delete = %+v err=%v", months, err)
	}
}

func TestLibrarySnapshotTTLStaleWhileRevalidate(t *testing.T) {
	root := t.TempDir()
	store, err := Open(filepath.Join(t.TempDir(), "swr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(root, "one.jpg")
	if err := os.WriteFile(p1, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID: job.ID, TweetID: "tw-1", MediaURL: "https://pbs.twimg.com/1.jpg", FilePath: p1, Bytes: 3,
	}); err != nil {
		t.Fatal(err)
	}

	// 首次冷构建快照。
	page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10})
	if err != nil || page.Pagination.Total != 1 {
		t.Fatalf("initial page = %+v err=%v", page, err)
	}

	// 模拟快照与孤儿缓存均超过 TTL，同时磁盘新增一个外部孤儿文件（数据库未变化）。
	orphan := filepath.Join(root, "external.jpg")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.librarySnapMu.Lock()
	store.librarySnap.at = time.Now().Add(-libraryDownloadsCacheTTL - time.Minute)
	store.librarySnapMu.Unlock()
	store.orphanCacheMu.Lock()
	store.orphanCacheAt = time.Now().Add(-orphanFilesCacheTTL - time.Minute)
	store.orphanCacheMu.Unlock()

	release := make(chan struct{})
	started := make(chan struct{}, 1)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var bgBuilds atomic.Int32
	store.libraryBuildHook = func() {
		if bgBuilds.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
	}

	// 前台请求应立即返回当前快照（不阻塞在后台重建的 hook 上）。
	done := make(chan LibraryPage, 1)
	go func() {
		p, pErr := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10, Initial: true})
		if pErr == nil {
			done <- p
		}
	}()
	select {
	case p := <-done:
		if p.Partial || p.Pagination.Total != 1 {
			t.Fatalf("swr immediate page total = %d, want 1", p.Pagination.Total)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("TTL-expired read blocked instead of serving stale snapshot while revalidating")
	}

	// 等待后台刷新启动后放行，随后应能读到新发现的孤儿文件。
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("background revalidation did not start")
	}
	close(release)

	deadline := time.Now().Add(3 * time.Second)
	for {
		p, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10})
		if err != nil {
			t.Fatal(err)
		}
		if p.Pagination.Total == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background refresh did not publish updated snapshot, total=%d", p.Pagination.Total)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLargeLibraryTruncatedIncrementalAppendAndFallback(t *testing.T) {
	old := librarySnapshotMaxEntries
	librarySnapshotMaxEntries = 2
	t.Cleanup(func() { librarySnapshotMaxEntries = old })

	ctx := context.Background()
	store, jobID := newCursorTestStore(t)
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	addTweetDownload := func(id string, at time.Time, filename string, size int64) {
		t.Helper()
		archiveCursorTweet(t, store, jobID, id, at, 0, 0, 0)
		if _, err := store.CreateDownload(ctx, DownloadRecord{
			JobID: jobID, TweetID: id, MediaURL: "https://pbs.twimg.com/" + id + ".jpg",
			FilePath: filepath.Join(root, filename), Bytes: size, CreatedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	addTweetDownload("101", baseTime.Add(1*time.Minute), "a.jpg", 100)
	addTweetDownload("102", baseTime.Add(2*time.Minute), "b.jpg", 200)
	addTweetDownload("103", baseTime.Add(3*time.Minute), "c.mp4", 300)

	// 首次构建进入超限紧凑模式（3 > 2）。
	p1, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10})
	if err != nil || p1.Pagination.Total != 3 || !store.libraryLikelyTruncated.Load() {
		t.Fatalf("initial truncated page = %+v likely=%v err=%v", p1, store.libraryLikelyTruncated.Load(), err)
	}
	snap1 := store.librarySnap
	if snap1 == nil || !snap1.entriesTruncated || len(snap1.publishedIDs) != 3 {
		t.Fatalf("expected truncated snap with 3 publishedIDs: %+v", snap1)
	}

	// 追加一条更新的新下载（无路径冲突）：应命中超限增量前插，不延长 TTL。
	addTweetDownload("104", baseTime.Add(4*time.Minute), "d.jpg", 400)
	p2, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10})
	if err != nil || p2.Pagination.Total != 4 || filepath.Base(p2.Items[0].FilePath) != "d.jpg" {
		t.Fatalf("incremental append page = %+v err=%v", p2, err)
	}
	if !store.librarySnap.at.Equal(snap1.at) {
		t.Fatalf("incremental truncated append should reuse base.at without extending TTL")
	}
	if p2.Counts["images"] != 3 || p2.Counts["videos"] != 1 {
		t.Fatalf("incremental counts = %+v", p2.Counts)
	}
	stats, err := store.GetStorageStats(ctx)
	if err != nil || stats.TotalDownloads != 4 || stats.TotalBytes != 1000 {
		t.Fatalf("incremental storage stats = %+v err=%v", stats, err)
	}

	// 补录较早的推文仍走增量路径，按发布时间合并排序。
	addTweetDownload("100", baseTime, "oldest.jpg", 50)
	p3, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10})
	if err != nil || p3.Pagination.Total != 5 || filepath.Base(p3.Items[0].FilePath) != "d.jpg" || filepath.Base(p3.Items[4].FilePath) != "oldest.jpg" {
		t.Fatalf("incremental backfill page = %+v err=%v", p3, err)
	}

	// 删除记录跌回阈值以下后，全量重建应恢复非截断模式。
	if _, err := store.DeleteDownloads(ctx, []int64{p3.Items[0].ID, p3.Items[1].ID, p3.Items[2].ID}, false); err != nil {
		t.Fatal(err)
	}
	p4, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10})
	if err != nil || p4.Pagination.Total != 2 {
		t.Fatalf("after shrink page = %+v err=%v", p4, err)
	}
	if store.librarySnap.entriesTruncated || store.libraryLikelyTruncated.Load() || len(store.librarySnap.entries) != 2 {
		t.Fatalf("expected non-truncated snap after shrinking below threshold, truncated=%v entries=%d", store.librarySnap.entriesTruncated, len(store.librarySnap.entries))
	}
}
