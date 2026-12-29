package xapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/tidwall/gjson"
)

// MaxConsecutiveEmptyPages 是空页（items 为空但 Bottom cursor 仍在前进）连续出现
// 多少次后停止翻页，防止异常响应让单个用户翻满 1000 页、空耗 API 配额。
const MaxConsecutiveEmptyPages = 3

// PaginationPageDelay 是列表/关注/时间线分页之间的请求间隔，避免连续高频请求触发
// 短时限流/WAF。
const PaginationPageDelay = 250 * time.Millisecond

// UserMediaNeedsPrimaryClient 报告该用户的时间线是否必须由主账号视角读取。
// 受保护且已关注的用户，其媒体时间线只有关注者账号可见。
func UserMediaNeedsPrimaryClient(user User) bool {
	return user.Protected && user.Following
}

func GetUserTimelineWithStats(ctx context.Context, requester Requester, user User, options parser.ParseOptions) ([]parser.TweetData, MediaFetchStats, error) {
	if !user.Visible() {
		return nil, MediaFetchStats{}, nil
	}
	tweets := []parser.TweetData{}
	stats, err := WalkUserMediaPages(ctx, requester, user, UserMediaTimelineOptions{
		StopID: options.StopAtTweetID,
		Parse:  options,
	}, func(page UserMediaTimelinePage) error {
		tweets = append(tweets, page.Tweets...)
		return nil
	})
	return tweets, stats, err
}

const mediaTimelineCursorPrefix = "media:v2:"

type mediaTimelineStreamState struct {
	Cursor string `json:"cursor,omitempty"`
	Done   bool   `json:"done,omitempty"`
}

type mediaTimelineCursorState struct {
	Version int                      `json:"version"`
	Photo   mediaTimelineStreamState `json:"photo"`
	Video   mediaTimelineStreamState `json:"video"`
}

func encodeMediaTimelineCursor(photo, video mediaTimelineStreamState) string {
	raw, err := json.Marshal(mediaTimelineCursorState{Version: 2, Photo: photo, Video: video})
	if err != nil {
		return ""
	}
	return mediaTimelineCursorPrefix + string(raw)
}

func decodeMediaTimelineCursor(cursor string) (mediaTimelineCursorState, error) {
	if cursor == "" {
		return mediaTimelineCursorState{Version: 2}, nil
	}
	if !strings.HasPrefix(cursor, mediaTimelineCursorPrefix) {
		// 兼容旧版单时间线游标：视为图片流游标（旧游标在新接口上通常会被服务端判为
		// 失效，由上层清空后从第一页重扫；已下载媒体由去重跳过）。
		return mediaTimelineCursorState{
			Version: 2,
			Photo:   mediaTimelineStreamState{Cursor: cursor},
		}, nil
	}
	var state mediaTimelineCursorState
	if err := json.Unmarshal([]byte(strings.TrimPrefix(cursor, mediaTimelineCursorPrefix)), &state); err != nil || state.Version != 2 {
		return mediaTimelineCursorState{}, fmt.Errorf("%w: 无法解析媒体时间线游标", ErrInvalidTimelineCursor)
	}
	return state, nil
}

type mediaTimelineStreamDefinition struct {
	name             string
	path             string
	instructionsPath string
	values           func(screenName, cursor string) url.Values
}

var mediaTimelineStreamDefinitions = [...]mediaTimelineStreamDefinition{
	{
		name:             "photo",
		path:             UserPhotoTimelinePath,
		instructionsPath: "data.user_result_by_screen_name.result.profile_user_photo_timeline.timeline.instructions",
		values:           UserPhotoTimelineValues,
	},
	{
		name:             "video",
		path:             UserVideoTimelinePath,
		instructionsPath: "data.user_result_by_screen_name.result.profile_user_video_timeline.timeline.instructions",
		values:           UserVideoTimelineValues,
	},
}

type mediaTimelineStream struct {
	def              mediaTimelineStreamDefinition
	cursor           string
	done             bool
	seenCursors      map[string]struct{}
	seenIDs          map[string]struct{}
	pagesProcessed   int
	emptyPages       int
	unavailablePages int
	parseCandidates  int
	failedParse      int
	parsedTweets     int
	skippedIDs       []string
	reachedStop      bool
}

func newMediaTimelineStream(def mediaTimelineStreamDefinition, state mediaTimelineStreamState) *mediaTimelineStream {
	stream := &mediaTimelineStream{
		def:         def,
		cursor:      state.Cursor,
		done:        state.Done,
		seenCursors: map[string]struct{}{},
		seenIDs:     map[string]struct{}{},
	}
	if stream.cursor != "" {
		stream.seenCursors[stream.cursor] = struct{}{}
	}
	return stream
}

