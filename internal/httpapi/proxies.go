package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func urlHasMaskedUserinfo(raw string) bool {
	if !strings.Contains(raw, config.SecretPlaceholder) {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return true
	}
	if parsed.User == nil {
		return false
	}
	if strings.Contains(parsed.User.Username(), config.SecretPlaceholder) {
		return true
	}
	if pass, ok := parsed.User.Password(); ok && strings.Contains(pass, config.SecretPlaceholder) {
		return true
	}
	return false
}

// resolveProxyURLSubmission 还原编辑页回传的脱敏代理地址并校验。
// 遇到脱敏占位符时必须与库内当前代理同源且能还原出完整凭据，匹配失败直接报错，
// 绝不静默剥离 userinfo 生成无密代理。该函数供更新代理与账号绑定在事务内调用。
func resolveProxyURLSubmission(submitted, stored string) (string, error) {
	submitted = strings.TrimSpace(submitted)
	if submitted == "" {
		return "", storage.ErrValidation("代理地址不能为空")
	}
	restored := config.RestoreURLUserinfo(submitted, stored)
	if urlHasMaskedUserinfo(submitted) {
		if !config.SameURLAuthority(submitted, stored) {
			return "", storage.ErrValidation("代理地址包含脱敏占位符，与当前代理不匹配，请填写完整地址")
		}
		parsedStored, err := url.Parse(stored)
		if err != nil || parsedStored.User == nil {
			return "", storage.ErrValidation("代理地址包含脱敏占位符，请填写完整凭据")
		}
		if strings.Contains(restored, config.SecretPlaceholder) {
			return "", storage.ErrValidation("代理地址包含脱敏占位符，请填写完整凭据")
		}
	}
	if err := httpx.ValidateProxyURL(restored); err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return "", storage.ErrValidation("代理地址无效")
		}
		return "", storage.ErrValidation(err.Error())
	}
	return restored, nil
}

// proxyView 是代理的对外视图。URL 始终是脱敏值（密码替换为占位符）。
type proxyView struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	URL               string `json:"url"`
	API               bool   `json:"api"`
	Media             bool   `json:"media"`
	IsDefault         bool   `json:"isDefault"`
	Enabled           bool   `json:"enabled"`
	TrafficLimitBytes int64  `json:"trafficLimitBytes"`
	ResetDay          int    `json:"resetDay"`
	UsedBytes         int64  `json:"usedBytes"`
	PeriodStart       string `json:"periodStart"`
	NextResetAt       string `json:"nextResetAt"`
	OverLimit         bool   `json:"overLimit"`
	AccountCount      int    `json:"accountCount"`
}

type proxyListResponse struct {
	Proxies       []proxyView `json:"proxies"`
	EnvOverridden bool        `json:"envOverridden"`
}

// proxyWriteRequest 用指针区分"未提交"与零值，创建与部分更新共用。
type proxyWriteRequest struct {
	Name              *string `json:"name"`
	URL               *string `json:"url"`
	API               *bool   `json:"api"`
	Media             *bool   `json:"media"`
	IsDefault         *bool   `json:"isDefault"`
	Enabled           *bool   `json:"enabled"`
	TrafficLimitBytes *int64  `json:"trafficLimitBytes"`
	ResetDay          *int    `json:"resetDay"`
}

// SetProxyPool 注入代理池（internal/proxy.Manager）。须在开始处理请求前调用。
func (s *Server) SetProxyPool(pool *proxy.Manager) {
	s.proxyPool = pool
}

func (s *Server) makeProxyView(p storage.Proxy, accountCount int, now time.Time) proxyView {
	periodStart := storage.ProxyPeriodStart(p.ResetDay, now)
	used := p.UsedBytes
	if p.PeriodStart != periodStart {
		used = 0
	}
	over := p.TrafficLimitBytes > 0 && used >= p.TrafficLimitBytes
	if s.proxyPool != nil {
		used = s.proxyPool.Usage(p)
		over = s.proxyPool.OverLimit(p)
	}
	return proxyView{
		ID:                p.ID,
		Name:              p.Name,
		URL:               config.RedactURLUserinfo(p.URL),
		API:               p.API,
		Media:             p.Media,
		IsDefault:         p.IsDefault,
		Enabled:           p.Enabled,
		TrafficLimitBytes: p.TrafficLimitBytes,
		ResetDay:          p.ResetDay,
		UsedBytes:         used,
		PeriodStart:       periodStart,
		NextResetAt:       storage.NextProxyResetAt(p.ResetDay, now).UTC().Format(time.RFC3339),
		OverLimit:         over,
		AccountCount:      accountCount,
	}
}

