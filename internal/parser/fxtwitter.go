package parser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/tidwall/gjson"
)

const (
	defaultFxTwitterBaseURL       = "https://api.fxtwitter.com"
	defaultFxTwitterCanaryBaseURL = "https://api-canary.fxtwitter.com"
	defaultFxTwitterUserAgent     = "open-Xdownload (+https://github.com/chenbin3625/open-Xdownload)"
	fxTwitterMaxBodyBytes         = 8 << 20
	fxTwitterRequestTimeout       = 15 * time.Second
	fxTwitterStatusAttempts       = 4
	fxTwitterTimelineAttempts     = 8
	fxTwitterRetryDelay           = 300 * time.Millisecond
)

var (
	// ErrFxTwitterDisabled 表示通过环境变量关闭了 FxTwitter 回退通路。
	ErrFxTwitterDisabled    = errors.New("FxTwitter 数据源已禁用")
	errFxTwitterNotFound    = errors.New("FxTwitter 返回 404")
	fxTwitterTweetIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)
	fxTwitterPacing         struct {
		mu        sync.Mutex
		last      time.Time
		slowUntil time.Time
	}
	fxTwitterHostPreference struct {
		mu   sync.Mutex
		base string
	}
)

// fxTwitterBaseURLs 返回本次请求可用的 API 基地址。默认在官方主域名与 canary 域名间
// 自动故障切换（主站 5xx 时 canary 往往正常）；显式配置
// OPEN_XDOWNLOAD_FXTWITTER_BASE_URL 时只使用配置的地址（可指向自建实例）。
func fxTwitterBaseURLs() []string {
	if strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL")) != "" {
		base := FxTwitterBaseURL()
		if base == "" {
			return nil
		}
		return []string{base}
	}
	bases := []string{defaultFxTwitterBaseURL, defaultFxTwitterCanaryBaseURL}
	fxTwitterHostPreference.mu.Lock()
	preferred := fxTwitterHostPreference.base
	fxTwitterHostPreference.mu.Unlock()
	if preferred == defaultFxTwitterCanaryBaseURL {
		bases = []string{defaultFxTwitterCanaryBaseURL, defaultFxTwitterBaseURL}
	}
	return bases
}

func rememberFxTwitterBase(base string) {
	fxTwitterHostPreference.mu.Lock()
	fxTwitterHostPreference.base = base
	fxTwitterHostPreference.mu.Unlock()
}

// waitFxTwitterRequestSlot 给 FxTwitter 请求做独立匀速：公开 API 限额为每 IP 每分钟
// 1000 次，不需要复用 X 的 1 次/秒全局作用域限速器。遇到 429 后临时降速。
func waitFxTwitterRequestSlot(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fxTwitterPacing.mu.Lock()
	now := time.Now()
	interval := 100 * time.Millisecond
	if now.Before(fxTwitterPacing.slowUntil) {
		interval = 500 * time.Millisecond
	}
	wait := time.Duration(0)
	if !fxTwitterPacing.last.IsZero() {
		if slot := fxTwitterPacing.last.Add(interval); slot.After(now) {
			wait = slot.Sub(now)
		}
	}
	fxTwitterPacing.last = now.Add(wait)
	fxTwitterPacing.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func markFxTwitterSlow() {
	fxTwitterPacing.mu.Lock()
	fxTwitterPacing.slowUntil = time.Now().Add(10 * time.Second)
	fxTwitterPacing.mu.Unlock()
}

// FxUserStatusesPage 是一页 FxTwitter v2 用户状态列表（已按作者过滤并映射为 TweetData）。
type FxUserStatusesPage struct {
	Tweets    []TweetData
	Cursor    string
	RawCount  int
	FailedIDs []string
}

// FxTwitterBaseURL 返回 FxTwitter API 的基地址。默认使用公开实例 api.fxtwitter.com；
// OPEN_XDOWNLOAD_FXTWITTER_BASE_URL 可指向自建 Worker，设为 off/false/0/disabled 时关闭。
func FxTwitterBaseURL() string {
	value := strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL"))
	if value == "" {
		return defaultFxTwitterBaseURL
	}
	switch strings.ToLower(value) {
	case "off", "none", "disabled", "0", "false":
		return ""
	default:
		return strings.TrimRight(value, "/")
	}
}

func fxTwitterUserAgent() string {
	if value := strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_FXTWITTER_USER_AGENT")); value != "" {
		return value
	}
	return defaultFxTwitterUserAgent
}

