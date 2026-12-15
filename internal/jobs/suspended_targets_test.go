package jobs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

type targetSource struct {
	stubXSource
	lookups   int
	lookupErr error
}

func (s *targetSource) GetUserByInput(_ context.Context, input string) (xapi.User, error) {
	s.lookups++
	if s.lookupErr != nil {
		return xapi.User{}, s.lookupErr
	}
	return xapi.User{ID: "23", ScreenName: input}, nil
}

func TestSuspendedTargetPersistsAndSkipsOnlyMatchingJobs(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "jobs.db")
	source := &targetSource{lookupErr: fmt.Errorf("lookup: %w", xapi.ErrTargetSuspended)}
	open := func() *Manager {
		store, err := storage.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		manager := NewManager(store, nil, NewEventBus())
		manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) { return source, nil })
		return manager
	}
	manager := open()
	run := func(kind storage.JobKind, input string, origin storage.JobSource) storage.Job {
		t.Helper()
		job, err := manager.store.CreateJobFromSource(ctx, kind, input, input, origin)
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := manager.store.ClaimPendingJobs(ctx, 1)
		if err != nil || len(claimed) != 1 || claimed[0].ID != job.ID {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}
		manager.process(ctx, ctx, claimed[0])
		job, err = manager.store.GetJob(ctx, job.ID)
		if err != nil || job.Status != storage.JobCompleted || job.Error != "" {
			t.Fatalf("job = %+v, %v", job, err)
		}
		return job
	}
	first := run(storage.JobKindUser, "@Alice", storage.JobSourceManual)
	if first.TargetStatus != "suspended" || !strings.Contains(first.Message, "已跳过") {
		t.Fatalf("first = %+v", first)
	}
	if err := manager.store.DeleteJob(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	manager.store.Close()
	manager = open()
	defer manager.store.Close()
	source.lookupErr = nil
	for _, kind := range []storage.JobKind{storage.JobKindUser, storage.JobKindFollowing, storage.JobKindLikes} {
		if job := run(kind, "ALICE", storage.JobSourceSchedule); job.TargetStatus != "suspended" || source.lookups != 1 {
			t.Fatalf("cached = %+v, lookups = %d", job, source.lookups)
		}
	}
	if job := run(storage.JobKindUser, "bob", storage.JobSourceManual); job.TargetStatus != "available" || source.lookups != 2 {
		t.Fatalf("other user = %+v, lookups = %d", job, source.lookups)
	}
	for _, kind := range []storage.JobKind{storage.JobKindList, storage.JobKindSearch, storage.JobKindBookmarks, storage.JobKindLikes} {
		if _, ok := archiveTarget(storage.Job{Kind: kind, Input: "self"}); ok {
			t.Fatalf("unexpected account target: %s", kind)
		}
	}
}

type suspendedPageSource struct {
	xapi.ExtendedSource
	lookups, pages int
}

func (s *suspendedPageSource) GetUserByInput(context.Context, string) (xapi.User, error) {
	s.lookups++
	return xapi.User{ID: "42", ScreenName: "alice"}, nil
}

func (s *suspendedPageSource) GetFollowingPage(context.Context, xapi.User, string, string) (xapi.UserPage, error) {
	s.pages++
	return xapi.UserPage{}, xapi.ErrTargetSuspended
}

func (s *suspendedPageSource) WalkLikes(context.Context, xapi.User, xapi.TweetTimelineOptions, func(xapi.TweetTimelinePage) error) error {
	s.pages++
	return xapi.ErrTargetSuspended
}

func TestSuspendedPageUsesResolvedIdentity(t *testing.T) {
	for _, kind := range []storage.JobKind{storage.JobKindFollowing, storage.JobKindLikes} {
		t.Run(string(kind), func(t *testing.T) {
			ctx := t.Context()
			manager, _ := newMemberTestManager(t)
			source := &suspendedPageSource{}
			manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) { return source, nil })
			for _, input := range []string{"alice", "42", "renamed"} {
				job, err := manager.store.CreateJob(ctx, kind, input, input)
				if err != nil {
					t.Fatal(err)
				}
				manager.process(ctx, ctx, job)
				got, err := manager.store.GetJob(ctx, job.ID)
				if err != nil || got.Status != storage.JobCompleted || got.TargetStatus != "suspended" {
					t.Fatalf("%s: %+v, %v", input, got, err)
				}
			}
			if source.lookups != 2 || source.pages != 1 {
				t.Fatalf("lookups=%d pages=%d", source.lookups, source.pages)
			}
		})
	}
}

