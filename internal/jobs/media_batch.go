package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

type mediaDownloadWork struct {
	tweetIdx     int
	mediaIdx     int
	media        parser.Media
	mediaURL     string
	filenameHint string
}

type mediaDownloadOutcome struct {
	result mediaDownloadResult
	err    error
}

// preparedTweetMediaBatch 是推文落库后、媒体下载前的中间状态。归档任务把目标拆成
// 推文子任务和媒体子任务后，推文阶段只负责 prepare，媒体队列负责 download。
type preparedTweetMediaBatch struct {
	job            storage.Job
	cfg            config.AppConfig
	user           xapi.User
	entity         storage.UserEntity
	dir            string
	frozenDoc      config.StorageDocument
	tweets         []parser.TweetData
	works          []mediaDownloadWork
	workIndexByPos [][]int
}

type avatarTarget struct {
	userID, screenName, avatarURL string
}

const maxConcurrentAvatarFetches = 4

const (
	// mediaWorkUnavailable 表示媒体结构上没有可用下载地址。
	mediaWorkUnavailable = -1
	// mediaWorkFiltered 表示媒体被过滤规则排除，仅不下载，不记为失败。
	mediaWorkFiltered = -2
)

func (m *Manager) cacheAuthorAvatarsAsync(parentCtx context.Context, cfg config.AppConfig, targets []avatarTarget) {
	if len(targets) == 0 {
		return
	}
	base := m.avatarBaseContext(parentCtx)
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	if m.avatarSem == nil {
		m.avatarSem = make(chan struct{}, maxConcurrentAvatarFetches)
	}
	sem := m.avatarSem
	m.bgWG.Add(1)
	m.mu.Unlock()

	avatarCtx, cancelAvatars := context.WithTimeout(base, 5*time.Second)
	go func() {
		defer m.bgWG.Done()
		defer cancelAvatars()
		for _, t := range targets {
			select {
			case sem <- struct{}{}:
			case <-avatarCtx.Done():
				return
			}
			m.cacheAuthorAvatar(avatarCtx, cfg, t.userID, t.screenName, t.avatarURL)
			<-sem
		}
	}()
}

func (p *preparedTweetMediaBatch) hasMediaWork() bool {
	return p != nil && len(p.works) > 0
}

// preparedBatchHasMedia 表示批次中的推文是否带媒体（即使全部被过滤规则排除，
// 也属于已进入媒体阶段，应记录 not_requested 的媒体阶段结果）。
func preparedBatchHasMedia(p *preparedTweetMediaBatch) bool {
	if p == nil {
		return false
	}
	if len(p.works) > 0 {
		return true
	}
	for _, tweet := range p.tweets {
		if len(tweet.Media) > 0 {
			return true
		}
	}
	return false
}

