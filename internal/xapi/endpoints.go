package xapi

import (
	"encoding/json"
	"net/url"
	"os"
	"strings"
)

const (
	// Host 是 X 的站点根地址。GraphQL 路径都相对于它构造。
	Host = "https://x.com"
	// UserAgent 是请求 X 时使用的浏览器 UA。
	UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36"
)

// TimelineFeatures 是时间线类接口共用的 features 参数。
const TimelineFeatures = `{"rweb_video_screen_enabled":false,"rweb_cashtags_enabled":true,"responsive_web_jetfuel_supplementary_frame_enabled":false,"profile_label_improvements_pcf_label_in_post_enabled":true,"responsive_web_profile_redirect_enabled":true,"rweb_tipjar_consumption_enabled":false,"verified_phone_label_enabled":false,"creator_subscriptions_tweet_preview_api_enabled":true,"responsive_web_graphql_timeline_navigation_enabled":true,"premium_content_api_read_enabled":false,"communities_web_enable_tweet_community_results_fetch":true,"c9s_tweet_anatomy_moderator_badge_enabled":true,"responsive_web_grok_analyze_button_fetch_trends_enabled":false,"responsive_web_grok_analyze_post_followups_enabled":true,"rweb_cashtags_composer_attachment_enabled":true,"responsive_web_jetfuel_frame":true,"rweb_sports_post_context_enabled":true,"x_elections_post_context_enabled":true,"responsive_web_grok_share_attachment_enabled":true,"responsive_web_grok_annotations_enabled":true,"articles_preview_enabled":true,"responsive_web_edit_tweet_api_enabled":true,"rweb_conversational_replies_downvote_enabled":false,"graphql_is_translatable_rweb_tweet_is_translatable_enabled":true,"view_counts_everywhere_api_enabled":true,"longform_notetweets_consumption_enabled":true,"responsive_web_twitter_article_tweet_consumption_enabled":true,"content_disclosure_indicator_enabled":true,"content_disclosure_ai_generated_indicator_enabled":true,"responsive_web_grok_show_grok_translated_post":true,"responsive_web_grok_analysis_button_from_backend":true,"post_ctas_fetch_enabled":true,"freedom_of_speech_not_reach_fetch_enabled":true,"standardized_nudges_misinfo":true,"tweet_with_visibility_results_prefer_gql_limited_actions_policy_enabled":true,"longform_notetweets_rich_text_read_enabled":true,"longform_notetweets_inline_media_enabled":false,"responsive_web_nested_quote_preview_enabled":true,"responsive_web_grok_image_annotation_enabled":true,"responsive_web_grok_imagine_annotation_enabled":true,"responsive_web_grok_community_note_auto_translation_is_enabled":true,"responsive_web_enhance_cards_enabled":false}`

// GraphQLQueryIDs 集中管理 X GraphQL 的 queryId。X 轮换 queryId 时只需改这一处；
// 请求如果因 queryId 失效返回 404，会得到 ErrQueryIDStale（不自动猜测新 id）。
var GraphQLQueryIDs = struct {
	UserMedia              string
	UserPhotoTimeline      string
	UserVideoTimeline      string
	UserByRestId           string
	UserByScreenName       string
	ListByRestId           string
	ListMembers            string
	Following              string
	Bookmarks              string
	BookmarkFolderTimeline string
	Likes                  string
	TweetDetail            string
	SearchTimeline         string
	UserTweets             string
	UserOriginalsTimeline  string
	TweetResultByRestId    string
}{
	// 2026-12-25 从当前 X 前端部署/接口文档核对后的 queryId；2026-12-28 补充
	// 新 x-web 个人页图片/视频时间线。UserTweets 是仍被 responsive-web 记录的
	// userId 版操作；全文归档改走新 x-web 的 UserOriginalsTimeline（screenName 版，
	// 见 UserTweetsPath）。媒体归档使用 UserPhotoTimeline + UserVideoTimeline
	// （screenName 版，旧的 userId 版 UserMedia 已不再返回 timeline_v2 结构）。
	UserMedia:              "o3AFZstutfMe1EMu7T_Rqg",
	UserPhotoTimeline:      "2pYYeC3MBq5qhG_Xl6PsZw",
	UserVideoTimeline:      "lY-ZPVeACOA3-6jxhfq17w",
	UserByRestId:           "mxaYWwt52eAb6OAzYHMVzg",
	UserByScreenName:       "AMIBMjtxEEATh4z8V9GtRg",
	ListByRestId:           "T-YE5ZY0cd0UVtWu8AP04Q",
	ListMembers:            "OIEG37iplCmNuZ89h_jMeg",
	Following:              "28TzLNUpOoduwH1w8n3vlw",
	Bookmarks:              "-o3LMml9J5Q8INq3-2dxlw",
	BookmarkFolderTimeline: "IBPR7BliC4dF-i_sAv8c8A",
	Likes:                  "T3d9dQSqYsXq277yhUgNJQ",
	TweetDetail:            "lAupyVZsL-_LtGuRfwzAaQ",
	SearchTimeline:         "sWZ1gDRWJeyq091NSuyu8A",
	UserTweets:             "mN2hRhHZqFTDnh7vOo1O7A",
	UserOriginalsTimeline:  "JPHh5YxR8-2_Y5zRE0FHrQ",
	TweetResultByRestId:    "m6saLeawhcvnYmZi1Zzgmw",
}

