package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/notify"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// SetNotifier 注入外部通知派发器（Webhook / Telegram / Discord 等）。
func (m *Manager) SetNotifier(notifier *notify.Dispatcher) {
	m.mu.Lock()
	m.notifier = notifier
	m.mu.Unlock()
}

func (m *Manager) emitNotification(ev notify.Event) {
	m.mu.Lock()
	notifier := m.notifier
	m.mu.Unlock()
	if notifier != nil {
		notifier.Emit(ev)
	}
}

// effectiveFilter 合并全局过滤规则和任务级过滤规则。
func effectiveFilter(cfg config.AppConfig, job storage.Job) *config.ArchiveFilter {
	jobFilter := job.Filter
	if jobFilter == nil && strings.TrimSpace(job.FilterJSON) != "" {
		if parsed, err := config.ParseArchiveFilterJSON(job.FilterJSON); err == nil {
			jobFilter = parsed
		}
	}
	return config.EffectiveArchiveFilter(cfg.ArchiveFilter, jobFilter)
}

// sinceStopTweetID 把过滤规则的起始日期换算成雪花 ID 边界：时间线按时间倒序，
// 翻到不新于该 ID 的推文即可早停，更早的页面不再请求。返回空串表示不限制。
func sinceStopTweetID(filter *config.ArchiveFilter) string {
	if filter == nil || strings.TrimSpace(filter.SinceDate) == "" {
		return ""
	}
	since, err := time.Parse("2006-01-02", strings.TrimSpace(filter.SinceDate))
	if err != nil {
		return ""
	}
	ms := since.UTC().UnixMilli() - twitterEpochMillis
	const maxTwitterMillis = math.MaxInt64 >> 22
	if ms <= 0 || ms > maxTwitterMillis {
		return ""
	}
	// 该毫秒内最小的 ID 减一：当天及之后发布的推文都严格新于边界。
	return strconv.FormatInt(ms<<22-1, 10)
}

// twitterEpochMillis 是 X 雪花 ID 的纪元（2010-11-04T01:42:54.657Z）。
const twitterEpochMillis = 1288834974657

// archiveStopID 合并增量水位线与过滤起始日期，取较新的一方作为翻页早停边界。
func archiveStopID(incremental string, filter *config.ArchiveFilter) string {
	since := sinceStopTweetID(filter)
	if since == "" {
		return incremental
	}
	if incremental == "" || xapi.TweetIDNewerThan(since, incremental) {
		return since
	}
	return incremental
}

// hasContentFilter 表示过滤规则包含影响归档内容的限制（不含仅影响关注重叠的
// SkipFollowingOverlap）。只有这种任务才允许推进用户共享水位线。
func hasContentFilter(filter *config.ArchiveFilter) bool {
	if filter == nil {
		return false
	}
	content := *filter
	content.SkipFollowingOverlap = false
	return !content.IsEmpty()
}

// filterAllowsAnyMedia 判断推文媒体中是否存在满足过滤规则的条目。
func filterAllowsAnyMedia(filter *config.ArchiveFilter, tweet parser.TweetData) bool {
	if filter == nil || filter.IsEmpty() {
		return true
	}
	if len(tweet.Media) == 0 {
		return false
	}
	for _, item := range tweet.Media {
		if mediaAllowedByFilter(filter, item) {
			return true
		}
	}
	return false
}

// followingSkipOverlap 综合全局过滤配置与任务自身过滤配置判断是否跳过重叠关注。
func followingSkipOverlap(cfg config.AppConfig, job storage.Job) bool {
	if cfg.ArchiveFilter != nil && cfg.ArchiveFilter.SkipFollowingOverlap {
		return true
	}
	if filter := effectiveFilter(cfg, job); filter != nil && filter.SkipFollowingOverlap {
		return true
	}
	if job.Filter != nil && job.Filter.SkipFollowingOverlap {
		return true
	}
	if job.Filter == nil && strings.TrimSpace(job.FilterJSON) != "" {
		if parsed, err := config.ParseArchiveFilterJSON(job.FilterJSON); err == nil && parsed != nil && parsed.SkipFollowingOverlap {
			return true
		}
	}
	return false
}

