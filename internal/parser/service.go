package parser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/tidwall/gjson"
)

var (
	tweetURLPattern   = regexp.MustCompile(`(?i)^https?://(?:www\.|mobile\.)?(?:x|twitter)\.com/([a-z0-9_]{1,15}|i/web)/status/([0-9]+)(?:[/?#]|$)`)
	screenNamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)
	// 仅匹配主机为 twimg.com（及其子域 pbs./video. 等）的 URL：主机部分必须紧跟 :// 之后，
	// 避免 `http://攻击者/?pbs.twimg.com=x.mp4` 这类把 twimg.com 放在 query 里的伪造 URL
	// 被提取并随后由 downloader 拉取（SSRF，如云元数据端点）。
	// 同时避免吞入尾随的 JSON/正文标点（引号、逗号、括号、句点等）。
	mediaURLPattern = regexp.MustCompile(`(?i)https?://(?:[a-z0-9-]+\.)*twimg\.com/(?:[^\s"'<>\\{}\[\]()\x60,;]*[^\s"'<>\\{}\[\]()\x60,;.:!?])`)
	// qualityPattern 匹配 video.twimg.com 路径中的分辨率段，如 1280x720。
	qualityPattern = regexp.MustCompile(`(?i)^(\d{2,5})x(\d{2,5})$`)
)

const syndicationTweetResultURL = "https://cdn.syndication.twimg.com/tweet-result"

var (
	ErrTweetUnavailable = errors.New("推文不可用（已删除或受限）")
	errTweetBodyMissing = errors.New("缺少正文结构")
)

type Service struct {
	client         *http.Client
	clientGuarded  bool
	syndicationURL string
}

type ParseOptions struct {
	IncludeNestedTweets bool
	RequireRelated      bool

	// StopAtTweetID 用于增量归档：getUserTimeline 翻页时遇到该推文即停止，
	// 因为 timeline 按时间倒序，遇到已归档的旧推文即可早停，避免全量拉取。
	// 仅在配置开启增量归档时由 manager 传入；为空表示全量扫描。
	StopAtTweetID string
}

func NewService() *Service {
	client := httpx.Client("", 20*time.Second)
	s := &Service{
		client:         client,
		clientGuarded:  true,
		syndicationURL: syndicationTweetResultURL,
	}
	httpx.RestrictRedirects(client, s.isAllowedSyndicationRedirectHost)
	return s
}

func (s *Service) isAllowedSyndicationRedirectHost(host string) bool {
	if httpx.IsTwimgHost(host) {
		return true
	}
	if s != nil && s.syndicationURL != "" {
		if u, err := url.Parse(s.syndicationURL); err == nil {
			configured := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
			candidate := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			if configured != "" && candidate == configured {
				return true
			}
		}
	}
	return false
}

// ParseTweetLinkWithClient 使用调用方提供的 http.Client 解析推文。httpapi 用它把配置的
// 代理注入本次请求（M1），使单推解析链路与 timeline/下载一致地走代理。
func (s *Service) ParseTweetLinkWithClient(ctx context.Context, rawURL string, client *http.Client, options ParseOptions) (TweetData, error) {
	if err := ctx.Err(); err != nil {
		return TweetData{}, err
	}
	username, tweetID, err := ExtractTweetURL(rawURL)
	if err != nil {
		return TweetData{}, err
	}
	return s.parseSyndicationTweetWithClient(ctx, rawURL, username, tweetID, options, client)
}

func TweetFromGraphQLResultWithOptions(rawURL string, fallbackUsername string, fallbackID string, result gjson.Result, options ParseOptions) (TweetData, error) {
	return tweetFromResult(rawURL, fallbackUsername, fallbackID, result, options)
}

func validScreenNameFallback(username string) string {
	username = strings.TrimSpace(username)
	if !screenNamePattern.MatchString(username) {
		return ""
	}
	return username
}

func ExtractTweetURL(rawURL string) (string, string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", "", errors.New("链接不能为空")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", "", fmt.Errorf("无效链接: %s", rawURL)
	}
	matches := tweetURLPattern.FindStringSubmatch(rawURL)
	if len(matches) != 3 {
		return "", "", errors.New("请输入 x.com 或 twitter.com 的推文链接")
	}
	return validScreenNameFallback(matches[1]), matches[2], nil
}

func BestVariant(variants []MediaVariant) MediaVariant {
	// 仅从 twimg.com 主机的 MP4 变体中挑选最佳版本，拒绝伪造 video_info.variants 注入的
	// 任意主机 URL（SSRF）及 HLS（m3u8）播放列表。
	var best MediaVariant
	var bestPixels int64
	found := false
	for _, variant := range variants {
		if !isTwimgMediaURL(variant.URL) || !isMP4Variant(variant) {
			continue
		}
		if !found {
			best = variant
			bestPixels = -1
			found = true
			continue
		}
		if variant.Bitrate != best.Bitrate {
			if variant.Bitrate > best.Bitrate {
				best = variant
				bestPixels = -1
			}
			continue
		}
		if bestPixels < 0 {
			bestPixels = resolutionPixels(best.URL)
		}
		pixels := resolutionPixels(variant.URL)
		if pixels != bestPixels {
			if pixels > bestPixels {
				best = variant
				bestPixels = pixels
			}
			continue
		}
		if variant.ContentType > best.ContentType {
			best = variant
		}
	}
	return best
}

func tweetFromResult(rawURL string, fallbackUsername string, fallbackID string, result gjson.Result, options ParseOptions) (TweetData, error) {
	return tweetFromResultDepth(rawURL, fallbackUsername, fallbackID, result, options, 0)
}