func (s *Server) listProxies(w http.ResponseWriter, r *http.Request) {
	proxies, err := s.store.ListProxies(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	counts, err := s.store.ProxyAccountCounts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	now := time.Now()
	views := make([]proxyView, 0, len(proxies))
	for _, p := range proxies {
		views = append(views, s.makeProxyView(p, counts[p.ID], now))
	}
	writeJSON(w, http.StatusOK, proxyListResponse{
		Proxies:       views,
		EnvOverridden: config.ProxyURLFromEnv() != "",
	})
}

func (s *Server) createProxy(w http.ResponseWriter, r *http.Request) {
	var req proxyWriteRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.URL == nil || strings.TrimSpace(*req.URL) == "" {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("代理地址不能为空"))
		return
	}
	p := storage.Proxy{URL: *req.URL, Enabled: true}
	if req.Name != nil {
		p.Name = *req.Name
	}
	if req.API != nil {
		p.API = *req.API
	}
	if req.Media != nil {
		p.Media = *req.Media
	}
	if req.IsDefault != nil {
		p.IsDefault = *req.IsDefault
	}
	if req.Enabled != nil {
		p.Enabled = *req.Enabled
	}
	if req.TrafficLimitBytes != nil {
		p.TrafficLimitBytes = *req.TrafficLimitBytes
	}
	if req.ResetDay != nil {
		p.ResetDay = *req.ResetDay
	}
	created, err := s.store.CreateProxy(r.Context(), p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.afterProxyChange(r.Context())
	s.writeProxyView(w, r, http.StatusCreated, created)
}

func (s *Server) updateProxy(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var req proxyWriteRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	patch := storage.ProxyPatch{
		Name:              req.Name,
		API:               req.API,
		Media:             req.Media,
		IsDefault:         req.IsDefault,
		Enabled:           req.Enabled,
		TrafficLimitBytes: req.TrafficLimitBytes,
		ResetDay:          req.ResetDay,
	}
	if req.URL != nil {
		submitted := strings.TrimSpace(*req.URL)
		if submitted == "" {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("代理地址不能为空"))
			return
		}
		// 编辑页回传的是脱敏地址：在 UpdateProxy 的同一 SQLite 写事务内基于当前
		// 持久化地址还原 userinfo，避免先读后写 TOCTOU 用旧密码覆盖并发轮换的新密码。
		patch.URLResolver = func(currentURL string) (string, error) {
			return resolveProxyURLSubmission(submitted, currentURL)
		}
	}
	updated, err := s.store.UpdateProxy(r.Context(), id, patch)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.afterProxyChange(r.Context())
	s.writeProxyView(w, r, http.StatusOK, updated)
}

func (s *Server) deleteProxy(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.store.DeleteProxy(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.afterProxyChange(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeProxyView(w http.ResponseWriter, r *http.Request, status int, p storage.Proxy) {
	counts, err := s.store.ProxyAccountCounts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, status, s.makeProxyView(p, counts[p.ID], time.Now()))
}

// afterProxyChange 在代理列表或全局默认代理变化后刷新代理池快照并重建 X 数据源。
func (s *Server) afterProxyChange(ctx context.Context) {
	if s.proxyPool != nil {
		if err := s.proxyPool.Refresh(ctx); err != nil {
			log.Printf("[httpapi] 刷新代理池失败: %v", err)
		}
	}
	s.invalidateXSource()
}

// mediaProxyURL 为媒体类请求（海报回源等）选择代理；未注入代理池时回退配置全局代理。
func (s *Server) mediaProxyURL(cfg config.AppConfig) (string, error) {
	if s.proxyPool != nil {
		return s.proxyPool.SelectMedia()
	}
	return cfg.ProxyURL, nil
}