// filterTweetByRules 按归档过滤规则筛选推文（仅推文级别，例如转推/回复/发布时间）；
// 返回 (推文, 是否整条保留)。媒体筛选由 mediaAllowedByFilter 单独判断，避免在落库前
// 裁剪 tweet.Media 导致归档载荷、tweet_media 关联与 media_context 丢失原始媒体索引。
func filterTweetByRules(tweet parser.TweetData, filter *config.ArchiveFilter) (parser.TweetData, bool) {
	if filter == nil || filter.IsEmpty() {
		return tweet, true
	}
	if filter.ExcludeRetweets && tweet.RetweetedTweetID != "" {
		return tweet, false
	}
	if filter.ExcludeReplies && tweet.ReplyToID != "" {
		return tweet, false
	}
	if !filter.AllowsPublishedAt(tweet.CreatedAt) {
		return tweet, false
	}
	return tweet, true
}

// mediaAllowedByFilter 判断单条媒体是否满足归档过滤规则。只影响下载选择，
// 不改变推文本身保存的媒体列表与原始下标。
func mediaAllowedByFilter(filter *config.ArchiveFilter, item parser.Media) bool {
	if filter == nil || filter.IsEmpty() {
		return true
	}
	if !filter.AllowsMediaType(string(item.Type)) {
		return false
	}
	return filter.AllowsDimensions(item.Width, item.Height)
}

