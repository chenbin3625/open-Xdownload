package jobs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// splitWorkQueue 是拆分执行中的单个子任务队列：调度方 push 任务，worker 逐个执行
// 并通过回调/事件通道汇报结果。推文队列固定 1 并发（账号依赖），媒体队列按可用
// 媒体代理数量并发。
type splitWorkQueue struct {
	ctx      context.Context
	cancel   context.CancelFunc
	tasks    chan func(context.Context)
	wg       sync.WaitGroup
	closeOne sync.Once
}

func newSplitWorkQueue(parent context.Context, workers int) *splitWorkQueue {
	if workers < 1 {
		workers = 1
	}
	ctx, cancel := context.WithCancel(parent)
	q := &splitWorkQueue{ctx: ctx, cancel: cancel, tasks: make(chan func(context.Context), workers*2)}
	q.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer q.wg.Done()
			for task := range q.tasks {
				if q.ctx.Err() != nil {
					continue
				}
				task(q.ctx)
			}
		}()
	}
	return q
}

func (q *splitWorkQueue) submit(task func(context.Context)) bool {
	select {
	case q.tasks <- task:
		return true
	case <-q.ctx.Done():
		return false
	}
}

func (q *splitWorkQueue) close() {
	q.closeOne.Do(func() {
		q.cancel()
		close(q.tasks)
		q.wg.Wait()
	})
}

// mediaProxyConcurrencyProvider 是代理池对“当前可用媒体代理数量”的可选能力。
// *proxy.Manager 已实现；测试替身未实现时按默认 1 个并发处理。
type mediaProxyConcurrencyProvider interface {
	AvailableMediaProxyCount() int
}

// mediaQueueConcurrency 返回媒体队列并发数：默认一个可用媒体代理对应一个并发，
// 没有配置可用媒体代理（直连/全局出口）时为 1。
func (m *Manager) mediaQueueConcurrency() int {
	if pool := m.getProxyPool(); pool != nil {
		if provider, ok := pool.(mediaProxyConcurrencyProvider); ok {
			if count := provider.AvailableMediaProxyCount(); count > 0 {
				return count
			}
		}
	}
	return 1
}

type splitEventKind int

const (
	splitEvTweetStarted splitEventKind = iota
	splitEvTweetDone
	splitEvMediaStarted
	splitEvMediaDone
	splitEvActivity
)

type splitEvent struct {
	kind    splitEventKind
	index   int
	res     splitStageResult
	message string
}

type splitStageResult struct {
	stats       archiveStats
	runStatus   storage.ArchiveRunStatus
	runNote     string
	err         error
	targetCtx   *splitTargetContext
	mediaNeeded bool
	mediaWork   bool
	suspended   bool
	skipped     bool
	// countUser 为 false 时模拟旧路径受保护用户被屏蔽/静音后不增加 Users 的语义。
	countUser bool
}

type splitTargetContext struct {
	user      xapi.User
	entity    storage.UserEntity
	dir       string
	release   func()
	prepared  []*preparedTweetMediaBatch
	collected map[string]bool
}

type splitArchiveTarget struct {
	index          int
	task           archiveUserTask
	user           xapi.User
	finalReady     bool
	mediaSubmitted bool
	tweetRes       splitStageResult
	mediaRes       splitStageResult
	targetCtx      *splitTargetContext
	startEmitted   bool
	// pendingActivity 记录在该目标开始消息发出前到达的媒体活动，保证进度文案按目标顺序出现。
	pendingActivity    bool
	pendingActivityMsg string
	released           bool
}

func (t *splitArchiveTarget) releaseTarget() {
	if t == nil || t.released {
		return
	}
	t.released = true
	if t.targetCtx != nil && t.targetCtx.release != nil {
		t.targetCtx.release()
		t.targetCtx.release = nil
	}
}

