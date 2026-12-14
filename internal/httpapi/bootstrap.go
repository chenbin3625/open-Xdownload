package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

const bootstrapScriptID = "app-bootstrap"

type bootstrapSession struct {
	Configured    bool   `json:"configured"`
	Authenticated bool   `json:"authenticated"`
	Username      string `json:"username,omitempty"`
}

type appBootstrap struct {
	Session   *bootstrapSession          `json:"session,omitempty"`
	Jobs      *jobListPage               `json:"jobs,omitempty"`
	Meta      *dashboardMeta             `json:"meta,omitempty"`
	Schedules *[]storage.ArchiveSchedule `json:"schedules,omitempty"`
	Config    *config.AppConfig          `json:"config,omitempty"`
}

func normalizeBootstrapPath(path string) string {
	return strings.TrimSuffix(path, "/")
}

func includeWorkbenchBootstrap(path string) bool {
	return normalizeBootstrapPath(path) != "/settings"
}

func includeJobsBootstrap(path string) bool {
	switch normalizeBootstrapPath(path) {
	case "", "/overview", "/workbench", "/tasks":
		return true
	default:
		return false
	}
}

func includeSchedulesBootstrap(path string) bool {
	return normalizeBootstrapPath(path) == "/schedules"
}

func parseWorkbenchPage(r *http.Request) (page int, pageSize int) {
	page = parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize = parsePositiveInt(r, "pageSize", 10, 1, 100)
	switch pageSize {
	case 10, 20, 50, 100:
	default:
		pageSize = 10
	}
	return page, pageSize
}

func (s *Server) loadAppBootstrap(ctx context.Context, path string, page, pageSize int) (appBootstrap, bool) {
	payload := appBootstrap{}
	loaded := false
	if cfg, err := s.store.GetConfig(ctx); err != nil {
		log.Printf("bootstrap config: %v", err)
	} else {
		redacted := cfg.Redacted()
		payload.Config = &redacted
		loaded = true
	}
	if includeWorkbenchBootstrap(path) {
		if stats, failedTweetCount, err := s.store.DashboardMeta(ctx); err != nil {
			log.Printf("bootstrap meta: %v", err)
		} else {
			meta := dashboardMeta{Stats: stats, FailedTweetCount: failedTweetCount}
			payload.Meta = &meta
			loaded = true
		}
	}
	if includeJobsBootstrap(path) {
		if jobPage, err := s.store.ListJobsPageFiltered(ctx, pageSize, page, storage.JobListFilter{}); err != nil {
			log.Printf("bootstrap jobs: %v", err)
		} else {
			if jobPage.Items == nil {
				jobPage.Items = []storage.Job{}
			}
			jobs := jobListPage{
				Items:    jobPage.Items,
				Page:     jobPage.Page,
				PageSize: jobPage.PageSize,
				Total:    jobPage.Total,
				Counts:   jobPage.Counts,
			}
			payload.Jobs = &jobs
			loaded = true
		}
	}
	if includeSchedulesBootstrap(path) {
		if schedules, err := s.store.ListArchiveSchedules(ctx); err != nil {
			log.Printf("bootstrap schedules: %v", err)
		} else {
			if schedules == nil {
				schedules = []storage.ArchiveSchedule{}
			}
			payload.Schedules = &schedules
			loaded = true
		}
	}
	return payload, loaded
}

func injectBootstrapHTML(html []byte, payload any) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(true)
	if err := encoder.Encode(payload); err != nil {
		return html
	}
	jsonBytes := bytes.TrimSpace(buf.Bytes())
	snippet := make([]byte, 0, 64+len(jsonBytes))
	snippet = append(snippet, `<script type="application/json" id="`+bootstrapScriptID+`">`...)
	snippet = append(snippet, jsonBytes...)
	snippet = append(snippet, "</script>"...)
	if index := bytes.Index(html, []byte("</head>")); index >= 0 {
		out := make([]byte, 0, len(html)+len(snippet))
		out = append(out, html[:index]...)
		out = append(out, snippet...)
		out = append(out, html[index:]...)
		return out
	}
	return append(snippet, html...)
}

// InjectIndexHTML embeds first-paint JSON into index.html so the SPA can
// hydrate without waiting on /api/auth/session, /api/jobs, /api/dashboard/meta, or /api/config.
func (s *Server) InjectIndexHTML(r *http.Request, html []byte) []byte {
	if s == nil || s.store == nil {
		return html
	}
	s.authMu.RLock()
	account, err := s.requestAccount(r)
	s.authMu.RUnlock()
	if err != nil || account == nil {
		return html
	}
	page, pageSize := parseWorkbenchPage(r)
	payload, _ := s.loadAppBootstrap(r.Context(), r.URL.Path, page, pageSize)
	payload.Session = &bootstrapSession{
		Configured:    true,
		Authenticated: true,
		Username:      account.Username,
	}
	return injectBootstrapHTML(html, payload)
}
