package httpapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/go-chi/chi/v5"
)

func parseTweetDateRange(fromRaw, toRaw string) (string, string, error) {
	var fromDate, toDate time.Time
	if raw := strings.TrimSpace(fromRaw); raw != "" {
		date, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return "", "", storage.ErrValidation("无效的日期")
		}
		fromDate = date
	}
	if raw := strings.TrimSpace(toRaw); raw != "" {
		date, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return "", "", storage.ErrValidation("无效的日期")
		}
		toDate = date
	}
	if !fromDate.IsZero() && !toDate.IsZero() && fromDate.After(toDate) {
		return "", "", storage.ErrValidation("开始日期不能晚于结束日期")
	}
	var fromOut, toOut string
	if !fromDate.IsZero() {
		fromOut = fromDate.Format(time.RFC3339)
	}
	if !toDate.IsZero() {
		toOut = toDate.AddDate(0, 0, 1).Format(time.RFC3339)
	}
	return fromOut, toOut, nil
}

type tweetFilterPayload struct {
	Search         string `json:"search"`
	Author         string `json:"author"`
	MediaType      string `json:"mediaType"`
	ID             string `json:"id"`
	ConversationID string `json:"conversationId"`
	Retweets       string `json:"retweets"`
	From           string `json:"from"`
	To             string `json:"to"`
	JobID          int64  `json:"jobId"`
	Starred        *bool  `json:"starred"`
	TagID          int64  `json:"tagId"`
	CollectionID   int64  `json:"collectionId"`
}

func (p tweetFilterPayload) toStorageFilter() (storage.TweetFilter, error) {
	filter := storage.TweetFilter{
		Search:         strings.TrimSpace(p.Search),
		Author:         strings.TrimSpace(p.Author),
		MediaType:      strings.TrimSpace(p.MediaType),
		ID:             strings.TrimSpace(p.ID),
		ConversationID: strings.TrimSpace(p.ConversationID),
		Retweets:       strings.TrimSpace(p.Retweets),
		Starred:        p.Starred,
	}
	if filter.Retweets != "" && filter.Retweets != "exclude" && filter.Retweets != "only" {
		return filter, storage.ErrValidation("无效的转推筛选")
	}
	fromOut, toOut, err := parseTweetDateRange(p.From, p.To)
	if err != nil {
		return filter, err
	}
	filter.From = fromOut
	filter.To = toOut
	if p.JobID < 0 {
		return filter, storage.ErrValidation("无效的任务 ID")
	}
	filter.JobID = p.JobID
	if p.TagID > 0 {
		filter.TagID = p.TagID
	}
	if p.CollectionID > 0 {
		filter.CollectionID = p.CollectionID
	}
	return filter, nil
}

func parseTweetFilterFromRequest(r *http.Request) (storage.TweetFilter, error) {
	q := r.URL.Query()
	filter := storage.TweetFilter{
		Search:         q.Get("search"),
		Author:         q.Get("author"),
		MediaType:      q.Get("mediaType"),
		ID:             q.Get("id"),
		ConversationID: q.Get("conversationId"),
		Page:           parsePositiveInt(r, "page", 1, 1, 1000000),
		PageSize:       parsePositiveInt(r, "pageSize", 20, 1, 100),
	}
	filter.Sort = q.Get("sort")
	switch filter.Sort {
	case "", "desc", "asc", "likes_desc", "retweets_desc", "views_desc":
	default:
		return filter, storage.ErrValidation("无效的排序方式")
	}
	filter.Retweets = q.Get("retweets")
	if filter.Retweets != "" && filter.Retweets != "exclude" && filter.Retweets != "only" {
		return filter, storage.ErrValidation("无效的转推筛选")
	}
	fromOut, toOut, err := parseTweetDateRange(q.Get("from"), q.Get("to"))
	if err != nil {
		return filter, err
	}
	filter.From = fromOut
	filter.To = toOut
	if rawJobID := q.Get("jobId"); rawJobID != "" {
		jobID, err := strconv.ParseInt(rawJobID, 10, 64)
		if err != nil || jobID <= 0 {
			return filter, storage.ErrValidation("无效的任务 ID")
		}
		filter.JobID = jobID
	}
	if rawStarred := q.Get("starred"); rawStarred != "" {
		v := rawStarred == "1" || rawStarred == "true"
		filter.Starred = &v
	}
	if rawTag := q.Get("tagId"); rawTag != "" {
		if tagID, err := strconv.ParseInt(rawTag, 10, 64); err == nil && tagID > 0 {
			filter.TagID = tagID
		}
	}
	if rawCol := q.Get("collectionId"); rawCol != "" {
		if colID, err := strconv.ParseInt(rawCol, 10, 64); err == nil && colID > 0 {
			filter.CollectionID = colID
		}
	}
	return filter, nil
}