func tweetFromResultDepth(rawURL string, fallbackUsername string, fallbackID string, result gjson.Result, options ParseOptions, depth int) (TweetData, error) {
	result = unwrapTweetResult(result)
	if kind := result.Get("__typename").String(); kind == "TweetTombstone" || kind == "TweetUnavailable" {
		return TweetData{}, ErrTweetUnavailable
	}
	legacy := result.Get("legacy")
	if !legacy.Exists() {
		return TweetData{}, errors.New("payload 中没有 legacy tweet")
	}
	id := result.Get("rest_id").String()
	if id == "" {
		id = legacy.Get("id_str").String()
	}
	if id == "" {
		id = fallbackID
	}
	author := parseAuthor(result.Get("core.user_results.result"), fallbackUsername)
	createdAt, err := tweetCreatedAt(legacy.Get("created_at").String(), time.RubyDate, id)
	if err != nil {
		return TweetData{}, err
	}
	noteText := result.Get("note_tweet.note_tweet_results.result.text")
	detailsText := result.Get("details.full_text")
	legacyText := legacy.Get("full_text")
	text := noteText.String()
	if text == "" {
		text = detailsText.String()
	}
	if text == "" {
		text = legacyText.String()
	}
	if options.RequireRelated && !noteText.Exists() && !detailsText.Exists() && !legacyText.Exists() {
		return TweetData{}, fmt.Errorf("推文 %s %w", id, errTweetBodyMissing)
	}
	// X 返回的推文文本包含 HTML 实体（&amp; &lt; &#39; 等），存储和文件命名前需解码。
	text = html.UnescapeString(text)
	if millis := result.Get("details.created_at_ms").Int(); millis > 0 {
		createdAt = time.UnixMilli(millis).UTC()
	}
	article := parseTweetArticle(result)
	card := result.Get("card")
	var bindings map[string]string
	if card.Exists() {
		bindings = cardBindings(card)
	}
	tweet := TweetData{
		ID:               id,
		URL:              canonicalTweetURL(author.ScreenName, id),
		Text:             text,
		CreatedAt:        createdAt,
		Author:           author,
		Media:            parseTweetResultMediaWithCard(result, article, true, card, bindings, true, options),
		ConversationID:   legacy.Get("conversation_id_str").String(),
		ReplyToID:        firstString(legacy.Get("in_reply_to_status_id_str"), legacy.Get("in_reply_to_status_id")),
		QuotedTweetID:    legacy.Get("quoted_status_id_str").String(),
		RetweetedTweetID: legacy.Get("retweeted_status_id_str").String(),
		Article:          article,
		Poll:             parseTweetPollWithBindings(card, bindings),
		Metrics:          parseTweetMetrics(result, legacy),
	}
	if tweet.Article != nil && strings.TrimSpace(tweet.Text) == "" {
		if tweet.Article.Title != "" {
			tweet.Text = tweet.Article.Title
		} else if tweet.Article.PreviewText != "" {
			tweet.Text = tweet.Article.PreviewText
		}
	}
	if tweet.ReplyToID == "" {
		tweet.ReplyToID = result.Get("reply_to_results.rest_id").String()
	}
	if tweet.ConversationID == "" {
		tweet.ConversationID = result.Get("details.conversation_id").String()
	}
	if depth < 2 {
		for _, relation := range []struct {
			paths  []string
			target *string
		}{
			{[]string{"reply_to_results.result", "in_reply_to_status_result.result"}, &tweet.ReplyToID},
			{[]string{"quoted_tweet_results.result", "quoted_status_result.result", "legacy.quoted_status_result.result"}, &tweet.QuotedTweetID},
			{[]string{"legacy.retweeted_status_results.result", "retweeted_status_results.result", "legacy.retweeted_status_result.result", "retweeted_status_result.result"}, &tweet.RetweetedTweetID},
		} {
			for _, nestedPath := range relation.paths {
				nested := result.Get(nestedPath)
				if isEmptyResult(nested) {
					continue
				}
				unwrapped := unwrapTweetResult(nested)
				if isEmptyResult(unwrapped) {
					continue
				}
				nestedTweet, nestedErr := tweetFromResultDepth("", "", "", unwrapped, options, depth+1)
				// 关联推文可能只返回部分字段；保留关系 ID，不把缺失正文当成已归档正文。
				if nestedErr != nil && options.RequireRelated && !errors.Is(nestedErr, ErrTweetUnavailable) && !errors.Is(nestedErr, errTweetBodyMissing) {
					return TweetData{}, fmt.Errorf("推文 %s 的关联正文解析失败: %w", id, nestedErr)
				}
				if nestedErr == nil && nestedTweet.ID != "" && nestedTweet.ID != tweet.ID {
					*relation.target = nestedTweet.ID
					tweet.Related = append(tweet.Related, nestedTweet)
				} else if nestedID := firstString(unwrapped.Get("rest_id"), unwrapped.Get("legacy.id_str")); nestedID != "" && nestedID != tweet.ID {
					*relation.target = nestedID
				}
				break
			}
		}
	}
	return tweet, nil
}

func parseAuthor(result gjson.Result, fallbackUsername string) Author {
	// X 已把 screen_name / name 从 legacy 迁到 core；新字段优先，旧结构兜底。
	legacy := result.Get("legacy")
	avatarURL := firstString(result.Get("avatar.image_url"), legacy.Get("profile_image_url_https"))
	if !isTwimgMediaURL(avatarURL) {
		avatarURL = ""
	}
	author := Author{
		ID:         result.Get("rest_id").String(),
		Name:       firstString(result.Get("core.name"), legacy.Get("name")),
		ScreenName: firstString(result.Get("core.screen_name"), legacy.Get("screen_name")),
		AvatarURL:  avatarURL,
	}
	if author.ScreenName == "" {
		author.ScreenName = validScreenNameFallback(fallbackUsername)
	}
	return author
}

func parseMedia(media gjson.Result) []Media {
	if !media.Exists() || !media.IsArray() {
		return nil
	}
	items := make([]Media, 0, len(media.Array()))
	for _, item := range media.Array() {
		parsed := mediaFromDetail(item)
		items = append(items, parsed)
	}
	return items
}

func parseTweetResultMediaWithCard(result gjson.Result, article *TweetArticle, hasArticle bool, card gjson.Result, bindings map[string]string, hasCard bool, options ParseOptions) []Media {
	items := []Media{}
	seen := map[string]struct{}{}
	collectTweetResultMedia(result, &items, seen, options, 0, article, hasArticle, card, bindings, hasCard)
	return items
}

func isGraphQLRetweet(result gjson.Result) bool {
	result = unwrapTweetResult(result)
	legacy := result.Get("legacy")
	if strings.TrimSpace(legacy.Get("retweeted_status_id_str").String()) != "" {
		return true
	}
	for _, path := range []string{
		"legacy.retweeted_status_results.result",
		"retweeted_status_results.result",
		"legacy.retweeted_status_result.result",
		"retweeted_status_result.result",
	} {
		if nested := result.Get(path); nested.Exists() && !isEmptyResult(nested) {
			return true
		}
	}
	return false
}