// ParseFxTwitterWithClient 通过 FxTwitter API 解析单条推文。调用方传入的 client 负责代理
// 与超时；该通路使用独立的请求节流作用域，不占用 X 账号池配额。
func (s *Service) ParseFxTwitterWithClient(ctx context.Context, rawURL string, client *http.Client, options ParseOptions) (TweetData, error) {
	if err := ctx.Err(); err != nil {
		return TweetData{}, err
	}
	username, tweetID, err := ExtractTweetURL(rawURL)
	if err != nil {
		return TweetData{}, err
	}
	return s.parseFxTwitter(ctx, username, tweetID, client, options)
}

// ParseFxTwitterByIDWithClient 通过 FxTwitter API 按推文 ID 解析单条推文。
func (s *Service) ParseFxTwitterByIDWithClient(ctx context.Context, tweetID string, client *http.Client, options ParseOptions) (TweetData, error) {
	if err := ctx.Err(); err != nil {
		return TweetData{}, err
	}
	tweetID = strings.TrimSpace(tweetID)
	if !fxTwitterTweetIDPattern.MatchString(tweetID) {
		return TweetData{}, fmt.Errorf("无效推文 ID: %s", tweetID)
	}
	return s.parseFxTwitter(ctx, "", tweetID, client, options)
}

// FetchFxUserStatusesPage 抓取 FxTwitter v2 用户主页推文的一页。
// 使用 id:<userID> 路径避开不稳定的用户名解析；with_replies=true 会让上游时间线包含回复，
// 返回后只保留作者 ID 等于目标用户的推文，避免把父推文/他人推文写进目标归档。
func (s *Service) FetchFxUserStatusesPage(ctx context.Context, userID, cursor string, client *http.Client, options ParseOptions) (FxUserStatusesPage, error) {
	userID = strings.TrimSpace(userID)
	if !fxTwitterTweetIDPattern.MatchString(userID) {
		return FxUserStatusesPage{}, fmt.Errorf("无效用户 ID: %s", userID)
	}
	query := url.Values{}
	query.Set("with_replies", "true")
	if cursor = strings.TrimSpace(cursor); cursor != "" {
		query.Set("cursor", cursor)
	}
	payload, err := fxTwitterGetJSON(ctx, "/2/profile/id:"+userID+"/statuses", query, client, fxTwitterTimelineAttempts, true)
	if err != nil {
		return FxUserStatusesPage{}, err
	}
	results := payload.Get("results").Array()
	tweets := make([]TweetData, 0, len(results))
	failedIDs := []string{}
	for _, item := range results {
		kind := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
		if kind == "tombstone" || (kind != "" && kind != "status") {
			continue
		}
		authorID := strings.TrimSpace(item.Get("author.id").String())
		if authorID != "" && authorID != userID {
			continue
		}
		tweet, parseErr := fxTwitterTweetFromResult("", item.Get("id").String(), item, options, 0)
		if parseErr != nil {
			if errors.Is(parseErr, ErrTweetUnavailable) {
				continue
			}
			itemID := strings.TrimSpace(item.Get("id").String())
			log.Printf("FxTwitter 跳过无法解析的推文 %s: %v", itemID, parseErr)
			if authorID == userID && itemID != "" {
				failedIDs = append(failedIDs, itemID)
			}
			continue
		}
		if tweet.Author.ID != "" && tweet.Author.ID != userID {
			continue
		}
		if tweet.ID == "" {
			continue
		}
		tweets = append(tweets, tweet)
	}
	return FxUserStatusesPage{
		Tweets:    tweets,
		Cursor:    strings.TrimSpace(payload.Get("cursor.bottom").String()),
		RawCount:  len(results),
		FailedIDs: failedIDs,
	}, nil
}

func (s *Service) parseFxTwitter(ctx context.Context, fallbackUsername, tweetID string, client *http.Client, options ParseOptions) (TweetData, error) {
	tweetID = strings.TrimSpace(tweetID)
	if !fxTwitterTweetIDPattern.MatchString(tweetID) {
		return TweetData{}, fmt.Errorf("无效推文 ID: %s", tweetID)
	}
	payload, err := fxTwitterGetJSON(ctx, "/2/status/"+tweetID, nil, client, fxTwitterStatusAttempts, false)
	if err != nil {
		return TweetData{}, err
	}
	// v2 返回 status，兼容旧版 v1 的 tweet 字段。
	tweet := payload.Get("status")
	if !tweet.Exists() || tweet.Type == gjson.Null {
		tweet = payload.Get("tweet")
	}
	if !tweet.Exists() || tweet.Type == gjson.Null {
		return TweetData{}, fmt.Errorf("%w: FxTwitter 响应中没有推文", ErrTweetUnavailable)
	}
	if strings.EqualFold(tweet.Get("type").String(), "tombstone") {
		return TweetData{}, ErrTweetUnavailable
	}
	result, err := fxTwitterTweetFromResult(fallbackUsername, tweetID, tweet, options, 0)
	if err != nil {
		return TweetData{}, err
	}
	log.Printf("FxTwitter 回退解析成功: tweet=%s media=%d", result.ID, len(result.Media))
	return result, nil
}