// GraphQLPath 由 queryId + operation 构造 GraphQL 端点路径。
func GraphQLPath(queryID, operation string) string {
	return "/i/api/graphql/" + queryID + "/" + operation
}

var (
	// UserMediaPath 是旧 responsive-web UserMedia 操作路径（已失效，仅保留兼容）。
	UserMediaPath = GraphQLPath(GraphQLQueryIDs.UserMedia, "UserMedia")
	// UserPhotoTimelinePath / UserVideoTimelinePath 是新 x-web 个人页图片/视频时间线。
	UserPhotoTimelinePath = GraphQLPath(GraphQLQueryIDs.UserPhotoTimeline, "UserPhotoTimeline")
	UserVideoTimelinePath = GraphQLPath(GraphQLQueryIDs.UserVideoTimeline, "UserVideoTimeline")
	UserByRestIDPath      = GraphQLPath(GraphQLQueryIDs.UserByRestId, "UserByRestId")
	UserByScreenNamePath  = GraphQLPath(GraphQLQueryIDs.UserByScreenName, "UserByScreenName")
	ListByRestIDPath      = GraphQLPath(GraphQLQueryIDs.ListByRestId, "ListByRestId")
	ListMembersPath       = GraphQLPath(GraphQLQueryIDs.ListMembers, "ListMembers")
	FollowingPath         = GraphQLPath(GraphQLQueryIDs.Following, "Following")
	BookmarksPath         = GraphQLPath(GraphQLQueryIDs.Bookmarks, "Bookmarks")
	BookmarkFolderPath    = GraphQLPath(GraphQLQueryIDs.BookmarkFolderTimeline, "BookmarkFolderTimeline")
	LikesPath             = GraphQLPath(GraphQLQueryIDs.Likes, "Likes")
	TweetDetailPath       = GraphQLPath(GraphQLQueryIDs.TweetDetail, "TweetDetail")
	SearchTimelinePath    = GraphQLPath(GraphQLQueryIDs.SearchTimeline, "SearchTimeline")
)