func collectTweetResultMedia(result gjson.Result, items *[]Media, seen map[string]struct{}, options ParseOptions, depth int, preParsedArticle *TweetArticle, hasPreParsedArticle bool, preParsedCard gjson.Result, preParsedBindings map[string]string, hasPreParsedCard bool) {
	if !result.Exists() || depth > 2 {
		return
	}
	result = unwrapTweetResult(result)
	// X 的 GraphQL 响应会把被转推原推的 extended_entities.media / entities.media 复制一份
	// 到外层转推的 legacy 里；关闭"引用/转推媒体入库"时，纯转推本身没有原创媒体，必须直接跳过。
	if depth == 0 && !options.IncludeNestedTweets && isGraphQLRetweet(result) {
		return
	}
	legacy := result.Get("legacy")
	appendUniqueMedia(items, seen, parseMedia(result.Get("media_entities2")))
	if legacy.Exists() {
		appendUniqueMedia(items, seen, parseMedia(legacy.Get("extended_entities.media")))
		appendUniqueMedia(items, seen, parseMedia(legacy.Get("entities.media")))
	}
	if hasPreParsedCard {
		appendUniqueMedia(items, seen, parseCardMediaWithBindings(preParsedCard, preParsedBindings))
	} else {
		appendUniqueMedia(items, seen, parseCardMedia(result.Get("card")))
	}
	article := preParsedArticle
	if !hasPreParsedArticle {
		article = parseTweetArticle(result)
	}
	if article != nil {
		appendUniqueMedia(items, seen, article.Media)
	}

	if !options.IncludeNestedTweets {
		return
	}
	for _, path := range []string{
		"quoted_tweet_results.result",
		"retweeted_status_results.result",
		"legacy.retweeted_status_results.result",
		"legacy.retweeted_status_result.result",
		"retweeted_status_result.result",
		"quoted_status_result.result",
		"legacy.quoted_status_result.result",
	} {
		if nested := result.Get(path); nested.Exists() {
			collectTweetResultMedia(nested, items, seen, options, depth+1, nil, false, gjson.Result{}, nil, false)
		}
	}
}

func unwrapTweetResult(result gjson.Result) gjson.Result {
	// 限制下钻深度，防止构造的深层嵌套 {"result":{"result":...}} payload 让循环 O(depth)、
	// 每轮 Get 再 O(depth)（O(depth^2)）而挂起解析器。与兄弟递归 helper 的深度上限一致。
	const maxDepth = 8
	for depth := 0; depth < maxDepth; depth++ {
		if result.Get("__typename").String() == "TweetWithVisibilityResults" && result.Get("tweet").Exists() {
			result = result.Get("tweet")
			continue
		}
		if result.Get("result").Exists() && !result.Get("legacy").Exists() {
			result = result.Get("result")
			continue
		}
		return result
	}
	return result
}

func (s *Service) parseSyndicationTweetWithClient(ctx context.Context, rawURL string, fallbackUsername string, fallbackID string, options ParseOptions, client *http.Client) (TweetData, error) {
	endpoint, err := url.Parse(s.syndicationURL)
	if err != nil {
		return TweetData{}, err
	}
	query := endpoint.Query()
	query.Set("id", fallbackID)
	query.Set("lang", "zh")
	query.Set("token", syndicationToken(fallbackID))
	endpoint.RawQuery = query.Encode()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return TweetData{}, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Mozilla/5.0 open-Xdownload/0.1")

	alreadyGuarded := false
	if client == nil {
		client = s.client
		alreadyGuarded = client != nil && s.clientGuarded
		if client == nil {
			client = httpx.Client("", 20*time.Second)
			alreadyGuarded = true
		}
	}
	effectiveClient := *client
	if !alreadyGuarded {
		if effectiveClient.Transport == nil {
			if fallback, tErr := httpx.Transport(""); tErr == nil {
				effectiveClient.Transport = httpx.GuardedRoundTripper(fallback)
			}
		} else {
			effectiveClient.Transport = httpx.GuardedRoundTripper(effectiveClient.Transport)
		}
	}
	origCheckRedirect := client.CheckRedirect
	httpx.RestrictRedirects(&effectiveClient, s.isAllowedSyndicationRedirectHost)
	if origCheckRedirect != nil {
		restrictedCheck := effectiveClient.CheckRedirect
		effectiveClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if err := restrictedCheck(req, via); err != nil {
				return err
			}
			return origCheckRedirect(req, via)
		}
	}
	if err := httpx.WaitXRequestForScope(ctx, "syndication"); err != nil {
		return TweetData{}, err
	}
	response, err := effectiveClient.Do(request)
	if err != nil {
		return TweetData{}, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		if response.StatusCode == http.StatusTooManyRequests {
			httpx.SlowXRequestsForScope("syndication")
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		return TweetData{}, fmt.Errorf("X 推文详情请求失败: HTTP %d", response.StatusCode)
	}
	var buf bytes.Buffer
	if _, err := httpx.CopyLimited(&buf, response.Body, 4<<20); err != nil {
		return TweetData{}, err
	}
	payload := buf.Bytes()
	if !json.Valid(payload) {
		return TweetData{}, errors.New("X 推文详情返回了非 JSON 内容")
	}
	result := gjson.ParseBytes(payload)
	if !result.Get("id_str").Exists() && !result.Get("__typename").Exists() {
		return TweetData{}, errors.New("X 推文详情响应中没有推文数据")
	}
	// 已删除/受限推文返回 TweetTombstone：不能当成"一条没有媒体的推文"静默处理。
	if kind := result.Get("__typename").String(); kind == "TweetTombstone" || kind == "TweetUnavailable" {
		return TweetData{}, ErrTweetUnavailable
	}
	return tweetFromSyndication(rawURL, fallbackUsername, fallbackID, result, options)
}

func tweetFromSyndication(rawURL string, fallbackUsername string, fallbackID string, result gjson.Result, options ParseOptions) (TweetData, error) {
	return tweetFromSyndicationDepth(rawURL, fallbackUsername, fallbackID, result, options, 0)
}