// prepareTweetMediaBatch 负责推文过滤、作者头像缓存、推文正文落库并生成媒体下载清单。
// 不执行任何媒体网络下载，便于推文队列完成后把媒体交给独立队列。
func (m *Manager) prepareTweetMediaBatch(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, user xapi.User, entity storage.UserEntity, dir string, tweets []parser.TweetData) (*preparedTweetMediaBatch, archiveStats, error) {
	stats := archiveStats{Tweets: len(tweets)}
	if len(tweets) == 0 {
		return nil, stats, nil
	}
	frozenDoc, err := m.store.FreezeJobStorage(saveCtx, job.ID)
	if err != nil {
		return nil, stats, err
	}

	filter := effectiveFilter(cfg, job)
	if filter != nil && !filter.IsEmpty() {
		filtered := make([]parser.TweetData, 0, len(tweets))
		for _, tweet := range tweets {
			if kept, ok := filterTweetByRules(tweet, filter); ok {
				filtered = append(filtered, kept)
			}
		}
		tweets = filtered
		stats.Tweets = len(tweets)
		if len(tweets) == 0 {
			return nil, stats, nil
		}
	}

	var avatarTargets []avatarTarget
	cachedAvatars := map[string]bool{}
	for _, tweet := range tweets {
		if tweet.Author.AvatarURL != "" && tweet.Author.ScreenName != "" {
			key := strings.ToLower(tweet.Author.ScreenName)
			if !cachedAvatars[key] {
				cachedAvatars[key] = true
				avatarTargets = append(avatarTargets, avatarTarget{
					userID:     tweet.Author.ID,
					screenName: tweet.Author.ScreenName,
					avatarURL:  tweet.Author.AvatarURL,
				})
			}
		}
	}
	if len(avatarTargets) > 0 && ctx.Err() == nil {
		m.cacheAuthorAvatarsAsync(ctx, cfg, avatarTargets)
	}

	if ctx.Err() != nil {
		return nil, stats, context.Canceled
	}
	batchItems := make([]storage.ArchiveTweetBatchItem, 0, len(tweets))
	var works []mediaDownloadWork
	workIndexByPos := make([][]int, len(tweets))
	for tweetIdx, tweet := range tweets {
		// 长串归档可能包含他人的回复：它们照常归档，但作者不是任务目标。
		notRoot := job.Kind == storage.JobKindThread && user.ID != "" && tweet.Author.ID != user.ID
		if job.ArchiveMode.IncludesTweets() {
			status := "pending"
			if job.ArchiveMode == storage.ArchiveTweets || len(tweet.Media) == 0 {
				status = "not_requested"
			}
			batchItems = append(batchItems, storage.ArchiveTweetBatchItem{
				Tweet:       tweet,
				BodyStatus:  "archived",
				MediaStatus: status,
				NotRoot:     notRoot,
			})
			if job.ArchiveMode == storage.ArchiveTweets {
				continue
			}
		} else {
			status := "pending"
			if len(tweet.Media) == 0 {
				status = "not_requested"
			}
			batchItems = append(batchItems, storage.ArchiveTweetBatchItem{
				Tweet:       tweet,
				BodyStatus:  "not_requested",
				MediaStatus: status,
				NotRoot:     notRoot,
			})
		}
		if len(tweet.Media) == 0 {
			continue
		}
		workIndexByPos[tweetIdx] = make([]int, len(tweet.Media))
		for mediaIndex, media := range tweet.Media {
			if !mediaAllowedByFilter(filter, media) {
				workIndexByPos[tweetIdx][mediaIndex] = mediaWorkFiltered
				continue
			}
			mediaURL := bestMediaURL(media)
			if mediaURL == "" {
				workIndexByPos[tweetIdx][mediaIndex] = mediaWorkUnavailable
				continue
			}
			workIndexByPos[tweetIdx][mediaIndex] = len(works)
			works = append(works, mediaDownloadWork{
				tweetIdx:     tweetIdx,
				mediaIdx:     mediaIndex,
				media:        media,
				mediaURL:     mediaURL,
				filenameHint: tweetFilename(cfg, tweet, mediaIndex),
			})
		}
	}
	if err := m.store.PrepareArchiveTweetsBatch(saveCtx, job.ID, batchItems); err != nil {
		stats.Tweets = 0
		return nil, stats, err
	}
	return &preparedTweetMediaBatch{
		job:            job,
		cfg:            cfg,
		user:           user,
		entity:         entity,
		dir:            dir,
		frozenDoc:      frozenDoc,
		tweets:         tweets,
		works:          works,
		workIndexByPos: workIndexByPos,
	}, stats, nil
}

