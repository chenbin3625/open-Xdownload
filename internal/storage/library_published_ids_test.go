package storage

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

func TestLargeLibraryPublishedIDs(t *testing.T) {
	old := librarySnapshotMaxEntries
	librarySnapshotMaxEntries = 1
	t.Cleanup(func() { librarySnapshotMaxEntries = old })
	ctx := context.Background()
	s, jobID := newCursorTestStore(t)
	root := t.TempDir()
	if _, err := s.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"101", "102", "103"} {
		archiveCursorTweet(t, s, jobID, id, base, 0, 0, 0)
	}
	if _, err := s.db.Exec(`UPDATE tweets SET published_at='0001-01-01T00:00:00.000000000Z' WHERE id='101'`); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"101", "102", "103", "102"} {
		at := base.Add(time.Duration(i+1) * time.Minute)
		if _, err := s.db.Exec(`INSERT INTO downloads(job_id,tweet_id,media_url,file_path,bytes,created_at) VALUES(?,?,?,?,?,?)`,
			jobID, id, "https://example.com/"+strconv.Itoa(i), filepath.Join(root, id+".jpg"), i+1, formatSortableTime(at)); err != nil {
			t.Fatal(err)
		}
	}
	orphan := filepath.Join(root, "orphan.jpg")
	if err := os.WriteFile(orphan, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(orphan, base, base.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"101.jpg", "orphan.jpg", "103.jpg", "102.jpg"} {
		p, err := s.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: i + 1, PageSize: 1})
		if err != nil {
			t.Fatal(err)
		}
		if p.Pagination.Total != 4 || len(p.Items) != 1 || filepath.Base(p.Items[0].FilePath) != name {
			t.Fatalf("page %d: got %+v, want %s", i+1, p, name)
		}
		if name == "102.jpg" && (p.Items[0].Bytes != 4 || p.Items[0].UserScreenName != "owner") {
			t.Fatalf("wrong duplicate or missing author: %+v", p.Items[0])
		}
	}
	snap, err := s.librarySnapshot(ctx)
	if err != nil || len(snap.publishedIDs) != 4 || len(snap.entries) != 0 {
		t.Fatalf("expected an ID-only index, err=%v", err)
	}
	stats, err := s.GetStorageStats(ctx)
	if err != nil || stats.TotalDownloads != 3 || stats.TotalBytes != 8 {
		t.Fatalf("unexpected stats including orphan: %+v, err=%v", stats, err)
	}
	// Simulate deletion between obtaining the snapshot and reading the page.
	if _, err := s.db.Exec(`DELETE FROM downloads WHERE tweet_id='101'`); err != nil {
		t.Fatal(err)
	}
	p, err := s.listLibraryDownloadsPageSQL(ctx, snap, 1, 2, normalizeLibraryFilter(LibraryFilter{}), "published_desc", true)
	if err != nil || p.Pagination.Total != 3 || len(p.Items) != 2 || p.Items[0].FilePath != orphan || p.Items[1].TweetID != "103" {
		t.Fatalf("page after deletion: %+v, err=%v", p, err)
	}
}

func TestLargeLibraryStatsAfterAppend(t *testing.T) {
	old := librarySnapshotMaxEntries
	librarySnapshotMaxEntries = 1
	t.Cleanup(func() { librarySnapshotMaxEntries = old })
	ctx := context.Background()
	s, jobID := newCursorTestStore(t)
	for i, entry := range []struct {
		path string
		size int64
	}{{"a.JPG", 12}, {"a.JPG", 3}, {"b.mp4", 8}, {"", 9}} {
		if _, err := s.db.Exec(`INSERT INTO downloads(job_id,media_url,file_path,bytes,created_at) VALUES(?,?,?,?,?)`,
			jobID, "https://example.com/"+strconv.Itoa(i), entry.path, entry.size, formatSortableTime(time.Unix(int64(i), 0))); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if _, err := s.librarySnapshot(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	base := s.librarySnap
	snap, err := s.buildLibrarySnapshot(ctx, base.gen, base)
	if err != nil {
		t.Fatal(err)
	}
	if snap.storageByKind["images"] != (KindStat{Count: 1, Bytes: 12}) || snap.storageByKind["videos"] != (KindStat{Count: 1, Bytes: 8}) || len(snap.storageByKind) != 2 {
		t.Fatalf("unexpected per-path maxima: %+v", snap.storageByKind)
	}
}