func tweetFromSyndicationDepth(rawURL string, fallbackUsername string, fallbackID string, result gjson.Result, options ParseOptions, depth int) (TweetData, error) {
	result = unwrapSyndicationResult(result)
	if kind := result.Get("__typename").String(); kind == "TweetTombstone" || kind == "TweetUnavailable" {
		return TweetData{}, ErrTweetUnavailable
	}
	id := result.Get("id_str").String()
	if id == "" {
		id = fallbackID
	}
	authorAvatar := result.Get("user.profile_image_url_https").String()
	if !isTwimgMediaURL(authorAvatar) {
		authorAvatar = ""
	}
	author := Author{
		ID:         result.Get("user.id_str").String(),
		Name:       result.Get("user.name").String(),
		ScreenName: result.Get("user.screen_name").String(),
		AvatarURL:  authorAvatar,
	}
	if author.ScreenName == "" {
		author.ScreenName = validScreenNameFallback(fallbackUsername)
	}
	createdAt, err := tweetCreatedAt(result.Get("created_at").String(), time.RFC3339Nano, id)
	if err != nil {
		return TweetData{}, err
	}
	article := parseTweetArticle(result)
	textResult := result.Get("text")
	if options.RequireRelated && !textResult.Exists() && article == nil {
		return TweetData{}, fmt.Errorf("推文 %s %w", id, errTweetBodyMissing)
	}
	card := result.Get("card")
	var bindings map[string]string
	if card.Exists() {
		bindings = cardBindings(card)
	}
	tweet := TweetData{
		ID:               id,
		URL:              canonicalTweetURL(author.ScreenName, id),
		Text:             html.UnescapeString(textResult.String()),
		CreatedAt:        createdAt,
		Author:           author,
		Media:            parseSyndicationMediaWithCard(result, article, true, card, bindings, true, options),
		ConversationID:   firstString(result.Get("conversation_id_str"), result.Get("conversation_id")),
		ReplyToID:        firstString(result.Get("in_reply_to_status_id_str"), result.Get("in_reply_to_status_id"), result.Get("reply_to_id")),
		QuotedTweetID:    firstString(result.Get("quoted_status_id_str"), result.Get("quoted_status_id"), result.Get("quoted_tweet_id")),
		RetweetedTweetID: firstString(result.Get("retweeted_status_id_str"), result.Get("retweeted_status_id"), result.Get("retweeted_tweet_id")),
		Article:          article,
		Poll:             parseTweetPollWithBindings(card, bindings),
		Metrics:          parseSyndicationMetrics(result),
	}
	if tweet.Article != nil && strings.TrimSpace(tweet.Text) == "" {
		if tweet.Article.Title != "" {
			tweet.Text = tweet.Article.Title
		} else if tweet.Article.PreviewText != "" {
			tweet.Text = tweet.Article.PreviewText
		}
	}
	if depth < 2 {
		for _, relation := range []struct {
			paths  []string
			target *string
		}{
			{[]string{"in_reply_to_status", "in_reply_to_status_result", "reply_to"}, &tweet.ReplyToID},
			{[]string{"quoted_tweet", "quoted_status", "quoted_status_result", "quoted_tweet_result"}, &tweet.QuotedTweetID},
			{[]string{"retweeted_tweet", "retweeted_status", "retweeted_status_result", "retweeted_tweet_result"}, &tweet.RetweetedTweetID},
		} {
			for _, relationPath := range relation.paths {
				nested := result.Get(relationPath)
				if isEmptyResult(nested) {
					continue
				}
				unwrapped := unwrapSyndicationResult(nested)
				if isEmptyResult(unwrapped) {
					continue
				}
				nestedTweet, nestedErr := tweetFromSyndicationDepth("", "", "", unwrapped, options, depth+1)
				if nestedErr != nil && options.RequireRelated && !errors.Is(nestedErr, ErrTweetUnavailable) && !errors.Is(nestedErr, errTweetBodyMissing) {
					return TweetData{}, fmt.Errorf("推文 %s 的关联正文解析失败: %w", id, nestedErr)
				}
				if nestedErr == nil && nestedTweet.ID != "" && nestedTweet.ID != tweet.ID {
					*relation.target = nestedTweet.ID
					tweet.Related = append(tweet.Related, nestedTweet)
				} else if nestedID := firstString(
					unwrapped.Get("id_str"), unwrapped.Get("rest_id"), unwrapped.Get("id"),
					nested.Get("id_str"), nested.Get("rest_id"), nested.Get("id"),
				); nestedID != "" && nestedID != tweet.ID {
					*relation.target = nestedID
				}
				break
			}
		}
	}
	return tweet, nil
}

func unwrapSyndicationResult(result gjson.Result) gjson.Result {
	for depth := 0; depth < 8; depth++ {
		if result.Get("tweet").Exists() && !result.Get("id_str").Exists() && !result.Get("text").Exists() {
			result = result.Get("tweet")
			continue
		}
		if result.Get("result").Exists() && !result.Get("id_str").Exists() && !result.Get("text").Exists() {
			result = result.Get("result")
			continue
		}
		return result
	}
	return result
}

func tweetCreatedAt(raw, layout, id string) (time.Time, error) {
	if raw != "" {
		parsed, err := time.Parse(layout, raw)
		if err != nil {
			return time.Time{}, fmt.Errorf("推文 %s 的 created_at 无效: %w", id, err)
		}
		return parsed, nil
	}
	// X snowflake IDs encode the creation time; missing metadata must not
	// turn an archived post into a post dated at the time of download.
	snowflake, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("推文 %s 缺少有效创建时间", id)
	}
	return time.UnixMilli(int64(snowflake>>22) + 1288834974657).UTC(), nil
}

func parseSyndicationMediaWithArticle(result gjson.Result, article *TweetArticle, hasArticle bool, options ParseOptions) []Media {
	return parseSyndicationMediaWithCard(result, article, hasArticle, gjson.Result{}, nil, false, options)
}

func parseSyndicationMediaWithCard(result gjson.Result, article *TweetArticle, hasArticle bool, card gjson.Result, bindings map[string]string, hasCard bool, options ParseOptions) []Media {
	seen := map[string]struct{}{}
	items := []Media{}
	collectSyndicationMedia(result, &items, seen, options, 0, article, hasArticle, card, bindings, hasCard)
	return items
}

func isSyndicationRetweet(result gjson.Result) bool {
	result = unwrapSyndicationResult(result)
	if firstString(result.Get("retweeted_status_id_str"), result.Get("retweeted_status_id"), result.Get("retweeted_tweet_id")) != "" {
		return true
	}
	for _, path := range []string{"retweeted_tweet", "retweeted_status", "retweeted_status_result", "retweeted_tweet_result"} {
		if nested := result.Get(path); nested.Exists() && !isEmptyResult(nested) {
			return true
		}
	}
	return false
}

