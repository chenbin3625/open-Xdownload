package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

// TestUpdateConfigSurvivesConcurrentWriters 覆盖"事务里先读后写"的锁升级问题：
// 默认的 BEGIN DEFERRED 会让事务以读者身份开始，写第一条语句时才升级为写者，而
// busy_timeout 对锁升级不生效，并发写者会立刻拿到 SQLITE_BUSY(5)/SQLITE_BUSY_SNAPSHOT(517)。
// 修复前 8 个 goroutine 全部失败。
func TestUpdateConfigSurvivesConcurrentWriters(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	base, err := store.GetConfig(ctx)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}

	const writers, iterations = 8, 25
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				cfg := base
				cfg.MaxConcurrency = 2 + (w+i)%8
				cfg.DownloadDir = filepath.Join(t.TempDir(), fmt.Sprintf("writer-%d-%d", w, i))
				if _, err := store.UpdateConfig(ctx, cfg); err != nil && errs[w] == nil {
					errs[w] = err
				}
			}
		}(w)
	}
	wg.Wait()
	for w, err := range errs {
		if err != nil {
			t.Fatalf("concurrent UpdateConfig writer %d failed: %v", w, err)
		}
	}
	var stored config.AppConfig
	if err := store.db.GetContext(ctx, &stored, storedConfigQuery); err != nil {
		t.Fatal(err)
	}
	cached, err := store.GetStoredConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cached.DownloadDir != stored.DownloadDir {
		t.Fatalf("cached directory = %q, database directory = %q", cached.DownloadDir, stored.DownloadDir)
	}
}

// TestOpenSurvivesConcurrentOpens 覆盖启动期竞态：main.go 在 Open 出错时直接退出，
// 因此多个进程同时首次启动必须都能成功。修复前 4 个并发 Open 会有多个失败
// （journal_mode 切换的 SQLITE_BUSY、app_config.id 唯一约束、duplicate column name、
// trigger already exists）。
func TestOpenSurvivesConcurrentOpens(t *testing.T) {
	for trial := 0; trial < 5; trial++ {
		path := filepath.Join(t.TempDir(), "test.db")
		stores := make([]*Store, 4)
		errs := make([]error, 4)
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				stores[i], errs[i] = Open(path)
			}(i)
		}
		wg.Wait()
		for i, store := range stores {
			if store != nil {
				store.Close()
			}
			if errs[i] != nil {
				t.Fatalf("trial %d: concurrent Open %d failed: %v", trial, i, errs[i])
			}
		}
	}
}

// TestDownloadLookupsUseUniqueIndexes 锁住归档热路径的查询计划。downloads 的两个唯一
// 索引都是部分索引，SQLite 只在查询能"证明"满足索引谓词时才会使用它们；一旦谓词被
// 改回纯绑定参数，这些每个媒体文件都要跑一次的查找会静默退化为全表扫描
// （5 万行约 2.5ms/次，1000 个媒体的归档要多花数秒）。
func TestDownloadLookupsUseUniqueIndexes(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	cases := []struct {
		name  string
		query string
		index string
		args  []any
	}{
		{"GetDownloadByTweetMedia", downloadByTweetMediaQuery, "idx_downloads_tweet_media_unique", []any{"tweet-1", "https://example.com/a.jpg"}},
		{"GetDownloadByTweetMedia/空 tweet_id", downloadByMediaURLQuery, "idx_downloads_media_url_unique", []any{"https://example.com/a.jpg"}},
		{"GetMediaDownloadState", mediaDownloadStateByTweetQuery, "idx_downloads_tweet_media_unique", []any{"tweet-1", "https://example.com/a.jpg"}},
		{"GetMediaDownloadState/空 tweet_id", mediaDownloadStateByMediaURLQuery, "idx_downloads_media_url_unique", []any{"https://example.com/a.jpg"}},
		{"HasDownload", hasDownloadByTweetMediaQuery, "idx_downloads_tweet_media_unique", []any{"tweet-1", "https://example.com/a.jpg"}},
		{"HasDownload/空 tweet_id", hasDownloadByMediaURLQuery, "idx_downloads_media_url_unique", []any{"https://example.com/a.jpg"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.db.Query("EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			if err != nil {
				t.Fatalf("explain: %v", err)
			}
			defer rows.Close()
			plan := []string{}
			for rows.Next() {
				var id, parent, notUsed int
				var detail string
				if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
					t.Fatalf("scan plan: %v", err)
				}
				plan = append(plan, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("plan rows: %v", err)
			}
			joined := strings.Join(plan, "\n")
			// 必须点名索引：全表扫描在 JOIN 里显示为 "SCAN d"（别名）而不是
			// "SCAN downloads"，只查后者会漏掉 GetMediaDownloadState 的退化。
			if !strings.Contains(joined, tc.index) {
				t.Fatalf("查询没有用到 %s，计划:\n%s\n查询:\n%s", tc.index, joined, tc.query)
			}
			for _, scan := range []string{"SCAN downloads", "SCAN d "} {
				if strings.Contains(joined+" ", scan) {
					t.Fatalf("查询里 downloads 仍是全表扫描（%q），计划:\n%s\n查询:\n%s", scan, joined, tc.query)
				}
			}
		})
	}
}

