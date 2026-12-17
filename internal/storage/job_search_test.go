package storage

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestJobSearchSubstringAndPagination(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	longPrefix := strings.Repeat("a", 63) + "中"
	for _, job := range []Job{
		{ID: 12345, Kind: JobKindUser, Status: JobCompleted, Title: `MiXeD   Name: %_"\ OR NOT`, Input: "source/UPSTREAM", Message: "任務已完成", Error: "ÄBC"},
		{ID: 22345, Kind: JobKindUser, Status: JobCompletedWithErrors, Title: "Mixed   Name", Input: "alice", Message: "before\x00after"},
		{ID: 32345, Kind: JobKindUser, Status: JobDownloading, Title: "Mixed   Name"},
		{ID: 42346, Kind: JobKindMediaURL, Status: JobCanceled, Title: "Mixed   Name"},
		{ID: 54321, Kind: JobKindUser, Status: JobFailed, Title: "cross", Input: "field", Error: "prefix现有搜\x82"},
		{ID: 54322, Kind: JobKindUser, Status: JobCompleted, Input: longPrefix + "different"},
		{ID: 54323, Kind: JobKindUser, Status: JobCompleted, Input: longPrefix + "needle"},
	} {
		if _, err := store.db.Exec(`INSERT INTO jobs(id, kind, status, title, input, message, error, created_at, updated_at, enqueued_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, job.ID, job.Kind, job.Status, job.Title, job.Input, job.Message, job.Error, now, now, now); err != nil {
			t.Fatal(err)
		}
	}

	for _, tt := range []struct {
		keyword string
		ids     []int64
	}{
		{` %_"\ OR NOT `, []int64{12345}},
		{"mixed   NAME", []int64{42346, 32345, 22345, 12345}},
		{"mixed name", nil},
		{"StReAm", []int64{12345}},
		{"已完成", []int64{12345}},
		{"完成", []int64{12345}},
		{"Äbc", []int64{12345}},
		{"äbc", nil},
		{"after", []int64{22345}},
		{"e\x00a", []int64{22345}},
		{"现有搜", []int64{54321}},
		{"有搜\x82", []int64{54321}},
		{"crossfield", nil},
		{"234", []int64{42346, 32345, 22345, 12345}},
		{"45", []int64{32345, 22345, 12345}},
		{longPrefix + "needle", []int64{54323}},
	} {
		page, err := store.ListJobsPageFiltered(t.Context(), 20, 1, JobListFilter{Keyword: tt.keyword})
		if err != nil {
			t.Fatalf("keyword %q: %v", tt.keyword, err)
		}
		if ids := jobSearchResultIDs(page); !slices.Equal(ids, tt.ids) || page.Total != len(tt.ids) {
			t.Errorf("keyword %q: ids=%v total=%d, want %v", tt.keyword, ids, page.Total, tt.ids)
		}
	}
	filter := JobListFilter{Keyword: "Mixed   Name", Kind: JobKindUser}
	page, err := store.ListJobsPageFiltered(t.Context(), 1, 2, filter)
	if err != nil || !slices.Equal(jobSearchResultIDs(page), []int64{22345}) || page.Total != 3 {
		t.Fatalf("second page: %+v, err=%v", page, err)
	}
	filter.Status = "with_errors"
	page, err = store.ListJobsPageFiltered(t.Context(), 1, 1, filter)
	if want := (JobListCounts{All: 3, Active: 1, Completed: 1, WithErrors: 1}); err != nil ||
		!slices.Equal(jobSearchResultIDs(page), []int64{22345}) || page.Total != 1 || page.Counts != want {
		t.Fatalf("with_errors filtered page: %+v, err=%v", page, err)
	}
	filter.Status = "failed"
	page, err = store.ListJobsPageFiltered(t.Context(), 1, 1, filter)
	if want := (JobListCounts{All: 3, Active: 1, Completed: 1, WithErrors: 1}); err != nil ||
		len(jobSearchResultIDs(page)) != 0 || page.Total != 0 || page.Counts != want {
		t.Fatalf("failed filtered page: %+v, err=%v", page, err)
	}
}

func TestJobSearchIndexTracksProgressAndRetries(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	check := func(keyword string, indexed []int64, visible ...int64) {
		t.Helper()
		var hits []int64
		if err := store.reader().SelectContext(ctx, &hits, `SELECT rowid FROM jobs_fts WHERE `+jobSearchMatchSQL+` ORDER BY rowid DESC`, keyword); err != nil || !slices.Equal(hits, indexed) {
			t.Fatalf("keyword %q: indexed ids=%v, want %v, err=%v", keyword, hits, indexed, err)
		}
		page, err := store.ListJobsPageFiltered(ctx, 20, 1, JobListFilter{Keyword: keyword})
		if ids := jobSearchResultIDs(page); err != nil || !slices.Equal(ids, visible) || page.Total != len(visible) {
			t.Fatalf("keyword %q: ids=%v total=%d, want %v, err=%v", keyword, ids, page.Total, visible, err)
		}
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "searchable title")
	if err != nil {
		t.Fatal(err)
	}
	check("searchable title", nil, job.ID)
	job.Status, job.Progress, job.Message = JobDownloading, 0.3, "first progress"
	if err := store.UpdateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	check("first progress", nil, job.ID)
	job.Progress, job.Message = 0.5, "second progress"
	if err := store.UpdateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	check("first progress", nil)
	check("second progress", nil, job.ID)
	job.Status, job.Error = JobFailed, "old failure"
	if err := store.UpdateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	check("old failure", []int64{job.ID}, job.ID)
	job.Error = "latest failure"
	if err := store.UpdateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	check("old failure", nil)
	check("latest failure", []int64{job.ID}, job.ID)
	retry, err := store.RetryJob(ctx, job.ID)
	if err != nil || retry.ID == job.ID {
		t.Fatalf("retry=%+v, err=%v", retry, err)
	}
	check("searchable title", []int64{job.ID}, retry.ID, job.ID)
	if err := store.DeleteJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	check("searchable title", nil, retry.ID)
	check("latest failure", nil)

	automatic, err := store.ReserveAutomaticRetryJob(ctx)
	if err != nil || automatic == nil {
		t.Fatalf("initial automatic retry=%+v, err=%v", automatic, err)
	}
	automatic.Status, automatic.Error = JobFailed, "automatic failure"
	if err := store.UpdateJob(ctx, *automatic); err != nil {
		t.Fatal(err)
	}
	check("automatic failure", []int64{automatic.ID}, automatic.ID)
	reset, err := store.ReserveAutomaticRetryJob(ctx)
	if err != nil || reset == nil || reset.ID != automatic.ID {
		t.Fatalf("reset automatic retry=%+v, err=%v", reset, err)
	}
	check("automatic failure", nil)
	check(AutomaticFailedRetryInput, nil, reset.ID)
	reset.Status = JobCompleted
	if err := store.UpdateJob(ctx, *reset); err != nil {
		t.Fatal(err)
	}
	check(AutomaticFailedRetryInput, []int64{reset.ID}, reset.ID)
	if count, err := store.PruneAutomaticRetryJobs(ctx, time.Now().Add(time.Hour)); err != nil || count != 1 {
		t.Fatalf("pruned %d automatic retries, err=%v", count, err)
	}
	check(AutomaticFailedRetryInput, nil)
}

func TestJobSearchMigrationFromV22(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "jobs.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.db.Exec(`
DROP TRIGGER jobs_fts_insert;
DROP TRIGGER jobs_fts_delete;
DROP TRIGGER jobs_fts_update;
DROP TABLE jobs_fts;
DELETE FROM schema_migrations WHERE name = 'index_job_search';
PRAGMA user_version = 22;`); err != nil {
		t.Fatal(err)
	}
	historical, err := store.CreateJob(ctx, JobKindUser, "a", "legacy title")
	if err != nil {
		t.Fatal(err)
	}
	historical.Status, historical.Error = JobFailed, "legacy indexed error"
	if err := store.UpdateJob(ctx, historical); err != nil {
		t.Fatal(err)
	}
	active, err := store.CreateJob(ctx, JobKindUser, "b", "legacy title")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		store, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		var indexed []int64
		if err := store.reader().SelectContext(ctx, &indexed, `SELECT rowid FROM jobs_fts WHERE `+jobSearchMatchSQL, "legacy title"); err != nil ||
			!slices.Equal(indexed, []int64{historical.ID}) {
			t.Fatalf("backfilled ids=%v, err=%v", indexed, err)
		}
		page, err := store.ListJobsPageFiltered(ctx, 20, 1, JobListFilter{Keyword: "legacy title"})
		if err != nil || !slices.Equal(jobSearchResultIDs(page), []int64{active.ID, historical.ID}) {
			t.Fatalf("legacy page=%+v, err=%v", page, err)
		}
		var version int
		if err := store.db.Get(&version, `PRAGMA user_version`); err != nil || version != schemaVersion {
			t.Fatalf("user_version=%d, err=%v", version, err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func jobSearchResultIDs(page JobListPage) []int64 {
	ids := make([]int64, len(page.Items))
	for i, job := range page.Items {
		ids[i] = job.ID
	}
	return ids
}
