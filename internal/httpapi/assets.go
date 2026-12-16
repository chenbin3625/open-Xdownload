package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/go-chi/chi/v5"
	"github.com/minio/minio-go/v7"
)

const mediaContentSecurityPolicy = "default-src 'none'; media-src 'self'; img-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func setMediaSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", mediaContentSecurityPolicy)
}

func (s *Server) getStorage(w http.ResponseWriter, r *http.Request) {
	d, err := s.store.GetStorageDocument(r.Context())
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, d.Redacted())
}
func (s *Server) updateStorage(w http.ResponseWriter, r *http.Request) {
	var document config.StorageDocument
	if err := decodeJSON(w, r, &document); err != nil {
		writeError(w, 400, err)
		return
	}
	stored, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, 500, err)
		return
	}
	existing, err := s.store.GetStorageDocument(r.Context())
	if err != nil {
		writeError(w, 500, err)
		return
	}
	allowedRoots := storageAllowedRoots(stored, existing)
	for i := range document.Targets {
		if document.Targets[i].Type != "local" && document.Targets[i].Type != "nas" {
			continue
		}
		// Normalize Root in-place so the exact string validated here is persisted by SaveStorageDocument.
		document.Targets[i].Root = strings.TrimSpace(document.Targets[i].Root)
		if err := validateDownloadDir(document.Targets[i].Root, allowedRoots); err != nil {
			writeError(w, http.StatusBadRequest, storage.ErrValidation(err.Error()))
			return
		}
	}
	d, err := s.store.SaveStorageDocument(r.Context(), document)
	if err != nil {
		var validation *storage.UserFacingError
		if errors.As(err, &validation) {
			writeError(w, validation.Status, err)
		} else {
			writeError(w, 500, err)
		}
		return
	}
	s.invalidateRootCache()
	writeJSON(w, 200, d.Redacted())
}

