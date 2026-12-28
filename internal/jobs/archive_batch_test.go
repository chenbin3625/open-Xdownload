package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestSelectArchiveBatchOrdersByLeastRecentSync(t *testing.T) {
	now := time.Now()
	users := []xapi.User{
		{ID: "u1", ScreenName: "recent"},
		{ID: "u2", ScreenName: "old"},
		{ID: "u3", ScreenName: "never-a"},
		{ID: "u2", ScreenName: "duplicate"},
		{ID: "", ScreenName: "empty"},
		{ID: "u4", ScreenName: "blocked", Blocking: true},
		{ID: "u5", ScreenName: "muted", Muting: true},
		{ID: "u6", ScreenName: "never-b"},
	}
	synced := map[string]time.Time{
		"u1": now,
		"u2": now.Add(-2 * time.Hour),
	}

	got := selectArchiveBatchWithPrimary(users, synced, 3, false)
	want := []string{"u3", "u6", "u2"}
	if len(got) != len(want) {
		t.Fatalf("selected %d users, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i] {
			t.Fatalf("selected[%d] = %s, want %s", i, got[i].ID, want[i])
		}
	}
}

const emptyTimelinePayload = `{"data":{"user":{"result":{"timeline_v2":{"timeline":{"instructions":[]}}}}}}`

func seedArchiveBatchJob(t *testing.T, store *storage.Store, mode storage.ArchiveMode) storage.Job {
	t.Helper()
	job, err := store.CreateArchiveJob(context.Background(), storage.JobDraft{
		Kind: storage.JobKindFollowing, Input: "me", ArchiveMode: mode, BatchSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestArchiveUsersAppliesBatchSizeToTweetModes(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	store.TouchTweetSync(ctx, "u1")
	store.TouchTweetSync(ctx, "u3")

	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	var names []string
	pool := archiveTestPool(t, &cfg, func(w http.ResponseWriter, r *http.Request) {
		variables := r.URL.Query().Get("variables")
		var vars struct {
			ScreenName string `json:"screenName"`
		}
		_ = json.Unmarshal([]byte(variables), &vars)
		names = append(names, vars.ScreenName)
		fmt.Fprint(w, emptyTimelinePayload)
	})
	job := seedArchiveBatchJob(t, store, storage.ArchiveTweets)
	users := []xapi.User{
		{ID: "u1", ScreenName: "synced-a"},
		{ID: "u2", ScreenName: "never"},
		{ID: "u3", ScreenName: "synced-b"},
	}
	if _, err := NewManager(store, parser.NewService(), NewEventBus()).archiveUsers(
		ctx, ctx, job, cfg, pool, users, nil, 0, 1,
	); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "never" {
		t.Fatalf("requested users = %v, want only never-synced user", names)
	}
}

func TestFollowingOverlapBeforeBatchSelection(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip=%t", skip), func(t *testing.T) {
			store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx := context.Background()
			for _, input := range []string{"@ALICE", "202"} {
				if _, err := store.CreateJob(ctx, storage.JobKindUser, input, input); err != nil {
					t.Fatal(err)
				}
			}
			job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
				Kind: storage.JobKindFollowing, Input: "@owner", ArchiveMode: storage.ArchiveTweets, BatchSize: 1,
				Filter: &config.ArchiveFilter{SkipFollowingOverlap: skip},
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal, IncrementalArchive: true, ArchiveFilter: &config.ArchiveFilter{MinBytes: 100}}
			if filter := effectiveFilter(cfg, job); filter == nil || filter.MinBytes != 100 {
				t.Fatalf("global media filter lost: %+v", filter)
			}
			pool := archiveTestPool(t, &cfg, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, emptyTimelinePayload)
			})
			manager := NewManager(store, parser.NewService(), NewEventBus())
			list, err := manager.ensureListEntity(ctx, cfg, "following", "following-owner:1", "owner")
			if err != nil {
				t.Fatal(err)
			}
			users := []xapi.User{{ID: "101", ScreenName: "alice"}, {ID: "202", ScreenName: "bob"}, {ID: "303", ScreenName: "carol"}}
			if err := store.SaveTweetSync(ctx, storage.TweetSync{UserID: "303", LastID: "100", Status: "completed"}); err != nil {
				t.Fatal(err)
			}
			stats, err := manager.archiveUsers(ctx, ctx, job, cfg, pool, users, &list, 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			wantID, wantSkipped, wantIncremental := "101", 0, 0
			if skip {
				wantID, wantSkipped, wantIncremental = "303", 2, 1
			}
			if stats.Users != 1 || stats.OverlapCount != 2 || stats.SkippedUsers != wantSkipped || stats.IncrementalUsers != wantIncremental || len(stats.Issues) != 0 {
				t.Fatalf("unexpected stats: %+v", stats)
			}
			links, err := store.GetUserLinkTargets(ctx, wantID)
			if err != nil || len(links) != 1 || links[0].ListID != list.ListID {
				t.Fatalf("user %s links = %+v, err = %v", wantID, links, err)
			}
			manager.completeArchive(ctx, job, stats)
			saved, err := store.GetJob(ctx, job.ID)
			if err != nil || saved.Error != "" || !strings.Contains(saved.Message, "关注 @owner") || !strings.Contains(saved.Message, "@alice、@bob") {
				t.Fatalf("completion = %+v, err = %v", saved, err)
			}
		})
	}
}

