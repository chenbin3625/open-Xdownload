package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestDedupPreservesChangedCopiesAndAliases(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	m, s, _ := newDedupTestManager(t, root)
	doc := config.DefaultStorage(root)
	doc.Enabled = true
	doc, err := s.SaveStorageDocument(ctx, doc)
	if err != nil {
		t.Fatal(err)
	}
	data := archiveTestPNG(t)
	for _, name := range []string{"a", "b", "c"} {
		writeDedupFile(t, filepath.Join(root, name+".png"), data)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.Link(filepath.Join(root, name+".png"), filepath.Join(root, name+"2.png")); err != nil {
			t.Fatal(err)
		}
	}
	j, err := s.CreateJob(ctx, storage.JobKindMediaDedup, "scan", "scan")
	if err != nil {
		t.Fatal(err)
	}
	target := doc.Targets[0]
	for _, name := range []string{"c", "a2", "b2"} {
		key := name + ".png"
		_, _, err := s.RecordDownloadedAsset(ctx, storage.RecordDownloadedAssetInput{Asset: storage.Asset{ID: name, Kind: config.AssetImage, PolicyVersion: doc.Version, TargetID: target.ID, TargetVersion: target.Version, Key: key, Size: int64(len(data))}, CreateAsset: true, JobID: j.ID, Kind: config.AssetImage, MediaKey: name, MediaURL: "https://pbs.twimg.com/media/" + key, FilePath: filepath.Join(root, key)})
		if err != nil {
			t.Fatal(err)
		}
	}
	m.processMediaDedup(ctx, ctx, j)
	groups, _, err := s.ListDedupGroups(ctx, j.ID, true, 20, 0)
	if err != nil || len(groups) != 1 {
		t.Fatal(groups, err)
	}
	clean, _, _, err := s.EnqueueDedupCleanup(ctx, j.ID, "clean", nil, "manual", map[int64]string{groups[0].ID: filepath.Join(root, "a.png")})
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 1
	for _, name := range []string{"c", "a2", "b2"} {
		path := filepath.Join(root, name+".png")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		writeDedupFile(t, path, data)
	}
	m.processMediaDedup(ctx, ctx, clean)
	if _, err := os.Stat(filepath.Join(root, "b.png")); !os.IsNotExist(err) {
		t.Fatalf("duplicate remained: %v", err)
	}
	for _, name := range []string{"c", "a2", "b2"} {
		path := filepath.Join(root, name+".png")
		if b, err := os.ReadFile(path); err != nil || string(b) != string(data) {
			t.Fatalf("%s changed: %v", name, err)
		}
		if _, err := s.GetAsset(ctx, name); err != nil {
			t.Fatal(err)
		}
		r, err := s.GetDownloadByTweetMedia(ctx, "", "https://pbs.twimg.com/media/"+name+".png")
		if err != nil || r == nil || r.FilePath != path {
			t.Fatalf("download %s: %+v %v", name, r, err)
		}
		links, err := s.DownloadAssets(ctx, r.ID)
		if err != nil || links[config.AssetImage] != name {
			t.Fatalf("links: %v %v", links, err)
		}
	}
}

