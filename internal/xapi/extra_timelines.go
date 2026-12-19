package xapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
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

// extractGenericTimelineTweets 从常见 X GraphQL 时间线结构中提取推文条目和 Bottom 游标。
func extractGenericTimelineTweets(payload []byte, instructionPaths ...string) ([]gjson.Result, string, error) {
	root := gjson.ParseBytes(payload)
	for _, path := range instructionPaths {
		instructions := root.Get(path)
		if !instructions.IsArray() {
			continue
		}
		tweets := []gjson.Result{}
		next := ""
		for _, instruction := range instructions.Array() {
			kind := instructionKind(instruction)
			switch kind {
			case "TimelineAddEntries", "TimelineReplaceEntry", "TimelinePinEntry":
				entries := instruction.Get("entries").Array()
				if e := instruction.Get("entry"); e.Exists() {
					entries = append(entries, e)
				}
				for _, entry := range entries {
					content := entry.Get("content")
					entryType := contentKind(content)
					switch entryType {
					case "TimelineTimelineCursor":
						if strings.EqualFold(content.Get("cursorType").String(), "bottom") ||
							strings.EqualFold(content.Get("cursor_type").String(), "bottom") {
							next = content.Get("value").String()
						}
					case "TimelineTimelineItem":
						for _, p := range []string{"itemContent.tweet_results.result", "content.tweet_results.result"} {
							if r := content.Get(p); r.Exists() {
								tweets = append(tweets, r)
								break
							}
						}
					case "TimelineTimelineModule":
						for _, item := range content.Get("items").Array() {
							if r, ok := timelineModuleItemResult(item); ok {
								tweets = append(tweets, r)
							}
						}
					}
				}
			case "TimelineAddToModule":
				for _, item := range instruction.Get("moduleItems").Array() {
					if r, ok := timelineModuleItemResult(item); ok {
						tweets = append(tweets, r)
					}
				}
				for _, item := range instruction.Get("module_items").Array() {
					if r, ok := timelineModuleItemResult(item); ok {
						tweets = append(tweets, r)
					}
				}
			}
		}
		return tweets, next, nil
	}
	if result := root.Get("data.user.result"); result.Get("__typename").String() == "UserUnavailable" {
		return nil, "", unavailableUserError(result)
	}
	return nil, "", errors.New("未在 X 接口响应中找到有效时间线结构")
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
	seenCursors := map[string]bool{}
	consecutiveEmpty := 0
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
		rawTweets, next, err := extractGenericTimelineTweets(payload, instructionPaths...)
		if err != nil {
			return err
		}
		batch := TweetTimelinePage{Tweets: []parser.TweetData{}, HeadID: head}
		reachedStop := false
		for _, res := range rawTweets {
			tweet, err := parser.TweetFromGraphQLResultWithOptions("", "", "", res, options.Parse)
			if errors.Is(err, parser.ErrTweetUnavailable) {
				continue
			}
			if err != nil {
				id := TweetResultID(res)
				log.Printf("xapi: 跳过无法解析的时间线推文 %s: %v", id, err)
				ceiling.parseFailed(id, options.StopID)
				continue
			}
			if tweet.ID == "" {
				continue
			}
			if options.StopID != "" && !TweetIDNewerThan(tweet.ID, options.StopID) {
				reachedStop = true
				continue
			}
			if seen[tweet.ID] {
				continue
			}
			seen[tweet.ID] = true
			head = MaxTweetID(head, tweet.ID)
			batch.Tweets = append(batch.Tweets, tweet)
		}
		batch.HeadID = ceiling.cap(head)
		batch.Cursor = next
		if len(batch.Tweets) == 0 {
			consecutiveEmpty++
		} else {
			consecutiveEmpty = 0
		}
		batch.Complete = reachedStop || next == "" || next == cursor || seenCursors[next] || consecutiveEmpty >= MaxConsecutiveEmptyPages
		if err := save(batch); err != nil {
			return err
		}
		if batch.Complete {
			return nil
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
		rawTweets, next, err := extractGenericTimelineTweets(
			payload,
			"data.threaded_conversation_with_injections_v2.instructions",
			"data.threaded_conversation_with_injections.instructions",
		)
		if err != nil {
			return nil, err
		}
		for _, res := range rawTweets {
			tweet, err := parser.TweetFromGraphQLResultWithOptions("", "", "", res, options)
			if errors.Is(err, parser.ErrTweetUnavailable) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if tweet.ID == "" {
				return nil, errors.New("长串推文缺少 ID")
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
			}
		}
		if next == "" || next == cursor || seenCursors[next] {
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
		return result[i].ID < result[j].ID
	})
	return result, nil
}