// cacheAuthorAvatar 将作者头像下载缓存到 dataDir/avatars，失败不阻断归档流程。
// 使用任务 ctx 并附加短超时，避免任务取消后阻塞等待外部 CDN。
func (m *Manager) cacheAuthorAvatar(ctx context.Context, cfg config.AppConfig, userID, screenName, avatarURL string) {
	if ctx.Err() != nil {
		return
	}
	screenName = strings.TrimPrefix(strings.TrimSpace(screenName), "@")
	avatarURL = strings.TrimSpace(avatarURL)
	if screenName == "" || avatarURL == "" || m.store == nil {
		return
	}
	parsedAvatar, err := url.Parse(avatarURL)
	if err != nil || (parsedAvatar.Scheme != "http" && parsedAvatar.Scheme != "https") || !httpx.IsTwimgHost(parsedAvatar.Hostname()) {
		return
	}
	avatarCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if existing, err := m.store.GetAvatarCache(avatarCtx, screenName); err == nil && existing != nil {
		if existing.SourceURL == avatarURL && existing.FilePath != "" {
			if _, statErr := os.Stat(existing.FilePath); statErr == nil && time.Since(existing.UpdatedAt) < 7*24*time.Hour {
				return
			}
		}
	}
	avatarDir := m.store.AvatarDir()
	if err := os.MkdirAll(avatarDir, 0o700); err != nil {
		return
	}
	req, err := http.NewRequestWithContext(avatarCtx, http.MethodGet, avatarURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", xapi.UserAgent)
	avatarProxyURL, proxyErr := m.selectMediaProxy(cfg, false)
	if proxyErr != nil {
		return
	}
	client := httpx.Client(avatarProxyURL, 5*time.Second)
	httpx.RestrictRedirects(client, httpx.IsTwimgHost)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	ct := resp.Header.Get("Content-Type")
	mediaType, _, parseErr := mime.ParseMediaType(ct)
	if parseErr != nil || !strings.HasPrefix(strings.ToLower(mediaType), "image/") {
		return
	}
	ext := ".jpg"
	switch strings.ToLower(mediaType) {
	case "image/png":
		ext = ".png"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		ext = ".gif"
	}
	safeName := strings.ToLower(strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, screenName))
	destPath := filepath.Join(avatarDir, safeName+ext)
	tmpFile, err := os.CreateTemp(avatarDir, ".avatar-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmpFile.Name()
	written, err := httpx.CopyLimited(tmpFile, resp.Body, 2<<20)
	if err != nil || written == 0 {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = m.store.UpsertAvatarCache(avatarCtx, storage.AvatarCache{
		UserID:      userID,
		ScreenName:  screenName,
		SourceURL:   avatarURL,
		FilePath:    destPath,
		ContentType: mediaType,
	})
}

func (m *Manager) processBookmarks(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, err := m.store.GetConfig(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	pool, err := m.XSource(ctx, cfg)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	extPool, ok := pool.(xapi.ExtendedSource)
	if !ok {
		m.fail(saveCtx, job, "", errors.New("当前数据源不支持书签归档"))
		return
	}
	folderID := strings.TrimSpace(job.Input)
	folderID = strings.TrimPrefix(folderID, "folder:")
	syncKey := "bookmarks:all"
	if folderID != "" && !strings.EqualFold(folderID, "all") {
		syncKey = "bookmarks:" + folderID
	}
	m.runTimelineStreamJob(ctx, saveCtx, job, cfg, pool, xapi.User{}, syncKey, "书签归档", func(opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		return extPool.WalkBookmarks(ctx, folderID, opts, save)
	})
}

func (m *Manager) processLikes(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, err := m.store.GetConfig(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	pool, err := m.XSource(ctx, cfg)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	extPool, ok := pool.(xapi.ExtendedSource)
	if !ok {
		m.fail(saveCtx, job, "", errors.New("当前数据源不支持点赞归档"))
		return
	}
	input := strings.TrimSpace(job.Input)
	var target xapi.User
	if input != "" && !strings.EqualFold(input, "self") {
		resolved, err := pool.GetUserByInput(ctx, input)
		if err != nil {
			if isCancellation(ctx, err) {
				m.handleInterrupt(ctx, saveCtx, job)
				return
			}
			m.failTarget(saveCtx, job, xapi.User{}, err)
			return
		}
		if m.skipSuspendedTarget(saveCtx, job, resolved) {
			return
		}
		target = resolved
		job.TargetStatus = "available"
	}
	syncKey := "likes:self"
	if target.ID != "" {
		syncKey = "likes:" + target.ID
	}
	m.runTimelineStreamJob(ctx, saveCtx, job, cfg, pool, target, syncKey, "点赞归档", func(opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		return extPool.WalkLikes(ctx, target, opts, save)
	})
}

func (m *Manager) processSearch(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, err := m.store.GetConfig(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	pool, err := m.XSource(ctx, cfg)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	extPool, ok := pool.(xapi.ExtendedSource)
	if !ok {
		m.fail(saveCtx, job, "", errors.New("当前数据源不支持关键词搜索归档"))
		return
	}
	rawQuery := strings.TrimSpace(job.Input)
	product := "Latest"
	for _, prefix := range []struct{ tag, prod string }{
		{"top:", "Top"},
		{"latest:", "Latest"},
		{"media:", "Media"},
	} {
		if strings.HasPrefix(strings.ToLower(rawQuery), prefix.tag) {
			product = prefix.prod
			rawQuery = strings.TrimSpace(rawQuery[len(prefix.tag):])
			break
		}
	}
	if rawQuery == "" {
		m.fail(saveCtx, job, "", errors.New("搜索关键词不能为空"))
		return
	}
	syncKey := "search:" + strings.ToLower(product) + ":" + rawQuery
	m.runTimelineStreamJob(ctx, saveCtx, job, cfg, pool, xapi.User{}, syncKey, "搜索归档", func(opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		return extPool.WalkSearchTimeline(ctx, rawQuery, product, opts, save)
	})
}

func (m *Manager) processThread(ctx context.Context, saveCtx context.Context, job storage.Job) {
	cfg, err := m.store.GetConfig(saveCtx)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	input := strings.TrimSpace(job.Input)
	includeReplies := false
	if strings.HasPrefix(strings.ToLower(input), "replies:") {
		includeReplies = true
		input = strings.TrimSpace(input[len("replies:"):])
	}
	_, tweetID, err := parser.ExtractTweetURL(input)
	if err != nil {
		// 也支持直接输入纯数字推文 ID
		if input != "" {
			if _, parseErr := strconv.ParseUint(input, 10, 64); parseErr == nil {
				tweetID = input
			}
		}
		if tweetID == "" {
			m.fail(saveCtx, job, "", err)
			return
		}
	}
	pool, err := m.XSource(ctx, cfg)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	extPool, ok := pool.(xapi.ExtendedSource)
	if !ok {
		m.fail(saveCtx, job, "", errors.New("当前数据源不支持长串归档"))
		return
	}
	parseOpts := parserOptionsFromConfig(cfg)
	parseOpts.RequireRelated = true
	job.Status = storage.JobResolving
	job.Message = fmt.Sprintf("正在解析长串 %s", tweetID)
	job.Progress = 0.2
	m.save(saveCtx, job)

	tweets, err := extPool.FetchTweetThread(ctx, tweetID, includeReplies, parseOpts)
	if err != nil {
		if m.jobCanceled(ctx, saveCtx, job.ID) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		m.fail(saveCtx, job, "", err)
		return
	}
	job.ArchiveMode = job.ArchiveMode.Normalized()
	job.Status = storage.JobDownloading
	job.Message = fmt.Sprintf("正在归档长串（%d 条推文）", len(tweets))
	job.Progress = 0.5
	m.save(saveCtx, job)

	baseDir := filepath.Clean(cfg.DownloadDir)
	// 长串任务的目标用户是所指推文的作者：包含回复时，他人的回复不进入推文页的用户列表。
	user := xapi.User{}
	for _, tweet := range tweets {
		if tweet.ID == tweetID {
			user = xapi.User{ID: tweet.Author.ID, ScreenName: tweet.Author.ScreenName, Name: tweet.Author.Name}
			break
		}
	}
	if user.ID == "" && len(tweets) > 0 {
		user = xapi.User{ID: tweets[0].Author.ID, ScreenName: tweets[0].Author.ScreenName, Name: tweets[0].Author.Name}
	}
	stats, err := m.archiveTweetsBatch(ctx, saveCtx, job, cfg, user, storage.UserEntity{}, baseDir, tweets, func(msg string) {
		job.Message = msg
		m.save(saveCtx, job)
	})
	if err != nil {
		if m.jobCanceled(ctx, saveCtx, job.ID) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		m.fail(saveCtx, job, "", err)
		return
	}
	m.completeArchive(saveCtx, job, stats)
}

func (m *Manager) runTimelineStreamJob(
	ctx, saveCtx context.Context,
	job storage.Job,
	cfg config.AppConfig,
	pool xapi.Source,
	target xapi.User,
	syncKey, label string,
	walk func(opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error,
) {
	job.ArchiveMode = job.ArchiveMode.Normalized()
	state, err := m.store.GetTweetSync(saveCtx, syncKey)
	if err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}
	if job.Backfill && (state.Status == "completed" || state.LastID != "") {
		state.LastID = ""
		state.Cursor = ""
		state.HeadID = ""
		state.Count = 0
	}
	stopID := ""
	if cfg.IncrementalArchive && !job.Backfill && strings.HasPrefix(syncKey, "search:latest:") {
		stopID = archiveStopID(state.LastID, effectiveFilter(cfg, job))
	}
	state.Status = "running"
	state.Error = ""
	if err := m.store.SaveTweetSync(saveCtx, state); err != nil {
		m.fail(saveCtx, job, "", err)
		return
	}

	parseOpts := parserOptionsFromConfig(cfg)
	parseOpts.RequireRelated = true
	baseDir := filepath.Clean(cfg.DownloadDir)
	stats := archiveStats{}
	if payload, ok, err := m.store.LoadJobCheckpoint(saveCtx, job.ID); err != nil {
		m.fail(saveCtx, job, "", err)
		return
	} else if ok {
		if err := json.Unmarshal(payload, &stats); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
	}
	pages := 0
	sliceStart := time.Now()
	lastProgressWrite := time.Time{}

	job.Status = storage.JobDownloading
	job.Message = fmt.Sprintf("正在执行%s", label)
	job.Progress = 0.15
	m.save(saveCtx, job)

	savePage := func(page xapi.TweetTimelinePage) error {
		pages++
		if m.jobCanceled(ctx, saveCtx, job.ID) {
			return context.Canceled
		}
		if len(page.Tweets) > 0 {
			part, err := m.archiveTweetsBatch(ctx, saveCtx, job, cfg, xapi.User{}, storage.UserEntity{}, baseDir, page.Tweets, func(msg string) {
				if time.Since(lastProgressWrite) >= progressWriteInterval {
					lastProgressWrite = time.Now()
					job.Message = msg
					m.save(saveCtx, job)
				}
			})
			if err != nil {
				return err
			}
			stats.merge(part)
		}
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
		m.markProgress(job.ID)
		job.Progress = min(0.95, 0.15+float64(pages)*0.05)
		job.Message = fmt.Sprintf("%s：已处理 %d 条推文，下载 %d 个媒体", label, stats.Tweets, stats.Downloaded)
		if page.Complete || time.Since(lastProgressWrite) >= progressWriteInterval {
			lastProgressWrite = time.Now()
			m.save(saveCtx, job)
		}
		if !page.Complete && time.Since(sliceStart) >= archiveSliceBudget {
			return errYieldExecution
		}
		return nil
	}
	var walkErr error
	for attempt := 0; attempt < 2; attempt++ {
		startCursor := state.Cursor
		walkErr = walk(xapi.TweetTimelineOptions{Cursor: startCursor, StopID: stopID, HeadID: state.HeadID, Parse: parseOpts}, savePage)
		if walkErr == nil || attempt > 0 || startCursor == "" || pages > 0 {
			break
		}
		if !xapi.IsInvalidTimelineCursor(walkErr) && !(xapi.IsUnauthorized(walkErr) && pool.RecheckDisabledClients(ctx)) {
			break
		}
		state.Cursor, state.HeadID, state.Count = "", "", 0
		if err := m.store.SaveTweetSync(saveCtx, state); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
	}
	if walkErr == nil && state.Status != "completed" {
		walkErr = errors.New("时间线未返回完成标记")
	}
	if walkErr != nil {
		yielded := errors.Is(walkErr, errYieldExecution)
		resume := (yielded || errors.Is(walkErr, xapi.ErrTimelinePageLimit)) && state.Cursor != ""
		state.Status = "failed"
		if _, limited := xapi.RateLimitRetryAt(walkErr); resume || yielded || limited || ctx.Err() != nil {
			state.Status = "interrupted"
		}
		state.Error = walkErr.Error()
		if err := m.store.SaveTweetSync(saveCtx, state); err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
		payload, err := json.Marshal(stats)
		if err == nil {
			err = m.store.SaveJobCheckpoint(saveCtx, job.ID, payload)
		}
		if err != nil {
			m.fail(saveCtx, job, "", err)
			return
		}
		if m.jobCanceled(ctx, saveCtx, job.ID) {
			m.handleInterrupt(ctx, saveCtx, job)
			return
		}
		if resume {
			m.yieldJob(saveCtx, job, fmt.Sprintf("%s：已处理 %d 条推文，稍后继续", label, stats.Tweets))
			return
		}
		m.failTarget(saveCtx, job, target, walkErr)
		return
	}
	m.completeArchive(saveCtx, job, stats)
}
