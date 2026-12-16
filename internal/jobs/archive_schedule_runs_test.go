package jobs

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// completeArchive 的精确采集量应随终态一起写入调度执行记录与累计统计。
func TestCompleteArchiveRecordsScheduleRunStats(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	schedule, err := store.CreateArchiveSchedule(ctx, storage.ArchiveSchedule{
		Name: "daily", Enabled: true, IntervalMinutes: 60,
		Items: []storage.ArchiveScheduleItem{{Kind: storage.JobKindUser, Input: "alice"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.CreateJobsForArchiveSchedule(ctx, schedule, time.Now().UTC())
	if err != nil || len(jobs) != 1 {
		t.Fatalf("create jobs = %+v, %v", jobs, err)
	}
	manager := NewManager(store, nil, nil)
	manager.completeArchive(ctx, jobs[0], archiveStats{Tweets: 4, Downloaded: 2}, 0)

	page, err := store.ListArchiveScheduleRuns(ctx, schedule.ID, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Items[0].Status != "success" || page.Items[0].Tweets != 4 || page.Items[0].Media != 2 {
		t.Fatalf("run = %+v", page)
	}
	if page.Stats.SuccessRuns != 1 || page.Stats.SuccessJobs != 1 || page.Stats.Tweets != 4 || page.Stats.Media != 2 {
		t.Fatalf("stats = %+v", page.Stats)
	}
}
