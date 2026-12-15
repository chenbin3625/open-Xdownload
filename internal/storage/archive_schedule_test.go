package storage

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newTestSchedule(name string, interval int, inputs ...string) ArchiveSchedule {
	items := make([]ArchiveScheduleItem, 0, len(inputs))
	for _, input := range inputs {
		items = append(items, ArchiveScheduleItem{Kind: JobKindUser, Input: input, Title: input})
	}
	return ArchiveSchedule{Name: name, Enabled: true, IntervalMinutes: interval, Items: items}
}

func TestScheduleClaimAcrossSpringForward(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "schedule.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	runAt := time.Date(2027, 3, 14, 1, 0, 0, 0, loc)
	for expr, want := range map[string]time.Time{
		"0 3 * * *": time.Date(2027, 3, 14, 3, 0, 0, 0, loc),
		"0 2 * * *": time.Date(2027, 3, 15, 2, 0, 0, 0, loc),
	} {
		schedule := newTestSchedule(expr, 0, "alice")
		schedule.CronExpr, schedule.Timezone = expr, loc.String()
		schedule, err = store.CreateArchiveSchedule(ctx, schedule)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateScheduledArchiveJobs(ctx, schedule, runAt); err != nil {
			t.Fatal(err)
		}
		saved, err := store.GetArchiveSchedule(ctx, schedule.ID)
		if err != nil || !saved.NextRunAt.Equal(want) {
			t.Fatalf("%s next=%v want=%v err=%v", expr, saved.NextRunAt, want, err)
		}
	}
}