// archiveUsersBoth 是 ArchiveBoth（推文 + 媒体）列表/关注归档的拆分执行器：
// 每个目标拆成推文子任务 A（推文队列串行）和媒体子任务 B（媒体队列按代理数并发），
// 回调汇总结果后按原顺序记录目标执行细节与检查点。
func (m *Manager) archiveUsersBoth(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, pool xapi.Source, tasks []archiveUserTask, listEntity *storage.ListEntity, completed int, stats archiveStats, start, end float64) (archiveStats, error) {
	total := len(tasks)
	if completed >= total {
		return stats, nil
	}
	progressJob := job
	prefix := followingProgressPrefix(job)
	trackRuns := job.Kind == storage.JobKindUser || job.Kind == storage.JobKindFollowing
	runPipeline := archiveRunPipeline(job.ArchiveMode)
	sliceStart := time.Now()
	sliceStartIndex := completed

	suspendedIDs, suspendedNames, err := m.store.SuspendedMembers(saveCtx)
	if err != nil {
		return stats, err
	}
	isSuspended := func(user xapi.User) bool {
		return suspendedIDs[user.ID] || suspendedNames[strings.ToLower(user.ScreenName)]
	}
	recordSuspended := func(user xapi.User) {
		stats.SkippedUsers++
		stats.SuspendedUsers++
		if len(stats.SuspendedNames) < 5 {
			stats.SuspendedNames = append(stats.SuspendedNames, "@"+fallbackUserName(user))
		}
	}

	lastProgressWrite := time.Time{}
	saveProgress := func(status storage.JobStatus, message string, completedNow int) {
		lastProgressWrite = time.Now()
		progressJob.Status = status
		progressJob.Progress = start + (end-start)*float64(completedNow)/float64(total)
		progressJob.Message = prefix + message
		progressJob.Error = ""
		m.save(saveCtx, progressJob)
	}
	updateStage := func(user xapi.User, phase, tweetStage, mediaStage string) {
		if !trackRuns || user.ID == "" {
			return
		}
		if err := m.store.RecordArchiveRun(saveCtx, storage.ArchiveRunUpdate{
			JobID: job.ID, UserID: user.ID, ScreenName: user.ScreenName, Name: user.Name,
			Pipeline: runPipeline, Status: storage.ArchiveRunRunning,
			Phase: phase, TweetStage: tweetStage, MediaStage: mediaStage,
		}); err != nil {
			log.Printf("record archive run stage for @%s (job=%d): %v", fallbackUserName(user), job.ID, err)
		}
	}
	recordRun := func(user xapi.User, delta archiveStats, status storage.ArchiveRunStatus, note, phase, tweetStage, mediaStage string) {
		if !trackRuns || user.ID == "" {
			return
		}
		if status == "" {
			status = delta.runStatus
			note = delta.runNote
		}
		if status == "" {
			status = storage.ArchiveRunCompleted
			if delta.Failed > 0 {
				status = storage.ArchiveRunPartial
			}
		}
		if note == "" && len(delta.Issues) > 0 {
			note = delta.Issues[0]
		}
		if err := m.store.RecordArchiveRun(saveCtx, storage.ArchiveRunUpdate{
			JobID: job.ID, UserID: user.ID, ScreenName: user.ScreenName, Name: user.Name,
			Pipeline: runPipeline, Incremental: delta.runIncremental, Prior: delta.runPrior,
			Status: status, Tweets: delta.Tweets, Media: delta.Downloaded, Existing: delta.SkippedMedia,
			Failed: delta.Failed, Error: note,
			Phase: phase, TweetStage: tweetStage, MediaStage: mediaStage,
			// 拆分执行跨切片/重试会重复写同一用户的累计结果，必须用绝对值覆写，
			// 否则 ON CONFLICT 累加会把 archive_user_runs 膨胀为 O(K²)。
			Absolute: true,
		}); err != nil {
			log.Printf("record archive run for @%s (job=%d): %v", fallbackUserName(user), job.ID, err)
		}
	}

	deferredPrimary := map[string]bool{}
	canDeferPrimaryRateLimit := func(idx int, task archiveUserTask) bool {
		if (!task.primaryOnly && !task.user.Protected) || deferredPrimary[task.user.ID] || pool == nil {
			return false
		}
		for j := idx + 1; j < len(tasks); j++ {
			if !tasks[j].primaryOnly && !tasks[j].user.Protected {
				return pool.Diagnostics().Available > 1
			}
		}
		return false
	}
	deferPrimaryTask := func(idx int) error {
		moved := tasks[idx]
		deferredPrimary[moved.user.ID] = true
		copy(tasks[idx:], tasks[idx+1:])
		tasks[len(tasks)-1] = moved
		for i := idx; i < len(tasks); i++ {
			tasks[i].order = i
		}
		m.clearCheckpointTasksCache(job.ID)
		synced, err := m.saveArchiveCheckpointMerged(saveCtx, job.ID, tasks, idx, stats, stagedMerge{syncAll: true})
		if err == nil {
			stats = synced
		}
		return err
	}

	mediaWorkers := m.mediaQueueConcurrency()
	batchMediaWorkers := 1
	if total == 1 {
		batchMediaWorkers = mediaWorkers
	}
	qctx, cancelQueues := context.WithCancel(ctx)
	events := make(chan splitEvent, 256)
	tweetQ := newSplitWorkQueue(qctx, 1)
	mediaQ := newSplitWorkQueue(qctx, mediaWorkers)
	queuesClosed := false
	closeQueues := func() {
		if queuesClosed {
			return
		}
		queuesClosed = true
		cancelQueues()
		tweetQ.close()
		mediaQ.close()
	}

	targets := make(map[int]*splitArchiveTarget)
	// Single cleanup guaranteeing exact order:
	// (1) wait for all mediaQ/tweetQ workers to exit,
	// (2) drain buffered events and release any splitEvTweetDone target locks,
	// (3) release locks for all targets still tracked in targets.
	defer func() {
		closeQueues()
		for {
			select {
			case ev := <-events:
				if ev.kind == splitEvTweetDone && ev.res.targetCtx != nil && ev.res.targetCtx.release != nil {
					ev.res.targetCtx.release()
					ev.res.targetCtx.release = nil
				}
			default:
				for id, t := range targets {
					t.releaseTarget()
					t.targetCtx = nil
					t.tweetRes.targetCtx = nil
					delete(targets, id)
				}
				return
			}
		}
	}()

	nextSubmit := completed
	ordered := completed
	tweetOutstanding := false
	mediaPending := 0
	noMoreSubmits := false
	abortSubmitting := false
	maxInFlight := max(2, mediaWorkers+1)

	sendEvent := func(ev splitEvent, runCtx context.Context) {
		select {
		case events <- ev:
		case <-runCtx.Done():
			if ev.kind == splitEvTweetDone && ev.res.targetCtx != nil && ev.res.targetCtx.release != nil {
				ev.res.targetCtx.release()
				ev.res.targetCtx.release = nil
			}
		}
	}
	applyActivity := func(t *splitArchiveTarget, msg string) {
		if t == nil {
			return
		}
		if !t.startEmitted {
			t.pendingActivity = true
			if msg != "" {
				t.pendingActivityMsg = msg
			}
			return
		}
		if progressJob.Status != storage.JobDownloading {
			progressJob.Status = storage.JobDownloading
			if (job.Kind == storage.JobKindList || job.Kind == storage.JobKindUser) && msg != "" {
				progressJob.Message = prefix + msg
				lastProgressWrite = time.Now()
			}
			m.save(saveCtx, progressJob)
			return
		}
		if (job.Kind == storage.JobKindList || job.Kind == storage.JobKindUser) && msg != "" {
			if time.Since(lastProgressWrite) >= progressWriteInterval {
				lastProgressWrite = time.Now()
				progressJob.Message = prefix + msg
				m.save(saveCtx, progressJob)
			}
		}
	}
	finishMessage := func(doneCount int) string {
		msg := fmt.Sprintf("已同步用户 %d/%d", doneCount, total)
		if job.Kind == storage.JobKindUser {
			msg = singleArchiveCount(job.ArchiveMode, stats)
		} else if job.Kind == storage.JobKindFollowing {
			msg = stats.followingProgress(doneCount)
		}
		if stats.IncrementalUsers > 0 {
			msg += fmt.Sprintf("，增量同步 %d", stats.IncrementalUsers)
		}
		return msg
	}
	emitStart := func(index int) {
		if index < completed || index >= total {
			return
		}
		t := targets[index]
		if t == nil || t.startEmitted {
			return
		}
		t.startEmitted = true
		message := fmt.Sprintf("同步用户 %d/%d @%s", index+1, total, fallbackUserName(t.task.user))
		switch job.Kind {
		case storage.JobKindFollowing:
			message = stats.followingProgress(index) + "，正在采集 @" + fallbackUserName(t.task.user)
		case storage.JobKindUser:
			message = singleArchiveCount(job.ArchiveMode, stats)
		}
		if t.task.overlap {
			message += "（与单用户归档重叠）"
		}
		saveProgress(storage.JobResolving, message, index)
		if t.pendingActivity {
			t.pendingActivity = false
			applyActivity(t, t.pendingActivityMsg)
		}
	}

	submitNextTweet := func() {
		for !tweetOutstanding && !abortSubmitting && !noMoreSubmits && nextSubmit < total {
			if nextSubmit > sliceStartIndex && time.Since(sliceStart) >= archiveSliceBudget {
				noMoreSubmits = true
				return
			}
			if nextSubmit > ordered && nextSubmit-ordered >= maxInFlight {
				return
			}
			index := nextSubmit
			task := tasks[index]
			nextSubmit++
			t := &splitArchiveTarget{index: index, task: task, user: task.user}
			targets[index] = t
			if isSuspended(task.user) {
				// 检查点恢复时目标可能已被标记封禁：不发请求，直接内联标记完成，避免伪造事件污染 tweetOutstanding。
				t.finalReady = true
				t.tweetRes = splitStageResult{
					suspended: true, runStatus: storage.ArchiveRunSuspended, runNote: "目标账号已封禁", countUser: true,
				}
				continue
			}
			tweetOutstanding = true
			if !tweetQ.submit(func(runCtx context.Context) {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("split tweet worker panic: %v\n%s", r, debug.Stack())
						sendEvent(splitEvent{kind: splitEvTweetDone, index: index, res: splitStageResult{err: errors.New("internal panic"), countUser: true}}, runCtx)
					}
				}()
				sendEvent(splitEvent{kind: splitEvTweetStarted, index: index}, runCtx)
				res := m.runSplitTweetStage(runCtx, saveCtx, job, cfg, pool, task, listEntity, func(msg string) {
					sendEvent(splitEvent{kind: splitEvActivity, index: index, message: msg}, runCtx)
				}, sliceStart)
				sendEvent(splitEvent{kind: splitEvTweetDone, index: index, res: res}, runCtx)
			}) {
				tweetOutstanding = false
				t.finalReady = true
				t.tweetRes = splitStageResult{err: context.Canceled, countUser: true}
				return
			}
			return
		}
	}

	releaseAndAdvance := func(t *splitArchiveTarget) {
		t.releaseTarget()
		t.targetCtx = nil
		t.tweetRes.targetCtx = nil
		delete(targets, ordered)
		ordered++
		if ordered < total && targets[ordered] != nil {
			emitStart(ordered)
		}
	}

	loadRunStats := func(userID string, fallback archiveStats) (archiveStats, bool) {
		if userID == "" {
			return fallback, false
		}
		cp, ok, err := m.loadArchiveCheckpointProgress(saveCtx, job.ID)
		if err != nil || !ok {
			return fallback, false
		}
		if staged := cp.UserStats[userID]; staged != nil {
			restored := staged.toArchiveStats()
			if fallback.runStatus != "" {
				restored.runStatus, restored.runNote = fallback.runStatus, fallback.runNote
			} else if fallback.runNote != "" && restored.runNote == "" {
				restored.runNote = fallback.runNote
			}
			if fallback.mediaWork {
				restored.mediaWork = true
			}
			return restored, true
		}
		return fallback, false
	}

	// finalizeReady finalizes completed targets strictly in task order so stats,
	// checkpoints, and progress match the original sequential contract.
	finalizeReady := func() error {
		for ordered < total {
			t := targets[ordered]
			if t == nil || !t.finalReady {
				break
			}
			emitStart(ordered)
			res := t.tweetRes
			mediaRes := t.mediaRes
			combined := res.stats
			combined.mergeNoUsers(mediaRes.stats)
			// H16: tweet stage 的 runStatus/runNote 优先于媒体阶段（媒体阶段多为空），
			// 不能只取 mediaRes 导致跳过/失败/私密号被错记成 completed。
			if res.runStatus != "" || res.runNote != "" {
				combined.runStatus, combined.runNote = res.runStatus, res.runNote
			} else if mediaRes.runStatus != "" || mediaRes.runNote != "" {
				combined.runStatus, combined.runNote = mediaRes.runStatus, mediaRes.runNote
			}
			if mediaRes.mediaWork {
				combined.mediaWork = true
			}

			// 1) Suspended target.
			if res.suspended {
				recordRun(t.user, archiveStats{}, storage.ArchiveRunSuspended, "目标账号已封禁",
					storage.ArchivePhaseCompleted, storage.ArchiveStageSkipped, storage.ArchiveStageNotRequested)
				if !isSuspended(t.user) {
					if err := m.store.MarkTargetSuspended(saveCtx, t.user.ID, t.user.ScreenName); err != nil {
						return err
					}
				}
				recordSuspended(t.user)
				stats.Users++
				synced, cpErr := m.saveArchiveCheckpointMerged(saveCtx, job.ID, tasks, ordered+1, stats, stagedMerge{syncAll: true})
				stats = synced
				if cpErr != nil {
					return cpErr
				}
				saveProgress(storage.JobResolving, finishMessage(ordered+1), ordered+1)
				m.markProgress(job.ID)
				releaseAndAdvance(t)
				continue
			}

			// 2) Tweet-stage fatal/yield error.
			if res.err != nil {
				runStats, staged := loadRunStats(t.user.ID, combined)
				if _, limited := xapi.RateLimitRetryAt(res.err); limited && nextSubmit == ordered+1 && canDeferPrimaryRateLimit(ordered, t.task) {
					recordRun(t.user, runStats, storage.ArchiveRunRunning, "", storage.ArchivePhaseFetchingTweets, storage.ArchiveStageRunning, storage.ArchiveStagePending)
					if cpErr := deferPrimaryTask(ordered); cpErr != nil {
						return cpErr
					}
					t.releaseTarget()
					t.targetCtx = nil
					t.tweetRes.targetCtx = nil
					delete(targets, ordered)
					nextSubmit = ordered
					abortSubmitting = false
					submitNextTweet()
					emitStart(ordered)
					return nil
				}
				var pathErr *os.PathError
				var linkErr *os.LinkError
				perUserFS := errors.Is(res.err, errUserDirectoryConflict) || errors.As(res.err, &pathErr) || errors.As(res.err, &linkErr)
				userUnauthorized := !isCancellation(ctx, res.err) && xapi.IsUnauthorized(res.err) && pool != nil && pool.RecheckDisabledClients(ctx)
				if errors.Is(res.err, errYieldExecution) || (!userUnauthorized && !perUserFS) {
					recordRun(t.user, runStats, storage.ArchiveRunRunning, "", storage.ArchivePhaseFetchingTweets, storage.ArchiveStageRunning, storage.ArchiveStagePending)
					synced, cpErr := m.saveArchiveCheckpointMerged(saveCtx, job.ID, tasks, ordered, stats, stagedMerge{syncAll: true})
					stats = synced
					if cpErr != nil {
						// M19: 分段让出必须把检查点写入错误上抛，否则会无检查点地重新入队。
						if errors.Is(res.err, errYieldExecution) {
							return cpErr
						}
						log.Printf("save archive checkpoint on tweet-stage error for job %d: %v", job.ID, cpErr)
					}
					return res.err
				}
				// Per-user failure (filesystem/path/link or unauthorized timeline): record failure, continue.
				issue := fmt.Sprintf("归档 @%s 失败: %v", fallbackUserName(t.user), res.err)
				failed := runStats
				if !staged {
					stats.mergeNoUsers(combined)
				}
				failed.Failed++
				failed.addIssue(issue)
				failed.runStatus = storage.ArchiveRunFailed
				failed.runNote = res.err.Error()
				log.Printf("archiveUserBoth @%s: %v", fallbackUserName(t.user), res.err)
				recordRun(t.user, failed, storage.ArchiveRunFailed, res.err.Error(),
					storage.ArchivePhaseCompleted, storage.ArchiveStageFailed, storage.ArchiveStageNotRequested)
				if job.ArchiveMode.IncludesTweets() && t.user.ID != "" {
					if touchErr := m.store.TouchTweetSync(saveCtx, t.user.ID); touchErr != nil {
						log.Printf("touch tweet sync for @%s: %v", fallbackUserName(t.user), touchErr)
					}
				}
				stats.Users++
				merge := stagedMerge{userID: t.user.ID, extraFailed: 1, extraIssue: issue, includeIssue: true}
				synced, cpErr := m.saveArchiveCheckpointMerged(saveCtx, job.ID, tasks, ordered+1, stats, merge)
				stats = synced
				if cpErr != nil {
					return cpErr
				}
				saveProgress(storage.JobResolving, finishMessage(ordered+1), ordered+1)
				m.markProgress(job.ID)
				abortSubmitting = false
				releaseAndAdvance(t)
				continue
			}

			// 3) Media-stage errors.
			if mediaRes.err != nil {
				runStats, staged := loadRunStats(t.user.ID, combined)
				if !staged {
					stats.mergeNoUsers(combined)
				}
				recordRun(t.user, runStats, storage.ArchiveRunRunning, "", storage.ArchivePhaseDownloadingMedia, storage.ArchiveStageCompleted, storage.ArchiveStageRunning)
				synced, cpErr := m.saveArchiveCheckpointMerged(saveCtx, job.ID, tasks, ordered, stats, stagedMerge{syncAll: true})
				stats = synced
				if cpErr != nil {
					if errors.Is(mediaRes.err, errYieldExecution) {
						return cpErr
					}
					log.Printf("save archive checkpoint on media-stage error for job %d: %v", job.ID, cpErr)
				}
				return mediaRes.err
			}

			// 4) Target finished normally (or per-user failed/skipped).
			runStats, staged := loadRunStats(t.user.ID, combined)
			if !staged {
				// 没有被 staged 覆盖的计数（例如跳过/早期失败目标）直接合并当前结果。
				stats.mergeNoUsers(combined)
			}
			countUser := res.countUser
			mediaStage := storage.ArchiveStageNotRequested
			tweetStage := storage.ArchiveStageCompleted
			if res.skipped || res.runStatus == storage.ArchiveRunSkipped || runStats.runStatus == storage.ArchiveRunSkipped {
				tweetStage = storage.ArchiveStageSkipped
			} else if res.runStatus == storage.ArchiveRunFailed || runStats.runStatus == storage.ArchiveRunFailed {
				tweetStage = storage.ArchiveStageFailed
			}
			mediaWork := mediaRes.mediaWork || runStats.mediaWork || combined.mediaWork
			if mediaWork {
				if runStats.Failed > 0 {
					if runStats.Downloaded > 0 || runStats.SkippedMedia > 0 {
						mediaStage = storage.ArchiveStagePartial
					} else {
						mediaStage = storage.ArchiveStageFailed
					}
				} else {
					mediaStage = storage.ArchiveStageCompleted
				}
			}
			recordRun(t.user, runStats, "", "", storage.ArchivePhaseCompleted, tweetStage, mediaStage)
			if runStats.Failed > 0 && job.ArchiveMode.IncludesTweets() && t.user.ID != "" {
				if touchErr := m.store.TouchTweetSync(saveCtx, t.user.ID); touchErr != nil {
					log.Printf("touch tweet sync for @%s: %v", fallbackUserName(t.user), touchErr)
				}
			}
			if countUser {
				stats.Users++
			}
			merge := stagedMerge{userID: t.user.ID, includeIssue: true}
			synced, cpErr := m.saveArchiveCheckpointMerged(saveCtx, job.ID, tasks, ordered+1, stats, merge)
			stats = synced
			if cpErr != nil {
				return cpErr
			}
			saveProgress(storage.JobResolving, finishMessage(ordered+1), ordered+1)
			m.markProgress(job.ID)
			releaseAndAdvance(t)
		}
		return nil
	}

	for {
		if err := finalizeReady(); err != nil {
			return stats, err
		}
		if ordered >= total {
			break
		}
		submitNextTweet()
		if targets[ordered] != nil && targets[ordered].finalReady {
			continue
		}
		if targets[ordered] == nil {
			break
		}
		emitStart(ordered)
		if !tweetOutstanding && mediaPending == 0 {
			break
		}
		select {
		case ev := <-events:
			switch ev.kind {
			case splitEvTweetStarted:
				t := targets[ev.index]
				if t != nil {
					updateStage(t.user, storage.ArchivePhaseFetchingTweets, storage.ArchiveStageRunning, storage.ArchiveStagePending)
				}
			case splitEvTweetDone:
				t := targets[ev.index]
				if t == nil {
					if ev.res.targetCtx != nil && ev.res.targetCtx.release != nil {
						ev.res.targetCtx.release()
						ev.res.targetCtx.release = nil
					}
					continue
				}
				t.tweetRes = ev.res
				tweetOutstanding = false
				res := ev.res
				if res.targetCtx != nil {
					t.targetCtx = res.targetCtx
					t.user = res.targetCtx.user
				}
				if res.err != nil {
					t.finalReady = true
					abortSubmitting = true
				} else if res.suspended {
					t.finalReady = true
				} else if res.mediaNeeded && res.targetCtx != nil {
					updateStage(t.user, storage.ArchivePhaseTweetsDone, storage.ArchiveStageCompleted, storage.ArchiveStageQueued)
					t.mediaSubmitted = true
					mediaPending++
					if !mediaQ.submit(func(runCtx context.Context) {
						defer func() {
							if r := recover(); r != nil {
								log.Printf("split media worker panic: %v\n%s", r, debug.Stack())
								sendEvent(splitEvent{kind: splitEvMediaDone, index: ev.index, res: splitStageResult{err: errors.New("internal panic"), countUser: true}}, runCtx)
							}
						}()
						sendEvent(splitEvent{kind: splitEvMediaStarted, index: ev.index}, runCtx)
						res2 := m.runSplitMediaStage(runCtx, saveCtx, job, cfg, res.targetCtx, batchMediaWorkers, func(msg string) {
							sendEvent(splitEvent{kind: splitEvActivity, index: ev.index, message: msg}, runCtx)
						}, func() bool { return time.Since(sliceStart) >= archiveSliceBudget })
						sendEvent(splitEvent{kind: splitEvMediaDone, index: ev.index, res: res2}, runCtx)
					}) {
						mediaPending--
						t.mediaSubmitted = false
						t.finalReady = true
						t.mediaRes = splitStageResult{err: context.Canceled, countUser: true}
						abortSubmitting = true
					}
				} else {
					t.finalReady = true
				}
				submitNextTweet()
			case splitEvMediaStarted:
				t := targets[ev.index]
				if t != nil {
					if t.targetCtx != nil {
						t.user = t.targetCtx.user
					}
					updateStage(t.user, storage.ArchivePhaseDownloadingMedia, storage.ArchiveStageCompleted, storage.ArchiveStageRunning)
					applyActivity(t, "下载 @"+fallbackUserName(t.task.user)+" 的媒体")
				}
			case splitEvMediaDone:
				t := targets[ev.index]
				if t == nil {
					continue
				}
				t.mediaRes = ev.res
				if t.mediaSubmitted {
					mediaPending--
				}
				t.finalReady = true
				if ev.res.err != nil {
					if errors.Is(ev.res.err, errYieldExecution) {
						noMoreSubmits = true
					} else {
						abortSubmitting = true
					}
				}
				submitNextTweet()
			case splitEvActivity:
				t := targets[ev.index]
				applyActivity(t, ev.message)
			}
		case <-ctx.Done():
			closeQueues()
			synced, cpErr := m.saveArchiveCheckpointMerged(saveCtx, job.ID, tasks, ordered, stats, stagedMerge{syncAll: true})
			stats = synced
			if cpErr != nil {
				log.Printf("save archive checkpoint on cancel for job %d: %v", job.ID, cpErr)
			}
			return stats, ctx.Err()
		}
	}
	if ordered < total {
		return stats, errYieldExecution
	}
	m.clearCheckpointTasksCache(job.ID)
	return stats, nil
}

