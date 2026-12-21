package httpapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// listJobArchiveRuns 返回用户/关注归档任务的逐用户采集记录（分页）。
func (s *Server) listJobArchiveRuns(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := s.store.GetVisibleJob(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("任务不存在", err))
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	show := r.URL.Query().Get("show")
	switch show {
	case "", "all", "zero", "failed", "no_first":
	default:
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的用户筛选"))
		return
	}
	keyword := strings.TrimSpace(r.URL.Query().Get("q"))
	if characters := []rune(keyword); len(characters) > 120 {
		keyword = string(characters[:120])
	}
	page, err := s.store.ListArchiveRuns(r.Context(), id,
		parsePositiveInt(r, "page", 1, 1, 1000000),
		parsePositiveInt(r, "pageSize", 20, 1, 100),
		storage.ArchiveRunFilter{Keyword: keyword, Show: show})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// listJobArchiveUserHistory 返回该任务某个目标用户的历次（首次 + 增量）归档记录。
func (s *Server) listJobArchiveUserHistory(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := s.store.GetVisibleJob(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("任务不存在", err))
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	userID := strings.TrimSpace(chi.URLParam(r, "userID"))
	if userID == "" {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的用户 ID"))
		return
	}
	items, err := s.store.ListArchiveUserHistory(r.Context(), id, userID, parsePositiveInt(r, "limit", 30, 1, 100))
	if err != nil {
		if storage.IsArchiveRunNotFound(err) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("该任务没有此用户的归档记录", err))
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
