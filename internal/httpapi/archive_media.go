package httpapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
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
	result, err := s.store.ListArchivedMedia(r.Context(), q.Get("tweetId"), q.Get("author"), q.Get("search"), status, page, pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type archivedMediaDownloadRequest struct {
	Items []struct {
		TweetID string `json:"tweetId"`
		MediaID string `json:"mediaId"`
	} `json:"items"`
}

func (s *Server) downloadArchivedMedia(w http.ResponseWriter, r *http.Request) {
	var request archivedMediaDownloadRequest
	if err := decodeJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(request.Items) == 0 || len(request.Items) > 100 {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("请选择 1 到 100 个媒体"))
		return
	}
	seen := make(map[string]struct{}, len(request.Items))
	created := make([]storage.Job, 0, len(request.Items))
	for _, item := range request.Items {
		tweetID, mediaID := strings.TrimSpace(item.TweetID), strings.TrimSpace(item.MediaID)
		if tweetID == "" || mediaID == "" {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("媒体标识不能为空"))
			return
		}
		key := tweetID + "\x00" + mediaID
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		_, media, _, err := s.store.ArchivedMediaForDownload(r.Context(), tweetID, mediaID)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("媒体不存在", err))
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		mediaURL := strings.TrimSpace(parser.MediaDownloadURL(media))
		if mediaURL == "" {
			writeError(w, http.StatusUnprocessableEntity, storage.ErrValidation("媒体没有可下载地址"))
			return
		}
		mediaURL = downloader.NormalizeMediaURL(mediaURL)
		if copies, err := s.store.FindDownloadsByMediaKey(r.Context(), downloader.MediaIdentity(mediaURL), 1); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		} else if len(copies) > 0 {
			continue
		}
		active, err := s.store.HasActiveMediaURLJob(r.Context(), mediaURL)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if active {
			continue
		}
		job, err := s.store.CreateJob(r.Context(), storage.JobKindMediaURL, mediaURL, "媒体库补下载")
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		created = append(created, job)
	}
	for _, job := range created {
		s.publish(s.withMeta(r.Context(), jobs.Event{Type: "job.created", JobID: job.ID, Payload: job}))
	}
	if len(created) > 0 && s.manager != nil {
		s.manager.Notify()
	}
	writeJSON(w, http.StatusCreated, map[string]any{"jobs": created})
}