func collectSyndicationMedia(result gjson.Result, items *[]Media, seen map[string]struct{}, options ParseOptions, depth int, preParsedArticle *TweetArticle, hasPreParsedArticle bool, preParsedCard gjson.Result, preParsedBindings map[string]string, hasPreParsedCard bool) {
	if !result.Exists() || depth > 2 {
		return
	}
	result = unwrapSyndicationResult(result)
	if depth == 0 && !options.IncludeNestedTweets && isSyndicationRetweet(result) {
		return
	}
	for _, item := range result.Get("mediaDetails").Array() {
		appendUniqueMedia(items, seen, []Media{mediaFromDetail(item)})
	}
	if hasPreParsedCard {
		appendUniqueMedia(items, seen, parseCardMediaWithBindings(preParsedCard, preParsedBindings))
	} else {
		appendUniqueMedia(items, seen, parseCardMedia(result.Get("card")))
	}
	article := preParsedArticle
	if !hasPreParsedArticle {
		article = parseTweetArticle(result)
	}
	if article != nil {
		appendUniqueMedia(items, seen, article.Media)
	}
	for _, item := range result.Get("photos").Array() {
		rawURL := item.Get("url").String()
		if rawURL == "" {
			continue
		}
		// 与 mediaFromURL 一致：仅接受 twimg.com 域下的媒体 URL，拒绝伪造 photos
		// 指向内网/任意主机（SSRF）。
		if !isTwimgMediaURL(rawURL) {
			continue
		}
		// 走 appendUniqueMedia 而不是自己比对 rawURL 字符串：syndication 的 photos 与
		// mediaDetails 常常是同一份图片的不同写法（`.jpg` 对 `?format=jpg`），按原始
		// 字符串去重会漏判，把同一张图片重复下载一次。
		appendUniqueMedia(items, seen, []Media{{
			ID:         stableMediaID(rawURL),
			Type:       MediaPhoto,
			URL:        rawURL,
			PreviewURL: rawURL,
			BestURL:    rawURL,
		}})
	}
	if !options.IncludeNestedTweets {
		return
	}
	for _, path := range []string{
		"quoted_tweet",
		"retweeted_tweet",
		"quoted_status",
		"retweeted_status",
		"quoted_status_result",
		"quoted_tweet_result",
		"retweeted_status_result",
		"retweeted_tweet_result",
	} {
		if nested := result.Get(path); nested.Exists() {
			collectSyndicationMedia(nested, items, seen, options, depth+1, nil, false, gjson.Result{}, nil, false)
		}
	}
}

func mediaFromDetail(item gjson.Result) Media {
	kind := MediaType(item.Get("type").String())
	mediaURL := firstString(item.Get("media_url_https"), item.Get("media_url"), item.Get("url"))
	// 与 mediaFromURL 一致：仅接受 twimg.com 域下的媒体 URL，拒绝伪造 media entity
	// 指向内网/任意主机（SSRF，如云元数据 169.254.169.254）。
	if !isTwimgMediaURL(mediaURL) {
		mediaURL = ""
	}
	width := int(item.Get("original_info.width").Int())
	height := int(item.Get("original_info.height").Int())
	if width <= 0 {
		width = int(item.Get("sizes.large.w").Int())
	}
	if height <= 0 {
		height = int(item.Get("sizes.large.h").Int())
	}
	altText := html.UnescapeString(strings.TrimSpace(firstString(item.Get("ext_alt_text"), item.Get("alt_text"))))
	media := Media{
		// Media.ID 语义：优先 Snowflake ID（id_str/id）；缺失时由 stableMediaID 从
		// 归一化 URL 生成稳定 hash，下游可安全当去重/展示键使用。
		ID:         firstString(item.Get("id_str"), item.Get("id")),
		Type:       kind,
		URL:        mediaURL,
		PreviewURL: mediaURL,
		AltText:    altText,
		Width:      width,
		Height:     height,
	}
	if kind == MediaVideo || kind == MediaGIF {
		media.Variants = parseVariantList(firstResult(item.Get("video_info.variants"), item.Get("videoInfo.variants")))
		best := BestVariant(media.Variants)
		media.BestURL = best.URL
		if media.ID == "" {
			media.ID = stableMediaID(mediaIdentityURL(media))
		}
		return media
	}
	if media.Type == "" {
		media.Type = MediaPhoto
	}
	media.BestURL = media.URL
	if media.ID == "" {
		media.ID = stableMediaID(mediaIdentityURL(media))
	}
	return media
}

func parseCardMedia(card gjson.Result) []Media {
	if !card.Exists() {
		return nil
	}
	return parseCardMediaWithBindings(card, cardBindings(card))
}

func parseCardMediaWithBindings(card gjson.Result, bindings map[string]string) []Media {
	if !card.Exists() {
		return nil
	}
	// 只有 unified_card 携带推文自身的媒体（图片/视频卡片）。其他 binding（普通链接卡片的
	// thumbnail_image_*、player_image 等）是链接预览配图或站点头像，不是推文媒体。
	unified := strings.TrimSpace(bindings["unified_card"])
	if unified == "" {
		return nil
	}
	mediaEntities := map[string]gjson.Result{}
	for _, path := range []string{
		"legacy.media_entities",
		"media_entities",
		"legacy.mediaEntities",
		"mediaEntities",
	} {
		raw := card.Get(path)
		if !raw.Exists() || !raw.IsObject() {
			continue
		}
		raw.ForEach(func(key, value gjson.Result) bool {
			mediaEntities[key.String()] = value
			return true
		})
	}
	return parseCardBindingMedia(unified, mediaEntities)
}

func parseCardBindingMedia(binding string, mediaEntities map[string]gjson.Result) []Media {
	binding = strings.TrimSpace(binding)
	if binding == "" {
		return nil
	}
	items := []Media{}
	if json.Valid([]byte(binding)) {
		result := gjson.Parse(binding)
		appendUniqueMedia(&items, map[string]struct{}{}, parseUnifiedCardMedia(result, mediaEntities))
		if len(items) > 0 {
			return items
		}
	}
	seen := map[string]int{}
	for _, rawURL := range mediaURLPattern.FindAllString(binding, -1) {
		appendScannedMedia(&items, seen, mediaFromURL(rawURL))
	}
	return items
}