func (s *mediaTimelineStream) state() mediaTimelineStreamState {
	return mediaTimelineStreamState{Cursor: s.cursor, Done: s.done}
}

// parseMediaTimelinePage 解析新 x-web 个人页图片/视频时间线的一页。响应结构与全文
// 时间线一致，只是字段名分别为 profile_user_photo_timeline / profile_user_video_timeline。
func parseMediaTimelinePage(payload []byte, stream mediaTimelineStreamDefinition) ([]timelineItem, string, error) {
	root := gjson.ParseBytes(payload)
	path := stream.instructionsPath
	if instructions := root.Get(path); instructions.Exists() {
		return timelineItemsFromInstructions(instructions, path)
	}
	for _, resultPath := range []string{"data.user_result_by_screen_name.result", "data.user.result"} {
		if result := root.Get(resultPath); result.Get("__typename").String() == "UserUnavailable" {
			return nil, "", unavailableUserError(result)
		}
	}
	return nil, "", fmt.Errorf("无法解析 timeline instructions（%s）", path)
}

// WalkUserMediaPages 逐页抓取用户媒体时间线，并在每页解析/早停判断完成后调用 save。
// 新 x-web 个人页把媒体拆成图片（UserPhotoTimeline）与视频（UserVideoTimeline）两条
// 独立时间线：这里按页交替抓取，每成功解析一页就保存包含两条时间线进度的合并游标，
// 保证新游标可以分别续跑两条时间线；图片/视频共用的推文按 tweet ID 去重，增量早停
// （StopID）对两条时间线分别生效，只有两条都结束才算整轮完成。
//
// 早停、置顶、空页、cursor 不前进等语义与旧实现完全一致，便于既有测试与行为保持。
func WalkUserMediaPages(ctx context.Context, requester Requester, user User, options UserMediaTimelineOptions, save func(UserMediaTimelinePage) error) (MediaFetchStats, error) {
	stats := MediaFetchStats{}
	if !user.Visible() {
		return stats, nil
	}
	cursorState, err := decodeMediaTimelineCursor(options.Cursor)
	if err != nil {
		return stats, err
	}
	photo := newMediaTimelineStream(mediaTimelineStreamDefinitions[0], cursorState.Photo)
	video := newMediaTimelineStream(mediaTimelineStreamDefinitions[1], cursorState.Video)
	streams := [...]*mediaTimelineStream{photo, video}
	if photo.done && video.done {
		return stats, nil
	}
	seenTweetIDs := map[string]struct{}{}
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		madeProgress := false
		for _, stream := range streams {
			if stream.done {
				continue
			}
			if stats.Requests >= 1000 {
				return stats, errors.New("媒体时间线超过安全页数上限，保留进度以供继续")
			}
			if stats.Requests > 0 {
				// 翻页间微小间隔，防止连续高频请求触发 X 接口短时限流与 WAF
				select {
				case <-ctx.Done():
					return stats, ctx.Err()
				case <-time.After(PaginationPageDelay):
				}
			}
			values := stream.def.values(user.ScreenName, stream.cursor)
			requestStarted := time.Now()
			payload, err := requester.GraphQL(ctx, stream.def.path, values)
			stats.Requests++
			stats.APITime += time.Since(requestStarted)
			if err != nil {
				// 恢复用的游标可能已过期（用户删推/服务端分页令牌轮换）。显式分类后由上层
				// 清空游标、退回第 0 页重翻；已下载媒体会被去重跳过。
				if stream.cursor != "" && isInvalidCursorError(err) {
					return stats, fmt.Errorf("%w: %v", ErrInvalidTimelineCursor, err)
				}
				return stats, err
			}
			items, next, err := parseMediaTimelinePage(payload, stream.def)
			if err != nil {
				return stats, err
			}
			stats.Pages++
			lastTweetID := ""
			pageTweets := []parser.TweetData{}
			nonPinnedItems := 0
			pageProgressed := false
			unavailable := 0
			for _, item := range items {
				if item.pinned && stream.cursor != "" {
					continue
				}
				result := item.content.Get("tweet_results.result")
				if !result.Exists() {
					continue
				}
				if !item.pinned {
					nonPinnedItems++
				}
				// 先判断早停（在 media/parse 跳过之前）：直接从 rest_id 取 ID，使无媒体或解析
				// 失败的停止推文仍能触发早停，避免切换 IncludeNestedTweetMedia 或停止推文被删
				// 时全量重翻页、空耗 X API 配额。
				id := TweetResultID(result)
				seenInStream := false
				if id != "" {
					if !item.pinned {
						_, seenInStream = stream.seenIDs[id]
						lastTweetID = id
					}
					stats.LastSeenTweetID = MaxTweetID(stats.LastSeenTweetID, id)
					if item.pinned && options.StopID != "" && !TweetIDNewerThan(id, options.StopID) {
						continue
					}
					if _, ok := seenTweetIDs[id]; ok {
						if !item.pinned && !seenInStream {
							stream.seenIDs[id] = struct{}{}
							pageProgressed = true
						}
						// 翻页边界/置顶/图片与视频时间线重复返回同一条推文：只保留一份。
						continue
					}
					seenTweetIDs[id] = struct{}{}
					if !item.pinned && !seenInStream {
						stream.seenIDs[id] = struct{}{}
					}
				}
				if options.StopID != "" && !stream.reachedStop && !item.pinned && ShouldStopAt(id, options.StopID, stream.pagesProcessed) {
					// 不能立即 return：page 0 的精确命中可能落在置顶推文上——上次归档时它恰为
					// 最新推文（newestTweetID 游标就是它），而其后仍排着本次新增的推文。继续
					// 扫完本页，只保留数值更新的项，再根据页尾判断是否继续翻页。
					stream.reachedStop = true
				}
				if stream.reachedStop {
					// 已到上次归档位置：数值不新于 stopID 的推文均已归档（含 stopID 本身），跳过；
					// 仅保留比 stopID 新的（置顶命中场景）。
					if !TweetIDNewerThan(id, options.StopID) {
						continue
					}
				}
				archived := options.StopID != "" && id != "" && !TweetIDNewerThan(id, options.StopID)
				tweet, err := parser.TweetFromGraphQLResultWithOptions("", user.ScreenName, "", result, options.Parse)
				if errors.Is(err, parser.ErrTweetUnavailable) {
					if !item.pinned {
						unavailable++
					}
					continue
				}
				if err != nil {
					if !item.pinned && !seenInStream {
						pageProgressed = true
					}
					if archived {
						continue
					}
					stream.parseCandidates++
					// 单条推文解析失败只跳过并计数：不再让整个用户的时间线归档失败
					// （否则一条无法解析的推文会让增量游标永远无法推进）。
					stats.SkippedTweets++
					stream.failedParse++
					stream.skippedIDs = append(stream.skippedIDs, id)
					stats.SkippedTweetIDs = append(stats.SkippedTweetIDs, id)
					log.Printf("xclient: 跳过无法解析的推文 %s (user=%s): %v", id, user.ID, err)
					continue
				}
				if !archived && options.StopID != "" && tweet.ID != "" && !TweetIDNewerThan(tweet.ID, options.StopID) {
					archived = true
				}
				if !archived {
					stream.parseCandidates++
				}
				if len(tweet.Media) == 0 {
					// 转推外层仍可解析，但原推可能只剩 ID。不要把普通无媒体推文计入。
					if options.Parse.IncludeNestedTweets && tweet.RetweetedTweetID != "" && len(tweet.Related) == 0 {
						if !item.pinned {
							unavailable++
						}
						continue
					}
					if !item.pinned {
						if id != "" {
							if !seenInStream {
								pageProgressed = true
							}
						} else if tweet.ID != "" {
							if _, ok := stream.seenIDs[tweet.ID]; !ok {
								stream.seenIDs[tweet.ID] = struct{}{}
								pageProgressed = true
							}
						}
					}
					continue
				}
				if !item.pinned {
					if id != "" {
						if !seenInStream {
							pageProgressed = true
						}
					} else if tweet.ID != "" {
						if _, ok := stream.seenIDs[tweet.ID]; !ok {
							stream.seenIDs[tweet.ID] = struct{}{}
							pageProgressed = true
						}
					}
				}
				pageTweets = append(pageTweets, tweet)
			}
			if stream.pagesProcessed == 0 && options.StopID != "" {
				if stream.reachedStop && lastTweetID != "" && TweetIDNewerThan(lastTweetID, options.StopID) {
					stream.reachedStop = false
				} else if !stream.reachedStop && lastTweetID != "" && !TweetIDNewerThan(lastTweetID, options.StopID) {
					// StopID 推文已被删除导致首页未精确命中，但页尾非置顶推文已不新于 StopID：
					// 直接在首页早停并滤掉不新于 StopID 的已归档推文，避免多余翻页。
					stream.reachedStop = true
					filtered := pageTweets[:0]
					for _, tw := range pageTweets {
						if TweetIDNewerThan(tw.ID, options.StopID) {
							filtered = append(filtered, tw)
						}
					}
					pageTweets = filtered
				}
			}
			allUnavailable := nonPinnedItems > 0 && unavailable > 0 && unavailable == nonPinnedItems
			if !allUnavailable {
				if !pageProgressed {
					if next != "" {
						stream.emptyPages++
						if stream.emptyPages >= MaxConsecutiveEmptyPages {
							log.Printf("xclient: 时间线连续 %d 页无有效推进但 cursor 仍在前进，停止翻页 (user=%s, stream=%s)", stream.emptyPages, user.ID, stream.def.name)
							next = ""
						}
					}
				} else {
					stream.emptyPages = 0
				}
			} else {
				stream.emptyPages = 0
			}
			complete := stream.reachedStop || next == ""
			if !complete {
				if next == stream.cursor {
					// 服务端没有推进 cursor：立即结束，避免死循环。
					complete = true
				} else if _, seen := stream.seenCursors[next]; seen {
					// 回退到已见过的游标：同样结束，避免循环。
					complete = true
				}
			}
			for _, tw := range pageTweets {
				if options.StopID == "" || TweetIDNewerThan(tw.ID, options.StopID) {
					stream.parsedTweets++
				}
			}
			if complete {
				// 安全检查：timeline 返回了推文条目但全部被解析失败跳过。这通常意味着 X 改了
				// 推文结构或 legacy 字段缺失，而非"该用户没有媒体推文"。若当成正常空结果返回，
				// 上层会推进增量游标，导致这些推文的媒体被永久跳过。
				// 必须在 save(batch) 之前执行，防止把 Complete: true 持久化后才报错。
				if stream.parsedTweets == 0 && stream.failedParse > 0 && stream.failedParse == stream.parseCandidates {
					return stats, fmt.Errorf("时间线返回了 %d 条推文但全部解析失败（user=%s，跳过的推文: %s）",
						stream.failedParse, user.ID, strings.Join(stream.skippedIDs, ", "))
				}
			}
			stream.pagesProcessed++
			stream.cursor = next
			stream.done = complete
			if !complete {
				stream.seenCursors[next] = struct{}{}
			}
			allDone := photo.done && video.done
			batch := UserMediaTimelinePage{
				Tweets:   pageTweets,
				Cursor:   encodeMediaTimelineCursor(photo.state(), video.state()),
				Complete: allDone,
			}
			if err := save(batch); err != nil {
				return stats, err
			}
			if allDone {
				return stats, nil
			}
			// 全是失效条目的页面仍有 items，无法触发空页保护。保留刚保存的下一页游标，
			// 暂停该用户，本轮继续归档其他人，避免把尚未读取的旧媒体标记为已同步。
			if allUnavailable {
				stream.unavailablePages++
				if stream.unavailablePages >= MaxConsecutiveEmptyPages {
					return stats, fmt.Errorf("媒体时间线连续 %d 页只有不可用推文或缺失原文的转推，保留游标稍后继续", stream.unavailablePages)
				}
			} else {
				stream.unavailablePages = 0
			}
			madeProgress = true
		}
		if !madeProgress {
			return stats, nil
		}
	}
}

