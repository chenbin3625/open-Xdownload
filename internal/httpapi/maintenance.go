package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func (s *Server) getMaintenanceStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.GetStorageStats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (s *Server) scanMaintenance(w http.ResponseWriter, r *http.Request) {
	res, err := s.store.ScanMaintenance(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) cleanupMaintenance(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	res, err := s.store.RunMaintenanceCleanup(r.Context(), req.Action)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) downloadBackup(w http.ResponseWriter, r *http.Request) {
	if !s.backupRunning.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, &storage.UserFacingError{
			Status:  http.StatusConflict,
			Message: "数据库备份正在进行中，请稍后再试",
		})
		return
	}
	defer s.backupRunning.Store(false)

	tmpFile, err := os.CreateTemp(s.store.DataDir(), "open-xdownload-backup-*.db")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	if err := s.store.CreateOnlineBackup(r.Context(), tmpPath); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	filename := fmt.Sprintf("open-xdownload-backup-%s.db", time.Now().UTC().Format("2006-01-02"))
	w.Header().Set("Content-Type", "application/x-sqlite3")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	http.ServeContent(w, r, filename, info.ModTime(), f)
}

type configExportBundle struct {
	Version              int                       `json:"version"`
	ExportedAt           time.Time                 `json:"exportedAt"`
	ArchiveFilter        *config.ArchiveFilter     `json:"archiveFilter,omitempty"`
	WriteMetadataSidecar bool                      `json:"writeMetadataSidecar"`
	OfflineThumbnails    bool                      `json:"offlineThumbnails"`
	Schedules            []storage.ArchiveSchedule `json:"schedules"`
	Tags                 []storage.Tag             `json:"tags"`
	Collections          []storage.Collection      `json:"collections"`
}

func (s *Server) exportConfigBundle(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	schedules, err := s.store.ListArchiveSchedules(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	tags, _ := s.store.ListTags(r.Context())
	collections, _ := s.store.ListCollections(r.Context())
	bundle := configExportBundle{
		Version:              1,
		ExportedAt:           time.Now().UTC(),
		ArchiveFilter:        cfg.ArchiveFilter,
		WriteMetadataSidecar: cfg.WriteMetadataSidecar,
		OfflineThumbnails:    cfg.OfflineThumbnails,
		Schedules:            schedules,
		Tags:                 tags,
		Collections:          collections,
	}
	filename := fmt.Sprintf("open-xdownload-config-%s.json", time.Now().UTC().Format("2006-01-02"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(bundle)
}

func (s *Server) importConfigBundle(w http.ResponseWriter, r *http.Request) {
	var bundle struct {
		configExportBundle
		ArchiveFilter        json.RawMessage `json:"archiveFilter"`
		WriteMetadataSidecar json.RawMessage `json:"writeMetadataSidecar"`
		OfflineThumbnails    json.RawMessage `json:"offlineThumbnails"`
	}
	if err := decodeJSON(w, r, &bundle); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	fields := map[string]json.RawMessage{}
	if bundle.WriteMetadataSidecar != nil {
		fields["writeMetadataSidecar"] = bundle.WriteMetadataSidecar
	}
	if bundle.OfflineThumbnails != nil {
		fields["offlineThumbnails"] = bundle.OfflineThumbnails
	}
	// v1 完整导出始终包含两个开关，空过滤器会被 omitempty 省略。
	if bundle.ArchiveFilter != nil || len(fields) == 2 {
		fields["archiveFilter"] = bundle.ArchiveFilter
	}
	if len(fields) > 0 {
		if _, err := s.store.UpdateConfigPatch(r.Context(), fields); err != nil {
			writeStorageError(w, err)
			return
		}
	}
	createdSchedules, createdTags, createdCollections := 0, 0, 0
	for _, sc := range bundle.Schedules {
		sc.ID = 0
		if _, err := s.store.CreateArchiveSchedule(r.Context(), sc); err == nil {
			createdSchedules++
		}
	}
	for _, tg := range bundle.Tags {
		if _, err := s.store.CreateTag(r.Context(), tg.Name, tg.Color); err == nil {
			createdTags++
		}
	}
	for _, col := range bundle.Collections {
		if _, err := s.store.CreateCollection(r.Context(), col.Name, col.Description); err == nil {
			createdCollections++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"createdSchedules":   createdSchedules,
		"createdTags":        createdTags,
		"createdCollections": createdCollections,
		"backupDir":          filepath.Base(s.store.DataDir()),
	})
}
