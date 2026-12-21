package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func (s *Server) listArchivedMedia(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && status != "missing" && status != "downloaded" {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的媒体状态"))
		return
	}
	page := parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize := parsePositiveInt(r, "pageSize", 60, 1, 200)
	var jobID int64
	if raw := strings.TrimSpace(q.Get("jobId")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的任务 ID"))
			return
		}
		jobID = parsed
	}
	result, err := s.store.ListArchivedMedia(r.Context(), q.Get("tweetId"), jobID, q.Get("author"), q.Get("search"), status, page, pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) downloadArchivedMedia(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Items  []storage.ArchivedMediaSelection `json:"items"`
		Filter *storage.ArchivedMediaFilter     `json:"filter"`
	}
	if err := decodeJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if request.Filter != nil {
		if len(request.Items) > 0 {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("不能同时提交媒体列表和筛选条件"))
			return
		}
		if request.Filter.JobID < 0 {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("任务 ID 无效"))
			return
		}
		result, err := s.store.EnqueueArchivedMediaDownloadsByFilter(r.Context(), *request.Filter)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if len(result.Jobs) > 0 {
			if s.manager != nil {
				s.manager.Notify()
			}
			if s.eventBus != nil && s.eventBus.HasSubscribers() {
				s.publish(s.withMeta(r.Context(), jobs.Event{Type: "jobs.created", Payload: result.Jobs}))
			}
		}
		writeJSON(w, http.StatusCreated, result)
		return
	}
	created, err := s.store.EnqueueArchivedMediaDownloads(r.Context(), request.Items)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if len(created) > 0 {
		if s.manager != nil {
			s.manager.Notify()
		}
		if s.eventBus != nil && s.eventBus.HasSubscribers() {
			s.publish(s.withMeta(r.Context(), jobs.Event{Type: "jobs.created", Payload: created}))
		}
	}
	writeJSON(w, http.StatusCreated, map[string]any{"jobs": created})
}