// WalkUserTweets 逐页抓取全文时间线。全文有独立的 operation 和持久化页边界，
// 不能复用 UserMedia 的水位线。
func WalkUserTweets(ctx context.Context, requester Requester, user User, options TweetTimelineOptions, save func(TweetTimelinePage) error) error {
	if !user.Visible() {
		return nil
	}
	endpoint := UserTweetsPath()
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
	parsedValid := 0
	skippedIDs := []string{}
	ceiling := headCeiling{}
	for page := 0; page < 1000; page++ {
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
		values := UserOriginalsTimelineValues(user.ScreenName, cursor)
		payload, err := requester.GraphQL(ctx, endpoint, values)
		if err != nil {
			if cursor != "" && isInvalidCursorError(err) {
				return fmt.Errorf("%w: %v", ErrInvalidTimelineCursor, err)
			}
			return err
		}
		items, next, err := FullTimelineItems(payload)
		if err != nil {
			return err
		}
		batch := TweetTimelinePage{Tweets: []parser.TweetData{}, HeadID: head}
		reached := false
		lastOwnerID := ""
		unavailableCount := 0
		nonPinnedItems := 0
		nonPinnedParsedValid := 0
		pageProgressed := false
		for _, result := range items {
			if result.Pinned && cursor != "" {
				continue
			}
			if !result.Pinned {
				nonPinnedItems++
			}
			rawID := TweetResultID(result.Result)
			archived := options.StopID != "" && rawID != "" && !TweetIDNewerThan(rawID, options.StopID)
			tweet, err := parser.TweetFromGraphQLResultWithOptions("", user.ScreenName, "", result.Result, options.Parse)
			if errors.Is(err, parser.ErrTweetUnavailable) {
				if !result.Pinned {
					unavailableCount++
				}
				continue
			}
			if err != nil {
				if !result.Pinned && (rawID == "" || !seenTimelineIDs[rawID]) {
					if rawID != "" {
						seenTimelineIDs[rawID] = true
					}
					pageProgressed = true
				}
				if archived {
					continue
				}
				parseCandidates++
				failedParseCount++
				skippedIDs = append(skippedIDs, rawID)
				log.Printf("xapi: 全文时间线跳过无法解析的推文 %s (user=%s): %v", rawID, user.ID, err)
				ceiling.parseFailed(rawID, options.StopID)
				continue
			}
			if tweet.ID == "" {
				continue
			}
			if tweet.Author.ID == "" {
				if !result.Pinned && !seenTimelineIDs[tweet.ID] {
					seenTimelineIDs[tweet.ID] = true
					pageProgressed = true
				}
				if options.StopID != "" && !TweetIDNewerThan(tweet.ID, options.StopID) {
					continue
				}
				parseCandidates++
				failedParseCount++
				skippedIDs = append(skippedIDs, tweet.ID)
				log.Printf("xapi: 全文时间线跳过缺少作者 ID 的推文 %s (user=%s)", tweet.ID, user.ID)
				ceiling.parseFailed(tweet.ID, options.StopID)
				continue
			}
			if tweet.Author.ID != user.ID {
				if !result.Pinned && !seenTimelineIDs[tweet.ID] {
					seenTimelineIDs[tweet.ID] = true
					pageProgressed = true
				}
				if options.StopID == "" || TweetIDNewerThan(tweet.ID, options.StopID) {
					parseCandidates++
					parsedValid++
					if !result.Pinned {
						nonPinnedParsedValid++
					}
				}
				continue
			}
			if !result.Pinned {
				lastOwnerID = tweet.ID
				head = MaxTweetID(head, tweet.ID)
			}
			if options.StopID != "" && !TweetIDNewerThan(tweet.ID, options.StopID) {
				if !result.Pinned {
					reached = true
				}
				continue
			}
			parseCandidates++
			parsedValid++
			if !result.Pinned {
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
		// A pinned older post cannot terminate a page that still contains newer posts.
		if page == 0 && reached && lastOwnerID != "" && TweetIDNewerThan(lastOwnerID, options.StopID) {
			reached = false
		}
		batch.HeadID = ceiling.cap(head)
		batch.Cursor = next
		allUnavailable := nonPinnedItems > 0 && unavailableCount > 0 && (unavailableCount == nonPinnedItems || nonPinnedParsedValid == 0)
		if !pageProgressed && !allUnavailable {
			consecutiveEmpty++
		} else {
			consecutiveEmpty = 0
		}
		batch.Complete = reached || next == "" || consecutiveEmpty >= MaxConsecutiveEmptyPages
		if !batch.Complete && (next == cursor || seenCursors[next]) {
			// 服务端走到时间线末尾时会返回"0 条目 + 原样 Bottom cursor"（没有空 next，
			// 也没有 TimelineTerminateTimeline）。把它当成失败会让每个全量归档都卡在
			// 最后一个用户上，游标永远无法推进。与媒体时间线、成员列表一致：游标不再
			// 前进即视为已到末尾，本页作为最后一页正常提交。
			batch.Complete = true
		}
		if batch.Complete && parsedValid == 0 && failedParseCount > 0 && failedParseCount == parseCandidates {
			return fmt.Errorf("全文时间线返回了 %d 条推文但全部解析失败，保留上页进度（user=%s，跳过的推文: %s）",
				failedParseCount, user.ID, strings.Join(skippedIDs, ", "))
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
				return fmt.Errorf("全文时间线连续 %d 页只有不可用推文，保留游标稍后继续", unavailablePages)
			}
		} else {
			unavailablePages = 0
		}
		seenCursors[next] = true
		cursor = next
	}
	return errors.New("全文时间线超过安全页数上限，保留进度以供继续补抓")
}

type FullTimelineTweet struct {
	Result gjson.Result
	Pinned bool
}

func isUnavailableTweetResult(root gjson.Result, paths ...string) bool {
	for _, path := range paths {
		result := root.Get(path)
		if !result.Exists() {
			continue
		}
		for _, identity := range []string{"rest_id", "id"} {
			if value := result.Get(identity); value.Exists() && strings.TrimSpace(value.String()) != "" {
				return true
			}
		}
	}
	return false
}

func isTimelineTweetModuleItem(item gjson.Result) bool {
	for _, path := range timelineModuleItemContentPaths {
		if contentKind(item.Get(path)) == "TimelineTweet" {
			return true
		}
	}
	return false
}

// fullTimelineStandardPaths 是使用标准 entries/content 包裹结构的时间线路径，
// 可交给通用 timelineItemsFromInstructions 解析；其余路径（profile_with_replies、
// 新 x-web profile_user_*）的 entry.content 直接带 itemContent，沿用下面的嵌套解析
// 逻辑以保留不可用占位条目的特殊处理。
var fullTimelineStandardPaths = map[string]bool{
	"data.user.result.timeline_v2.timeline.instructions":                true,
	"data.user.result.timeline.timeline.instructions":                   true,
	"data.user_result_by_rest_id.result.timeline.timeline.instructions": true,
}

var fullTimelineInstructionPaths = []string{
	"data.user_result_by_screen_name.result.profile_with_replies_timeline_v2.timeline.instructions",
	"data.user_result_by_screen_name.result.profile_user_originals_timeline.timeline.instructions",
	"data.user_result_by_screen_name.result.profile_user_replies_timeline.timeline.instructions",
	"data.user_result_by_screen_name.result.profile_user_video_timeline.timeline.instructions",
	"data.user_result_by_screen_name.result.profile_user_photo_timeline.timeline.instructions",
	"data.user_result_by_screen_name.result.profile_user_reposts_timeline.timeline.instructions",
	"data.user_result_by_screen_name.result.profile_highlights_timeline.timeline.instructions",
	"data.user_result_by_rest_id.result.profile_user_originals_timeline.timeline.instructions",
	"data.user_result_by_rest_id.result.profile_user_replies_timeline.timeline.instructions",
	"data.user_result_by_rest_id.result.profile_user_video_timeline.timeline.instructions",
	"data.user_result_by_rest_id.result.profile_user_photo_timeline.timeline.instructions",
	"data.user_result_by_rest_id.result.profile_user_reposts_timeline.timeline.instructions",
	"data.user_result_by_rest_id.result.profile_highlights_timeline.timeline.instructions",
	"data.user_result_by_screen_name.result.timeline.timeline.instructions",
	"data.user_result_by_screen_name.result.timeline_v2.timeline.instructions",
	"data.user.result.timeline_v2.timeline.instructions",
	"data.user.result.timeline.timeline.instructions",
	"data.user_result_by_rest_id.result.timeline.timeline.instructions",
}

func FullTimelineItems(payload []byte) ([]FullTimelineTweet, string, error) {
	root := gjson.ParseBytes(payload)
	for _, path := range fullTimelineInstructionPaths {
		instructions := root.Get(path)
		if !instructions.IsArray() {
			continue
		}
		if fullTimelineStandardPaths[path] {
			items, next, err := timelineItemsFromInstructions(instructions, path)
			if err != nil {
				return nil, "", err
			}
			results := make([]FullTimelineTweet, 0, len(items))
			for _, item := range items {
				if r := item.content.Get("tweet_results.result"); r.Exists() {
					results = append(results, FullTimelineTweet{Result: r, Pinned: item.pinned})
				}
			}
			return results, next, nil
		}
		results := []FullTimelineTweet{}
		next := ""
		recognized := len(instructions.Array()) == 0
		for _, instruction := range instructions.Array() {
			kind := instructionKind(instruction)
			switch kind {
			case "TimelineAddEntries", "TimelineReplaceEntry", "TimelinePinEntry":
				recognized = true
			case "TimelineAddToModule":
				recognized = true
				for _, field := range []string{"module_items", "moduleItems"} {
					for _, item := range instruction.Get(field).Array() {
						result, found := timelineModuleItemResult(item)
						if !found {
							for _, path := range []string{"content.tweet_results.result"} {
								if candidate := item.Get(path); candidate.Exists() {
									result, found = candidate, true
									break
								}
							}
						}
						if found && result.Exists() {
							results = append(results, FullTimelineTweet{Result: result})
						} else if isTimelineTweetModuleItem(item) {
							if isUnavailableTweetResult(item, "item.item.itemContent.tweet_results", "item.item.content.tweet_results", "item.itemContent.tweet_results", "item.content.tweet_results", "content.tweet_results") {
								continue
							}
							log.Printf("xapi: 跳过缺少推文内容的全文模块项")
						}
					}
				}
				continue
			case "TimelineTerminateTimeline", "TimelineClearCache",
				"TimelineShowAlert", "TimelineClearEntriesUnreadState",
				"TimelineMarkEntriesUnreadGreaterThanSortIndex", "TimelineRemoveEntries", "TimelineShowCover":
				recognized = true
				continue
			default:
				log.Printf("xapi: 忽略未知全文 instruction 类型: %s", kind)
				continue
			}
			entries := instruction.Get("entries").Array()
			if entry := instruction.Get("entry"); entry.Exists() {
				entries = append(entries, entry)
			}
			for _, entry := range entries {
				content := entry.Get("content")
				entryKind := contentKind(content)
				switch entryKind {
				case "TimelineTimelineCursor":
					cursorType := FirstString(content.Get("cursorType"), content.Get("cursor_type"))
					if strings.EqualFold(cursorType, "bottom") {
						next = content.Get("value").String()
					}
				case "TimelineTimelineItem":
					found := false
					for _, field := range []string{"content", "itemContent"} {
						if result := content.Get(field).Get("tweet_results.result"); result.Exists() {
							results = append(results, FullTimelineTweet{Result: result, Pinned: kind == "TimelinePinEntry"})
							found = true
							break
						}
					}
					if found {
						continue
					}
					missingTweet := false
					for _, field := range []string{"content", "itemContent"} {
						tweetContent := content.Get(field)
						if !tweetContent.Exists() || contentKind(tweetContent) != "TimelineTweet" {
							continue
						}
						if isUnavailableTweetResult(tweetContent, "tweet_results") {
							missingTweet = false
							break
						}
						missingTweet = true
					}
					if missingTweet {
						log.Printf("xapi: 跳过缺少推文内容的全文条目")
					}
				case "TimelineTimelineModule":
					for _, item := range content.Get("items").Array() {
						if r, ok := timelineModuleItemResult(item); ok {
							results = append(results, FullTimelineTweet{Result: r})
							continue
						}
						if isTimelineTweetModuleItem(item) {
							if isUnavailableTweetResult(item, "item.item.itemContent.tweet_results", "item.item.content.tweet_results", "item.itemContent.tweet_results", "item.content.tweet_results") {
								continue
							}
							log.Printf("xapi: 跳过缺少推文内容的全文模块项")
						}
					}
				default:
					log.Printf("xapi: 忽略未知全文 entry 类型: %s", entryKind)
				}
			}
		}
		if !recognized {
			return nil, "", errors.New("无法识别全文时间线结构")
		}
		return results, next, nil
	}
	for _, path := range []string{"data.user_result_by_screen_name.result", "data.user.result"} {
		if result := root.Get(path); result.Get("__typename").String() == "UserUnavailable" {
			return nil, "", unavailableUserError(result)
		}
	}
	return nil, "", errors.New("全文接口没有返回 timeline；请检查 X Cookie 权限或更新接口，未推进归档进度")
}

// GetListMembers 拉取列表全部成员。调用方需保证所有分页使用同一个账号视角
// （私有列表只有成员可见），这里只负责分页与去重。
func GetListMembers(ctx context.Context, requester Requester, list List) ([]User, error) {
	cursor := ""
	seenCursor := map[string]struct{}{}
	seenUserIDs := map[string]struct{}{}
	users := []User{}
	emptyPages := 0
	for page := 0; page < 1000; page++ {
		if page > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(PaginationPageDelay):
			}
		}
		payload, err := requester.GraphQL(ctx, ListMembersPath, ListMembersValues(list.ID, cursor))
		if err != nil {
			return nil, err
		}
		items, next, err := TimelineItems(payload, "data.list.members_timeline.timeline.instructions")
		if err != nil {
			return nil, err
		}
		added := 0
		for _, item := range items {
			user, err := ParseUser(item.Get("user_results"))
			if err != nil || user.ID == "" {
				continue
			}
			if _, ok := seenUserIDs[user.ID]; ok {
				continue
			}
			seenUserIDs[user.ID] = struct{}{}
			users = append(users, user)
			added++
		}
		if added == 0 {
			if next == "" {
				break
			}
			emptyPages++
			if emptyPages >= MaxConsecutiveEmptyPages {
				log.Printf("xclient: 列表成员连续 %d 页无新增用户但 cursor 仍在前进，停止翻页 (list=%s)", emptyPages, list.ID)
				break
			}
		} else {
			emptyPages = 0
		}
		if next == "" {
			break
		}
		if next == cursor {
			break
		}
		if _, ok := seenCursor[next]; ok {
			break
		}
		seenCursor[next] = struct{}{}
		cursor = next
	}
	return users, nil
}