func fxTwitterBuildEndpoint(base, path string, query url.Values) (string, string, error) {
	if base == "" {
		return "", "", ErrFxTwitterDisabled
	}
	endpoint, err := url.Parse(base)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return "", "", fmt.Errorf("FxTwitter 地址无效: %s", base)
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + path
	endpoint.RawQuery = query.Encode()
	endpoint.Fragment = ""
	allowedHost := strings.ToLower(strings.TrimSuffix(endpoint.Hostname(), "."))
	return endpoint.String(), allowedHost, nil
}

func fxTwitterGetJSON(ctx context.Context, path string, query url.Values, client *http.Client, attempts int, retryNotFound bool) (gjson.Result, error) {
	bases := fxTwitterBaseURLs()
	if len(bases) == 0 {
		return gjson.Result{}, ErrFxTwitterDisabled
	}
	type fxEndpoint struct {
		url, host, base string
	}
	endpoints := make([]fxEndpoint, 0, len(bases))
	var buildErr error
	for _, base := range bases {
		endpoint, allowedHost, err := fxTwitterBuildEndpoint(base, path, query)
		if err != nil {
			buildErr = err
			continue
		}
		endpoints = append(endpoints, fxEndpoint{url: endpoint, host: allowedHost, base: base})
	}
	if len(endpoints) == 0 {
		if buildErr != nil {
			return gjson.Result{}, buildErr
		}
		return gjson.Result{}, errors.New("FxTwitter 地址无效")
	}
	if attempts < 1 {
		attempts = 1
	}
	if client == nil {
		client = httpx.Client("", fxTwitterRequestTimeout)
	}
	var lastErr error
	notFoundAttempts := 0
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return gjson.Result{}, err
		}
		ep := endpoints[(attempt-1)%len(endpoints)]
		payload, retry, callErr := fxTwitterGetJSONOnce(ctx, ep.url, ep.host, client, retryNotFound)
		if callErr == nil {
			rememberFxTwitterBase(ep.base)
			return payload, nil
		}
		lastErr = callErr
		if errors.Is(callErr, errFxTwitterNotFound) {
			// 404 通常表示用户不存在/受保护/空时间线，最多重试一次，避免白等整个重试周期。
			notFoundAttempts++
			if notFoundAttempts >= 2 {
				break
			}
		}
		if !retry || attempt == attempts {
			break
		}
		timer := time.NewTimer(time.Duration(attempt) * fxTwitterRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return gjson.Result{}, ctx.Err()
		case <-timer.C:
		}
	}
	return gjson.Result{}, lastErr
}

