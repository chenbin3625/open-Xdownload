package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

// configExportProxy 是配置导出中的代理记录。URL 为脱敏值（不含密码），导入时按脱敏
// 地址匹配已有代理；无法还原凭据的新代理会被跳过并在结果中计数。
type configExportProxy struct {
	Name              string `json:"name"`
	URL               string `json:"url"`
	API               bool   `json:"api"`
	Media             bool   `json:"media"`
	IsDefault         bool   `json:"isDefault"`
	Enabled           bool   `json:"enabled"`
	TrafficLimitBytes int64  `json:"trafficLimitBytes"`
	ResetDay          int    `json:"resetDay"`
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
	Proxies              []configExportProxy       `json:"proxies,omitempty"`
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
	proxies, _ := s.store.ListProxies(r.Context())
	exportProxies := make([]configExportProxy, 0, len(proxies))
	for _, p := range proxies {
		exportProxies = append(exportProxies, configExportProxy{
			Name:              p.Name,
			URL:               config.RedactURLUserinfo(p.URL),
			API:               p.API,
			Media:             p.Media,
			IsDefault:         p.IsDefault,
			Enabled:           p.Enabled,
			TrafficLimitBytes: p.TrafficLimitBytes,
			ResetDay:          p.ResetDay,
		})
	}
	bundle := configExportBundle{
		Version:              2,
		ExportedAt:           time.Now().UTC(),
		ArchiveFilter:        cfg.ArchiveFilter,
		WriteMetadataSidecar: cfg.WriteMetadataSidecar,
		OfflineThumbnails:    cfg.OfflineThumbnails,
		Schedules:            schedules,
		Tags:                 tags,
		Collections:          collections,
		Proxies:              exportProxies,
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
	createdProxies, updatedProxies, skippedProxies := 0, 0, 0
	if len(bundle.Proxies) > 0 {
		var proxyErr error
		createdProxies, updatedProxies, skippedProxies, proxyErr = s.importProxies(r.Context(), bundle.Proxies)
		if proxyErr != nil {
			writeStorageError(w, proxyErr)
			return
		}
		if createdProxies+updatedProxies > 0 {
			s.afterProxyChange(r.Context())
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
		"createdProxies":     createdProxies,
		"updatedProxies":     updatedProxies,
		"skippedProxies":     skippedProxies,
		"backupDir":          filepath.Base(s.store.DataDir()),
	})
}

// importProxies 把配置导出里的代理合并进当前代理列表：按脱敏地址匹配已有代理并更新
// 名称/用途/上限/默认标记（保留库内密码）；匹配不到且地址含脱敏占位符的新代理无法还原
// 凭据，跳过并计数；其余新建。
func (s *Server) importProxies(ctx context.Context, exported []configExportProxy) (created, updated, skipped int, err error) {
	existing, err := s.store.ListProxies(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, item := range exported {
		rawURL := strings.TrimSpace(item.URL)
		if rawURL == "" {
			skipped++
			continue
		}
		var matched *storage.Proxy
		for i := range existing {
			if existing[i].URL == rawURL || config.RedactURLUserinfo(existing[i].URL) == rawURL {
				matched = &existing[i]
				break
			}
		}
		if matched != nil {
			api, media, isDefault, enabled := item.API, item.Media, item.IsDefault, item.Enabled
			name, limit, resetDay := item.Name, item.TrafficLimitBytes, item.ResetDay
			if _, updateErr := s.store.UpdateProxy(ctx, matched.ID, storage.ProxyPatch{
				Name:              &name,
				API:               &api,
				Media:             &media,
				IsDefault:         &isDefault,
				Enabled:           &enabled,
				TrafficLimitBytes: &limit,
				ResetDay:          &resetDay,
			}); updateErr != nil {
				skipped++
				continue
			}
			updated++
			continue
		}
		if strings.Contains(rawURL, config.SecretPlaceholder) {
			// 导出脱敏后的新代理没有可用密码，跳过而不是写入不可用的代理。
			skipped++
			continue
		}
		p := storage.Proxy{
			Name:              item.Name,
			URL:               rawURL,
			API:               item.API,
			Media:             item.Media,
			IsDefault:         item.IsDefault,
			Enabled:           item.Enabled,
			TrafficLimitBytes: item.TrafficLimitBytes,
			ResetDay:          item.ResetDay,
		}
		if createdProxy, createErr := s.store.CreateProxy(ctx, p); createErr == nil {
			existing = append(existing, createdProxy)
			created++
		} else {
			skipped++
		}
	}
	return created, updated, skipped, nil
}
