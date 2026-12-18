package httpapi

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/go-chi/chi/v5"
)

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
	deleteFiles := query.Get("deleteFiles") == "1" || query.Get("deleteFiles") == "true"
	deleteTweet := query.Get("deleteTweet") == "1" || query.Get("deleteTweet") == "true"
	res, err := s.store.DeleteLibraryDownload(r.Context(), id, deleteFiles, deleteTweet)
	if err != nil {
		writeStorageError(w, err)
		return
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
		writeStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) deleteTweet(w http.ResponseWriter, r *http.Request) {
	tweetID := chi.URLParam(r, "tweetID")
	deleteFiles := r.URL.Query().Get("deleteFiles") == "1" || r.URL.Query().Get("deleteFiles") == "true"
	res, err := s.store.DeleteTweets(r.Context(), []string{tweetID}, deleteFiles)
	if err != nil {
		writeStorageError(w, err)
		return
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
		res, err := s.store.DeleteTweetsByFilter(r.Context(), filter, req.DeleteFiles)
		if err != nil {
			writeStorageError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > 500 {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("一次可删除 1-500 条推文"))
		return
	}
	res, err := s.store.DeleteTweets(r.Context(), req.IDs, req.DeleteFiles)
	if err != nil {
		writeStorageError(w, err)
		return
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
		writeStorageError(w, err)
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
		writeStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"starred": req.Starred})
}
