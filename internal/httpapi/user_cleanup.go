package httpapi

import (
	"errors"
	"net/http"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// listArchivedUsers 返回合并后的归档用户列表（推文作者 + 媒体库账号 + 用户元信息）。
func (s *Server) listArchivedUsers(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	search := strings.TrimSpace(query.Get("q"))
	sortOrder := strings.TrimSpace(query.Get("sort"))
	switch sortOrder {
	case "", "latest_desc", "bytes_desc", "tweets_desc":
	default:
		sortOrder = "latest_desc"
	}
	page := parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize := parsePositiveInt(r, "pageSize", 50, 1, 200)
	items, total, err := s.store.ListArchivedUsers(r.Context(), search, sortOrder, page, pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if items == nil {
		items = []storage.ArchivedUserSummary{}
	}
	totalPages := max(1, (total+pageSize-1)/pageSize)
	if page > totalPages {
		page = totalPages
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"pagination": storage.Pagination{
			Page:       page,
			PageSize:   pageSize,
			Total:      total,
			TotalPages: totalPages,
		},
	})
}

// previewUserCleanup 返回清理预览（统计、活跃任务冲突、命中的定时计划）。
func (s *Server) previewUserCleanup(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	user := strings.TrimSpace(query.Get("user"))
	userID := strings.TrimSpace(query.Get("userId"))
	preview, err := s.store.PreviewUserCleanup(r.Context(), user, userID)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

// cleanupUserData 执行按用户清理；存在活跃任务冲突时返回 409 与冲突任务列表。
func (s *Server) cleanupUserData(w http.ResponseWriter, r *http.Request) {
	var req struct {
		User        string `json:"user"`
		UserID      string `json:"userId"`
		DeleteFiles *bool  `json:"deleteFiles"`
		ResetSync   *bool  `json:"resetSync"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	deleteFiles := true
	resetSync := true
	if req.DeleteFiles != nil {
		deleteFiles = *req.DeleteFiles
	}
	if req.ResetSync != nil {
		resetSync = *req.ResetSync
	}
	result, err := s.store.CleanupUserData(r.Context(), storage.UserCleanupOptions{
		User:        strings.TrimSpace(req.User),
		UserID:      strings.TrimSpace(req.UserID),
		DeleteFiles: deleteFiles,
		ResetSync:   resetSync,
	})
	if err != nil {
		var conflict *storage.UserCleanupConflictError
		if errors.As(err, &conflict) {
			activeJobs := conflict.ActiveJobs
			if activeJobs == nil {
				activeJobs = []storage.UserCleanupJobRef{}
			}
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":      conflict.Error(),
				"activeJobs": activeJobs,
			})
			return
		}
		writeStorageError(w, err)
		return
	}
	changed := result.DeletedTweets > 0 || result.DeletedDownloads > 0 ||
		result.DeletedLocalFiles > 0 || result.DeletedOrphanFiles > 0 ||
		result.DeletedRemoteAssets > 0 || result.DeletedFailedTweets > 0 ||
		result.ResetSync
	if changed {
		s.publish(s.withMeta(r.Context(), jobs.Event{Type: "archive.user_cleaned", Payload: result}))
	}
	writeJSON(w, http.StatusOK, result)
}