// runSplitTweetStage 执行目标 A 子任务：账号相关的推文获取与落库，不下载媒体。
func (m *Manager) runSplitTweetStage(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, pool xapi.Source, task archiveUserTask, listEntity *storage.ListEntity, emitActivity func(string), sliceStart time.Time) (res splitStageResult) {
	res.countUser = true
	user := task.user
	handedOff := false
	defer func() {
		if !handedOff || user.ID == "" || (res.runStatus == "" && res.runNote == "") {
			return
		}
		status, note := res.runStatus, res.runNote
		if err := m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(cp *archiveCheckpoint) {
			cp.setUserRunMeta(user.ID, status, note)
		}); err != nil {
			log.Printf("persist archive run status for @%s (job=%d): %v", fallbackUserName(user), job.ID, err)
		}
	}()

	stageExtra := func(delta archiveStats, status storage.ArchiveRunStatus, note string) {
		if user.ID == "" {
			return
		}
		if cpErr := m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(cp *archiveCheckpoint) {
			cp.addUserStats(user.ID, delta, false, false, false)
			cp.setUserRunMeta(user.ID, status, note)
		}); cpErr != nil {
			res.err = cpErr
		}
	}
	if user.Protected && user.ID != "" && pool != nil && pool.HasPrimary() {
		refreshed, err := pool.GetUserByIDAsPrimary(ctx, user.ID)
		if err != nil {
			if errors.Is(err, xapi.ErrTargetSuspended) {
				res.suspended = true
				res.runStatus = storage.ArchiveRunSuspended
				res.runNote = "目标账号已封禁"
				return res
			}
			if isCancellation(ctx, err) || shouldAbortArchiveUsers(err) {
				res.err = err
				return res
			}
			if _, limited := xapi.RateLimitRetryAt(err); limited {
				res.err = err
				return res
			}
			issue := fmt.Sprintf("读取 @%s 的主账号关系失败: %v", fallbackUserName(user), err)
			res.stats.Failed++
			res.stats.addIssue(issue)
			res.runStatus = storage.ArchiveRunFailed
			res.runNote = fmt.Sprintf("读取主账号关系失败: %v", err)
			stageExtra(archiveStats{Failed: 1, Issues: []string{issue}}, res.runStatus, res.runNote)
			return res
		}
		user = refreshed
		if user.Blocking || user.Muting {
			res.skipped = true
			res.runStatus = storage.ArchiveRunSkipped
			res.runNote = "用户屏蔽或静音了本账号"
			issue := fmt.Sprintf("跳过 @%s 的归档: 用户屏蔽或静音了本账号", fallbackUserName(user))
			res.stats.SkippedUsers++
			res.stats.addIssue(issue)
			stageExtra(archiveStats{SkippedUsers: 1, Issues: []string{issue}}, res.runStatus, res.runNote)
			if job.ArchiveMode.IncludesTweets() && user.ID != "" {
				if touchErr := m.store.TouchTweetSync(saveCtx, user.ID); touchErr != nil {
					log.Printf("touch tweet sync for @%s: %v", fallbackUserName(user), touchErr)
				}
			}
			if job.Kind != storage.JobKindFollowing {
				res.countUser = false
			}
			return res
		}
	}

	release, waited, err := m.lockUser(ctx, user.ID)
	if err != nil {
		res.err = err
		return res
	}
	defer func() {
		if !handedOff && release != nil {
			release()
		}
	}()
	if _, err := m.store.UpsertUser(saveCtx, storageUser(user)); err != nil {
		res.err = err
		return res
	}
	document, err := m.store.FreezeJobStorage(saveCtx, job.ID)
	if err != nil {
		res.err = err
		return res
	}
	target, err := filestore.New(cfg)
	if err != nil {
		res.err = err
		return res
	}
	entity, dir, plans, err := m.ensureUserEntityWithPlans(saveCtx, target, document, user)
	if err != nil {
		res.err = err
		return res
	}
	if listEntity != nil && dir == "" && job.Kind == storage.JobKindFollowing {
		if _, err := m.store.EnsureUserLink(saveCtx, user.ID, listEntity.ID, entity.Name); err != nil {
			res.err = err
			return res
		}
	}
	if listEntity != nil && dir != "" {
		if err := m.ensureUserLinkWithStore(saveCtx, target, *listEntity, user, dir); err != nil {
			var databaseError interface{ Code() int }
			if errors.As(err, &databaseError) {
				res.err = err
				return res
			}
			res.stats.Failed++
			res.stats.addIssue(fmt.Sprintf("创建 @%s 的归档链接失败: %v", fallbackUserName(user), err))
		} else if err := m.ensureUserKindLinksWithPlans(target, *listEntity, plans, dir); err != nil {
			var databaseError interface{ Code() int }
			if errors.As(err, &databaseError) {
				res.err = err
				return res
			}
			res.stats.Failed++
			res.stats.addIssue(fmt.Sprintf("创建 @%s 的归档目录链接失败: %v", fallbackUserName(user), err))
		}
	}
	if waited {
		res.stats.SkippedUsers++
		res.runStatus = storage.ArchiveRunSkipped
		res.runNote = "其他任务正在归档该用户"
		stageExtra(archiveStats{SkippedUsers: 1}, res.runStatus, res.runNote)
		return res
	}
	if user.Protected && !user.Following {
		res.runStatus = storage.ArchiveRunSkipped
		res.runNote = "私密账号且本账号未关注，无法采集"
		if cfg.AutoFollowProtected && !user.Requested && pool != nil && pool.HasPrimary() {
			_ = pool.FollowUserAsPrimary(ctx, user)
		}
		if job.ArchiveMode.IncludesTweets() {
			if err := m.store.TouchTweetSync(saveCtx, user.ID); err != nil {
				log.Printf("touch tweet sync for @%s: %v", fallbackUserName(user), err)
			}
		}
		return res
	}
	if pool == nil {
		issue := fmt.Sprintf("读取 @%s 的媒体时间线失败: 没有可用 X 客户端", fallbackUserName(user))
		res.stats.Failed++
		res.stats.addIssue(issue)
		res.runStatus = storage.ArchiveRunFailed
		res.runNote = "没有可用 X 客户端"
		stageExtra(archiveStats{Failed: 1, Issues: []string{issue}}, res.runStatus, res.runNote)
		return res
	}

	collected := map[string]bool{}
	var prepared []*preparedTweetMediaBatch
	progress := &archiveProgress{downloading: emitActivity}
	if job.Kind == storage.JobKindUser {
		progress.archived = func(part archiveStats) {
			if emitActivity != nil {
				emitActivity(singleArchiveCount(job.ArchiveMode, part))
			}
		}
	}
	progress.mediaBatchSink = func(batch *preparedTweetMediaBatch) error {
		prepared = append(prepared, batch)
		for _, tweet := range batch.tweets {
			if tweet.ID != "" {
				collected[tweet.ID] = true
			}
		}
		return nil
	}
	if res.stats.Failed > 0 {
		linkErrStats := res.stats
		_ = m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(cp *archiveCheckpoint) {
			cp.addUserStats(user.ID, linkErrStats, false, false, false)
		})
	}
	shouldYield := func() bool { return time.Since(sliceStart) >= archiveSliceBudget }
	part, tlErr := m.archiveFullTimeline(ctx, saveCtx, job, cfg, pool, user, entity, dir, progress, shouldYield)
	if tlErr != nil {
		res.stats.mergeNoUsers(part)
		if errors.Is(tlErr, xapi.ErrTargetSuspended) {
			res.suspended = true
			res.runStatus = storage.ArchiveRunSuspended
			res.runNote = "目标账号已封禁"
			return res
		}
		var databaseError interface{ Code() int }
		if isCancellation(ctx, tlErr) || shouldAbortArchiveUsers(tlErr) || errors.Is(tlErr, errYieldExecution) || errors.As(tlErr, &databaseError) || xapi.IsUnauthorized(tlErr) {
			res.err = tlErr
			return res
		}
		if _, limited := xapi.RateLimitRetryAt(tlErr); limited {
			res.err = tlErr
			return res
		}
		issue := fmt.Sprintf("读取 @%s 的推文时间线失败: %v", fallbackUserName(user), tlErr)
		res.stats.Failed++
		res.stats.addIssue(issue)
		res.runStatus = storage.ArchiveRunFailed
		res.runNote = tlErr.Error()
		stageExtra(archiveStats{Failed: 1, Issues: []string{issue}}, res.runStatus, res.runNote)
		return res
	}
	res.stats.mergeNoUsers(part)
	res.stats.runPrior, res.stats.runIncremental = part.runPrior, part.runIncremental
	if res.stats.IncrementalUsers > 0 && user.ID != "" {
		if cpErr := m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(cp *archiveCheckpoint) {
			cp.addUserStats(user.ID, archiveStats{IncrementalUsers: res.stats.IncrementalUsers}, false, false, false)
			cp.setUserRunMeta(user.ID, res.runStatus, res.runNote)
		}); cpErr != nil {
			res.err = cpErr
			return res
		}
	}
	res.mediaNeeded = job.ArchiveMode == storage.ArchiveBoth
	res.targetCtx = &splitTargetContext{
		user:      user,
		entity:    entity,
		dir:       dir,
		release:   release,
		prepared:  prepared,
		collected: collected,
	}
	handedOff = true
	return res
}