func fxTwitterGetJSONOnce(ctx context.Context, endpoint, allowedHost string, client *http.Client, retryNotFound bool) (gjson.Result, bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return gjson.Result{}, false, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", fxTwitterUserAgent())

	effectiveClient := *client
	if effectiveClient.Timeout == 0 || effectiveClient.Timeout > fxTwitterRequestTimeout {
		effectiveClient.Timeout = fxTwitterRequestTimeout
	}
	httpx.RestrictRedirects(&effectiveClient, func(host string) bool {
		return strings.EqualFold(strings.TrimSuffix(host, "."), allowedHost)
	})
	if err := waitFxTwitterRequestSlot(ctx); err != nil {
		return gjson.Result{}, false, err
	}
	response, err := effectiveClient.Do(request)
	if err != nil {
		return gjson.Result{}, true, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		markFxTwitterSlow()
		return gjson.Result{}, true, errors.New("FxTwitter 请求限流: HTTP 429")
	}
	if response.StatusCode >= 500 {
		return gjson.Result{}, true, fmt.Errorf("FxTwitter 请求失败: HTTP %d", response.StatusCode)
	}
	if response.StatusCode == http.StatusUnauthorized {
		return gjson.Result{}, false, fmt.Errorf("%w: FxTwitter 返回 401（私密或受限）", ErrTweetUnavailable)
	}
	if response.StatusCode == http.StatusNotFound {
		return gjson.Result{}, retryNotFound, fmt.Errorf("%w: %w", ErrTweetUnavailable, errFxTwitterNotFound)
	}
	if response.StatusCode >= 400 {
		return gjson.Result{}, false, fmt.Errorf("FxTwitter 请求失败: HTTP %d", response.StatusCode)
	}
	var buf bytes.Buffer
	if _, err := httpx.CopyLimited(&buf, response.Body, fxTwitterMaxBodyBytes); err != nil {
		return gjson.Result{}, false, err
	}
	payloadBytes := buf.Bytes()
	if !json.Valid(payloadBytes) {
		return gjson.Result{}, false, errors.New("FxTwitter 返回了非 JSON 内容")
	}
	payload := gjson.ParseBytes(payloadBytes)
	code := int(payload.Get("code").Int())
	switch {
	case code == http.StatusTooManyRequests:
		markFxTwitterSlow()
		return gjson.Result{}, true, errors.New("FxTwitter 返回限流状态 429")
	case code == http.StatusUnauthorized:
		return gjson.Result{}, false, fmt.Errorf("%w: FxTwitter 返回 401（私密或受限）", ErrTweetUnavailable)
	case code == http.StatusNotFound:
		return gjson.Result{}, retryNotFound, fmt.Errorf("%w: %w", ErrTweetUnavailable, errFxTwitterNotFound)
	case code >= 500:
		return gjson.Result{}, true, fmt.Errorf("FxTwitter 返回失败状态 %d", code)
	case code != 0 && code != http.StatusOK:
		message := strings.TrimSpace(payload.Get("message").String())
		if message == "" {
			message = "未知错误"
		}
		return gjson.Result{}, false, fmt.Errorf("FxTwitter 返回失败状态 %d: %s", code, message)
	}
	return payload, false, nil
}

func fxTwitterTweetFromResult(fallbackUsername, fallbackID string, tweet gjson.Result, options ParseOptions, depth int) (TweetData, error) {
	if tweet.Get("type").String() == "tombstone" {
		return TweetData{}, ErrTweetUnavailable
	}
	id := strings.TrimSpace(tweet.Get("id").String())
	if id == "" {
		id = fallbackID
	}
	if id == "" {
		return TweetData{}, errors.New("FxTwitter 响应缺少推文 ID")
	}

	authorNode := tweet.Get("author")
	avatarURL := authorNode.Get("avatar_url").String()
	if !isTwimgMediaURL(avatarURL) {
		avatarURL = ""
	}
	author := Author{
		ID:         authorNode.Get("id").String(),
		Name:       authorNode.Get("name").String(),
		ScreenName: authorNode.Get("screen_name").String(),
		AvatarURL:  avatarURL,
	}
	if author.ScreenName == "" {
		author.ScreenName = validScreenNameFallback(fallbackUsername)
	}

	var createdAt time.Time
	if timestamp := tweet.Get("created_timestamp").Int(); timestamp > 0 {
		if timestamp > 1_000_000_000_000 {
			createdAt = time.UnixMilli(timestamp).UTC()
		} else {
			createdAt = time.Unix(timestamp, 0).UTC()
		}
	} else {
		parsed, err := tweetCreatedAt(tweet.Get("created_at").String(), time.RubyDate, id)
		if err != nil {
			return TweetData{}, err
		}
		createdAt = parsed
	}

	article := fxTwitterArticle(tweet)
	textResult := tweet.Get("text")
	text := html.UnescapeString(textResult.String())
	if options.RequireRelated && !textResult.Exists() && strings.TrimSpace(text) == "" && article == nil {
		return TweetData{}, fmt.Errorf("推文 %s %w", id, errTweetBodyMissing)
	}
	if article != nil && strings.TrimSpace(text) == "" {
		if article.Title != "" {
			text = article.Title
		} else if article.PreviewText != "" {
			text = article.PreviewText
		}
	}

	replyTo := firstString(tweet.Get("replying_to_status"), tweet.Get("replying_to.status"), tweet.Get("replying_to.post"))
	result := TweetData{
		ID:        id,
		URL:       canonicalTweetURL(author.ScreenName, id),
		Text:      text,
		CreatedAt: createdAt,
		Author:    author,
		Media:     fxTwitterMedia(tweet.Get("media")),
		ReplyToID: replyTo,
		Article:   article,
		Poll:      fxTwitterPoll(tweet.Get("poll")),
		Metrics:   fxTwitterMetrics(tweet),
	}

	if depth < 2 {
		if quote := tweet.Get("quote"); quote.IsObject() {
			quoteID := strings.TrimSpace(quote.Get("id").String())
			if quoteID != "" && quoteID != result.ID {
				result.QuotedTweetID = quoteID
				nested, nestedErr := fxTwitterTweetFromResult("", quoteID, quote, options, depth+1)
				if nestedErr != nil && options.RequireRelated && !errors.Is(nestedErr, ErrTweetUnavailable) && !errors.Is(nestedErr, errTweetBodyMissing) {
					return TweetData{}, fmt.Errorf("推文 %s 的关联正文解析失败: %w", result.ID, nestedErr)
				}
				if nestedErr == nil && nested.ID != "" && nested.ID != result.ID {
					result.Related = append(result.Related, nested)
				}
			}
		}
	}
	return result, nil
}

