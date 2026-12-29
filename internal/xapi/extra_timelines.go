package xapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/tidwall/gjson"
)

var ErrTimelinePageLimit = errors.New("时间线达到本轮页数上限，需从游标继续")

// ExtendedSource 扩展了 xapi.Source，提供书签、点赞、长串对话与关键词搜索能力。
// 通过独立扩展接口保持对既有单测 mock 的零破坏性兼容。
type ExtendedSource interface {
	Source
	WalkBookmarks(ctx context.Context, folderID string, options TweetTimelineOptions, save func(TweetTimelinePage) error) error
	WalkLikes(ctx context.Context, user User, options TweetTimelineOptions, save func(TweetTimelinePage) error) error
	FetchTweetThread(ctx context.Context, tweetID string, includeReplies bool, options parser.ParseOptions) ([]parser.TweetData, error)
	WalkSearchTimeline(ctx context.Context, rawQuery, product string, options TweetTimelineOptions, save func(TweetTimelinePage) error) error
}

// timelineModuleItemPaths 是模块条目中推文结果可能出现的路径。X 的全文时间线等接口
// 会在模块条目外再包一层 item（item.item.content.tweet_results.result），这里逐一兼容。
var timelineModuleItemPaths = []string{
	"item.item.itemContent.tweet_results.result",
	"item.item.content.tweet_results.result",
	"item.itemContent.tweet_results.result",
	"item.content.tweet_results.result",
}

// timelineModuleItemResult 从模块条目中取第一个存在的推文结果。
func timelineModuleItemResult(item gjson.Result) (gjson.Result, bool) {
	for _, p := range timelineModuleItemPaths {
		if r := item.Get(p); r.Exists() {
			return r, true
		}
	}
	return gjson.Result{}, false
}

// extractGenericTimelineEntries 复用共享 timelineItemsFromInstructions 从常见 X GraphQL
// 时间线结构中提取推文条目（保留 Pinned 标记与 recognized 校验）和 Bottom 游标。
func extractGenericTimelineEntries(payload []byte, instructionPaths ...string) ([]FullTimelineTweet, string, error) {
	root := gjson.ParseBytes(payload)
	for _, path := range instructionPaths {
		instructions := root.Get(path)
		if !instructions.IsArray() {
			continue
		}
		items, next, err := timelineItemsFromInstructions(instructions, path)
		if err != nil {
			return nil, "", err
		}
		tweets := make([]FullTimelineTweet, 0, len(items))
		for _, item := range items {
			if r := item.content.Get("tweet_results.result"); r.Exists() {
				tweets = append(tweets, FullTimelineTweet{Result: r, Pinned: item.pinned})
			}
		}
		return tweets, next, nil
	}
	if result := root.Get("data.user.result"); result.Get("__typename").String() == "UserUnavailable" {
		return nil, "", unavailableUserError(result)
	}
	return nil, "", errors.New("未在 X 接口响应中找到有效时间线结构")
}

// extractGenericTimelineTweets 保留旧返回值形状，供既有测试与只需原始结果的调用方复用。
func extractGenericTimelineTweets(payload []byte, instructionPaths ...string) ([]gjson.Result, string, error) {
	entries, next, err := extractGenericTimelineEntries(payload, instructionPaths...)
	if err != nil {
		return nil, "", err
	}
	tweets := make([]gjson.Result, len(entries))
	for i, entry := range entries {
		tweets[i] = entry.Result
	}
	return tweets, next, nil
}