func (s *Server) listTweets(w http.ResponseWriter, r *http.Request) {
	filter, err := parseTweetFilterFromRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// 游标只在列表接口解析：导出、RSS 复用 parseTweetFilterFromRequest，但仍走页码分页。
	if q := r.URL.Query(); q.Has("cursor") {
		filter.CursorMode = true
		filter.Cursor = q.Get("cursor")
		// at=YYYY-MM：时间导航跳转，从该年月开始返回第一页；带 cursor 的后续页忽略它。
		if raw := strings.TrimSpace(q.Get("at")); raw != "" && filter.Cursor == "" {
			month, err := time.Parse("2006-01", raw)
			if err != nil {
				writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的年月"))
				return
			}
			filter.AnchorMonth = month
		}
	}
	page, err := s.store.ListTweets(r.Context(), filter)
	if err != nil {
		var uf *storage.UserFacingError
		if errors.As(err, &uf) {
			writeError(w, uf.Status, err)
			return
		}
		writeError(w, 500, err)
		return
	}
	s.enrichTweetsDownloads(r, page.Items)
	if filter.CursorMode {
		writeJSON(w, 200, cursorTweetPage{TweetPage: page, NextCursor: page.NextCursor, HasMore: page.HasMore})
		return
	}
	writeJSON(w, 200, page)
}

// listTweetMonths 按与列表相同的筛选条件返回每个发布年月的推文数，供时间导航使用。
func (s *Server) listTweetMonths(w http.ResponseWriter, r *http.Request) {
	filter, err := parseTweetFilterFromRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	months, err := s.store.ListTweetMonths(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": months})
}

// cursorTweetPage 是游标模式的响应：在 {items, pagination} 之上增加 nextCursor/hasMore。
type cursorTweetPage struct {
	storage.TweetPage
	NextCursor string `json:"nextCursor"`
	HasMore    bool   `json:"hasMore"`
}

func (s *Server) listTweetAuthors(w http.ResponseWriter, r *http.Request) {
	authors, err := s.store.ListTweetAuthors(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	q := r.URL.Query()
	if needle := strings.ToLower(strings.TrimSpace(q.Get("q"))); needle != "" {
		filtered := make([]storage.TweetAuthor, 0, min(len(authors), 100))
		for _, a := range authors {
			if strings.Contains(strings.ToLower(a.Value), needle) ||
				strings.Contains(strings.ToLower(a.Label), needle) {
				filtered = append(filtered, a)
			}
		}
		authors = filtered
	}
	offset := parsePositiveInt(r, "offset", 0, 0, len(authors))
	authors = authors[offset:]
	if rawLimit := q.Get("limit"); rawLimit != "" {
		limit := parsePositiveInt(r, "limit", 100, 1, 500)
		if len(authors) > limit {
			authors = authors[:limit]
		}
	}
	writeJSON(w, http.StatusOK, authors)
}

func (s *Server) enrichDownloads(r *http.Request, records []storage.DownloadRecord) {
	for i := range records {
		records[i].FileURL = "/api/library/downloads/" + strconv.FormatInt(records[i].ID, 10) + "/file"
	}
	s.enrichAssetURLs(r, records)
}

func (s *Server) enrichTweetsDownloads(r *http.Request, tweets []storage.ArchivedTweet) {
	var ids []int64
	for i := range tweets {
		for j := range tweets[i].Downloads {
			rec := &tweets[i].Downloads[j]
			rec.FileURL = "/api/library/downloads/" + strconv.FormatInt(rec.ID, 10) + "/file"
			if rec.ID > 0 {
				ids = append(ids, rec.ID)
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	assetsByID, err := s.store.DownloadAssetsBatch(r.Context(), ids)
	if err != nil {
		return
	}
	for i := range tweets {
		if len(tweets[i].Downloads) > 0 {
			applyAssetURLs(tweets[i].Downloads, assetsByID)
		}
	}
}

func (s *Server) getTweet(w http.ResponseWriter, r *http.Request) {
	tweet, err := s.store.GetTweet(r.Context(), chi.URLParam(r, "tweetID"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, 404, storage.ErrNotFound("推文未归档", err))
		} else {
			writeError(w, 500, err)
		}
		return
	}
	s.enrichDownloads(r, tweet.Downloads)
	writeJSON(w, 200, tweet)
}

func (s *Server) tweetProgress(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListTweetSync(r.Context())
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Server) retryTweetMedia(w http.ResponseWriter, r *http.Request) {
	tweet, err := s.store.GetTweet(r.Context(), chi.URLParam(r, "tweetID"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, 404, storage.ErrNotFound("推文未归档", err))
		} else {
			writeError(w, 500, err)
		}
		return
	}
	job, err := s.store.RetryTweetMedia(r.Context(), tweet.ID)
	if err != nil {
		if errors.Is(err, storage.ErrJobRetryBusy) {
			writeError(w, http.StatusConflict, &storage.UserFacingError{Status: http.StatusConflict, Message: "媒体重试任务已在队列中"})
			return
		}
		writeError(w, 500, err)
		return
	}
	s.manager.Notify()
	s.publish(s.withMeta(r.Context(), jobs.Event{Type: "job.created", JobID: job.ID, Payload: job}))
	writeJSON(w, 201, job)
}