// runSplitMediaStage 执行目标 B 子任务：下载该目标已落库推文的媒体，并重放本地待下载媒体。
func (m *Manager) runSplitMediaStage(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, target *splitTargetContext, batchWorkers int, emitActivity func(string), shouldYield func() bool) (res splitStageResult) {
	res.countUser = true
	if target == nil {
		return res
	}
	if emitActivity == nil {
		emitActivity = func(string) {}
	}
	var stats archiveStats
	hadMedia := false
	for i, batch := range target.prepared {
		if i > 0 && shouldYield != nil && shouldYield() {
			res.stats = stats
			res.err = errYieldExecution
			res.mediaWork = hadMedia
			return res
		}
		if batch == nil {
			continue
		}
		batchHasMedia := preparedBatchHasMedia(batch)
		if batchHasMedia {
			hadMedia = true
		}
		part, err := m.downloadPreparedTweetMediaBatch(ctx, saveCtx, batch, batchWorkers, emitActivity)
		stats.mergeNoUsers(part)
		if cpErr := m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(cp *archiveCheckpoint) {
			cp.addUserStats(target.user.ID, part, false, false, false)
			if batchHasMedia {
				cp.markUserMediaWork(target.user.ID)
			}
		}); cpErr != nil && err == nil {
			err = cpErr
		}
		if err != nil {
			res.stats = stats
			res.err = err
			res.mediaWork = hadMedia
			return res
		}
	}
	cp, ok, err := m.loadArchiveCheckpointProgress(saveCtx, job.ID)
	if err != nil {
		res.stats = stats
		res.err = err
		res.mediaWork = hadMedia
		return res
	}
	if ok {
		if state := cp.replayFor(target.user.ID); state != nil && !state.Complete {
			part, replayWorked, err := m.replayArchivedTweetMediaSplit(ctx, saveCtx, job, cfg, target, state, batchWorkers, shouldYield, emitActivity)
			stats.mergeNoUsers(part)
			if replayWorked {
				hadMedia = true
			}
			if err != nil {
				res.stats = stats
				res.err = err
				res.mediaWork = hadMedia
				return res
			}
		}
	}
	res.stats = stats
	res.mediaWork = hadMedia
	return res
}