func walkGenericTweetTimeline(
	ctx context.Context,
	requester Requester,
	endpoint string,
	buildValues func(cursor string) url.Values,
	instructionPaths []string,
	options TweetTimelineOptions,
	maxPages int,
	save func(TweetTimelinePage) error,
) error {
	if maxPages <= 0 || maxPages > 500 {
		maxPages = 200
	}
	cursor, head := options.Cursor, options.HeadID
	seen := map[string]bool{}
	seenTimelineIDs := map[string]bool{}
	seenCursors := map[string]bool{}
	if cursor != "" {
		seenCursors[cursor] = true
	}
	consecutiveEmpty := 0
	unavailablePages := 0
	parseCandidates := 0
	failedParseCount := 0
	parsedTweets := 0
	skippedIDs := []string{}
	ceiling := headCeiling{}
	for page := 0; page < maxPages; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if page > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(PaginationPageDelay):
			}
		}
		payload, err := requester.GraphQL(ctx, endpoint, buildValues(cursor))
		if err != nil {
			if cursor != "" && isInvalidCursorError(err) {
				return fmt.Errorf("%w: %v", ErrInvalidTimelineCursor, err)
			}
			return err
		}
		rawTweets, next, err := extractGenericTimelineEntries(payload, instructionPaths...)
		if err != nil {
			return err
		}
		batch := TweetTimelinePage{Tweets: []parser.TweetData{}, HeadID: head}
		reachedStop := false
		lastTweetID := ""
		unavailableCount := 0
		nonPinnedItems := 0
		nonPinnedParsedValid := 0
		pageProgressed := false
		for _, res := range rawTweets {
			if res.Pinned && cursor != "" {
				continue
			}
			if !res.Pinned {
				nonPinnedItems++
			}
			rawID := TweetResultID(res.Result)
			if rawID != "" && !res.Pinned {
				lastTweetID = rawID
			}
			if res.Pinned && options.StopID != "" && !TweetIDNewerThan(rawID, options.StopID) {
				continue
			}
			archived := options.StopID != "" && rawID != "" && !TweetIDNewerThan(rawID, options.StopID)
			tweet, err := parser.TweetFromGraphQLResultWithOptions("", "", "", res.Result, options.Parse)
			if errors.Is(err, parser.ErrTweetUnavailable) {
				if !res.Pinned {
					unavailableCount++
				}
				continue
			}
			if err != nil {
				if !res.Pinned && (rawID == "" || !seenTimelineIDs[rawID]) {
					if rawID != "" {
						seenTimelineIDs[rawID] = true
					}
					pageProgressed = true
				}
				if archived {
					if !res.Pinned {
						reachedStop = true
					}
					continue
				}
				parseCandidates++
				failedParseCount++
				skippedIDs = append(skippedIDs, rawID)
				log.Printf("xapi: 跳过无法解析的时间线推文 %s: %v", rawID, err)
				ceiling.parseFailed(rawID, options.StopID)
				continue
			}
			if tweet.ID == "" {
				continue
			}
			if rawID == "" && !res.Pinned {
				lastTweetID = tweet.ID
			}
			if options.StopID != "" && !TweetIDNewerThan(tweet.ID, options.StopID) {
				if !res.Pinned {
					reachedStop = true
				}
				continue
			}
			parseCandidates++
			parsedTweets++
			if !res.Pinned {
				nonPinnedParsedValid++
				if !seenTimelineIDs[tweet.ID] {
					seenTimelineIDs[tweet.ID] = true
					pageProgressed = true
				}
			}
			if seen[tweet.ID] {
				continue
			}
			seen[tweet.ID] = true
			head = MaxTweetID(head, tweet.ID)
			batch.Tweets = append(batch.Tweets, tweet)
		}
		if page == 0 && options.StopID != "" {
			if reachedStop && lastTweetID != "" && TweetIDNewerThan(lastTweetID, options.StopID) {
				reachedStop = false
			} else if !reachedStop && lastTweetID != "" && !TweetIDNewerThan(lastTweetID, options.StopID) {
				reachedStop = true
				filtered := batch.Tweets[:0]
				for _, tw := range batch.Tweets {
					if TweetIDNewerThan(tw.ID, options.StopID) {
						filtered = append(filtered, tw)
					}
				}
				batch.Tweets = filtered
			}
		}
		batch.HeadID = ceiling.cap(head)
		batch.Cursor = next
		allUnavailable := nonPinnedItems > 0 && unavailableCount > 0 && (unavailableCount == nonPinnedItems || nonPinnedParsedValid == 0)
		if !pageProgressed && !allUnavailable {
			consecutiveEmpty++
		} else {
			consecutiveEmpty = 0
		}
		batch.Complete = reachedStop || next == "" || next == cursor || seenCursors[next] || consecutiveEmpty >= MaxConsecutiveEmptyPages
		if batch.Complete && parsedTweets == 0 && failedParseCount > 0 && failedParseCount == parseCandidates {
			return fmt.Errorf("时间线返回了 %d 条推文但全部解析失败（跳过的推文: %s）",
				failedParseCount, strings.Join(skippedIDs, ", "))
		}
		if err := save(batch); err != nil {
			return err
		}
		if batch.Complete {
			return nil
		}
		if allUnavailable {
			unavailablePages++
			if unavailablePages >= MaxConsecutiveEmptyPages {
				return fmt.Errorf("时间线连续 %d 页只有不可用推文，保留游标稍后继续", unavailablePages)
			}
		} else {
			unavailablePages = 0
		}
		seenCursors[next] = true
		cursor = next
	}
	return ErrTimelinePageLimit
}

// WalkBookmarks 逐页抓取登录账号的书签（或指定书签文件夹）时间线。
func WalkBookmarks(ctx context.Context, requester Requester, folderID string, options TweetTimelineOptions, save func(TweetTimelinePage) error) error {
	options.StopID = ""
	folderID = strings.TrimSpace(folderID)
	if folderID != "" && !strings.EqualFold(folderID, "all") {
		return walkGenericTweetTimeline(
			ctx, requester, BookmarkFolderPath,
			func(cursor string) url.Values { return BookmarkFolderValues(folderID, cursor) },
			[]string{
				"data.bookmark_collection_timeline.timeline.instructions",
				"data.bookmark_timeline_v2.timeline.instructions",
			},
			options, 200, save,
		)
	}
	return walkGenericTweetTimeline(
		ctx, requester, BookmarksPath,
		BookmarksValues,
		[]string{
			"data.bookmark_timeline_v2.timeline.instructions",
			"data.bookmark_timeline.timeline.instructions",
		},
		options, 200, save,
	)
}

