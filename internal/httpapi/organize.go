package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/go-chi/chi/v5"
)

func (s *Server) removeThumbnails(ids ...int64) {
	if len(ids) == 0 || s.store == nil {
		return
	}
	root, err := os.OpenRoot(s.store.ThumbnailDir())
	if err != nil {
		return
	}
	defer root.Close()
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if err := root.Remove(fmt.Sprintf("%d.jpg", id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("remove thumbnail %d: %v", id, err)
		}
	}
}

func (s *Server) cachedThumbnailIDs() []int64 {
	if s.store == nil {
		return nil
	}
	entries, err := os.ReadDir(s.store.ThumbnailDir())
	if err != nil || len(entries) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		stem, ok := strings.CutSuffix(name, ".jpg")
		if !ok {
			continue
		}
		id, err := strconv.ParseInt(stem, 10, 64)
		if err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *Server) removeDeletedThumbnailIDs(ctx context.Context, candidates []int64) {
	if len(candidates) == 0 || s.store == nil {
		return
	}
	const chunkSize = 500
	var missing []int64
	for start := 0; start < len(candidates); start += chunkSize {
		chunk := candidates[start:min(start+chunkSize, len(candidates))]
		existing, err := s.store.GetDownloadsByIDs(ctx, chunk)
		if err != nil {
			log.Printf("removeDeletedThumbnailIDs: lookup downloads: %v", err)
			return
		}
		present := make(map[int64]struct{}, len(existing))
		for _, rec := range existing {
			present[rec.ID] = struct{}{}
		}
		for _, id := range chunk {
			if _, ok := present[id]; !ok {
				missing = append(missing, id)
			}
		}
	}
	s.removeThumbnails(missing...)
}

func (s *Server) getTweetThread(w http.ResponseWriter, r *http.Request) {
	tweetID := chi.URLParam(r, "tweetID")
	items, err := s.store.ListConversationTweets(r.Context(), tweetID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("推文未归档", err))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.enrichTweetsDownloads(r, items)
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) deleteDownload(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	query := r.URL.Query()
	deleteFiles := parseBoolQuery(query.Get("deleteFiles"))
	deleteTweet := parseBoolQuery(query.Get("deleteTweet"))
	res, err := s.store.DeleteLibraryDownload(r.Context(), id, deleteFiles, deleteTweet)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if res.DeletedRecords > 0 {
		s.removeThumbnails(id)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) batchDeleteDownloads(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs         []int64  `json:"ids"`
		DeleteFiles bool     `json:"deleteFiles"`
		ByPath      bool     `json:"byPath"`
		OrphanPaths []string `json:"orphanPaths"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if count := len(req.IDs) + len(req.OrphanPaths); count == 0 || count > 500 {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("一次可删除 1-500 条媒体记录"))
		return
	}
	if len(req.OrphanPaths) > 0 && !req.ByPath {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("未登记媒体只能按路径删除"))
		return
	}
	var res storage.DeleteResult
	var err error
	if req.ByPath {
		res, err = s.store.DeleteLibraryItems(r.Context(), req.IDs, req.OrphanPaths, req.DeleteFiles)
	} else {
		res, err = s.store.DeleteDownloads(r.Context(), req.IDs, req.DeleteFiles)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if res.DeletedRecords > 0 && len(req.IDs) > 0 {
		s.removeThumbnails(req.IDs...)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) deleteTweet(w http.ResponseWriter, r *http.Request) {
	tweetID := chi.URLParam(r, "tweetID")
	deleteFiles := parseBoolQuery(r.URL.Query().Get("deleteFiles"))
	var dlIDs []int64
	if deleteFiles {
		if tw, err := s.store.GetTweet(r.Context(), tweetID); err == nil {
			for _, dl := range tw.Downloads {
				if dl.ID > 0 {
					dlIDs = append(dlIDs, dl.ID)
				}
			}
		}
	}
	res, err := s.store.DeleteTweets(r.Context(), []string{tweetID}, deleteFiles)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if len(dlIDs) > 0 {
		s.removeThumbnails(dlIDs...)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) batchDeleteTweets(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs         []string            `json:"ids"`
		Filter      *tweetFilterPayload `json:"filter"`
		DeleteAll   bool                `json:"deleteAll"`
		DeleteFiles bool                `json:"deleteFiles"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	hasIDs := len(req.IDs) > 0
	hasFilterMode := req.Filter != nil || req.DeleteAll
	if hasIDs && hasFilterMode {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("不能同时指定推文 ID 列表和筛选条件"))
		return
	}
	if hasFilterMode {
		var filter storage.TweetFilter
		if req.Filter != nil {
			parsed, err := req.Filter.toStorageFilter()
			if err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
			filter = parsed
		}
		if !filter.HasAnyFilter() && !req.DeleteAll {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("未指定筛选条件，如需清空全部归档推文请显式确认"))
			return
		}
		var thumbCandidates []int64
		if req.DeleteFiles {
			thumbCandidates = s.cachedThumbnailIDs()
		}
		res, err := s.store.DeleteTweetsByFilter(r.Context(), filter, req.DeleteFiles)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if res.DeletedRecords > 0 && len(thumbCandidates) > 0 {
			s.removeDeletedThumbnailIDs(r.Context(), thumbCandidates)
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > 500 {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("一次可删除 1-500 条推文"))
		return
	}
	var thumbCandidates []int64
	if req.DeleteFiles {
		thumbCandidates = s.cachedThumbnailIDs()
	}
	res, err := s.store.DeleteTweets(r.Context(), req.IDs, req.DeleteFiles)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if res.DeletedRecords > 0 && len(thumbCandidates) > 0 {
		s.removeDeletedThumbnailIDs(r.Context(), thumbCandidates)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) setTweetStar(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Starred bool `json:"starred"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.store.SetTweetStarred(r.Context(), chi.URLParam(r, "tweetID"), req.Starred); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"starred": req.Starred})
}

func (s *Server) setDownloadStar(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Starred bool `json:"starred"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.store.SetDownloadStarred(r.Context(), id, req.Starred); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"starred": req.Starred})
}