const replayMediaBatchSize = 20

// replayArchivedTweetMediaSplit 与 replayArchivedTweetMedia 语义一致，但按用户更新检查点
// 中的 replay 状态，支持多个目标的媒体子任务并发执行，并按批次并发下载媒体。
func (m *Manager) replayArchivedTweetMediaSplit(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, target *splitTargetContext, initial *tweetMediaReplay, batchWorkers int, shouldYield func() bool, emitActivity func(string)) (archiveStats, bool, error) {
	stats := archiveStats{}
	hadMedia := false
	state := *initial
	for !state.Complete {
		if err := ctx.Err(); err != nil {
			return stats, hadMedia, err
		}
		var local []parser.TweetData
		var err error
		if job.Backfill {
			local, err = m.store.ListTweetReplay(saveCtx, target.user.ID, state.AfterID, state.ArchivedBefore, 100)
		} else {
			// H17: 必须包含当前任务自己尚未收口的 pending 关联行，不能只看其它任务已完成的历史。
			local, err = m.store.ListTweetReplayPendingForJob(saveCtx, target.user.ID, state.AfterID, state.ArchivedBefore, job.ID, 100)
		}
		if err != nil {
			return stats, hadMedia, err
		}
		var pageDelta archiveStats
		eligible := make([]parser.TweetData, 0, min(len(local), replayMediaBatchSize))
		flushEligible := func() error {
			if len(eligible) == 0 {
				return nil
			}
			hadMedia = true
			prepared, _, prepErr := m.prepareTweetMediaBatch(ctx, saveCtx, job, cfg, target.user, target.entity, target.dir, eligible)
			if prepErr != nil {
				return prepErr
			}
			if prepared != nil {
				part, dlErr := m.downloadPreparedTweetMediaBatch(ctx, saveCtx, prepared, batchWorkers, emitActivity)
				stats.mergeMediaOnly(part)
				pageDelta.mergeMediaOnly(part)
				if dlErr != nil {
					return dlErr
				}
			}
			eligible = eligible[:0]
			return nil
		}
		var runErr error
		for _, archived := range local {
			if len(archived.Media) == 0 || target.collected[archived.ID] {
				continue
			}
			eligible = append(eligible, archived)
			if len(eligible) >= replayMediaBatchSize {
				if err := flushEligible(); err != nil {
					runErr = err
					break
				}
			}
		}
		if runErr == nil {
			runErr = flushEligible()
		}
		if runErr != nil {
			_ = m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(cp *archiveCheckpoint) {
				cp.addUserStats(target.user.ID, pageDelta, false, false, false)
				if hadMedia {
					cp.markUserMediaWork(target.user.ID)
				}
			})
			return stats, hadMedia, runErr
		}
		if len(local) > 0 {
			state.AfterID = local[len(local)-1].ID
		}
		state.Complete = len(local) < 100
		stateCopy := state
		if err := m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(cp *archiveCheckpoint) {
			cp.setReplay(target.user.ID, &stateCopy)
			cp.addUserStats(target.user.ID, pageDelta, false, false, false)
			if hadMedia {
				cp.markUserMediaWork(target.user.ID)
			}
		}); err != nil {
			return stats, hadMedia, err
		}
		if !state.Complete && shouldYield != nil && shouldYield() {
			return stats, hadMedia, errYieldExecution
		}
	}
	return stats, hadMedia, nil
}