// GetFollowing 拉取关注列表。调用方需保证受保护用户由主账号视角读取。
func GetFollowing(ctx context.Context, requester Requester, user User) ([]User, error) {
	cursor := ""
	seenCursor := map[string]struct{}{}
	seenUserIDs := map[string]struct{}{}
	users := []User{}
	emptyPages := 0
	for page := 0; page < 1000; page++ {
		if page > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(PaginationPageDelay):
			}
		}
		payload, err := requester.GraphQL(ctx, FollowingPath, FollowingValues(user.ID, cursor))
		if err != nil {
			return nil, err
		}
		items, next, err := TimelineItems(payload, "data.user.result.timeline.timeline.instructions")
		if err != nil {
			return nil, err
		}
		added := 0
		for _, item := range items {
			parsed, err := ParseUser(item.Get("user_results"))
			if err != nil || parsed.ID == "" {
				continue
			}
			if _, ok := seenUserIDs[parsed.ID]; ok {
				continue
			}
			seenUserIDs[parsed.ID] = struct{}{}
			users = append(users, parsed)
			added++
		}
		if added == 0 {
			if next == "" {
				break
			}
			emptyPages++
			if emptyPages >= MaxConsecutiveEmptyPages {
				log.Printf("xclient: 关注列表连续 %d 页无新增用户但 cursor 仍在前进，停止翻页 (user=%s)", emptyPages, user.ID)
				break
			}
		} else {
			emptyPages = 0
		}
		if next == "" {
			break
		}
		if next == cursor {
			break
		}
		if _, ok := seenCursor[next]; ok {
			break
		}
		seenCursor[next] = struct{}{}
		cursor = next
	}
	return users, nil
}

