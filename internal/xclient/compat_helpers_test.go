package xclient

import (
	"context"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// 以下 helper 对应旧生产封装的测试兼容入口，内部统一转调 xapi 现行实现。

func getUserTimeline(ctx context.Context, requester timelineRequester, user User, options parser.ParseOptions) ([]parser.TweetData, error) {
	tweets, _, err := xapi.GetUserTimelineWithStats(ctx, requesterAdapter{requester}, user, options)
	return tweets, err
}

// walkUserMediaPages 是 xapi.WalkUserMediaPages 的测试适配版本。
func walkUserMediaPages(ctx context.Context, requester timelineRequester, user User, options UserMediaTimelineOptions, save func(UserMediaTimelinePage) error) (MediaFetchStats, error) {
	return xapi.WalkUserMediaPages(ctx, requesterAdapter{requester}, user, options, save)
}

// walkUserTweets 是 xapi.WalkUserTweets 的测试适配版本。
func walkUserTweets(ctx context.Context, requester timelineRequester, user User, options TweetTimelineOptions, save func(TweetTimelinePage) error) error {
	return xapi.WalkUserTweets(ctx, requesterAdapter{requester}, user, options, save)
}

// markRateLimitedFor 以指定冷却时长把 path 标记为不可用；block<=0 时默认 1 分钟。
func (rl *rateLimiter) markRateLimitedFor(path string, block time.Duration) {
	if block <= 0 {
		block = time.Minute
	}
	reset := time.Now().Add(block)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	state := rl.limits[path]
	if state.limit <= 0 {
		state.limit = 1
	}
	if state.reset.After(reset) {
		reset = state.reset
	}
	state.remaining = 0
	state.reset = reset
	state.ready = true
	rl.limits[path] = state
}