// TestArchiveScheduleCRUD 覆盖定时归档计划的增删改查：创建后能按 id / 列表读回，
// 更新会按开关与间隔的变化重算 next_run_at，Reschedule 只挪时间，Delete 之后读不到。
func TestArchiveScheduleCRUD(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()

	created, err := store.CreateArchiveSchedule(ctx, newTestSchedule("每日归档", 60, "alice", "bob"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.ID == 0 || len(created.Items) != 2 || !created.Enabled {
		t.Fatalf("created = %#v", created)
	}
	if created.NextRunAt.IsZero() {
		t.Fatal("next_run_at 未初始化")
	}

	got, err := store.GetArchiveSchedule(ctx, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "每日归档" || len(got.Items) != 2 || got.Items[0].Input != "alice" {
		t.Fatalf("get = %#v", got)
	}

	list, err := store.ListArchiveSchedules(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].ID != created.ID || len(list[0].Items) != 2 {
		t.Fatalf("list = %#v", list)
	}

	// 间隔变化必须重算 next_run_at。
	changed := created
	changed.Name = "改名"
	changed.IntervalMinutes = 120
	updated, err := store.UpdateArchiveSchedule(ctx, changed)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Name != "改名" || updated.IntervalMinutes != 120 {
		t.Fatalf("updated = %#v", updated)
	}
	if !updated.NextRunAt.After(created.NextRunAt) {
		t.Fatalf("next_run_at = %v, 应因间隔变化而重算到 %v 之后", updated.NextRunAt, created.NextRunAt)
	}

	// 仅改名字不应挪动 next_run_at。
	renamed := updated
	renamed.Name = "再改名"
	again, err := store.UpdateArchiveSchedule(ctx, renamed)
	if err != nil {
		t.Fatalf("update rename: %v", err)
	}
	if !again.NextRunAt.Equal(updated.NextRunAt) {
		t.Fatalf("next_run_at = %v, want 不变 %v", again.NextRunAt, updated.NextRunAt)
	}

	// Reschedule 只改 next_run_at。
	target := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	rescheduled, err := store.RescheduleArchiveSchedule(ctx, created.ID, target)
	if err != nil {
		t.Fatalf("reschedule: %v", err)
	}
	if !rescheduled.NextRunAt.Equal(target) {
		t.Fatalf("next_run_at = %v, want %v", rescheduled.NextRunAt, target)
	}
	if rescheduled.IntervalMinutes != 120 || rescheduled.Name != "再改名" {
		t.Fatalf("reschedule 改动了其他字段: %#v", rescheduled)
	}

	if err := store.DeleteArchiveSchedule(ctx, created.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := store.GetArchiveSchedule(ctx, created.ID); err == nil {
		t.Fatal("删除后仍能读到计划")
	}
	remaining, err := store.ListArchiveSchedules(ctx)
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("list after delete = %#v, want empty", remaining)
	}
}

func TestArchiveScheduleLastRunStatus(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	schedule, err := store.CreateArchiveSchedule(ctx, newTestSchedule("状态", 60, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateJob(ctx, JobKindUser, "bob", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE archive_schedules SET last_job_ids=? WHERE id=?`, fmt.Sprintf("[%d,%d]", first.ID, second.ID), schedule.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		first, second JobStatus
		want          string
	}{
		{JobPending, JobCompleted, "running"},
		{JobFailed, JobCompleted, "failed"},
		{JobCanceled, JobCompleted, "canceled"},
		{JobCompleted, JobCompleted, "success"},
	} {
		if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET status=CASE id WHEN ? THEN ? ELSE ? END WHERE id IN (?,?)`, first.ID, tc.first, tc.second, first.ID, second.ID); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetArchiveSchedule(ctx, schedule.ID)
		if err != nil || got.LastRunStatus != tc.want {
			t.Fatalf("get = %+v, %v, want %s", got, err, tc.want)
		}
		list, err := store.ListArchiveSchedules(ctx)
		if err != nil || len(list) != 1 || list[0].LastRunStatus != tc.want {
			t.Fatalf("list = %+v, %v, want %s", list, err, tc.want)
		}
	}
}

// TestListDueArchiveSchedules 覆盖到期筛选：只返回 enabled 且 next_run_at <= now 的计划，
// 并按 next_run_at 升序、受 limit 约束。
func TestListDueArchiveSchedules(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Now().UTC()

	mk := func(name string, enabled bool, nextRunAt time.Time) int64 {
		schedule, err := store.CreateArchiveSchedule(ctx, newTestSchedule(name, 60, "alice"))
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := store.db.Exec(`UPDATE archive_schedules SET enabled = ?, next_run_at = ? WHERE id = ?`,
			enabled, nextRunAt, schedule.ID); err != nil {
			t.Fatalf("adjust %s: %v", name, err)
		}
		return schedule.ID
	}

	overdue := mk("很久前到期", true, now.Add(-2*time.Hour))
	dueSoon := mk("刚到期", true, now.Add(-time.Minute))
	mk("未到期", true, now.Add(time.Hour))
	mk("已停用但到期", false, now.Add(-time.Hour))

	due, err := store.ListDueArchiveSchedules(ctx, now, 10)
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	if len(due) != 2 {
		t.Fatalf("due count = %d (%#v), want 2", len(due), due)
	}
	if due[0].ID != overdue || due[1].ID != dueSoon {
		t.Fatalf("due order = %d,%d; want %d,%d", due[0].ID, due[1].ID, overdue, dueSoon)
	}
	if len(due[0].Items) != 1 {
		t.Fatalf("items 未 hydrate: %#v", due[0])
	}

	limited, err := store.ListDueArchiveSchedules(ctx, now, 1)
	if err != nil {
		t.Fatalf("list due limit: %v", err)
	}
	if len(limited) != 1 || limited[0].ID != overdue {
		t.Fatalf("limited = %#v", limited)
	}
}

// TestUpdateArchiveScheduleConcurrentEditsStayConsistent 覆盖"读当前值→推算 next_run_at
// →写回"的读改写竞态：并发编辑不应互相基于过期的 enabled / interval_minutes 推算。
func TestUpdateArchiveScheduleConcurrentEditsStayConsistent(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()

	created, err := store.CreateArchiveSchedule(ctx, newTestSchedule("并发", 60, "alice"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	const writers = 8
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				edit := created
				edit.IntervalMinutes = 10 + (w*10+i)%100
				if _, err := store.UpdateArchiveSchedule(ctx, edit); err != nil && errs[w] == nil {
					errs[w] = err
				}
			}
		}(w)
	}
	wg.Wait()
	for w, err := range errs {
		if err != nil {
			t.Fatalf("并发编辑 writer %d 失败: %v", w, err)
		}
	}

	final, err := store.GetArchiveSchedule(ctx, created.ID)
	if err != nil {
		t.Fatalf("get final: %v", err)
	}
	// next_run_at 必须与最终落库的 interval_minutes 自洽，不能来自别人的旧值。
	// 断言要能区分"按 10 分钟推算"与"按 109 分钟推算"：只检查上界 now+(interval+1)min
	// 时两者都能通过，因此改为与 now+interval 比较（允许 2 分钟调度/执行误差）。
	want := time.Now().UTC().Add(time.Duration(final.IntervalMinutes) * time.Minute)
	drift := final.NextRunAt.Sub(want)
	if drift < -2*time.Minute || drift > 2*time.Minute {
		t.Fatalf("next_run_at = %v 与 interval=%d 不自洽（期望约 %v，偏差 %v）", final.NextRunAt, final.IntervalMinutes, want, drift)
	}
}

// TestScheduledClaimSkipsScheduleDisabledAfterListing 覆盖调度器读到到期计划后、领取前
// 用户停用计划的竞态：UpdateArchiveSchedule 停用时保留 next_run_at，领取条件若只看
// next_run_at，会按已停用的计划再跑一次。
func TestScheduledClaimSkipsScheduleDisabledAfterListing(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	created, err := store.CreateArchiveSchedule(ctx, newTestSchedule("daily", MinArchiveScheduleIntervalMinutes, "alice"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	snapshot := created // 调度器在 ListDueArchiveSchedules 中读到的快照

	disabled := created
	disabled.Enabled = false
	if _, err := store.UpdateArchiveSchedule(ctx, disabled); err != nil {
		t.Fatalf("disable: %v", err)
	}
	jobs, err := store.CreateScheduledArchiveJobs(ctx, snapshot, time.Now().UTC())
	if !errors.Is(err, ErrArchiveScheduleAlreadyClaimed) || len(jobs) != 0 {
		t.Fatalf("scheduled claim of a disabled schedule = %d jobs, err %v; want none and ErrArchiveScheduleAlreadyClaimed", len(jobs), err)
	}
}

// TestScheduleClaimUsesItemsFromClaimTransaction 覆盖领取前用户编辑了目标清单（间隔不变，
// next_run_at 不变）：任务必须按领取时库里的最新 items 生成，而不是调度器手里的旧快照。
func TestScheduleClaimUsesItemsFromClaimTransaction(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	created, err := store.CreateArchiveSchedule(ctx, newTestSchedule("daily", MinArchiveScheduleIntervalMinutes, "alice", "bob"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	snapshot := created

	edited := created
	edited.Items = []ArchiveScheduleItem{{Kind: JobKindUser, Input: "carol", Title: "carol"}}
	if _, err := store.UpdateArchiveSchedule(ctx, edited); err != nil {
		t.Fatalf("edit items: %v", err)
	}
	for name, claim := range map[string]func(context.Context, ArchiveSchedule, time.Time) ([]Job, error){
		"scheduled": store.CreateScheduledArchiveJobs,
		"manual":    store.CreateJobsForArchiveSchedule,
	} {
		current, err := store.GetArchiveSchedule(ctx, created.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		stale := snapshot
		// 快照与库里的领取条件一致（claim_version 相同），只有 items 是旧的；这样验证
		// 领取时用的是库里的最新清单，而不是调用方快照。
		stale.NextRunAt = current.NextRunAt
		stale.ClaimVersion = current.ClaimVersion
		jobs, err := claim(ctx, stale, time.Now().UTC())
		if err != nil {
			t.Fatalf("%s claim: %v", name, err)
		}
		if len(jobs) != 1 || jobs[0].Input != "carol" {
			inputs := make([]string, 0, len(jobs))
			for _, job := range jobs {
				inputs = append(inputs, job.Input)
			}
			t.Fatalf("%s claim created jobs for %v, want [carol] (stale snapshot items used)", name, inputs)
		}
		// 入队去重会拒绝与上一种领取方式刚创建的 carol 相同的活动任务，因此先取消，
		// 让下一种领取方式重新验证一次"使用领取事务里的最新 items"。
		for _, job := range jobs {
			if _, err := store.CancelJob(ctx, job.ID); err != nil {
				t.Fatalf("%s cancel: %v", name, err)
			}
		}
	}
}

// TestManualRunStillWorksForPausedSchedule 保证手动"立即运行"对已暂停的计划仍然可用。
func TestManualRunStillWorksForPausedSchedule(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	schedule := newTestSchedule("paused", MinArchiveScheduleIntervalMinutes, "alice")
	schedule.Enabled = false
	created, err := store.CreateArchiveSchedule(ctx, schedule)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	jobs, err := store.CreateJobsForArchiveSchedule(ctx, created, time.Now().UTC())
	if err != nil || len(jobs) != 1 {
		t.Fatalf("manual run of paused schedule = %d jobs, err %v; want 1 job", len(jobs), err)
	}
}
