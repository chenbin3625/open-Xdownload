package storage

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

func TestLargeLibrarySnapshotReusesAppendBase(t *testing.T) {
	old := librarySnapshotMaxEntries
	librarySnapshotMaxEntries = 1
	t.Cleanup(func() { librarySnapshotMaxEntries = old })
	ctx := context.Background()
	s, root, job := newFlightTestStore(t)
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	archiveCursorTweet(t, s, job.ID, "original", at.Add(5*time.Minute), 0, 0, 0)
	archiveCursorTweet(t, s, job.ID, "replacement", at.Add(time.Minute), 0, 0, 0)
	if _, err := s.db.Exec(`UPDATE tweets SET screen_name='replacement', author_name='New Owner' WHERE id='replacement'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertUser(ctx, User{ID: "folder", ScreenName: "folder", Name: "Folder Owner"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureUserEntity(ctx, "folder", root, "folder"); err != nil {
		t.Fatal(err)
	}
	appendRow := func(tweet, path string, size int64, minute int) int64 {
		t.Helper()
		result, err := s.db.Exec(`INSERT INTO downloads(job_id,tweet_id,media_url,file_path,bytes,created_at) VALUES(?,?,?,?,?,?)`,
			job.ID, tweet, "https://example.test/"+strconv.Itoa(minute), path, size, formatSortableTime(at.Add(time.Duration(minute)*time.Minute)))
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		s.noteLibraryDownloadWrite(id)
		return id
	}
	orphan := filepath.Join(root, "folder", "orphan.gif")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(orphan, at, at.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	dupPath := filepath.Join(root, "shared.JPG")
	firstID := appendRow("original", dupPath, 40, 1)
	videoID := appendRow("", filepath.Join(root, "video.mp4"), 15, 3)
	base, err := s.librarySnapshot(ctx)
	if err != nil || !slices.Equal(base.publishedIDs, []int64{firstID, -1, videoID}) {
		t.Fatalf("initial snapshot = %+v, err = %v", base, err)
	}

	appendRow("original", dupPath, 90, 0) // 只更新路径历史最大字节数。
	afterLoser, err := s.librarySnapshot(ctx)
	if err != nil || !afterLoser.at.Equal(base.at) || !slices.Equal(afterLoser.publishedIDs, base.publishedIDs) ||
		afterLoser.storageByKind["images"] != (KindStat{Count: 1, Bytes: 90}) {
		t.Fatalf("snapshot after losing duplicate = %+v, err = %v", afterLoser, err)
	}
	if base.storageByKind["images"].Bytes != 40 || base.compactEntries[0].maxBytes != 40 {
		t.Fatal("append changed previous snapshot")
	}

	replacementID := appendRow("replacement", dupPath, 11, 7)
	promotedID := appendRow("", orphan, 6, 6)
	blankID := appendRow("", "", 7, 2)
	otherBlankID := appendRow("replacement", "", 8, 8)
	page, err := s.ListLibraryDownloadsPage(ctx, LibraryPageOptions{})
	if err != nil || page.Pagination.Total != 5 || len(page.Items) != 5 || page.Items[0].UserScreenName != "folder" {
		t.Fatalf("page after append = %+v, err = %v", page, err)
	}
	wantOrder := []int64{promotedID, videoID, blankID, otherBlankID, replacementID}
	for i, item := range page.Items {
		if item.ID != wantOrder[i] {
			t.Fatalf("position %d = %d, want %d", i, item.ID, wantOrder[i])
		}
	}
	snap, err := s.librarySnapshot(ctx)
	if err != nil || !snap.at.Equal(base.at) || len(snap.orphans) != 0 {
		t.Fatalf("snapshot after appended winners = %+v, err = %v", snap, err)
	}
	fresh, err := s.buildLibrarySnapshot(ctx, snap.gen, nil)
	if err != nil || !slices.Equal(snap.publishedIDs, fresh.publishedIDs) || !slices.Equal(snap.users, fresh.users) ||
		snap.counts != (libraryCounts{all: 5, images: 1, videos: 1, gifs: 1}) || snap.counts != fresh.counts ||
		!reflect.DeepEqual(snap.userAggregates, fresh.userAggregates) || !reflect.DeepEqual(snap.storageByKind, fresh.storageByKind) {
		t.Fatalf("incremental snapshot differs from full build: incremental=%+v full=%+v err=%v", snap, fresh, err)
	}
}

func TestLargeLibrarySnapshotInvalidatesAppendBase(t *testing.T) {
	old := librarySnapshotMaxEntries
	librarySnapshotMaxEntries = 1
	t.Cleanup(func() { librarySnapshotMaxEntries = old })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, root, job := newFlightTestStore(t)
	write := func(url, path string, bytes int64) int64 {
		t.Helper()
		row, err := s.CreateDownload(ctx, DownloadRecord{
			JobID: job.ID, MediaURL: "https://example.test/" + url, FilePath: filepath.Join(root, path), Bytes: bytes,
		})
		if err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	getSnapshot := func() *librarySnapshot {
		t.Helper()
		snap, err := s.librarySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	firstID := write("first", "first.jpg", 1)
	write("second", "second.jpg", 2)
	base := getSnapshot()
	thirdID := write("third", "third.jpg", 3)

	// Hold the read connection until the flight has selected its incremental base.
	reader := s.reader()
	reader.SetMaxOpenConns(1)
	conn, err := reader.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := reader.Stats().WaitCount
	flightDone := make(chan error, 1)
	go func() {
		_, err := s.librarySnapshot(ctx)
		flightDone <- err
	}()
	for reader.Stats().WaitCount == before {
		select {
		case <-ctx.Done():
			t.Fatal("snapshot flight did not reach the reader")
		case <-time.After(time.Millisecond):
		}
	}
	if id := write("first", "changed.mp4", 10); id != firstID {
		t.Fatalf("update returned %d, want existing ID %d", id, firstID)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-flightDone; err != nil {
		t.Fatal(err)
	}
	updated := getSnapshot()
	if updated.at.Equal(base.at) || updated.counts != (libraryCounts{all: 3, images: 2, videos: 1}) ||
		updated.storageByKind["videos"] != (KindStat{Count: 1, Bytes: 10}) {
		t.Fatalf("snapshot after overlapping update = %+v", updated)
	}

	if _, err := s.DeleteDownloads(ctx, []int64{thirdID}, false); err != nil {
		t.Fatal(err)
	}
	afterDelete := getSnapshot()
	if afterDelete.at.Equal(updated.at) || afterDelete.counts.all != 2 || slices.Contains(afterDelete.publishedIDs, thirdID) {
		t.Fatalf("snapshot after delete = %+v", afterDelete)
	}

	s.librarySnapMu.Lock()
	afterDelete.at = time.Now().Add(-libraryDownloadsCacheTTL)
	s.librarySnapMu.Unlock()
	write("fourth", "fourth.gif", 4)
	refreshed := getSnapshot()
	if refreshed.at.Equal(afterDelete.at) || refreshed.counts != (libraryCounts{all: 3, images: 1, videos: 1, gifs: 1}) {
		t.Fatalf("snapshot after TTL = %+v", refreshed)
	}
}