func fxTwitterArticle(tweet gjson.Result) *TweetArticle {
	articleNode := tweet.Get("article")
	if !articleNode.IsObject() {
		return nil
	}
	article := &TweetArticle{
		ID:            strings.TrimSpace(articleNode.Get("id").String()),
		Title:         html.UnescapeString(strings.TrimSpace(articleNode.Get("title").String())),
		PreviewText:   html.UnescapeString(strings.TrimSpace(articleNode.Get("preview_text").String())),
		CoverImageURL: "",
	}
	parts := []string{}
	for _, block := range articleNode.Get("content.blocks").Array() {
		text := strings.TrimSpace(html.UnescapeString(block.Get("text").String()))
		if text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) > 0 {
		article.PlainText = strings.Join(parts, "\n\n")
	}
	seen := map[string]struct{}{}
	media := []Media{}
	for _, entity := range articleNode.Get("media_entities").Array() {
		fxTwitterArticleMedia(entity, &media, seen)
	}
	if cover := articleNode.Get("cover_media"); cover.IsObject() {
		fxTwitterArticleMedia(cover, &media, seen)
	}
	if len(media) > 0 {
		article.Media = media
	}
	if coverURL := strings.TrimSpace(articleNode.Get("cover_media.media_info.original_img_url").String()); isTwimgMediaURL(coverURL) {
		article.CoverImageURL = coverURL
	}
	if article.ID == "" && article.Title == "" && article.PreviewText == "" && article.PlainText == "" && len(media) == 0 {
		return nil
	}
	return article
}

func fxTwitterArticleMedia(entity gjson.Result, items *[]Media, seen map[string]struct{}) {
	info := entity.Get("media_info")
	if !info.IsObject() {
		return
	}
	mediaID := firstString(entity.Get("id"), entity.Get("media_id"), info.Get("id"), info.Get("id_str"))
	if strings.EqualFold(info.Get("__typename").String(), "ApiImage") {
		rawURL := strings.TrimSpace(info.Get("original_img_url").String())
		if !isTwimgMediaURL(rawURL) {
			return
		}
		media := Media{
			ID:         mediaID,
			Type:       MediaPhoto,
			URL:        rawURL,
			PreviewURL: rawURL,
			BestURL:    rawURL,
			Width:      int(info.Get("original_img_width").Int()),
			Height:     int(info.Get("original_img_height").Int()),
		}
		if media.ID == "" {
			media.ID = stableMediaID(mediaIdentityURL(media))
		}
		appendUniqueMedia(items, seen, []Media{media})
		return
	}
	media := mediaFromDetail(info)
	if mediaID != "" {
		media.ID = mediaID
	}
	if media.ID == "" {
		media.ID = stableMediaID(mediaIdentityURL(media))
	}
	if media.Type == "" {
		media.Type = MediaVideo
	}
	if media.URL == "" && media.BestURL == "" {
		return
	}
	appendUniqueMedia(items, seen, []Media{media})
}

func fxTwitterMedia(mediaNode gjson.Result) []Media {
	if !mediaNode.IsObject() {
		return nil
	}
	rawItems := mediaNode.Get("all").Array()
	if len(rawItems) == 0 {
		rawItems = append(rawItems, mediaNode.Get("photos").Array()...)
		rawItems = append(rawItems, mediaNode.Get("videos").Array()...)
	}
	items := []Media{}
	seen := map[string]struct{}{}
	for _, rawItem := range rawItems {
		media, ok := fxTwitterMediaItem(rawItem)
		if !ok {
			continue
		}
		appendUniqueMedia(&items, seen, []Media{media})
	}
	return items
}

