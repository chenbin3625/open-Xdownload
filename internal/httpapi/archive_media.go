package httpapi

import (
	"net/http"
	"strings"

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
	jobID := int64(parsePositiveInt(r, "jobId", 0, 1, 2147483647))
	result, err := s.store.ListArchivedMedia(r.Context(), q.Get("tweetId"), jobID, q.Get("author"), q.Get("search"), status, page, pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) downloadArchivedMedia(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Items []storage.ArchivedMediaSelection `json:"items"`
	}
	if err := decodeJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	created, err := s.store.EnqueueArchivedMediaDownloads(r.Context(), request.Items)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if len(created) > 0 && s.manager != nil {
		s.manager.Notify()
	}
	writeJSON(w, http.StatusCreated, map[string]any{"jobs": created})
}