func storageAllowedRoots(stored config.AppConfig, existing config.StorageDocument) []string {
	roots := localDirectoryAllowedRoots(stored)
	for _, target := range existing.Targets {
		root := strings.TrimSpace(target.Root)
		if (target.Type == "local" || target.Type == "nas") && root != "" && !unsafeDownloadRoot(root) {
			roots = append(roots, root)
		}
	}
	if extra := strings.TrimSpace(os.Getenv("OPEN_XDOWNLOAD_ALLOWED_STORAGE_ROOTS")); extra != "" {
		for _, root := range filepath.SplitList(extra) {
			root = strings.TrimSpace(root)
			if root != "" && filepath.IsAbs(root) && !unsafeDownloadRoot(root) {
				roots = append(roots, root)
			}
		}
	}
	return roots
}
func (s *Server) previewStoragePath(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Document  config.StorageDocument `json:"document"`
		Kind      config.AssetKind       `json:"kind"`
		Tweet     parser.TweetData       `json:"tweet"`
		Media     parser.Media           `json:"media"`
		Index     int                    `json:"index"`
		Extension string                 `json:"extension"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, 400, err)
		return
	}
	if err := req.Document.Validate(); err != nil {
		writeError(w, 400, err)
		return
	}
	rule, target, err := req.Document.Rule(req.Kind)
	if err != nil {
		writeError(w, 400, err)
		return
	}
	key, err := filestore.TemplatePath(rule, req.Kind, req.Tweet, req.Media, req.Index, req.Extension)
	if err != nil {
		writeError(w, 400, err)
		return
	}
	location := target.Root + "/" + key
	if target.Type == "s3" {
		location = "s3://" + target.Bucket + "/" + key
	}
	writeJSON(w, 200, map[string]string{"key": key, "location": location})
}
func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request) {
	s.serveAssetID(w, r, chi.URLParam(r, "assetID"))
}
func (s *Server) serveAssetID(w http.ResponseWriter, r *http.Request, id string) {
	_ = s.serveAssetIDResult(w, r, id, true)
}

func (s *Server) getStorageVersionCached(ctx context.Context, version int64) (config.StorageDocument, error) {
	s.storageVerMu.RLock()
	if doc, ok := s.storageVersions[version]; ok {
		s.storageVerMu.RUnlock()
		return doc, nil
	}
	s.storageVerMu.RUnlock()

	doc, err := s.store.GetStorageVersion(ctx, version)
	if err != nil {
		return config.StorageDocument{}, err
	}
	s.storageVerMu.Lock()
	if s.storageVersions == nil {
		s.storageVersions = make(map[int64]config.StorageDocument)
	}
	if len(s.storageVersions) >= 256 {
		clear(s.storageVersions)
	}
	s.storageVersions[version] = doc
	s.storageVerMu.Unlock()
	return doc, nil
}

// openAssetByID resolves an asset's versioned storage target and opens it,
// rejecting objects whose size no longer matches the record. On failure it
// returns the HTTP status that the single-file endpoint reports.
func (s *Server) openAssetByID(ctx context.Context, id string) (storage.Asset, io.ReadSeekCloser, int, error) {
	a, err := s.store.GetAsset(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return a, nil, http.StatusNotFound, fmt.Errorf("asset not found")
		}
		return a, nil, http.StatusInternalServerError, err
	}
	d, err := s.getStorageVersionCached(ctx, a.PolicyVersion)
	if err != nil {
		return a, nil, http.StatusInternalServerError, err
	}
	var target config.StorageTarget
	for _, t := range d.Targets {
		if t.ID == a.TargetID && t.Version == a.TargetVersion {
			target = t
			break
		}
	}
	if target.ID == "" {
		return a, nil, http.StatusInternalServerError, fmt.Errorf("asset target version not found")
	}
	file, size, err := filestore.OpenAsset(ctx, target, a.Key)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, os.ErrNotExist) || minio.ToErrorResponse(err).StatusCode == 404 {
			status = http.StatusNotFound
		}
		return a, nil, status, &storage.UserFacingError{Status: status, Message: "asset unavailable", Cause: err}
	}
	if size != a.Size {
		_ = file.Close()
		return a, nil, http.StatusConflict, fmt.Errorf("asset size changed")
	}
	return a, file, http.StatusOK, nil
}

// serveAssetIDResult writes an asset response and reports whether bytes were
// served. Download records can retain a legacy local path, so callers that
// have a fallback must be able to try that path when the versioned asset is
// missing or temporarily unavailable.
func (s *Server) serveAssetIDResult(w http.ResponseWriter, r *http.Request, id string, writeErrors bool) bool {
	a, file, status, err := s.openAssetByID(r.Context(), id)
	if err != nil {
		if writeErrors {
			writeError(w, status, err)
		}
		return false
	}
	defer file.Close()
	if contentType := strings.TrimSpace(a.ContentType); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if contentHash := strings.TrimSpace(a.ContentHash); contentHash != "" && !strings.ContainsAny(contentHash, "\"\r\n") {
		w.Header().Set("ETag", `"`+contentHash+`"`)
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Disposition", `inline`)
	setMediaSecurityHeaders(w)
	http.ServeContent(w, r, path.Base(a.Key), a.CreatedAt, file)
	return true
}
func (s *Server) serveDownloadAsset(w http.ResponseWriter, r *http.Request, id int64, preview bool) bool {
	assets, err := s.store.DownloadAssets(r.Context(), id)
	if err != nil {
		writeError(w, 500, err)
		return true
	}
	kinds := []config.AssetKind{config.AssetImage, config.AssetVideo}
	if preview {
		// Derived thumbnails are no longer generated. An image can still be
		// previewed from its original asset; videos use the remote poster fallback.
		kinds = []config.AssetKind{config.AssetImage}
	}
	for _, kind := range kinds {
		if assetID := assets[kind]; assetID != "" {
			if s.serveAssetIDResult(w, r, assetID, false) {
				return true
			}
		}
	}
	return false
}
func (s *Server) enrichAssetURLs(r *http.Request, records []storage.DownloadRecord) {
	if len(records) == 0 {
		return
	}
	ids := make([]int64, len(records))
	for i := range records {
		ids[i] = records[i].ID
	}
	assetsByID, err := s.store.DownloadAssetsBatch(r.Context(), ids)
	if err != nil {
		return
	}
	applyAssetURLs(records, assetsByID)
}

func applyAssetURLs(records []storage.DownloadRecord, assetsByID map[int64]map[config.AssetKind]string) {
	for i := range records {
		assets := assetsByID[records[i].ID]
		records[i].AssetURLs = map[config.AssetKind]string{}
		for kind := range assets {
			// Download/preview endpoints retain the legacy FilePath fallback when
			// an asset object was removed or its historical target is unavailable.
			if kind == config.AssetImage || kind == config.AssetVideo {
				records[i].AssetURLs[kind] = "/api/library/downloads/" + strconv.FormatInt(records[i].ID, 10) + "/file"
			}
		}
		for _, kind := range []config.AssetKind{config.AssetImage, config.AssetVideo} {
			if id := assets[kind]; id != "" {
				records[i].FileURL = "/api/library/downloads/" + strconv.FormatInt(records[i].ID, 10) + "/file"
				break
			}
		}
	}
}

func (s *Server) migrateStorage(w http.ResponseWriter, r *http.Request) {
	document, err := s.store.GetStorageDocument(r.Context())
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if !document.Enabled {
		writeError(w, 400, fmt.Errorf("请先启用分类存储"))
		return
	}
	created, err := s.store.CreateJobs(r.Context(), []storage.JobDraft{{
		Kind:   storage.JobKindAssetMigration,
		Input:  "historical-assets",
		Title:  "历史资源迁移",
		Source: storage.JobSourceMaintenance,
	}})
	if err != nil {
		var validation *storage.UserFacingError
		if errors.As(err, &validation) {
			writeError(w, validation.Status, err)
			return
		}
		writeError(w, 500, err)
		return
	}
	if len(created) == 0 {
		writeError(w, http.StatusConflict, &storage.UserFacingError{Status: http.StatusConflict, Message: "历史资源迁移任务已在队列中"})
		return
	}
	job := created[0]
	s.manager.Notify()
	s.publish(s.withMeta(r.Context(), jobs.Event{Type: "job.created", JobID: job.ID, Payload: job}))
	writeJSON(w, 201, job)
}