func fxTwitterMediaItem(item gjson.Result) (Media, bool) {
	kind := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
	width := int(item.Get("width").Int())
	height := int(item.Get("height").Int())
	mediaID := strings.TrimSpace(item.Get("id").String())
	switch kind {
	case "photo":
		rawURL := strings.TrimSpace(item.Get("url").String())
		if !isTwimgMediaURL(rawURL) {
			return Media{}, false
		}
		media := Media{
			ID:         mediaID,
			Type:       MediaPhoto,
			URL:        rawURL,
			PreviewURL: rawURL,
			BestURL:    rawURL,
			AltText:    html.UnescapeString(strings.TrimSpace(item.Get("altText").String())),
			Width:      width,
			Height:     height,
		}
		if media.ID == "" {
			media.ID = stableMediaID(mediaIdentityURL(media))
		}
		return media, true
	case "video", "gif":
		variants := []MediaVariant{}
		for _, format := range item.Get("formats").Array() {
			rawURL := strings.TrimSpace(format.Get("url").String())
			if !isTwimgMediaURL(rawURL) {
				continue
			}
			container := strings.ToLower(strings.TrimSpace(format.Get("container").String()))
			if container != "" && container != "mp4" {
				continue
			}
			contentType := strings.TrimSpace(format.Get("content_type").String())
			if contentType == "" {
				contentType = "video/mp4"
			}
			variants = append(variants, MediaVariant{
				URL:         rawURL,
				ContentType: contentType,
				Bitrate:     format.Get("bitrate").Int(),
				Quality:     qualityFromURL(rawURL),
			})
		}
		topURL := strings.TrimSpace(item.Get("url").String())
		if len(variants) == 0 && isTwimgMediaURL(topURL) {
			contentType := strings.TrimSpace(item.Get("format").String())
			if contentType == "" {
				contentType = "video/mp4"
			}
			variants = append(variants, MediaVariant{
				URL:         topURL,
				ContentType: contentType,
				Quality:     qualityFromURL(topURL),
			})
		}
		best := BestVariant(variants)
		bestURL := best.URL
		if bestURL == "" {
			if !isTwimgMediaURL(topURL) {
				return Media{}, false
			}
			bestURL = topURL
		}
		thumbnailURL := strings.TrimSpace(item.Get("thumbnail_url").String())
		if !isTwimgMediaURL(thumbnailURL) {
			thumbnailURL = ""
		}
		mediaType := MediaVideo
		if kind == "gif" {
			mediaType = MediaGIF
		}
		media := Media{
			ID:         mediaID,
			Type:       mediaType,
			URL:        thumbnailURL,
			PreviewURL: thumbnailURL,
			BestURL:    bestURL,
			Width:      width,
			Height:     height,
			Variants:   variants,
		}
		if media.ID == "" {
			media.ID = stableMediaID(mediaIdentityURL(media))
		}
		return media, true
	default:
		return Media{}, false
	}
}

func fxTwitterPoll(poll gjson.Result) *TweetPoll {
	if !poll.IsObject() {
		return nil
	}
	choices := make([]PollChoice, 0, 4)
	var total int64
	for _, choice := range poll.Get("choices").Array() {
		label := html.UnescapeString(strings.TrimSpace(choice.Get("label").String()))
		if label == "" {
			continue
		}
		votes := choice.Get("count").Int()
		if votes < 0 {
			votes = 0
		}
		total += votes
		choices = append(choices, PollChoice{Label: label, Votes: votes})
	}
	if len(choices) == 0 {
		return nil
	}
	if reported := poll.Get("total_votes").Int(); reported > 0 {
		total = reported
	}
	return &TweetPoll{
		EndDatetime: strings.TrimSpace(poll.Get("ends_at").String()),
		TotalVotes:  total,
		Choices:     choices,
	}
}

func fxTwitterMetrics(tweet gjson.Result) *TweetMetrics {
	likes := tweet.Get("likes").Int()
	retweets := firstInt(tweet.Get("retweets"), tweet.Get("reposts"))
	replies := tweet.Get("replies").Int()
	bookmarks := tweet.Get("bookmarks").Int()
	views := tweet.Get("views").Int()
	if likes <= 0 && retweets <= 0 && replies <= 0 && bookmarks <= 0 && views <= 0 {
		return nil
	}
	return &TweetMetrics{
		Likes:     max(0, likes),
		Retweets:  max(0, retweets),
		Replies:   max(0, replies),
		Bookmarks: max(0, bookmarks),
		Views:     max(0, views),
	}
}