func TestOtherErrorsDoNotSuspendTarget(t *testing.T) {
	manager, _ := newMemberTestManager(t)
	ctx := t.Context()
	source := &targetSource{}
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) { return source, nil })
	for i, failure := range []error{
		errors.New("network timeout"),
		&xapi.HTTPError{StatusCode: 401},
		&xapi.HTTPError{StatusCode: 403},
		&xapi.HTTPError{StatusCode: 404, Payload: "用户不存在或已被封禁"},
		&xapi.APIError{Code: 64, Raw: "Account suspended"},
		&xapi.RateLimitedError{RetryAt: time.Now().Add(time.Minute), Cause: &xapi.HTTPError{StatusCode: 429}},
	} {
		input := fmt.Sprintf("user%d", i)
		job, err := manager.store.CreateJob(ctx, storage.JobKindUser, input, input)
		if err != nil {
			t.Fatal(err)
		}
		source.lookupErr = failure
		manager.process(ctx, ctx, job)
		got, err := manager.store.GetJob(ctx, job.ID)
		want := storage.JobFailed
		if _, limited := xapi.RateLimitRetryAt(failure); limited {
			want = storage.JobPending
		}
		if err != nil || got.Status != want || got.TargetStatus != "" {
			t.Fatalf("%v: got %+v, err = %v", failure, got, err)
		}
		if suspended, err := manager.store.IsTargetSuspended(ctx, "", input); err != nil || suspended {
			t.Fatalf("%v marked target suspended: %v", failure, err)
		}
	}
}

func TestSuspendedMemberDoesNotBlockBatchOrOwner(t *testing.T) {
	manager, job := newMemberTestManager(t)
	ctx := t.Context()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	job.ArchiveMode = storage.ArchiveTweets
	job.TargetStatus = "available"
	users := []xapi.User{{ID: "42", ScreenName: "alice"}, {ID: "23", ScreenName: "bob"}}
	source := &stubXSource{}
	var visits []string
	source.walkTweets = func(_ context.Context, user xapi.User, _ xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		visits = append(visits, user.ID)
		if user.ID == "42" {
			return xapi.ErrTargetSuspended
		}
		return save(xapi.TweetTimelinePage{Complete: true})
	}
	stats, err := manager.archiveUsers(ctx, ctx, job, cfg, source, users, nil, 0, 1)
	if err != nil || stats.Failed != 0 || stats.SuspendedUsers != 1 || len(visits) != 2 {
		t.Fatalf("first batch = %+v, %v, visits = %v", stats, err, visits)
	}
	manager.completeArchive(ctx, job, stats, 0)
	owner, err := manager.store.GetJob(ctx, job.ID)
	if err != nil || owner.TargetStatus != "available" || !strings.Contains(owner.Message, "已封禁 1（@alice）") {
		t.Fatalf("owner = %+v, %v", owner, err)
	}
	for _, input := range []string{"42", "@ALICE"} {
		target, _ := archiveTarget(storage.Job{Kind: storage.JobKindUser, Input: input})
		if ok, err := manager.store.IsTargetSuspended(ctx, target.ID, target.ScreenName); err != nil || !ok {
			t.Fatalf("target %s not marked: %v", input, err)
		}
	}
	next, err := manager.store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindList, Input: "42", ArchiveMode: storage.ArchiveTweets, BatchSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	visits = nil
	stats, err = manager.archiveUsers(ctx, ctx, next, cfg, source, users, nil, 0, 1)
	if err != nil || stats.SuspendedUsers != 1 || len(visits) != 1 || visits[0] != "23" {
		t.Fatalf("limited batch = %+v, %v, visits = %v", stats, err, visits)
	}
}

func TestSuspendedMemberOnCheckpointResume(t *testing.T) {
	manager, job := newMemberTestManager(t)
	ctx := t.Context()
	tasks := []archiveUserTask{
		{user: xapi.User{ID: "1", ScreenName: "done"}},
		{user: xapi.User{ID: "2", ScreenName: "blocked", Protected: true}},
		{user: xapi.User{ID: "3", ScreenName: "reassigned"}},
	}
	if err := manager.saveArchiveCheckpoint(ctx, job.ID, tasks, 1, archiveStats{Users: 1}); err != nil {
		t.Fatal(err)
	}
	// 旧快照里的用户已改名，原用户名已由另一个 ID 使用。
	if err := manager.store.MarkTargetSuspended(ctx, "2", "reassigned"); err != nil {
		t.Fatal(err)
	}
	var visits []string
	source := &stubXSource{hasPrimary: true}
	source.walkMedia = func(_ context.Context, user xapi.User, _ xapi.UserMediaTimelineOptions, save func(xapi.UserMediaTimelinePage) error) (xapi.MediaFetchStats, error) {
		visits = append(visits, user.ID)
		return xapi.MediaFetchStats{}, save(xapi.UserMediaTimelinePage{Complete: true})
	}
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}
	stats, err := manager.archiveUsers(ctx, ctx, job, cfg, source, nil, nil, 0, 1)
	if err != nil || stats.SuspendedUsers != 1 || len(visits) != 1 || visits[0] != "3" {
		t.Fatalf("resume = %+v, %v, visits = %v", stats, err, visits)
	}
}