// downloadPreparedTweetMediaBatch 下载并提交 preparedTweetMediaBatch 的媒体结果。
// workers 控制同一批次内的并发下载数；拆分队列路径由媒体队列 worker 数控制并发，
// 批次内按顺序下载；旧路径仍沿用 pageMediaDownloadConcurrency。
func (m *Manager) downloadPreparedTweetMediaBatch(ctx, saveCtx context.Context, prepared *preparedTweetMediaBatch, workers int, updateDownloading func(message string)) (archiveStats, error) {
	stats := archiveStats{}
	if prepared == nil {
		return stats, nil
	}
	job := prepared.job
	cfg := prepared.cfg
	user := prepared.user
	dir := prepared.dir
	tweets := prepared.tweets
	works := prepared.works
	workIndexByPos := prepared.workIndexByPos

	outcomes := make([]mediaDownloadOutcome, len(works))
	var batchFatalErr error
	var sharedStore filestore.Store
	if len(works) > 0 {
		if !prepared.frozenDoc.Enabled {
			if store, storeErr := filestore.New(cfg); storeErr == nil {
				sharedStore = store
			}
		}
		if updateDownloading != nil {
			if name := fallbackUserName(user); name != "" {
				updateDownloading(fmt.Sprintf("下载 @%s 的媒体", name))
			} else {
				updateDownloading("下载媒体")
			}
		}
		if workers < 1 {
			workers = 1
		}
		if len(works) == 1 || workers == 1 {
			for i, work := range works {
				if ctx.Err() != nil {
					for j := i; j < len(works); j++ {
						outcomes[j].err = context.Canceled
					}
					break
				}
				tweet := tweets[work.tweetIdx]
				res, dlErr := m.downloadMediaWithContext(ctx, saveCtx, job, cfg, mediaDownloadOptions{document: &prepared.frozenDoc, tweet: &tweet, store: sharedStore}, work.mediaURL, tweet.ID, dir, work.filenameHint, work.media.Type == parser.MediaPhoto, tweet.CreatedAt, work.media.PreviewURL)
				outcomes[i] = mediaDownloadOutcome{result: res, err: dlErr}
				if dlErr != nil {
					var databaseError interface{ Code() int }
					if isCancellation(ctx, dlErr) || errors.As(dlErr, &databaseError) || isFatalMediaError(dlErr) {
						batchFatalErr = dlErr
						for j := i + 1; j < len(works); j++ {
							outcomes[j].err = context.Canceled
						}
						break
					}
				}
			}
		} else {
			batchCtx, cancelBatch := context.WithCancel(ctx)
			defer cancelBatch()
			var fatalMu sync.Mutex
			setFatal := func(err error) {
				fatalMu.Lock()
				if batchFatalErr == nil {
					batchFatalErr = err
				}
				fatalMu.Unlock()
				cancelBatch()
			}
			workCh := make(chan int, len(works))
			for i := range works {
				workCh <- i
			}
			close(workCh)
			var wg sync.WaitGroup
			for w := 0; w < min(workers, len(works)); w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range workCh {
						if batchCtx.Err() != nil {
							outcomes[i].err = batchCtx.Err()
							continue
						}
						work := works[i]
						tweet := tweets[work.tweetIdx]
						res, dlErr := m.downloadMediaWithContext(batchCtx, saveCtx, job, cfg, mediaDownloadOptions{document: &prepared.frozenDoc, tweet: &tweet, store: sharedStore}, work.mediaURL, tweet.ID, dir, work.filenameHint, work.media.Type == parser.MediaPhoto, tweet.CreatedAt, work.media.PreviewURL)
						outcomes[i] = mediaDownloadOutcome{result: res, err: dlErr}
						if dlErr != nil {
							var databaseError interface{ Code() int }
							if isCancellation(ctx, dlErr) || errors.As(dlErr, &databaseError) || isFatalMediaError(dlErr) {
								setFatal(dlErr)
							}
						}
					}
				}()
			}
			wg.Wait()
		}
	}

	pendingResults := make([]storage.TweetMediaResultItem, 0, len(tweets))
	flushResults := func() error {
		if len(pendingResults) == 0 {
			return nil
		}
		err := m.store.FinalizeTweetMediaResultsBatch(saveCtx, job.ID, pendingResults)
		pendingResults = pendingResults[:0]
		return err
	}
	fatalMediaErr := func(err error) error {
		if isProxyFatalError(err) {
			return fmt.Errorf("媒体下载代理不可用，中止归档: %w", err)
		}
		if isDiskFatalError(err) {
			return fmt.Errorf("磁盘写入失败，中止归档: %w", err)
		}
		return err
	}
	for tweetIdx, tweet := range tweets {
		if job.ArchiveMode == storage.ArchiveTweets {
			continue
		}
		// 媒体在下载阶段被取消时，先落库前面已经完整处理好的推文结果，再停止；
		// 这样被取消任务的 tweet_media 不会一直停留在 pending 状态。
		if ctx.Err() != nil || batchFatalErr != nil {
			canceled := false
			for mediaIndex := range tweet.Media {
				workIdx := workIndexByPos[tweetIdx][mediaIndex]
				if workIdx >= 0 && workIdx < len(outcomes) && errors.Is(outcomes[workIdx].err, context.Canceled) {
					canceled = true
					break
				}
			}
			if canceled {
				if err := flushResults(); err != nil {
					return stats, err
				}
				if batchFatalErr != nil {
					return stats, fatalMediaErr(batchFatalErr)
				}
				return stats, context.Canceled
			}
		}
		succeeded := 0
		selected := 0
		hasRetryableFailure := false
		rememberedFailed := false
		tweetErrors := []string{}
		for mediaIndex, media := range tweet.Media {
			workIdx := workIndexByPos[tweetIdx][mediaIndex]
			if workIdx == mediaWorkFiltered {
				continue
			}
			selected++
			if workIdx < 0 {
				// 结构上不可解析（例如只有缩略图、没有 mp4 变体的视频）：重试同一 payload
				// 永远不会成功，因此只记失败与 Issue，不写失败队列（否则条目会按 24h
				// 退避被反复重试而永不清理），也不阻塞增量游标（否则该用户会永久全量
				// 重扫）。是否重新解析取决于 xclient 未来能否给出可下载地址。
				stats.Failed++
				tweetErrors = append(tweetErrors, "媒体未解析到下载地址")
				stats.addIssue(fmt.Sprintf("推文 %s 的媒体 %d 未解析到下载地址", tweet.ID, mediaIndex+1))
				continue
			}
			out := outcomes[workIdx]
			if out.err != nil {
				var databaseError interface{ Code() int }
				if isCancellation(ctx, out.err) || errors.As(out.err, &databaseError) {
					_ = flushResults()
					return stats, out.err
				}
				// 代理不可用：继续下载只会持续失败，直接中止并给出明确文案。
				if isProxyFatalError(out.err) {
					_ = flushResults()
					return stats, fmt.Errorf("媒体下载代理不可用，中止归档: %w", out.err)
				}
				// 磁盘/文件系统致命错误：继续下载只会持续失败并刷满失败记录。
				if isDiskFatalError(out.err) {
					_ = flushResults()
					return stats, fmt.Errorf("磁盘写入失败，中止归档: %w", out.err)
				}
				// 同页其他并发下载触发了致命错误并取消了本页子上下文：立即返回该致命错误，
				// 不把被连带取消的正常媒体记入失败队列。
				if errors.Is(out.err, context.Canceled) && batchFatalErr != nil {
					_ = flushResults()
					return stats, fatalMediaErr(batchFatalErr)
				}
				if errors.Is(out.err, httpx.ErrBodyTooLarge) {
					stats.SkippedOversized++
					tweetErrors = append(tweetErrors, "媒体文件过大，已跳过")
					continue
				}
				stats.Failed++
				tweetErrors = append(tweetErrors, out.err.Error())
				stats.addIssue(fmt.Sprintf("推文 %s 下载媒体 %d 失败: %v", tweet.ID, mediaIndex+1, out.err))
				if _, recordErr := m.store.CreateFailedMedia(saveCtx, storage.FailedMedia{JobID: job.ID, MediaURL: works[workIdx].mediaURL, Error: out.err.Error()}); recordErr != nil {
					_ = flushResults()
					return stats, recordErr
				}
				if shouldRetryMediaError(out.err) || isPermanentlyUnavailableMediaError(out.err) {
					hasRetryableFailure = true
					if !rememberedFailed {
						if rememberErr := m.rememberFailedTweet(saveCtx, job, prepared.entity, tweet, out.err); rememberErr != nil {
							_ = flushResults()
							return stats, rememberErr
						}
						rememberedFailed = true
					}
				}
				continue
			}
			if out.result.unavailable {
				if isPersistentMediaSkipReason(out.result.skipReason) {
					tweetErrors = append(tweetErrors, "媒体持续失败，已跳过")
					stats.SkippedPersistent++
				} else {
					tweetErrors = append(tweetErrors, "媒体永久不可用")
					stats.SkippedUnavailable++
				}
				continue
			}
			succeeded++
			if out.result.skipped {
				stats.SkippedMedia++
			} else {
				stats.Downloaded++
			}
			if err := m.store.LinkRelatedTweetMedia(saveCtx, job.ID, tweet, media); err != nil {
				_ = flushResults()
				return stats, err
			}
		}
		status := "completed"
		if len(tweetErrors) > 0 && hasRetryableFailure {
			status = "failed"
			if succeeded > 0 {
				status = "partial"
			}
		}
		if len(tweet.Media) == 0 || selected == 0 {
			status = "not_requested"
		}
		pendingResults = append(pendingResults, storage.TweetMediaResultItem{
			Tweet:       tweet,
			Status:      status,
			Message:     strings.Join(tweetErrors, "; "),
			ClearFailed: status == "completed" && !hasRetryableFailure && len(tweetErrors) == 0,
		})
	}
	if err := flushResults(); err != nil {
		return stats, err
	}
	if ctx.Err() != nil && len(works) > 0 {
		return stats, context.Canceled
	}
	return stats, nil
}