func TestStoredImageMatchesEmbeddedMetadataAndRejectsTruncation(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	m, s, cfg := newDedupTestManager(t, root)
	useTestDownloader(t, m)
	cfg.WriteMetadataSidecar = true
	doc := config.DefaultStorage(root)
	doc.Enabled = true
	doc, err := s.SaveStorageDocument(ctx, doc)
	if err != nil {
		t.Fatal(err)
	}
	job, err := s.CreateJob(ctx, storage.JobKindBookmarks, "all", "all")
	if err != nil {
		t.Fatal(err)
	}
	data := archiveTestPNG(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	url := srv.URL + "/photo.png"
	for attempt := 0; attempt < 2; attempt++ {
		res, err := m.downloadAssetMedia(ctx, ctx, job, cfg, doc, url, "101", true, time.Now())
		if err != nil || res.skipped {
			t.Fatalf("attempt %d: %+v %v", attempt, res, err)
		}
		r, err := s.GetDownloadByTweetMedia(ctx, "101", url)
		if err != nil || r == nil {
			t.Fatal(err)
		}
		hash, size, err := filestore.AssetHash(ctx, r.FilePath)
		if err != nil || size <= int64(len(data)) || r.ContentHash != hash || r.Bytes != size {
			t.Fatalf("download: %+v hash=%s size=%d err=%v", r, hash, size, err)
		}
		asset, err := s.GetMediaAsset(ctx, downloader.MediaIdentity(url), config.AssetImage)
		if err != nil || asset == nil || asset.ContentHash != hash || asset.Size != size {
			t.Fatalf("asset: %+v %v", asset, err)
		}
		if attempt == 0 {
			if err := os.Truncate(r.FilePath, 3); err != nil {
				t.Fatal(err)
			}
			if _, ok := m.assetAvailable(ctx, *asset); ok {
				t.Fatal("truncated asset reused")
			}
		}
	}
}

func TestContentReuseChecksActualBytes(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	m, s, cfg := newDedupTestManager(t, root)
	job, err := s.CreateJob(ctx, storage.JobKindBookmarks, "all", "all")
	if err != nil {
		t.Fatal(err)
	}
	old, fresh := filepath.Join(root, "old.png"), filepath.Join(root, "fresh.png")
	writeDedupFile(t, fresh, []byte("good"))
	hash, err := hashDedupFile(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDownload(ctx, storage.DownloadRecord{JobID: job.ID, MediaURL: "https://pbs.twimg.com/media/old.png", FilePath: old, Bytes: 4, ContentHash: hash}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"x", "edit"} {
		writeDedupFile(t, old, []byte(bad))
		if p, _, err := m.findReusableFileByHash(ctx, ctx, hash, fresh); err != nil || p != "" {
			t.Fatalf("reused %q: %v", p, err)
		}
		skipped, err := m.skipSameContentMedia(ctx, ctx, job, cfg, nil, downloader.Result{Path: fresh, Bytes: 4, ContentHash: hash}, "https://pbs.twimg.com/media/fresh.png", "1", "")
		if err != nil || skipped {
			t.Fatalf("skipped=%t err=%v", skipped, err)
		}
		if b, err := os.ReadFile(fresh); err != nil || string(b) != "good" {
			t.Fatal("fresh copy lost")
		}
	}
}

func TestRescanMembersPastThreeKnownPages(t *testing.T) {
	prev := memberPageDelay
	memberPageDelay = 0
	defer func() { memberPageDelay = prev }()
	ctx := t.Context()
	m, s, _ := newDedupTestManager(t, t.TempDir())
	j, err := s.CreateJob(ctx, storage.JobKindList, "list", "list")
	if err != nil {
		t.Fatal(err)
	}
	expired := true
	fetch := func(cur, _ string) (xapi.UserPage, error) {
		if cur == "3" && expired {
			return xapi.UserPage{}, xapi.ErrInvalidTimelineCursor
		}
		id := map[string]string{"": "1", "1": "2", "2": "3", "3": "4"}[cur]
		next := id
		if id == "4" {
			next = ""
		}
		return xapi.UserPage{Users: []xapi.User{{ID: id}}, Cursor: next}, nil
	}
	_, err = m.collectArchiveMembers(ctx, ctx, j, fetch)
	if !xapi.IsInvalidTimelineCursor(err) {
		t.Fatal(err)
	}
	expired = false
	users, err := m.collectArchiveMembers(ctx, ctx, j, fetch)
	if len(users) != 4 || err != nil || users[3].ID != "4" {
		t.Fatalf("resumed %v: %v", users, err)
	}
}

func TestTimelineStreamRestartsStaleCursorAndResumesPageLimit(t *testing.T) {
	ctx := t.Context()
	m, s, cfg := newDedupTestManager(t, t.TempDir())
	cfg.IncrementalArchive = true
	j, err := s.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindBookmarks, Input: "all", ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	const key = "bookmarks:all"
	if err := s.SaveTweetSync(ctx, storage.TweetSync{UserID: key, Cursor: "expired", LastID: "500", Status: "interrupted"}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	walk := func(opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		if opts.StopID != "" {
			t.Fatalf("unexpected stop %s", opts.StopID)
		}
		calls++
		switch calls {
		case 1:
			if opts.Cursor != "expired" {
				t.Fatal(opts)
			}
			return xapi.ErrInvalidTimelineCursor
		case 2:
			if opts.Cursor != "" {
				t.Fatal(opts)
			}
			if err := save(xapi.TweetTimelinePage{Cursor: "next", HeadID: "123"}); err != nil {
				return err
			}
			return xapi.ErrTimelinePageLimit
		case 3:
			if opts.Cursor != "next" || opts.HeadID != "123" {
				t.Fatal(opts)
			}
			return save(xapi.TweetTimelinePage{Complete: true, HeadID: "123"})
		}
		return errors.New("extra call")
	}
	for _, want := range []string{"interrupted", "completed"} {
		m.runTimelineStreamJob(ctx, ctx, j, cfg, &stubXSource{}, xapi.User{}, key, "test", walk)
		state, err := s.GetTweetSync(ctx, key)
		if err != nil || state.Status != want {
			t.Fatalf("state %+v %v", state, err)
		}
		j, err = s.GetJob(ctx, j.ID)
		if err != nil || want == "interrupted" && j.Status != storage.JobPending || want == "completed" && j.Status != storage.JobCompleted {
			t.Fatalf("job %+v %v", j, err)
		}
	}
}

type retryRefreshSource struct{ *stubXSource }

func (*retryRefreshSource) Diagnostics() xapi.PoolDiagnostics {
	return xapi.PoolDiagnostics{Available: 1}
}

func TestStreamRetryUsesOriginalFilterAfterRefresh(t *testing.T) {
	ctx := t.Context()
	m, s, cfg := newDedupTestManager(t, t.TempDir())
	useTestDownloader(t, m)
	data := archiveTestPNG(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/photo.png" {
			t.Errorf("filtered media requested: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(data)
	}))
	defer server.Close()
	original, err := s.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindBookmarks, Input: "all", Filter: &config.ArchiveFilter{MediaTypes: []string{"photo"}}})
	if err != nil {
		t.Fatal(err)
	}
	tweet := parser.TweetData{ID: "101", Author: parser.Author{ID: "42", ScreenName: "alice"}, Media: []parser.Media{{ID: "1", Type: parser.MediaPhoto, URL: server.URL + "/photo.png"}}}
	if err := m.rememberFailedTweet(ctx, original, storage.UserEntity{}, tweet, errors.New("timeout")); err != nil {
		t.Fatal(err)
	}
	refreshed := false
	m.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) {
		return &retryRefreshSource{&stubXSource{fetchTweet: func(context.Context, string, parser.ParseOptions) (parser.TweetData, error) {
			refreshed = true
			tweet.Media = append(tweet.Media, parser.Media{ID: "2", Type: parser.MediaVideo, BestURL: server.URL + "/filtered.mp4"})
			return tweet, nil
		}}}, nil
	})
	retry, err := s.CreateJob(ctx, storage.JobKindFailedRetry, "all", "retry")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := m.retryFailedTweets(ctx, ctx, retry, cfg, true); err != nil || n != 1 || !refreshed {
		t.Fatalf("retried %d refreshed %t: %v", n, refreshed, err)
	}
	if r, err := s.GetDownloadByTweetMedia(ctx, tweet.ID, server.URL+"/photo.png"); err != nil || r == nil {
		t.Fatalf("missing retry download: %v", err)
	}
}

func TestFullTimelineStopBoundary(t *testing.T) {
	for _, tc := range []struct{ incremental, scheduled, backfill, wantOld bool }{{false, false, false, true}, {true, false, false, false}, {false, true, false, false}, {true, true, true, true}} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			ctx := context.Background()
			m, s, cfg := newDedupTestManager(t, t.TempDir())
			cfg.IncrementalArchive = tc.incremental
			source := storage.JobSourceManual
			if tc.scheduled {
				source = storage.JobSourceSchedule
			}
			job, err := s.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "author", ArchiveMode: storage.ArchiveTweets, Source: source, Backfill: tc.backfill})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SaveTweetSync(ctx, storage.TweetSync{UserID: "42", LastID: "100", Status: "completed"}); err != nil {
				t.Fatal(err)
			}
			pool := archiveSingleClientPool(t, &cfg, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, fullReviewTimelinePayload("90", "")) })
			_, err = m.archiveUserWithBudget(ctx, ctx, job, cfg, pool, xapi.User{ID: "42", ScreenName: "author"}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.GetTweet(ctx, "90")
			if (err == nil) != tc.wantOld {
				t.Fatalf("older tweet err=%v, want archived=%t", err, tc.wantOld)
			}
		})
	}
}
