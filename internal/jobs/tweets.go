package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// Refresh only the media the endpoint returned. A partial public response must
// not remove previously requested media or discard its last usable URL.
func mergeRefreshedMedia(original, fresh []parser.Media) []parser.Media {
	result := append([]parser.Media(nil), original...)
	for _, media := range fresh {
		if parser.MediaDownloadURL(media) == "" {
			continue
		}
		found := false
		mediaKey := downloader.MediaIdentity(parser.MediaDownloadURL(media))
		for index, prior := range result {
			priorKey := downloader.MediaIdentity(parser.MediaDownloadURL(prior))
			if (media.ID != "" && prior.ID == media.ID) || (mediaKey != "" && priorKey == mediaKey) {
				if media.PreviewURL == "" {
					media.PreviewURL = prior.PreviewURL
				}
				result[index], found = media, true
				break
			}
		}
		if !found {
			result = append(result, media)
		}
	}
	return result
}

func (m *Manager) archiveFullTimeline(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, pool xapi.Source, user xapi.User, entity storage.UserEntity, dir string, progress *archiveProgress, shouldYield func() bool) (archiveStats, error) {
	stats := archiveStats{}
	if progress == nil {
		progress = &archiveProgress{}
	}
	cp, _, err := m.loadArchiveCheckpointProgress(saveCtx, job.ID)
	if err != nil {
		return stats, err
	}
	if job.ArchiveMode == storage.ArchiveBoth {
		if replay := cp.replayFor(user.ID); replay != nil {
			if progress.mediaBatchSink != nil {
				// 拆分执行：推文子任务不再内联下载媒体，由媒体子任务按持久化状态续跑重放。
				return stats, nil
			}
			cp.Replay = replay
			return m.replayArchivedTweetMedia(ctx, saveCtx, job, cfg, user, entity, dir, progress, shouldYield, cp, stats, nil)
		}
	}
	state, err := m.store.GetTweetSync(saveCtx, user.ID)
	if err != nil {
		return stats, err
	}
	stats.runPrior = state.LastID != ""
	// Resume an unfinished unbounded scan, but never reuse an incremental stop boundary for backfill.
	if job.Backfill && (state.Status == "completed" || state.LastID != "") {
		state.LastID = ""
		state.Cursor = ""
		state.HeadID = ""
		state.Count = 0
	}
	stopID := ""
	if !job.Backfill && (cfg.IncrementalArchive || job.Source.Normalized() == storage.JobSourceSchedule) {
		stopID = state.LastID
	}
	incremental := stopID != ""
	stats.runIncremental = incremental
	// 过滤起始日期之前的推文不会入库：作为早停边界，省掉更早页面的请求。
	stopID = archiveStopID(stopID, effectiveFilter(cfg, job))
	state.Status = "running"
	state.Error = ""
	if err := m.store.SaveTweetSync(saveCtx, state); err != nil {
		return stats, err
	}
	parseOptions := parserOptionsFromConfig(cfg)
	parseOptions.RequireRelated = true
	collected := map[string]bool{}
	savePage := func(page xapi.TweetTimelinePage) error {
		if progress.downloading != nil && job.Kind == storage.JobKindList {
			progress.downloading(fmt.Sprintf("全文归档 @%s：%d", user.ScreenName, state.Count+len(page.Tweets)))
		}
		tweets := make([]parser.TweetData, 0, len(page.Tweets))
		for _, tweet := range page.Tweets {
			if !collected[tweet.ID] {
				tweets = append(tweets, tweet)
				collected[tweet.ID] = true
			}
		}
		// 续跑只核对本页，避免每次切片扫描整个任务。已落库的推文仍可重放媒体。
		overlap := 0
		if job.Kind == storage.JobKindUser && cp.Stats.Tweets > 0 && len(tweets) > 0 {
			var err error
			overlap, err = m.store.CountArchivedPageTweets(saveCtx, job.ID, tweets)
			if err != nil {
				return err
			}
		}
		var part archiveStats
		var err error
		if progress.mediaBatchSink != nil {
			part, err = m.archiveTweetsWithSeenProgress(ctx, saveCtx, job, cfg, user, entity, dir, tweets, progress.downloading, progress, "")
		} else {
			part, err = m.archiveTweetsWithSeen(ctx, saveCtx, job, cfg, user, entity, dir, tweets, progress.downloading, "")
		}
		if err != nil {
			return err
		}
		part.Tweets = max(0, part.Tweets-overlap)
		stats.merge(part)
		state.Count += len(page.Tweets)
		state.Cursor = page.Cursor
		state.HeadID = page.HeadID
		if page.Complete {
			if newerTweetID(page.HeadID, state.LastID) {
				state.LastID = page.HeadID
			}
			state.Cursor = ""
			state.HeadID = ""
			state.Status = "completed"
		}
		if err := m.store.SaveTweetSync(saveCtx, state); err != nil {
			return err
		}
		if progress.mediaBatchSink != nil {
			if err := m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(target *archiveCheckpoint) {
				target.addUserStats(user.ID, part, stats.runPrior, stats.runIncremental, true)
			}); err != nil {
				return err
			}
		}
		m.markProgress(job.ID)
		if progress.archived != nil {
			progress.archived(stats)
		}
		if !page.Complete && shouldYield != nil && shouldYield() {
			return errYieldExecution
		}
		return nil
	}
	startCursor := state.Cursor
	skipX := false
	var fxFallbackErr error
	if fxTwitterTimelineEnabled() && !user.Protected && strings.TrimSpace(user.ID) != "" {
		originalCursor, originalHead, originalCount := state.Cursor, state.HeadID, state.Count
		_, hasFxCursor := fxTimelineCursor(originalCursor)
		if !hasFxCursor {
			// 旧 X 游标与 FxTwitter 游标不兼容；从头扫描，已归档内容由推文/媒体去重跳过。
			state.Cursor, state.HeadID, state.Count = "", "", 0
		}
		fxPages, fxErr := m.walkFxTwitterUserTweets(ctx, cfg, user, &state, stopID, parseOptions, savePage)
		switch {
		case fxErr == nil:
			skipX = true
			err = nil
		case fxPages > 0:
			// 已通过 FxTwitter 保存了部分页与游标：保留进度直接结束该用户，避免回退 X
			// 从头重扫覆盖游标。下次运行会从 fx: 游标续跑。
			err = fxErr
			skipX = true
		case ctx.Err() != nil || errors.Is(fxErr, errYieldExecution):
			err = fxErr
			skipX = true
		default:
			fxFallbackErr = fxErr
			log.Printf("FxTwitter 时间线不可用 @%s，回退 X GraphQL: %v", fallbackUserName(user), fxErr)
			if hasFxCursor {
				state.Cursor, state.HeadID, state.Count = "", "", 0
			} else {
				state.Cursor, state.HeadID, state.Count = originalCursor, originalHead, originalCount
			}
			if saveErr := m.store.SaveTweetSync(saveCtx, state); saveErr != nil {
				return stats, saveErr
			}
		}
	}
	if !skipX {
		if _, isFxCursor := fxTimelineCursor(state.Cursor); isFxCursor {
			state.Cursor, state.HeadID, state.Count = "", "", 0
		}
		startCursor = state.Cursor
		for attempt := 0; attempt < 2; attempt++ {
			pagesSaved := 0
			err = pool.WalkUserTweets(ctx, user, xapi.TweetTimelineOptions{Cursor: state.Cursor, StopID: stopID, HeadID: state.HeadID, Parse: parseOptions}, func(page xapi.TweetTimelinePage) error {
				if saveErr := savePage(page); saveErr != nil {
					return saveErr
				}
				pagesSaved++
				return nil
			})
			if err == nil || attempt != 0 || startCursor == "" || pagesSaved > 0 {
				break
			}
			// 只有带着持久化游标续跑且首页即失效时才清空回第 0 页重扫；
			// 全新扫描（startCursor == ""）或已翻过深页后出错必须保留当前游标，避免进度被清空。
			// X 对失效的深翻页游标有时回 401 而非 400：Cookie 通过校验就当作游标失效。
			staleCursor := xapi.IsInvalidTimelineCursor(err) ||
				(xapi.IsUnauthorized(err) && pool.RecheckDisabledClients(ctx))
			if !staleCursor {
				break
			}
			state.Cursor, state.HeadID, state.Count = "", "", 0
			if err := m.store.SaveTweetSync(saveCtx, state); err != nil {
				return stats, err
			}
			startCursor = ""
		}
		if fxFallbackErr != nil && err != nil && ctx.Err() == nil && !errors.Is(err, errYieldExecution) {
			// FxTwitter 失败后回退 X 又遇到账号池限流/无可用账号时，不让单个用户把整个
			// 公开账号批次拖回每日预算等待：改为普通错误，标记该用户失败并继续下一个。
			if _, limited := xapi.RateLimitRetryAt(err); limited {
				err = fmt.Errorf("%w；回退 X 时间线同样受限: %v", fxFallbackErr, err)
			}
		}
	}
	if err != nil {
		state.Status = "failed"
		if _, limited := xapi.RateLimitRetryAt(err); ctx.Err() != nil || errors.Is(err, errYieldExecution) || limited {
			state.Status = "interrupted"
		}
		state.Error = err.Error()
		if saveErr := m.store.SaveTweetSync(saveCtx, state); saveErr != nil {
			return stats, saveErr
		}
		return stats, err
	}
	if job.Kind == storage.JobKindFollowing && incremental {
		stats.IncrementalUsers = 1
	}
	if job.ArchiveMode == storage.ArchiveBoth {
		replayState := &tweetMediaReplay{UserID: user.ID, ArchivedBefore: time.Now().UTC()}
		if progress.mediaBatchSink != nil {
			// 拆分执行：只登记待重放的本地媒体状态与已取得的运行元数据，具体下载由媒体队列处理。
			if err := m.updateArchiveCheckpointProgress(saveCtx, job.ID, func(target *archiveCheckpoint) {
				target.setReplay(user.ID, replayState)
				target.addUserStats(user.ID, archiveStats{}, stats.runPrior, stats.runIncremental, true)
			}); err != nil {
				return stats, err
			}
			return stats, nil
		}
		cp.Replay = replayState
		payload, err := json.Marshal(cp.progress())
		if err != nil {
			return stats, err
		}
		if err := m.store.SaveJobCheckpoint(saveCtx, job.ID, payload); err != nil {
			return stats, err
		}
		return m.replayArchivedTweetMedia(ctx, saveCtx, job, cfg, user, entity, dir, progress, shouldYield, cp, stats, collected)
	}
	return stats, nil
}