// WalkLikes 逐页抓取用户点赞时间线。
func WalkLikes(ctx context.Context, requester Requester, user User, options TweetTimelineOptions, save func(TweetTimelinePage) error) error {
	options.StopID = ""
	return walkGenericTweetTimeline(
		ctx, requester, LikesPath,
		func(cursor string) url.Values { return LikesValues(user.ID, cursor) },
		[]string{
			"data.user.result.timeline_v2.timeline.instructions",
			"data.user.result.timeline.timeline.instructions",
		},
		options, 200, save,
	)
}

// WalkSearchTimeline 逐页抓取关键词或高级搜索时间线。
func WalkSearchTimeline(ctx context.Context, requester Requester, rawQuery, product string, options TweetTimelineOptions, save func(TweetTimelinePage) error) error {
	if product != "" && !strings.EqualFold(product, "Latest") {
		options.StopID = ""
	}
	return walkGenericTweetTimeline(
		ctx, requester, SearchTimelinePath,
		func(cursor string) url.Values { return SearchTimelineValues(rawQuery, product, cursor) },
		[]string{
			"data.search_by_raw_query.search_timeline.timeline.instructions",
		},
		options, 100, save,
	)
}

// maxTweetThreadPages 是单条长串最多读取的页数，超长长串（>20 页）也可完整归档。
const maxTweetThreadPages = 100

// FetchTweetThread 使用 TweetDetail 抓取单条推文所属的完整对话长串（默认保留作者自回复长串，
// includeReplies=true 时保留同对话下的其他回复）。结果按发布时间升序排列。
func FetchTweetThread(ctx context.Context, requester Requester, tweetID string, includeReplies bool, options parser.ParseOptions) ([]parser.TweetData, error) {
	seen := map[string]parser.TweetData{}
	cursor := ""
	seenCursors := map[string]bool{}
	consecutiveEmpty := 0
	focalAuthorID := ""
	focalConvID := ""

	for page := 0; page < maxTweetThreadPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if page > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(PaginationPageDelay):
			}
		}
		payload, err := requester.GraphQL(ctx, TweetDetailPath, TweetDetailValues(tweetID, cursor))
		if err != nil {
			return nil, err
		}
		rawTweets, next, err := extractGenericTimelineEntries(
			payload,
			"data.threaded_conversation_with_injections_v2.instructions",
			"data.threaded_conversation_with_injections.instructions",
		)
		if err != nil {
			return nil, err
		}
		pageNew := 0
		for _, res := range rawTweets {
			rawID := TweetResultID(res.Result)
			tweet, err := parser.TweetFromGraphQLResultWithOptions("", "", "", res.Result, options)
			if errors.Is(err, parser.ErrTweetUnavailable) {
				continue
			}
			if err != nil {
				if rawID == tweetID {
					return nil, err
				}
				log.Printf("xapi: 长串跳过无法解析的非目标推文 %s (focal=%s): %v", rawID, tweetID, err)
				continue
			}
			if tweet.ID == "" {
				if rawID == tweetID {
					return nil, errors.New("长串推文缺少 ID")
				}
				log.Printf("xapi: 长串跳过缺少 ID 的非目标推文 (focal=%s)", tweetID)
				continue
			}
			if tweet.ID == tweetID {
				focalAuthorID = tweet.Author.ID
				if tweet.ConversationID != "" {
					focalConvID = tweet.ConversationID
				} else {
					focalConvID = tweet.ID
				}
			}
			if _, ok := seen[tweet.ID]; !ok {
				seen[tweet.ID] = tweet
				pageNew++
			}
		}
		if pageNew == 0 {
			consecutiveEmpty++
		} else {
			consecutiveEmpty = 0
		}
		if next == "" || next == cursor || seenCursors[next] || consecutiveEmpty >= MaxConsecutiveEmptyPages {
			break
		}
		if page == maxTweetThreadPages-1 {
			return nil, fmt.Errorf("长串超过 %d 页，未能完整读取", maxTweetThreadPages)
		}
		seenCursors[next] = true
		cursor = next
	}
	if _, ok := seen[tweetID]; !ok {
		return nil, errors.New("未在长串响应中找到目标推文")
	}
	result := make([]parser.TweetData, 0, len(seen))
	for _, tweet := range seen {
		if tweet.ID != tweetID && tweet.ConversationID != focalConvID && tweet.ID != focalConvID {
			continue
		}
		if !includeReplies && tweet.ID != tweetID && (focalAuthorID == "" || tweet.Author.ID != focalAuthorID) {
			continue
		}
		result = append(result, tweet)
	}
	sort.SliceStable(result, func(i, j int) bool {
		if !result[i].CreatedAt.Equal(result[j].CreatedAt) {
			return result[i].CreatedAt.Before(result[j].CreatedAt)
		}
		ai, errA := strconv.ParseUint(result[i].ID, 10, 64)
		bi, errB := strconv.ParseUint(result[j].ID, 10, 64)
		if errA == nil && errB == nil {
			return ai < bi
		}
		return result[i].ID < result[j].ID
	})
	return result, nil
}