// FetchUserPage 抓取成员/关注分页的一页。调用方负责选定账号并补上 ViewerKey。
func FetchUserPage(ctx context.Context, requester Requester, path, instructions string, variables map[string]any, cursor string) (UserPage, error) {
	vars := make(map[string]any, len(variables)+1)
	for k, v := range variables {
		vars[k] = v
	}
	vars["cursor"] = cursor
	values := url.Values{"variables": {EncodeVariables(vars)}, "features": {TimelineFeatures}}
	payload, err := requester.GraphQL(ctx, path, values)
	if err != nil {
		if cursor != "" && isInvalidCursorError(err) {
			return UserPage{}, fmt.Errorf("%w: %v", ErrInvalidTimelineCursor, err)
		}
		return UserPage{}, err
	}
	items, next, err := TimelineItems(payload, instructions)
	if err != nil {
		return UserPage{}, err
	}
	page := UserPage{Cursor: next}
	for _, item := range items {
		user, err := ParseUser(item.Get("user_results"))
		if err == nil && user.ID != "" {
			page.Users = append(page.Users, user)
		}
	}
	return page, nil
}

func isInvalidCursorError(err error) bool {
	if IsRateLimitError(err) || IsPermanentClientError(err) || IsWAFChallengeError(err) || IsTransientError(err) {
		return false
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest {
		return mentionsInvalidCursor(httpErr.Payload)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return mentionsInvalidCursor(apiErr.Raw)
	}
	return false
}

// mentionsInvalidCursor 只在错误明确指向分页游标时返回 true。"Invalid variables: count"
// 这类普通参数错误不能当成游标失效，否则上层会清空持久化游标、从头重扫。
// JSON 载荷只看 errors[].message，避免 data 里的 cursor 字段造成误判。
func mentionsInvalidCursor(payload string) bool {
	if errs := gjson.Get(payload, "errors"); gjson.Valid(payload) && errs.IsArray() {
		for _, entry := range errs.Array() {
			if strings.Contains(strings.ToLower(entry.Get("message").String()), "cursor") {
				return true
			}
		}
		return false
	}
	return strings.Contains(strings.ToLower(payload), "cursor")
}

// headCeiling 记录本轮时间线里解析失败的推文，把可提交的 HeadID 压到失败推文之下。
// 上层在完成时用 HeadID 推进增量边界（LastID）；若越过失败推文，下一轮早停后它会被
// 永久漏掉。压低边界后下一轮会重新覆盖失败区间，已归档的推文由下游去重。
type headCeiling struct {
	set   bool
	value string
}

// parseFailed 登记一条解析失败的推文。不新于 stopID 的推文已在上次边界内，不影响边界；
// 拿不到 ID 时无法定位失败区间，边界最多停在本轮 stopID（为空表示不推进）。
func (c *headCeiling) parseFailed(id, stopID string) {
	limit := stopID
	if value, err := strconv.ParseUint(id, 10, 64); err == nil {
		if stopID != "" && !TweetIDNewerThan(id, stopID) {
			return
		}
		limit = ""
		if value > 0 {
			limit = strconv.FormatUint(value-1, 10)
		}
	}
	switch {
	case !c.set:
		c.set, c.value = true, limit
	case c.value == "":
		// 已经是最严格的"不推进"，后续失败不能放宽。
	case limit == "" || TweetIDNewerThan(c.value, limit):
		c.value = limit
	}
}

func (c headCeiling) cap(head string) string {
	if !c.set || head == "" {
		return head
	}
	if c.value == "" {
		return ""
	}
	if TweetIDNewerThan(head, c.value) {
		return c.value
	}
	return head
}