// TestConcurrentArchiveScheduleClaimCreatesJobsOnce 覆盖计划领取的并发原子性：
// 多个调度器/多个 Store 实例同时用同一快照领取，只能有一个成功、只创建一批任务。
func TestConcurrentArchiveScheduleClaimCreatesJobsOnce(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	schedule, err := store.CreateArchiveSchedule(ctx, ArchiveSchedule{
		Name: "daily", Enabled: true, IntervalMinutes: MinArchiveScheduleIntervalMinutes,
		Items: []ArchiveScheduleItem{{Kind: JobKindUser, Input: "alice"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	errs := make([]error, workers)
	var successes, alreadyClaimed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			jobs, err := store.CreateScheduledArchiveJobs(ctx, schedule, time.Now().UTC())
			switch {
			case err == nil:
				if len(jobs) != 1 {
					errs[i] = fmt.Errorf("claimed %d jobs, want 1", len(jobs))
					return
				}
				successes.Add(1)
			case errors.Is(err, ErrArchiveScheduleAlreadyClaimed):
				alreadyClaimed.Add(1)
			default:
				errs[i] = err
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	if successes.Load() != 1 {
		t.Fatalf("successful claims = %d, want 1 (other %d should be AlreadyClaimed)", successes.Load(), alreadyClaimed.Load())
	}
	if alreadyClaimed.Load() != workers-1 {
		t.Fatalf("already-claimed count = %d, want %d", alreadyClaimed.Load(), workers-1)
	}
	var jobCount int
	if err := store.db.Get(&jobCount, `SELECT COUNT(*) FROM jobs WHERE kind = ? AND input = ?`, JobKindUser, "alice"); err != nil {
		t.Fatal(err)
	}
	if jobCount != 1 {
		t.Fatalf("created %d jobs, want 1 (duplicate claims executed the schedule twice)", jobCount)
	}
	final, err := store.GetArchiveSchedule(ctx, schedule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.ClaimVersion != schedule.ClaimVersion+1 {
		t.Fatalf("claim_version = %d, want %d", final.ClaimVersion, schedule.ClaimVersion+1)
	}
}

// TestConcurrentReserveAutomaticRetryJobCreatesOneTask 并发调用复用接口也只能产生一条任务。
func TestConcurrentReserveAutomaticRetryJobCreatesOneTask(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	const workers = 8
	errs := make([]error, workers)
	var reserved atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			job, err := store.ReserveAutomaticRetryJob(ctx)
			if err != nil {
				errs[i] = err
				return
			}
			if job != nil {
				reserved.Add(1)
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	if reserved.Load() != 1 {
		t.Fatalf("reserved %d retry jobs, want 1", reserved.Load())
	}
	var rows int
	if err := store.db.Get(&rows, `SELECT COUNT(*) FROM jobs WHERE kind = ? AND input = ?`, JobKindFailedRetry, AutomaticFailedRetryInput); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("automatic retry rows = %d, want 1", rows)
	}
}

// TestConcurrentLibraryPageDuringWrites 覆盖分页快照与写入并发：读路径不得报错、不得把
// 同一文件在一页里重复返回（-race 下同时覆盖缓存/快照的数据竞争）。
func TestConcurrentLibraryPageDuringWrites(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	const writers, readers, iterations = 1, 4, 15
	errs := make([]error, readers)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			path := filepath.Join(root, fmt.Sprintf("media-%d.jpg", i))
			if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
				return
			}
			if _, err := store.CreateDownload(ctx, DownloadRecord{
				JobID: job.ID, TweetID: fmt.Sprintf("t%d", i),
				MediaURL: fmt.Sprintf("https://pbs.twimg.com/media/%d.jpg", i), FilePath: path, Bytes: 1,
			}); err != nil {
				return
			}
		}
	}()
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: MaxLibraryPageSize})
				if err != nil {
					errs[i] = err
					return
				}
				seen := make(map[string]struct{}, len(page.Items))
				for _, item := range page.Items {
					if _, exists := seen[item.FilePath]; exists {
						errs[i] = fmt.Errorf("duplicate file path in one page: %s", item.FilePath)
						return
					}
					seen[item.FilePath] = struct{}{}
				}
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("reader %d: %v", i, err)
		}
	}
	final, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: MaxLibraryPageSize})
	if err != nil {
		t.Fatal(err)
	}
	if final.Pagination.Total != iterations {
		t.Fatalf("final total = %d, want %d", final.Pagination.Total, iterations)
	}
}

