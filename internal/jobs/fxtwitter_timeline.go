package jobs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

const (
	// fxTimelineCursorPrefix 标记持久化在 tweet_sync.cursor 中的游标来自 FxTwitter，
	// 与 X GraphQL 游标不兼容；中断续跑时据此选择同一通路。
	fxTimelineCursorPrefix = "fx:"
	fxTimelinePageDelay    = 120 * time.Millisecond
)

// fxTwitterTimelineEnabled 报告是否允许公开账号的全文时间线优先走 FxTwitter v2。
// 设置 OPEN_XDOWNLOAD_FXTWITTER_TIMELINE=off 可单独关闭该通路（不影响单推回退）。
func fxTwitterTimelineEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_FXTWITTER_TIMELINE"))) {
	case "off", "false", "0", "disabled", "none":
		return false
	}
	return parser.FxTwitterBaseURL() != ""
}

func fxTimelineCursor(cursor string) (string, bool) {
	if strings.HasPrefix(cursor, fxTimelineCursorPrefix) {
		return strings.TrimPrefix(cursor, fxTimelineCursorPrefix), true
	}
	return "", false
}

// walkFxTwitterUserTweets 逐页抓取公开用户的时间线（含回复），按目标作者过滤后通过
// savePage 交给既有归档流程。页游标以 fx: 前缀保存；增量早停、去重、页间节流与
// xapi.WalkUserTweets 的语义保持一致，便于中断后续跑和后续切换回 X GraphQL。
func (m *Manager) walkFxTwitterUserTweets(ctx context.Context, cfg config.AppConfig, user xapi.User, state *storage.TweetSync, stopID string, parseOptions parser.ParseOptions, savePage func(xapi.TweetTimelinePage) error) (int, error) {
	if m.parser == nil {
		return 0, errors.New("推文解析服务不可用")
	}
	if strings.TrimSpace(user.ID) == "" {
		return 0, errors.New("用户 ID 不能为空")
	}
	resolved, err := m.resolveAPIProxy(cfg)
	if err != nil {
		return 0, err
	}
	client := httpx.Client(resolved.ProxyURL, 20*time.Second)

	cursor, _ := fxTimelineCursor(state.Cursor)
	head := state.HeadID
	seen := map[string]bool{}
	seenCursors := map[string]bool{}
	if cursor != "" {
		seenCursors[cursor] = true
	}
	pagesSaved := 0
	consecutiveEmpty := 0
	for page := 0; page < 1000; page++ {
		if err := ctx.Err(); err != nil {
			return pagesSaved, err
		}
		if page > 0 {
			select {
			case <-ctx.Done():
				return pagesSaved, ctx.Err()
			case <-time.After(fxTimelinePageDelay):
			}
		}
		pageData, fetchErr := m.parser.FetchFxUserStatusesPage(ctx, user.ID, cursor, client, parseOptions)
		if fetchErr != nil {
			return pagesSaved, fmt.Errorf("FxTwitter 时间线 @%s: %w", fallbackUserName(user), fetchErr)
		}
		batch := xapi.TweetTimelinePage{HeadID: head}
		reached := false
		for _, tweet := range pageData.Tweets {
			if tweet.ID == "" {
				continue
			}
			if tweet.Author.ID != "" && tweet.Author.ID != user.ID {
				continue
			}
			if stopID != "" && !xapi.TweetIDNewerThan(tweet.ID, stopID) {
				reached = true
				continue
			}
			if seen[tweet.ID] {
				continue
			}
			seen[tweet.ID] = true
			head = xapi.MaxTweetID(head, tweet.ID)
			batch.Tweets = append(batch.Tweets, tweet)
		}
		rawNext := strings.TrimSpace(pageData.Cursor)
		next := ""
		if rawNext != "" {
			next = fxTimelineCursorPrefix + rawNext
		}
		batch.HeadID = head
		batch.Cursor = next
		if pageData.RawCount == 0 {
			consecutiveEmpty++
		} else {
			consecutiveEmpty = 0
		}
		batch.Complete = reached || rawNext == "" || rawNext == cursor || seenCursors[rawNext] || consecutiveEmpty >= xapi.MaxConsecutiveEmptyPages
		if !batch.Complete {
			seenCursors[rawNext] = true
			cursor = rawNext
		}
		if saveErr := savePage(batch); saveErr != nil {
			return pagesSaved, saveErr
		}
		pagesSaved++
		if batch.Complete {
			log.Printf("FxTwitter 时间线完成 @%s: %d 页", fallbackUserName(user), pagesSaved)
			return pagesSaved, nil
		}
	}
	return pagesSaved, errors.New("FxTwitter 时间线超过安全页数上限，保留进度以供继续补抓")
}