// EncodeVariables 用 encoding/json 构造 GraphQL variables：%q 是 Go 字面量转义，
// 遇到非 JSON 字符（如 \x 形式）会产生非法 JSON，交给 json.Marshal 更稳妥。
func EncodeVariables(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// UserByIDValues 构造 UserByRestId 的查询参数。
func UserByIDValues(id string) url.Values {
	values := url.Values{}
	values.Set("variables", EncodeVariables(map[string]any{"userId": id, "withSafetyModeUserFields": true}))
	values.Set("features", `{"hidden_profile_likes_enabled":true,"hidden_profile_subscriptions_enabled":true,"rweb_tipjar_consumption_enabled":true,"responsive_web_graphql_exclude_directive_enabled":true,"verified_phone_label_enabled":false,"highlights_tweets_tab_ui_enabled":true,"responsive_web_twitter_article_notes_tab_enabled":true,"subscriptions_feature_can_gift_premium":false,"creator_subscriptions_tweet_preview_api_enabled":true,"responsive_web_graphql_skip_user_profile_image_extensions_enabled":false,"responsive_web_graphql_timeline_navigation_enabled":true}`)
	return values
}

// UserByScreenNameValues 构造 UserByScreenName 的查询参数。
func UserByScreenNameValues(screenName string) url.Values {
	values := url.Values{}
	values.Set("variables", EncodeVariables(map[string]any{"screen_name": screenName, "withSafetyModeUserFields": true}))
	values.Set("features", `{"hidden_profile_subscriptions_enabled":true,"rweb_tipjar_consumption_enabled":true,"responsive_web_graphql_exclude_directive_enabled":true,"verified_phone_label_enabled":false,"subscriptions_verification_info_is_identity_verified_enabled":true,"subscriptions_verification_info_verified_since_enabled":true,"highlights_tweets_tab_ui_enabled":true,"responsive_web_twitter_article_notes_tab_enabled":true,"subscriptions_feature_can_gift_premium":false,"creator_subscriptions_tweet_preview_api_enabled":true,"responsive_web_graphql_skip_user_profile_image_extensions_enabled":false,"responsive_web_graphql_timeline_navigation_enabled":true}`)
	values.Set("fieldToggles", `{"withAuxiliaryUserLabels":false}`)
	return values
}

// ListByIDValues 构造 ListByRestId 的查询参数。
func ListByIDValues(id string) url.Values {
	values := url.Values{}
	values.Set("variables", EncodeVariables(map[string]any{"listId": id}))
	values.Set("features", `{"rweb_tipjar_consumption_enabled":true,"responsive_web_graphql_exclude_directive_enabled":true,"verified_phone_label_enabled":false,"responsive_web_graphql_skip_user_profile_image_extensions_enabled":false,"responsive_web_graphql_timeline_navigation_enabled":true}`)
	return values
}

// UserMediaValues 构造旧 UserMedia 时间线一页的查询参数（已失效，仅保留兼容）。
func UserMediaValues(userID, cursor string) url.Values {
	values := url.Values{}
	values.Set("variables", EncodeVariables(map[string]any{
		"userId":                 userID,
		"count":                  100,
		"cursor":                 cursor,
		"includePromotedContent": false,
		"withClientEventToken":   false,
		"withBirdwatchNotes":     false,
		"withVoice":              true,
		"withV2Timeline":         true,
	}))
	values.Set("features", TimelineFeatures)
	values.Set("fieldToggles", `{"withArticlePlainText":false}`)
	return values
}

// ListMembersVariables 构造 ListMembers 分页的 variables map。
func ListMembersVariables(listID, cursor string) map[string]any {
	return map[string]any{
		"listId":                   listID,
		"count":                    200,
		"withSafetyModeUserFields": true,
		"cursor":                   cursor,
	}
}

// ListMembersValues 构造 ListMembers 分页的查询参数（cursor 由调用方补入）。
func ListMembersValues(listID, cursor string) url.Values {
	values := url.Values{}
	values.Set("variables", EncodeVariables(ListMembersVariables(listID, cursor)))
	values.Set("features", TimelineFeatures)
	return values
}

// FollowingVariables 构造 Following 分页的 variables map。
func FollowingVariables(userID, cursor string) map[string]any {
	return map[string]any{
		"userId":                 userID,
		"count":                  200,
		"includePromotedContent": false,
		"cursor":                 cursor,
	}
}

// FollowingValues 构造 Following 分页的查询参数（cursor 由调用方补入）。
func FollowingValues(userID, cursor string) url.Values {
	values := url.Values{}
	values.Set("variables", EncodeVariables(FollowingVariables(userID, cursor)))
	values.Set("features", TimelineFeatures)
	return values
}

const viewerLoggedInRelayKey = "__relay_internal__pv__xclientsfeaturesappviewerisloggedinrelayprovider"

var defaultTweetRelayVars = map[string]bool{
	"__relay_internal__pv__xclientsfeaturestranslationgroktranslatedpostenabledrelayprovider":  true,
	"__relay_internal__pv__replydownvoteenabledrelayprovider":                                  false,
	"__relay_internal__pv__postctafetchenabledrelayprovider":                                   true,
	"__relay_internal__pv__xclientsfeaturestweetcomponentsgrokanalyzepostrelayprovider":        true,
	"__relay_internal__pv__xclientsfeaturestranslationnoteautotranslationenabledrelayprovider": true,
	"__relay_internal__pv__liveeventpostcontextenabledrelayprovider":                           true,
	"__relay_internal__pv__sportspostcontextenabledrelayprovider":                              true,
}

// TweetVariables 返回 TweetResultByRestId 的 __relay_internal__pv__ 变量集合。
func TweetVariables(loggedIn bool) map[string]any {
	variables := make(map[string]any, len(defaultTweetRelayVars)+3)
	variables[viewerLoggedInRelayKey] = loggedIn
	for key, value := range defaultTweetRelayVars {
		variables[key] = value
	}
	return variables
}

// TweetResultPath 返回推文详情接口路径。queryId 可用环境变量
// OPEN_XDOWNLOAD_TWEET_RESULT_QUERY_ID 覆盖，无需改代码即可轮换。
func TweetResultPath() string {
	queryID := strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_TWEET_RESULT_QUERY_ID"))
	if queryID == "" {
		queryID = GraphQLQueryIDs.TweetResultByRestId
	}
	return GraphQLPath(queryID, "TweetResultByRestId")
}

// UserTweetsPath 返回全文时间线接口路径。X 已将个人页全文时间线迁移到新 x-web 的
// UserOriginalsTimeline（screenName 变量、新响应结构，限流 250/15min；旧的
// screenName 版 UserTweets 对部分账号只回空时间线壳）。queryId 可用环境变量
// OPEN_XDOWNLOAD_USER_TWEETS_QUERY_ID 覆盖。
func UserTweetsPath() string {
	queryID := strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_USER_TWEETS_QUERY_ID"))
	if queryID == "" {
		queryID = GraphQLQueryIDs.UserOriginalsTimeline
	}
	// X 已不再接受裸 /graphql/ 前缀（一律 401），必须与其他接口一样走 /i/api/graphql/。
	return GraphQLPath(queryID, "UserOriginalsTimeline")
}

// operationQueueAliases 把新的 GraphQL operation 归并到稳定的统计/限额队列名，
// 避免切换实现后每日 UserTweets 预算与前端展示失效。
var operationQueueAliases = map[string]string{
	"UserOriginalsTimeline": "UserTweets",
	// 媒体归档拆分为图片/视频两个新 operation，统一归并回 UserMedia 队列，
	// 保持账号限流锁、每日额度与前端统计口径不变。
	"UserPhotoTimeline": "UserMedia",
	"UserVideoTimeline": "UserMedia",
}

// RequestQueue 返回跨 query ID 稳定的 GraphQL operation 或 REST 请求路径。
func RequestQueue(path string) string {
	if graphql, ok := strings.CutPrefix(path, "/i/api/graphql/"); ok {
		if queryID, operation, ok := strings.Cut(graphql, "/"); ok && queryID != "" && operation != "" && !strings.Contains(operation, "/") {
			if alias, exists := operationQueueAliases[operation]; exists {
				return alias
			}
			return operation
		}
	}
	if trimmed := strings.TrimPrefix(path, "/"); trimmed != "" {
		return trimmed
	}
	return path
}

// newXWebRelayVars 是新 x-web Relay 操作（UserOriginalsTimeline 等）所需的
// __relay_internal__pv__ 特性开关。X 要求变量声明齐全，缺失会返回 422
// GRAPHQL_VALIDATION_FAILED；这些开关只影响客户端特性展示，服务端时间线数据与
// 登录鉴权不依赖它们。http 请求没传 features 参数，对应新 x-web 的调用方式。
var newXWebRelayVars = []string{
	"__relay_internal__pv__brandpartnerlabelenabledrelayprovider",
	"__relay_internal__pv__brandpartnerreviewenabledrelayprovider",
	"__relay_internal__pv__brandpartnertaggingenabledrelayprovider",
	"__relay_internal__pv__composerv2enabledrelayprovider",
	"__relay_internal__pv__replydownvoteenabledrelayprovider",
	"__relay_internal__pv__timelineuserbioautotranslationrelayprovider",
	"__relay_internal__pv__xclientsfeaturesappviewercansendmoneyrelayprovider",
	"__relay_internal__pv__xclientsfeaturesappviewerisloggedinrelayprovider",
	"__relay_internal__pv__xclientsfeaturestranslationgroktranslatedpostenabledrelayprovider",
	"__relay_internal__pv__xclientsfeaturestranslationnoteautotranslationenabledrelayprovider",
	"__relay_internal__pv__xclientsfeaturestweetcomponentsgrokanalyzepostrelayprovider",
	"__relay_internal__pv__xclientsfeaturestweetcomponentsmediavideochaptersfetchenabledrelayprovider",
	"__relay_internal__pv__xclientsfeaturestweetcomponentspostctapostctafetchenabledrelayprovider",
	"__relay_internal__pv__xclientsfeaturestweetcomponentssupplementaryframeenabledrelayprovider",
	"__relay_internal__pv__xclientsfeaturestweetliveeventpostcontextliveeventpostcontextenabledrelayprovider",
	"__relay_internal__pv__xclientsfeaturestweetsportspostcontextenabledrelayprovider",
}

// newXWebTimelineValues 构造新 x-web 个人页时间线（全文/图片/视频）一页的查询参数。
// 新接口不传 features，使用 screenName + Relay 开关；cursor 为空时显式传 null
// （X 要求声明的变量必须出现，null 表示从首页开始）。
func newXWebTimelineValues(screenName, cursor string, includeSortByMostLiked bool) url.Values {
	variables := make(map[string]any, len(newXWebRelayVars)+4)
	variables["screenName"] = screenName
	variables["count"] = 100
	if cursor == "" {
		variables["cursor"] = nil
	} else {
		variables["cursor"] = cursor
	}
	if includeSortByMostLiked {
		variables["sortByMostLiked"] = false
	}
	for _, key := range newXWebRelayVars {
		variables[key] = false
	}
	return url.Values{"variables": {EncodeVariables(variables)}}
}

// UserOriginalsTimelineValues 构造新 x-web 个人页全文时间线（UserOriginalsTimeline）
// 一页的查询参数。
func UserOriginalsTimelineValues(screenName, cursor string) url.Values {
	return newXWebTimelineValues(screenName, cursor, true)
}

// UserPhotoTimelineValues 构造新 x-web 个人页图片时间线（UserPhotoTimeline）一页的查询参数。
func UserPhotoTimelineValues(screenName, cursor string) url.Values {
	return newXWebTimelineValues(screenName, cursor, false)
}

// UserVideoTimelineValues 构造新 x-web 个人页视频时间线（UserVideoTimeline）一页的查询参数。
func UserVideoTimelineValues(screenName, cursor string) url.Values {
	return newXWebTimelineValues(screenName, cursor, false)
}

// BookmarksValues 构造书签时间线分页的查询参数。
func BookmarksValues(cursor string) url.Values {
	vars := map[string]any{
		"count":                  100,
		"includePromotedContent": false,
	}
	if cursor != "" {
		vars["cursor"] = cursor
	}
	return url.Values{
		"variables": {EncodeVariables(vars)},
		"features":  {TimelineFeatures},
	}
}

// BookmarkFolderValues 构造指定书签文件夹分页的查询参数。
func BookmarkFolderValues(folderID, cursor string) url.Values {
	vars := map[string]any{
		"bookmark_collection_id": folderID,
		"count":                  100,
		"includePromotedContent": false,
	}
	if cursor != "" {
		vars["cursor"] = cursor
	}
	return url.Values{
		"variables": {EncodeVariables(vars)},
		"features":  {TimelineFeatures},
	}
}

// LikesValues 构造点赞时间线分页的查询参数。
func LikesValues(userID, cursor string) url.Values {
	vars := map[string]any{
		"userId":                 userID,
		"count":                  100,
		"includePromotedContent": false,
		"withClientEventToken":   false,
		"withBirdwatchNotes":     false,
		"withVoice":              true,
		"withV2Timeline":         true,
	}
	if cursor != "" {
		vars["cursor"] = cursor
	}
	return url.Values{
		"variables": {EncodeVariables(vars)},
		"features":  {TimelineFeatures},
	}
}

// TweetDetailValues 构造推文对话长串（TweetDetail）的查询参数。
func TweetDetailValues(tweetID, cursor string) url.Values {
	vars := map[string]any{
		"focalTweetId":                           tweetID,
		"with_rux_injections":                    false,
		"rankingMode":                            "Relevance",
		"includePromotedContent":                 false,
		"withCommunity":                          true,
		"withQuickPromoteEligibilityTweetFields": true,
		"withBirdwatchNotes":                     true,
		"withVoice":                              true,
	}
	if cursor != "" {
		vars["cursor"] = cursor
	}
	return url.Values{
		"variables":    {EncodeVariables(vars)},
		"features":     {TimelineFeatures},
		"fieldToggles": {`{"withArticleRichContentState":true,"withArticlePlainText":true,"withGrokAnalyze":false,"withDisallowedReplyControls":false}`},
	}
}

// SearchTimelineValues 构造关键词 / 高级搜索时间线的查询参数。
func SearchTimelineValues(rawQuery, product, cursor string) url.Values {
	if product == "" {
		product = "Latest"
	}
	vars := map[string]any{
		"rawQuery":    rawQuery,
		"count":       40,
		"querySource": "typed_query",
		"product":     product,
	}
	if cursor != "" {
		vars["cursor"] = cursor
	}
	return url.Values{
		"variables": {EncodeVariables(vars)},
		"features":  {TimelineFeatures},
	}
}