func parseUnifiedCardMedia(result gjson.Result, mediaEntities map[string]gjson.Result) []Media {
	items := []Media{}
	seen := map[string]struct{}{}
	if cardMedia := result.Get("media_entities"); cardMedia.IsArray() || cardMedia.IsObject() {
		cardMedia.ForEach(func(_, media gjson.Result) bool {
			appendUniqueMedia(&items, seen, []Media{mediaFromDetail(media)})
			return true
		})
	}
	if len(mediaEntities) > 0 {
		for _, containerKey := range []string{"component_objects", "destination_objects"} {
			container := result.Get(containerKey)
			if !container.Exists() || (!container.IsObject() && !container.IsArray()) {
				continue
			}
			container.ForEach(func(_, obj gjson.Result) bool {
				if mediaID := obj.Get("data.media_id").String(); mediaID != "" {
					if entity, ok := mediaEntities[mediaID]; ok {
						appendUniqueMedia(&items, seen, []Media{mediaFromDetail(entity)})
					}
				}
				return true
			})
		}
		for _, mediaID := range collectMediaEntityIDs(result) {
			if entity, ok := mediaEntities[mediaID]; ok {
				appendUniqueMedia(&items, seen, []Media{mediaFromDetail(entity)})
			}
		}
	}
	if len(items) == 0 {
		collectMediaURLs(result, &items, map[string]int{}, 0)
	}
	return items
}

func collectMediaEntityIDs(result gjson.Result) []string {
	seen := map[string]struct{}{}
	items := []string{}
	collectMediaEntityIDsInto(result, seen, &items, 0)
	return items
}

func collectMediaEntityIDsInto(result gjson.Result, seen map[string]struct{}, items *[]string, depth int) {
	if !result.Exists() || result.Type != gjson.JSON || depth > 8 {
		return
	}
	result.ForEach(func(key, value gjson.Result) bool {
		name := strings.ToLower(key.String())
		if value.Type == gjson.String && (name == "media_id" || name == "media_key" || name == "id") {
			raw := value.String()
			if raw != "" {
				if _, ok := seen[raw]; !ok {
					seen[raw] = struct{}{}
					*items = append(*items, raw)
				}
			}
		}
		collectMediaEntityIDsInto(value, seen, items, depth+1)
		return true
	})
}

func collectMediaURLs(result gjson.Result, items *[]Media, seen map[string]int, depth int) {
	if !result.Exists() || depth > 8 {
		return
	}
	if result.Type == gjson.String {
		for _, rawURL := range mediaURLPattern.FindAllString(result.String(), -1) {
			appendScannedMedia(items, seen, mediaFromURL(rawURL))
		}
		return
	}
	if result.Type != gjson.JSON {
		return
	}
	result.ForEach(func(_, value gjson.Result) bool {
		collectMediaURLs(value, items, seen, depth+1)
		return true
	})
}

func cardBindings(card gjson.Result) map[string]string {
	bindings := map[string]string{}
	for _, path := range []string{"legacy.binding_values", "binding_values", "legacy.bindingValues", "bindingValues"} {
		raw := card.Get(path)
		if !raw.Exists() {
			continue
		}
		if raw.IsArray() {
			for _, item := range raw.Array() {
				key := item.Get("key").String()
				value := cardBindingValue(item.Get("value"))
				if key != "" && value != "" {
					bindings[key] = value
				}
			}
			continue
		}
		if raw.IsObject() {
			raw.ForEach(func(key, value gjson.Result) bool {
				if binding := cardBindingValue(value); binding != "" {
					bindings[key.String()] = binding
				}
				return true
			})
		}
	}
	return bindings
}

func cardBindingValue(value gjson.Result) string {
	if !value.Exists() {
		return ""
	}
	for _, path := range []string{"string_value", "stringValue", "scribe_key", "url", "value"} {
		if candidate := value.Get(path); candidate.Exists() && candidate.Type != gjson.JSON && candidate.Type != gjson.Null {
			if raw := candidate.String(); raw != "" {
				return raw
			}
		}
	}
	for _, path := range []string{"boolean_value", "booleanValue"} {
		if candidate := value.Get(path); candidate.Type == gjson.True || candidate.Type == gjson.False {
			return strconv.FormatBool(candidate.Bool())
		}
	}
	for _, path := range []string{"integer_value", "float_value"} {
		if candidate := value.Get(path); candidate.Exists() && candidate.Type == gjson.Number {
			return candidate.Raw
		}
	}
	if value.Type == gjson.JSON || value.Type == gjson.Null {
		return ""
	}
	return value.String()
}

func parseVariantList(variants gjson.Result) []MediaVariant {
	if !variants.Exists() || !variants.IsArray() {
		return nil
	}
	items := []MediaVariant{}
	for _, variant := range variants.Array() {
		rawURL := variant.Get("url").String()
		if rawURL == "" {
			continue
		}
		// 仅接受 twimg.com 主机的变体 URL，拒绝伪造 video_info.variants 注入的任意主机
		// URL（SSRF），与 mediaFromURL 的 isTwimgHost 校验保持一致。
		if !isTwimgMediaURL(rawURL) {
			continue
		}
		items = append(items, MediaVariant{
			URL:         rawURL,
			ContentType: firstString(variant.Get("content_type"), variant.Get("contentType")),
			Bitrate:     variant.Get("bitrate").Int(),
			Quality:     qualityFromURL(rawURL),
		})
	}
	return items
}

func mediaFromURL(rawURL string) Media {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return Media{}
	}
	// 仅接受 twimg.com 域下的媒体 URL，避免经伪造推文 card 内容注入的内网/任意主机 URL
	// 被提取并由 downloader 拉取（SSRF，如云元数据 169.254.169.254）。
	if parsed.Scheme != "http" && parsed.Scheme != "https" || !isTwimgHost(parsed.Hostname()) {
		return Media{}
	}
	kind := MediaPhoto
	if strings.EqualFold(path.Ext(parsed.Path), ".mp4") {
		kind = MediaVideo
	} else if !isPhotoMediaURL(rawURL) {
		return Media{}
	}
	media := Media{
		ID:         stableMediaID(rawURL),
		Type:       kind,
		URL:        rawURL,
		PreviewURL: rawURL,
		BestURL:    rawURL,
	}
	if kind == MediaVideo {
		media.Variants = []MediaVariant{{
			URL:         rawURL,
			ContentType: "video/mp4",
			Quality:     qualityFromURL(rawURL),
		}}
	}
	return media
}

// isTwimgHost 报告 host 是否为 twimg.com 或其子域（pbs.twimg.com / video.twimg.com 等）。
func isTwimgHost(host string) bool {
	return httpx.IsTwimgHost(host)
}

