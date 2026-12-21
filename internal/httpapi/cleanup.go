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
		writeError(w, http.StatusInternalServerError, err)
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
		writeError(w, http.StatusInternalServerError, err)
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
	// 与 storage.normalizeCleanupRequest 保持一致的模式归一化，防止 "CACHE"/" cache "
	// 绕过 VACUUM 与在线备份的互斥锁。
	mode := strings.ToLower(strings.TrimSpace(string(req.Mode)))
	isVacuum := mode == string(storage.CleanupModeCache) && cleanupHasCacheTarget(req.CacheTargets, "vacuum")
	release, conflictMsg := s.tryBeginCleanup(isVacuum)
	if release == nil {
		writeError(w, http.StatusConflict, &storage.UserFacingError{
			Status:  http.StatusConflict,
			Message: conflictMsg,
		})
		return
	}
	defer release()
	result, err := s.store.ExecuteStorageCleanup(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if s.eventBus != nil && s.eventBus.HasSubscribers() {
		s.publish(s.withMeta(r.Context(), jobs.Event{Type: "storage.cleaned", Payload: result}))
	}
	writeJSON(w, http.StatusOK, result)
}
