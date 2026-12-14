package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestArchiveStatsIssuesBoundedAndSummarized(t *testing.T) {
	var stats archiveStats
	for i := 0; i < maxArchiveStatsIssues+42; i++ {
		stats.addIssue(fmt.Sprintf("归档 @user%d 失败: timeout", i))
	}
	if len(stats.Issues) != maxArchiveStatsIssues {
		t.Fatalf("len(stats.Issues) = %d, want %d", len(stats.Issues), maxArchiveStatsIssues)
	}
	if stats.DroppedIssues != 42 {
		t.Fatalf("stats.DroppedIssues = %d, want 42", stats.DroppedIssues)
	}
	summary := archiveStatsIssueSummary(stats)
	if !strings.Contains(summary, "另有 42 条异常已省略") {
		t.Fatalf("summary missing dropped issues note: %q", summary)
	}

	// Merging into another stats must preserve the cap and accumulate DroppedIssues.
	var target archiveStats
	for i := 0; i < 80; i++ {
		target.addIssue(fmt.Sprintf("归档 @a%d 失败: err", i))
	}
	target.merge(stats)
	if len(target.Issues) != maxArchiveStatsIssues {
		t.Fatalf("merged len(Issues) = %d, want %d", len(target.Issues), maxArchiveStatsIssues)
	}
	wantDropped := 42 + (80 + maxArchiveStatsIssues - maxArchiveStatsIssues)
	if target.DroppedIssues != wantDropped {
		t.Fatalf("merged DroppedIssues = %d, want %d", target.DroppedIssues, wantDropped)
	}
}

func TestCollectArchiveMembersBatchedCheckpointFlushesOnErrorAndResume(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "members-cp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateJob(ctx, storage.JobKindList, "10", "list")
	if err != nil {
		t.Fatal(err)
	}

	oldDelay := memberPageDelay
	memberPageDelay = 0
	defer func() { memberPageDelay = oldDelay }()

	mgr := &Manager{store: store}
	// Fail on page 4 (index 3): pages 1..3 must still be flushed to checkpoint before returning error.
	callCount := 0
	_, err = mgr.collectArchiveMembers(ctx, ctx, job, func(cursor, _ string) (xapi.UserPage, error) {
		callCount++
		if callCount == 4 {
			return xapi.UserPage{}, errors.New("transient boom")
		}
		return xapi.UserPage{
			Users:  []xapi.User{{ID: fmt.Sprintf("u%d", callCount), ScreenName: fmt.Sprintf("user%d", callCount)}},
			Cursor: fmt.Sprintf("c%d", callCount),
		}, nil
	})
	if err == nil {
		t.Fatal("expected transient error on page 4")
	}

	// Resume from saved checkpoint: cursor must start at "c3" and finish cleanly across 12 more pages.
	resumed := 0
	users, err := mgr.collectArchiveMembers(ctx, ctx, job, func(cursor, _ string) (xapi.UserPage, error) {
		if resumed == 0 && cursor != "c3" {
			t.Fatalf("resumed cursor = %q, want c3", cursor)
		}
		resumed++
		idx := 3 + resumed
		next := fmt.Sprintf("c%d", idx)
		if resumed == 12 {
			next = ""
		}
		return xapi.UserPage{
			Users:  []xapi.User{{ID: fmt.Sprintf("u%d", idx), ScreenName: fmt.Sprintf("user%d", idx)}},
			Cursor: next,
		}, nil
	})
	if err != nil {
		t.Fatalf("resume collectArchiveMembers: %v", err)
	}
	if len(users) != 15 {
		t.Fatalf("len(users) = %d, want 15", len(users))
	}
}

func TestCollapseDedupAliasesWithCachedStatAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	f1 := filepath.Join(realDir, "a.jpg")
	f1Hard := filepath.Join(realDir, "a-hard.jpg")
	f1Spell := filepath.Join(linkDir, "a.jpg")
	f2 := filepath.Join(realDir, "b.jpg")
	if err := os.WriteFile(f1, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(f1, f1Hard); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	members := collapseDedupAliases([]storage.DedupCandidate{
		{Path: f1, Size: 5, ModNS: 100},
		{Path: f1Hard, Size: 5, ModNS: 90},
		{Path: f1Spell, Size: 5, ModNS: 110},
		{Path: f2, Size: 5, ModNS: 120},
	})
	if len(members) != 2 {
		t.Fatalf("len(members) = %d, want 2: %+v", len(members), members)
	}
	if len(members[0].aliases) != 1 || members[0].aliases[0] != f1Hard {
		t.Fatalf("aliases = %v, want [%s]", members[0].aliases, f1Hard)
	}
	if len(members[0].spellings) != 1 || members[0].spellings[0] != f1Spell {
		t.Fatalf("spellings = %v, want [%s]", members[0].spellings, f1Spell)
	}
	if members[0].modNS != 90 {
		t.Fatalf("modNS = %d, want 90", members[0].modNS)
	}
}

func TestCacheAuthorAvatarRespectsCanceledContext(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "avatar-cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("img"))
	}))
	defer srv.Close()

	mgr := &Manager{store: store}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	mgr.cacheAuthorAvatar(canceledCtx, config.AppConfig{}, "u1", "alice", srv.URL+"/avatar.jpg")
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests on canceled ctx, got %d", hits.Load())
	}
}
