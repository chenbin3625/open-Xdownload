package storage

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

func newFlightTestStore(t *testing.T) (*Store, string, Job) {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "flight.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	root := t.TempDir()
	ctx := context.Background()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	return store, root, job
}

func TestInitialLibraryPageDoesNotWaitForSnapshot(t *testing.T) {
	store, root, job := newFlightTestStore(t)
	ctx := context.Background()
	path := filepath.Join(root, "recorded.jpg")
	for _, tweetID := range []string{"older", "newer"} {
		if _, err := store.CreateDownload(ctx, DownloadRecord{
			JobID: job.ID, TweetID: tweetID, MediaURL: "https://pbs.twimg.com/" + tweetID + ".jpg",
			FilePath: path, Bytes: 10,
		}); err != nil {
			t.Fatal(err)
		}
	}
	writeLibraryTestFile(t, path, "media")
	writeLibraryTestFile(t, filepath.Join(root, "orphan.jpg"), "orphan")

	var builds atomic.Int32
	store.libraryBuildHook = func() { builds.Add(1) }
	initial, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Initial: true, PageSize: 10})
	if err != nil || !initial.Partial || len(initial.Items) != 1 || initial.Items[0].TweetID != "newer" {
		t.Fatalf("initial page = %+v, err=%v", initial, err)
	}
	if builds.Load() != 0 {
		t.Fatal("initial page built the snapshot")
	}
	full, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{PageSize: 10})
	if err != nil || full.Partial || len(full.Items) != 2 || full.Pagination.Total != 2 {
		t.Fatalf("full page = %+v, err=%v", full, err)
	}
	warm, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Initial: true, PageSize: 10})
	if err != nil || warm.Partial || len(warm.Items) != 2 || builds.Load() != 1 {
		t.Fatalf("warm initial page = %+v, builds=%d, err=%v", warm, builds.Load(), err)
	}
}

// 并发请求共享同一次快照构建；请求方取消不会中止构建，结果仍会被缓存供后续请求复用。
func TestLibrarySnapshotCoalescesAndSurvivesCancel(t *testing.T) {
	store, root, job := newFlightTestStore(t)
	if _, err := store.CreateDownload(context.Background(), DownloadRecord{
		JobID: job.ID, TweetID: "tw-1", MediaURL: "https://pbs.twimg.com/1.jpg",
		FilePath: filepath.Join(root, "one.jpg"), Bytes: 10,
	}); err != nil {
		t.Fatal(err)
	}

	var builds atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	store.libraryBuildHook = func() {
		if builds.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := store.ListLibraryDownloadsPage(cancelledCtx, LibraryPageOptions{Page: 1, PageSize: 10})
		errCh <- err
	}()
	<-started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller err = %v, want context.Canceled", err)
	}

	// 取消之后到达的并发请求共享仍在进行的构建，不会各自重跑。
	var wg sync.WaitGroup
	pages := make([]LibraryPage, 3)
	errs := make([]error, 3)
	for i := range pages {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			pages[i], errs[i] = store.ListLibraryDownloadsPage(context.Background(), LibraryPageOptions{Page: 1, PageSize: 10})
		}(i)
	}
	// 给并发请求时间挂到同一 flight 上。
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	for i := range pages {
		if errs[i] != nil || pages[i].Pagination.Total != 1 || len(pages[i].Items) != 1 {
			t.Fatalf("caller %d: page=%+v err=%v", i, pages[i], errs[i])
		}
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("build count = %d, want 1 shared build", got)
	}
	// 构建在取消后已完成并写入缓存，后续读取不再触发构建。
	if _, err := store.ListLibraryDownloadsPage(context.Background(), LibraryPageOptions{Page: 1, PageSize: 10}); err != nil {
		t.Fatal(err)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("build count after cached read = %d, want 1", got)
	}
}

// 读取方到达后才提交的写入不能被到达前开始的构建结果掩盖：等待旧构建结束后需重建。
func TestLibrarySnapshotWaiterSeesWriteCommittedAfterFlightStarted(t *testing.T) {
	store, root, job := newFlightTestStore(t)
	if _, err := store.CreateDownload(context.Background(), DownloadRecord{
		JobID: job.ID, TweetID: "tw-1", MediaURL: "https://pbs.twimg.com/1.jpg",
		FilePath: filepath.Join(root, "one.jpg"), Bytes: 10,
	}); err != nil {
		t.Fatal(err)
	}

	var builds atomic.Int32
	releaseFirst := make(chan struct{})
	firstStarted := make(chan struct{})
	store.libraryBuildHook = func() {
		if builds.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
		}
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := store.ListLibraryDownloadsPage(context.Background(), LibraryPageOptions{Page: 1, PageSize: 10})
		firstDone <- err
	}()
	<-firstStarted

	// 旧构建开始后提交写入。
	if _, err := store.CreateDownload(context.Background(), DownloadRecord{
		JobID: job.ID, TweetID: "tw-2", MediaURL: "https://pbs.twimg.com/2.jpg",
		FilePath: filepath.Join(root, "two.jpg"), Bytes: 20,
	}); err != nil {
		t.Fatal(err)
	}

	pageCh := make(chan LibraryPage, 1)
	errCh := make(chan error, 1)
	go func() {
		page, err := store.ListLibraryDownloadsPage(context.Background(), LibraryPageOptions{Page: 1, PageSize: 10})
		pageCh <- page
		errCh <- err
	}()
	time.Sleep(20 * time.Millisecond)
	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	page := <-pageCh
	if page.Pagination.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("waiter page = %+v, want both downloads", page)
	}
	if got := builds.Load(); got < 1 || got > 2 {
		t.Fatalf("build count = %d, want 1 (write visible to in-flight scan) or 2 (rebuild)", got)
	}
}