func TestArchiveUsersBatchSizeIgnoredForMediaMode(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	store.TouchTweetSync(ctx, "u1")
	store.TouchTweetSync(ctx, "u3")

	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	var mediaCalls int
	pool := archiveTestPool(t, &cfg, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/UserPhotoTimeline") {
			mediaCalls++
			fmt.Fprint(w, mediaTimelinePayload(nil, ""))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/UserVideoTimeline") {
			fmt.Fprint(w, mediaVideoTimelinePayload(nil, ""))
			return
		}
		http.NotFound(w, r)
	})
	job := seedArchiveBatchJob(t, store, storage.ArchiveMedia)
	users := []xapi.User{
		{ID: "u1", ScreenName: "a"},
		{ID: "u2", ScreenName: "b"},
		{ID: "u3", ScreenName: "c"},
	}
	if _, err := NewManager(store, parser.NewService(), NewEventBus()).archiveUsers(
		ctx, ctx, job, cfg, pool, users, nil, 0, 1,
	); err != nil {
		t.Fatal(err)
	}
	if mediaCalls != 3 {
		t.Fatalf("media calls = %d, want 3 (batchSize must not apply to media)", mediaCalls)
	}
}

func TestArchiveUsersBatchResumeKeepsOriginalSelection(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	store.TouchTweetSync(ctx, "u1") // 已归档，不应入选

	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	var names []string
	pool := archiveTestPool(t, &cfg, func(w http.ResponseWriter, r *http.Request) {
		var vars struct {
			ScreenName string `json:"screenName"`
		}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("variables")), &vars)
		names = append(names, vars.ScreenName)
		fmt.Fprint(w, emptyTimelinePayload)
	})
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindFollowing, Input: "me", ArchiveMode: storage.ArchiveTweets, BatchSize: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	oldBudget := archiveSliceBudget
	archiveSliceBudget = 0
	defer func() { archiveSliceBudget = oldBudget }()

	manager := NewManager(store, parser.NewService(), NewEventBus())
	users := []xapi.User{
		{ID: "u1", ScreenName: "synced"},
		{ID: "u2", ScreenName: "never-a"},
		{ID: "u3", ScreenName: "never-b"},
	}
	if _, err := manager.archiveUsers(ctx, ctx, job, cfg, pool, users, nil, 0, 1); !errors.Is(err, errYieldExecution) {
		t.Fatalf("first slice err = %v, want yield", err)
	}
	if _, err := manager.archiveUsers(ctx, ctx, job, cfg, pool, users, nil, 0, 1); err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 || names[0] != "never-a" || names[1] != "never-b" {
		t.Fatalf("requested users = %v, want [never-a never-b] and no reselection", names)
	}
}

func TestArchiveUsersBatchTouchesProtectedNonFollowingUser(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind: storage.JobKindUser, Input: "locked", ArchiveMode: storage.ArchiveTweets, BatchSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	users := []xapi.User{{
		ID: "u1", ScreenName: "locked", Protected: true, Following: false,
	}}
	stats, err := NewManager(store, parser.NewService(), NewEventBus()).archiveUsers(
		ctx, ctx, job, cfg, nil, users, nil, 0, 1,
	)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Users != 1 {
		t.Fatalf("stats.Users = %d, want 1", stats.Users)
	}
	times, err := store.ListTweetSyncUpdatedAt(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if times["u1"].IsZero() {
		t.Fatal("protected non-following user was not touched; it would pin a batch slot")
	}
}