// isTwimgMediaURL 报告 rawURL 是否可解析且主机为 twimg.com（或其子域），供从 JSON 中
// 提取媒体 URL 的路径复用，与 mediaFromURL 的拒绝规则保持一致。
func isTwimgMediaURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	return isTwimgHost(parsed.Hostname())
}

// tweetPhotoPathPrefixes 是 pbs.twimg.com 上推文图片媒体（含视频/GIF 海报）的目录。
var tweetPhotoPathPrefixes = []string{
	"/media/",
	"/ext_tw_video_thumb/",
	"/amplify_video_thumb/",
	"/tweet_video_thumb/",
}

func isTweetPhotoPath(p string) bool {
	for _, prefix := range tweetPhotoPathPrefixes {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

func isPhotoMediaURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	// 图片媒体同样要求 twimg.com 主机，避免任意主机带图片扩展名的 URL 被当作媒体。
	if !isTwimgHost(parsed.Hostname()) {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(parsed.Hostname()), "."))
	if host == "pbs.twimg.com" || strings.HasSuffix(host, ".pbs.twimg.com") {
		// pbs 上除了推文媒体还有头像（profile_images）、横幅（profile_banners）、链接卡片
		// 配图（card_img）等：卡片兜底扫描整段 JSON 时只能接受推文媒体目录。
		cleaned := path.Clean("/" + strings.TrimPrefix(parsed.Path, "/"))
		return isTweetPhotoPath(cleaned)
	}
	switch strings.ToLower(path.Ext(parsed.Path)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif":
		return true
	default:
		return false
	}
}

func appendUniqueMedia(items *[]Media, seen map[string]struct{}, mediaItems []Media) {
	for _, media := range mediaItems {
		key := mediaKey(media)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		if media.Type == MediaPhoto && media.ID != "" && !strings.HasPrefix(media.ID, "url-") {
			if _, ok := seen["video-id:"+media.ID]; ok {
				continue
			}
			seen["photo-id:"+media.ID] = struct{}{}
		}
		if (media.Type == MediaVideo || media.Type == MediaGIF) && media.BestURL == "" && media.ID != "" && !strings.HasPrefix(media.ID, "url-") {
			if _, ok := seen["video-id:"+media.ID]; ok {
				continue
			}
		}
		seen[key] = struct{}{}
		if media.Type == MediaVideo || media.Type == MediaGIF {
			hasPriorMatch := false
			var thumbKeys []string
			if media.ID != "" && !strings.HasPrefix(media.ID, "url-") {
				if _, ok := seen["video-id:"+media.ID]; ok && media.BestURL != "" {
					hasPriorMatch = true
				}
				seen["video-id:"+media.ID] = struct{}{}
				if _, ok := seen["photo-id:"+media.ID]; ok {
					hasPriorMatch = true
				}
			}
			previewKey := ""
			if media.PreviewURL != "" {
				previewKey = downloader.MediaIdentity(media.PreviewURL)
				if previewKey != "" {
					if _, exists := seen[previewKey]; exists {
						hasPriorMatch = true
					} else {
						seen[previewKey] = struct{}{}
					}
					thumbKeys = append(thumbKeys, previewKey)
				}
			}
			if media.URL != "" && media.URL != media.PreviewURL {
				if urlKey := downloader.MediaIdentity(media.URL); urlKey != "" && urlKey != previewKey {
					if _, exists := seen[urlKey]; exists {
						hasPriorMatch = true
					} else {
						seen[urlKey] = struct{}{}
					}
					thumbKeys = append(thumbKeys, urlKey)
				}
			}
			if hasPriorMatch && len(*items) > 0 {
				replaced := false
				dst := (*items)[:0]
				for _, existing := range *items {
					replacePhoto := existing.Type == MediaPhoto && matchesVideoThumbnail(existing, media, thumbKeys)
					replaceUnplayable := (existing.Type == MediaVideo || existing.Type == MediaGIF) &&
						existing.BestURL == "" && media.BestURL != "" &&
						matchesVideoThumbnail(existing, media, thumbKeys)
					if replacePhoto || replaceUnplayable {
						if !replaced {
							dst = append(dst, media)
							replaced = true
						}
						continue
					}
					dst = append(dst, existing)
				}
				if replaced {
					*items = dst
					continue
				}
			}
		}
		*items = append(*items, media)
	}
}

func matchesVideoThumbnail(existing, video Media, thumbKeys []string) bool {
	if video.ID != "" && !strings.HasPrefix(video.ID, "url-") && existing.ID == video.ID {
		return true
	}
	if len(thumbKeys) == 0 {
		return false
	}
	existingKey := mediaKey(existing)
	existingPreviewKey := ""
	if existing.PreviewURL != "" {
		existingPreviewKey = downloader.MediaIdentity(existing.PreviewURL)
	}
	for _, tk := range thumbKeys {
		if (existingKey != "" && existingKey == tk) || (existingPreviewKey != "" && existingPreviewKey == tk) {
			return true
		}
	}
	return false
}

// appendScannedMedia 用于卡片兜底扫描：同一个视频的每个清晰度变体都会被扫到一次，
// 它们的身份键相同（媒体 ID）。appendUniqueMedia 保留先出现的那条，可能正好是最低
// 清晰度；这里改为保留路径里分辨率最高的那条。扫描结果都来自 mediaFromURL，替换时
// 不会丢掉海报地址或 Snowflake ID。
func appendScannedMedia(items *[]Media, seen map[string]int, media Media) {
	key := mediaKey(media)
	if key == "" {
		return
	}
	if index, ok := seen[key]; ok {
		if resolutionPixels(media.BestURL) > resolutionPixels((*items)[index].BestURL) {
			(*items)[index] = media
		}
		return
	}
	seen[key] = len(*items)
	*items = append(*items, media)
}

// resolutionPixels 返回 URL 路径里分辨率段（如 1280x720）的像素数，没有时返回 0。
func resolutionPixels(rawURL string) int64 {
	width, height, ok := strings.Cut(qualityFromURL(rawURL), "x")
	if !ok {
		return 0
	}
	w, _ := strconv.ParseInt(width, 10, 64)
	h, _ := strconv.ParseInt(height, 10, 64)
	return w * h
}