// TestConcurrentArchiveWritesAndReadsNoSQLiteBusy 模拟大关注列表归档期间的多协程并发写
// （4 路媒体下载写 + 4 路头像缓存写 + 主任务推文/检查点/账号统计写 + 后台维护 Optimize）
// 与多路并发读，验证单写池 + 独立读池下零 SQLITE_BUSY(5)。
func TestConcurrentArchiveWritesAndReadsNoSQLiteBusy(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	account, err := store.CreateXAccount(ctx, XAccount{
		ScreenName: "owner",
		AuthToken:  "tok-owner",
		CSRFToken:  "ct0-owner",
		Active:     true,
		IsPrimary:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindFollowing, "owner", "following")
	if err != nil {
		t.Fatal(err)
	}

	const (
		mediaWorkers  = 4
		avatarWorkers = 4
		readers       = 4
		rounds        = 25
	)
	var (
		wg    sync.WaitGroup
		errMu sync.Mutex
		first error
	)
	recordErr := func(label string, err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if first == nil {
			first = fmt.Errorf("%s: %w", label, err)
		}
		errMu.Unlock()
	}

	for w := 0; w < mediaWorkers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				tweetID := fmt.Sprintf("tw-%d-%d", w, i)
				mediaURL := fmt.Sprintf("https://pbs.twimg.com/media/%d_%d.jpg", w, i)
				filePath := filepath.Join(root, fmt.Sprintf("m-%d-%d.jpg", w, i))
				if _, err := store.CreateDownload(ctx, DownloadRecord{
					JobID:    job.ID,
					TweetID:  tweetID,
					MediaURL: mediaURL,
					FilePath: filePath,
					Bytes:    128,
				}); err != nil {
					recordErr("CreateDownload", err)
					return
				}
				if i%5 == 0 {
					if err := store.UpsertUnavailableMedia(ctx, UnavailableMedia{
						MediaURL: mediaURL + "?missing=1",
						TweetID:  tweetID,
						Error:    "http 404",
					}); err != nil {
						recordErr("UpsertUnavailableMedia", err)
						return
					}
				}
			}
		}(w)
	}

	for w := 0; w < avatarWorkers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				if err := store.UpsertAvatarCache(ctx, AvatarCache{
					UserID:      fmt.Sprintf("u-%d-%d", w, i),
					ScreenName:  fmt.Sprintf("user_%d_%d", w, i),
					SourceURL:   fmt.Sprintf("https://pbs.twimg.com/profile_images/%d_%d.jpg", w, i),
					FilePath:    filepath.Join(root, fmt.Sprintf("av-%d-%d.jpg", w, i)),
					ContentType: "image/jpeg",
				}); err != nil {
					recordErr("UpsertAvatarCache", err)
					return
				}
			}
		}(w)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			tweet := parser.TweetData{
				ID:        fmt.Sprintf("main-tw-%d", i),
				Text:      fmt.Sprintf("following batch tweet %d", i),
				CreatedAt: time.Now().UTC(),
				Author:    parser.Author{ID: fmt.Sprintf("author-%d", i%10), ScreenName: fmt.Sprintf("author_%d", i%10), Name: "Author"},
				Media:     []parser.Media{{ID: fmt.Sprintf("med-%d", i), Type: parser.MediaPhoto, URL: fmt.Sprintf("https://pbs.twimg.com/media/main_%d.jpg", i)}},
			}
			if err := store.PrepareArchiveTweetsBatch(ctx, job.ID, []ArchiveTweetBatchItem{{
				Tweet:       tweet,
				BodyStatus:  "archived",
				MediaStatus: "pending",
			}}); err != nil {
				recordErr("PrepareArchiveTweetsBatch", err)
				return
			}
			if err := store.SaveJobCheckpoint(ctx, job.ID, []byte(fmt.Sprintf(`{"next":%d}`, i))); err != nil {
				recordErr("SaveJobCheckpoint", err)
				return
			}
			if err := store.IncrementXAccountStat(ctx, account.ID, "UserMedia", time.Now().UTC()); err != nil {
				recordErr("IncrementXAccountStat", err)
				return
			}
			job.Message = fmt.Sprintf("已处理 %d", i)
			if _, err := store.UpdateJobAndGet(ctx, job); err != nil {
				recordErr("UpdateJobAndGet", err)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			if err := store.Optimize(ctx); err != nil {
				recordErr("Optimize", err)
				return
			}
			if _, err := store.PruneFailedRecords(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
				recordErr("PruneFailedRecords", err)
				return
			}
		}
	}()

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				if _, _, err := store.DashboardMeta(ctx); err != nil {
					recordErr("DashboardMeta", err)
					return
				}
				if _, err := store.ListJobs(ctx, 20); err != nil {
					recordErr("ListJobs", err)
					return
				}
				if _, err := store.ListTweets(ctx, TweetFilter{Page: 1, PageSize: 20}); err != nil {
					recordErr("ListTweets", err)
					return
				}
				if _, _, err := store.LoadJobCheckpoint(ctx, job.ID); err != nil {
					recordErr("LoadJobCheckpoint", err)
					return
				}
			}
		}()
	}

	wg.Wait()
	if first != nil {
		t.Fatalf("concurrent archive writes/reads failed: %v", first)
	}
}
