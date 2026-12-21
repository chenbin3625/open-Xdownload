package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestListArchivedMediaIncludesMissingAndDownloaded(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindTweetLink, Input: "https://x.com/a/status/1", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	tweet := parser.TweetData{ID: "1", Author: parser.Author{ScreenName: "alice"}, Media: []parser.Media{
		{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/one.jpg"},
		{ID: "m2", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/two.jpg"},
		{ID: "m3", Type: parser.MediaVideo},
	}}
	if err := store.ArchiveTweet(ctx, job.ID, tweet, "not_requested"); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListArchivedMedia(ctx, "", 0, "alice", "", "missing", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Counts.Total != 3 || page.Counts.Missing != 3 || len(page.Items) != 3 {
		t.Fatalf("missing page = %+v", page)
	}
	page, err = store.ListArchivedMedia(ctx, "", job.ID, "alice", "", "", 1, 20)
	if err != nil || page.Pagination.Total != 3 {
		t.Fatalf("job-scoped page = %+v, err=%v", page, err)
	}
	page, err = store.ListArchivedMedia(ctx, "", job.ID+1, "alice", "", "", 1, 20)
	if err != nil || page.Pagination.Total != 0 {
		t.Fatalf("unrelated job page = %+v, err=%v", page, err)
	}
	file := filepath.Join(t.TempDir(), "one.jpg")
	if err := os.WriteFile(file, []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "1", MediaURL: "https://pbs.twimg.com/media/one?format=jpg&name=orig", FilePath: file, Bytes: 5}); err != nil {
		t.Fatal(err)
	}
	page, err = store.ListArchivedMedia(ctx, "", 0, "alice", "", "", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Counts.Total != 3 || page.Counts.Downloaded != 1 || page.Counts.Missing != 2 {
		t.Fatalf("mixed page = %+v", page)
	}
	for i, want := range []string{"m2", "m3"} {
		page, err = store.ListArchivedMedia(ctx, "1", job.ID, "alice", "", "missing", i+1, 1)
		if err != nil || page.Pagination.Total != 2 || page.Pagination.TotalPages != 2 ||
			page.Counts.Downloaded != 1 || len(page.Items) != 1 || page.Items[0].MediaID != want {
			t.Fatalf("missing page %d = %+v, err=%v", i+1, page, err)
		}
	}
	page, err = store.ListArchivedMedia(ctx, "1", job.ID, "alice", "", "missing", 3, 1)
	if err != nil || page.Pagination.Total != 2 || len(page.Items) != 0 {
		t.Fatalf("out-of-range page = %+v, err=%v", page, err)
	}
	page, err = store.ListArchivedMedia(ctx, "1", job.ID, "alice", "", "downloaded", 1, 1)
	if err != nil || page.Pagination.Total != 1 || len(page.Items) != 1 || page.Items[0].MediaID != "m1" {
		t.Fatalf("downloaded page = %+v, err=%v", page, err)
	}
}

func TestArchivedMediaChecksLocalAssetAvailability(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "assets.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	root := t.TempDir()
	document, err := store.SaveStorageDocument(ctx, config.DefaultStorage(root))
	if err != nil {
		t.Fatal(err)
	}
	target := document.Targets[0]
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindTweetLink, ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	const url = "https://pbs.twimg.com/media/asset.jpg"
	tweet := parser.TweetData{ID: "2", Media: []parser.Media{{ID: "asset-media", Type: parser.MediaPhoto, URL: url}}}
	if err := store.ArchiveTweet(ctx, job.ID, tweet, "not_requested"); err != nil {
		t.Fatal(err)
	}
	_, download, err := store.RecordDownloadedAsset(ctx, RecordDownloadedAssetInput{
		Asset:       Asset{ID: "asset-2", Kind: config.AssetImage, PolicyVersion: document.Version, TargetID: target.ID, TargetVersion: target.Version, Key: "asset.jpg", Size: 5},
		CreateAsset: true, MediaKey: downloader.MediaIdentity(url), Kind: config.AssetImage, JobID: job.ID, TweetID: tweet.ID, MediaURL: url,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Asset-only paths and linked assets are both supported.
	for _, data := range []string{"image", "im"} {
		if err := os.WriteFile(filepath.Join(root, "asset.jpg"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		page, err := store.ListArchivedMedia(ctx, tweet.ID, job.ID, "", "", "", 1, 10)
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("asset page = %+v, err=%v", page, err)
		}
		wantID := download.ID
		if data == "im" {
			wantID = 0
		}
		if page.Items[0].DownloadID != wantID {
			t.Fatalf("asset download ID = %d, want %d", page.Items[0].DownloadID, wantID)
		}
		queued, err := store.EnqueueArchivedMediaDownloads(ctx, []ArchivedMediaSelection{{TweetID: tweet.ID, MediaID: "asset-media"}})
		if err != nil || (len(queued) == 0) != (wantID != 0) {
			t.Fatalf("asset enqueue = %+v, err=%v", queued, err)
		}
	}
}

func TestEnqueueArchivedMediaDownloadsByFilterBatchesDistinctMissingMedia(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "filter-batch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindTweetLink, ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	const sharedURL = "https://pbs.twimg.com/media/shared.jpg"
	tweets := []parser.TweetData{
		{ID: "1", Author: parser.Author{ScreenName: "alice"}, Media: []parser.Media{
			{ID: "shared-a", Type: parser.MediaPhoto, URL: sharedURL},
			{ID: "two", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/two.jpg"},
			{ID: "done", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/done.jpg"},
		}},
		{ID: "2", Author: parser.Author{ScreenName: "alice"}, Media: []parser.Media{
			{ID: "shared-b", Type: parser.MediaPhoto, URL: sharedURL},
		}},
		{ID: "3", Author: parser.Author{ScreenName: "bob"}, Media: []parser.Media{
			{ID: "bob-media", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/bob.jpg"},
		}},
	}
	for _, tweet := range tweets {
		if err := store.ArchiveTweet(ctx, job.ID, tweet, "not_requested"); err != nil {
			t.Fatal(err)
		}
	}
	doneFile := filepath.Join(t.TempDir(), "done.jpg")
	if err := os.WriteFile(doneFile, []byte("done"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "1", MediaURL: "https://pbs.twimg.com/media/done.jpg", FilePath: doneFile, Bytes: 4}); err != nil {
		t.Fatal(err)
	}

	result, err := store.EnqueueArchivedMediaDownloadsByFilter(ctx, ArchivedMediaFilter{Author: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total != 3 || result.Remaining != 0 || len(result.Jobs) != 2 {
		t.Fatalf("alice filter batch = %+v", result)
	}
	for _, queued := range result.Jobs {
		if queued.Kind != JobKindMediaURL || queued.Source != JobSourceMediaLibrary || !queued.HistoryCleared {
			t.Fatalf("queued hidden job = %+v", queued)
		}
	}

	again, err := store.EnqueueArchivedMediaDownloadsByFilter(ctx, ArchivedMediaFilter{Author: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Total != 3 || again.Remaining != 0 || len(again.Jobs) != 0 {
		t.Fatalf("repeat filter batch = %+v", again)
	}

	bob, err := store.EnqueueArchivedMediaDownloadsByFilter(ctx, ArchivedMediaFilter{Author: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	if bob.Total != 1 || bob.Remaining != 0 || len(bob.Jobs) != 1 || bob.Jobs[0].TargetStatus != "3" {
		t.Fatalf("bob filter batch = %+v", bob)
	}
}

func TestArchivedMediaSafeUDFsFTSSearchAndCanonicalDedupe(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "media-fixes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	// Safe UDFs must never panic on NULL or mismatched types.
	var key string
	if err := store.reader().GetContext(ctx, &key, `SELECT archive_media_key(NULL)`); err != nil || key != "" {
		t.Fatalf("archive_media_key(NULL) = %q err=%v", key, err)
	}
	if err := store.reader().GetContext(ctx, &key, `SELECT archive_media_key(123)`); err != nil || key != "" {
		t.Fatalf("archive_media_key(123) = %q err=%v", key, err)
	}
	var avail bool
	if err := store.reader().GetContext(ctx, &avail, `SELECT archive_file_available(NULL, '', '', 0)`); err != nil || avail {
		t.Fatalf("archive_file_available(NULL) = %v err=%v", avail, err)
	}
	if err := store.reader().GetContext(ctx, &avail, `SELECT archive_file_available('file', '', '/nope', 'bad')`); err != nil || avail {
		t.Fatalf("archive_file_available(bad size) = %v err=%v", avail, err)
	}

	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindTweetLink, ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	tw1 := parser.TweetData{ID: "10", Text: "glorious sunset hi", Author: parser.Author{ScreenName: "alice"}, Media: []parser.Media{
		{ID: "m10", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/dupmedia.jpg"},
	}}
	tw2 := parser.TweetData{ID: "11", Text: "rainy morning", Author: parser.Author{ScreenName: "bob"}, Media: []parser.Media{
		{ID: "m11", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/dupmedia?format=jpg&name=large"},
	}}
	for _, tw := range []parser.TweetData{tw1, tw2} {
		if err := store.ArchiveTweet(ctx, job.ID, tw, "not_requested"); err != nil {
			t.Fatal(err)
		}
	}
	// >= 3-rune search matches via tweets_fts.
	page, err := store.ListArchivedMedia(ctx, "", 0, "", "sunset", "", 1, 10)
	if err != nil || page.Pagination.Total != 1 || page.Items[0].TweetID != "10" {
		t.Fatalf("fts search page = %+v err=%v", page, err)
	}
	// < 3-rune search falls back to substring match.
	shortPage, err := store.ListArchivedMedia(ctx, "", 0, "", "hi", "", 1, 10)
	if err != nil || shortPage.Pagination.Total != 1 || shortPage.Items[0].TweetID != "10" {
		t.Fatalf("short search page = %+v err=%v", shortPage, err)
	}
	// Canonical MediaIdentity deduplication across two selections sharing the same media identity.
	queued, err := store.EnqueueArchivedMediaDownloads(ctx, []ArchivedMediaSelection{
		{TweetID: "10", MediaID: "m10"},
		{TweetID: "11", MediaID: "m11"},
	})
	if err != nil || len(queued) != 1 {
		t.Fatalf("expected 1 deduplicated job, got %+v err=%v", queued, err)
	}
}
