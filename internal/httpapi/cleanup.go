package httpapi

import (
	"net/http"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func (s *Server) getCleanupOptions(w http.ResponseWriter, r *http.Request) {
	options, err := s.store.GetCleanupOptions(r.Context())
	if err != nil {
		writeStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, options)
}

func (s *Server) previewStorageCleanup(w http.ResponseWriter, r *http.Request) {
	var req storage.CleanupRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	preview, err := s.store.PreviewStorageCleanup(r.Context(), req)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func cleanupHasCacheTarget(targets []string, want string) bool {
	for _, target := range targets {
		if strings.EqualFold(strings.TrimSpace(target), want) {
			return true
		}
	}
	return false
}

func (s *Server) executeStorageCleanup(w http.ResponseWriter, r *http.Request) {
	var req storage.CleanupRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if !req.Confirm {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("请确认执行清理操作"))
		return
	}
	if !s.cleanupRunning.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, &storage.UserFacingError{
			Status:  http.StatusConflict,
			Message: "已有存储清理任务正在执行，请稍后再试",
		})
		return
	}
	defer s.cleanupRunning.Store(false)
	if cleanupHasCacheTarget(req.CacheTargets, "vacuum") && s.backupRunning.Load() {
		writeError(w, http.StatusConflict, &storage.UserFacingError{
			Status:  http.StatusConflict,
			Message: "数据库备份正在进行中，请稍后再试",
		})
		return
	}
	result, err := s.store.ExecuteStorageCleanup(r.Context(), req)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	s.publish(s.withMeta(r.Context(), jobs.Event{Type: "storage.cleaned", Payload: result}))
	writeJSON(w, http.StatusOK, result)
}