// mediaKey 返回用于同一条推文内去重的媒体身份键。键按 downloader.MediaIdentity 归一化，
// 使同一份媒体的不同 URL 写法（`.jpg` 与 `?format=jpg`、易变的 `?tag=`、大小写主机名）
// 收敛到同一个键：推文自身、被转推推文与引用推文的媒体列表常常重复列出同一份媒体，
// 未归一化时会被当成多份媒体各自下载一次。
//
// 图片的 `?name=` 尺寸变体（small/large/orig 等）同样收敛到同一个键：它们是同一张照片的
// 不同分辨率，下载侧按最大尺寸取回。
func mediaKey(media Media) string {
	return downloader.MediaIdentity(mediaIdentityURL(media))
}

func isEmptyResult(r gjson.Result) bool {
	if !r.Exists() || r.Type == gjson.Null {
		return true
	}
	if r.IsObject() {
		empty := true
		r.ForEach(func(_, _ gjson.Result) bool {
			empty = false
			return false
		})
		return empty
	}
	return false
}

func isMP4Variant(variant MediaVariant) bool {
	if ct := strings.TrimSpace(variant.ContentType); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil {
			mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
		}
		if mediaType != "video/mp4" && mediaType != "application/mp4" {
			return false
		}
		if parsed, err := url.Parse(variant.URL); err == nil {
			ext := strings.ToLower(path.Ext(parsed.Path))
			if ext != "" && ext != ".mp4" {
				return false
			}
		}
		return true
	}
	parsed, err := url.Parse(variant.URL)
	if err != nil {
		return false
	}
	return strings.EqualFold(path.Ext(parsed.Path), ".mp4")
}

func firstResult(values ...gjson.Result) gjson.Result {
	for _, value := range values {
		if value.Exists() {
			return value
		}
	}
	return gjson.Result{}
}

func firstString(values ...gjson.Result) string {
	for _, value := range values {
		if raw := value.String(); raw != "" {
			return raw
		}
	}
	return ""
}

// v8Base36 复刻 V8 Number.prototype.toString(radix) 的 DoubleToRadixCString 算法：
// 以 double 精度（delta = 0.5*ulp）逐位生成小数、四舍六入五成双，并在进位时回溯。
// 这是 X 前端 ((id/1e15)*Math.PI).toString(36) 的实际行为；仅用"最短往返"
// 会在小 ID（如 id=20）上少一位，与真实 token 不一致。
func v8Base36(value float64) (string, bool) {
	const radix = 36
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	if value == 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return "", false
	}
	negative := value < 0
	if negative {
		value = -value
	}
	const maxSafeInt64Float = 9223372036854775808.0 // 2^63
	integer := math.Floor(value)
	if integer >= maxSafeInt64Float {
		return "", false
	}
	fraction := value - integer
	// 只计算到 double 精度：半个 ulp。
	delta := 0.5 * (math.Nextafter(value, math.Inf(1)) - value)
	if minDelta := math.Nextafter(0, 1); delta < minDelta {
		delta = minDelta
	}
	fracDigits := make([]byte, 0, 64)
	if fraction >= delta {
		for {
			fraction *= radix
			delta *= radix
			digit := int(fraction)
			if digit < 0 || digit >= radix {
				digit = 0
			}
			fracDigits = append(fracDigits, digits[digit])
			fraction -= float64(digit)
			// 四舍六入五成双；需要进位时回溯已写小数位。
			if fraction > 0.5 || (fraction == 0.5 && digit&1 == 1) {
				if fraction+delta > 1 {
					carried := false
					for len(fracDigits) > 0 {
						last := len(fracDigits) - 1
						previous := digitValue(fracDigits[last])
						fracDigits = fracDigits[:last]
						if previous+1 < radix {
							fracDigits = append(fracDigits, digits[previous+1])
							carried = true
							break
						}
					}
					if !carried {
						integer += 1
					}
					break
				}
			}
			if fraction < delta {
				break
			}
		}
	}
	if integer >= maxSafeInt64Float {
		return "", false
	}
	text := strconv.FormatInt(int64(integer), 36)
	var builder strings.Builder
	if negative {
		builder.WriteByte('-')
	}
	builder.WriteString(text)
	if len(fracDigits) > 0 {
		builder.WriteByte('.')
		builder.Write(fracDigits)
	}
	return builder.String(), true
}

func digitValue(ch byte) int {
	switch {
	case ch >= '0' && ch <= '9':
		return int(ch - '0')
	case ch >= 'a' && ch <= 'z':
		return int(ch-'a') + 10
	default:
		return 0
	}
}

func syndicationToken(tweetID string) string {
	id, err := strconv.ParseFloat(tweetID, 64)
	if err != nil {
		return ""
	}
	value := id / 1e15 * math.Pi
	raw, ok := v8Base36(value)
	if !ok {
		return ""
	}
	// 与 X 前端 ((id/1e15)*Math.PI).toString(36).replace(/(0+|\.)/g,"") 一致：
	// 去掉所有 '0' 与小数点（不是只去尾部零）。
	return strings.Map(func(ch rune) rune {
		if ch == '0' || ch == '.' {
			return -1
		}
		return ch
	}, raw)
}

// qualityFromURL 从 video.twimg.com 路径里的 "1280x720" 这类分辨率段提取清晰度；
// 旧实现要求同一段同时含 'x' 和 '.'，实际 URL 永远不满足，导致 Quality 恒为空。
func qualityFromURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	for _, part := range strings.Split(parsed.Path, "/") {
		if match := qualityPattern.FindStringSubmatch(part); match != nil {
			return match[1] + "x" + match[2]
		}
	}
	return ""
}

// stableMediaID 对没有 Snowflake ID（id_str/id）的媒体生成稳定身份 ID：对归一化后的
// 媒体 URL 取 FNV-64a。避免把完整 URL 当 ID（同一媒体不同写法会得到不同 ID），
// 也比 syndication 的 photo-N 序号稳定（序号会随 photos 数组顺序/内容变化）。
func stableMediaID(rawURL string) string {
	key := downloader.MediaIdentity(rawURL)
	if key == "" {
		return ""
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(key))
	return fmt.Sprintf("url-%016x", hash.Sum64())
}

// mediaIdentityURL 返回用于生成稳定 ID 的媒体 URL：优先下载地址，其次展示地址/变体。
func mediaIdentityURL(media Media) string {
	if media.BestURL != "" {
		return media.BestURL
	}
	if media.URL != "" {
		return media.URL
	}
	for _, variant := range media.Variants {
		if variant.URL != "" {
			return variant.URL
		}
	}
	return ""
}

func canonicalTweetURL(username string, tweetID string) string {
	if username == "" {
		username = "i"
	}
	return fmt.Sprintf("https://x.com/%s/status/%s", username, tweetID)
}