type tweetMediaReplay struct {
	UserID         string    `json:"userId"`
	AfterID        string    `json:"afterId"`
	ArchivedBefore time.Time `json:"archivedBefore"`
	Complete       bool      `json:"complete"`
}

func (m *Manager) replayArchivedTweetMedia(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, user xapi.User, entity storage.UserEntity, dir string, progress *archiveProgress, shouldYield func() bool, cp archiveCheckpoint, stats archiveStats, collected map[string]bool) (archiveStats, error) {
	state := cp.Replay
	for !state.Complete {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		var local []parser.TweetData
		var err error
		if job.Backfill {
			local, err = m.store.ListTweetReplay(saveCtx, user.ID, state.AfterID, state.ArchivedBefore, 100)
		} else {
			local, err = m.store.ListTweetReplayPendingForJob(saveCtx, user.ID, state.AfterID, state.ArchivedBefore, job.ID, 100)
		}
		if err != nil {
			return stats, err
		}
		for _, archived := range local {
			if len(archived.Media) == 0 || collected[archived.ID] {
				continue
			}
			part, err := m.archiveTweetsWithSeen(ctx, saveCtx, job, cfg, user, entity, dir, []parser.TweetData{archived}, progress.downloading, "")
			if err != nil {
				return stats, err
			}
			stats.mergeNoUsers(part)
			if progress.archived != nil {
				progress.archived(stats)
			}
		}
		if len(local) > 0 {
			state.AfterID = local[len(local)-1].ID
		}
		state.Complete = len(local) < 100
		// 只写进度部分：任务表可能已单独持久化，不能把整张表塞回进度 payload。
		payload, err := json.Marshal(cp.progress())
		if err != nil {
			return stats, err
		}
		if err := m.store.SaveJobCheckpoint(saveCtx, job.ID, payload); err != nil {
			return stats, err
		}
		if !state.Complete && shouldYield != nil && shouldYield() {
			return stats, errYieldExecution
		}
	}
	return stats, nil
}
