package httpapi

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

const (
	dedupScanTitle    = "媒体库去重扫描"
	dedupCleanupTitle = "媒体库去重清理"
)

type dedupFileView struct {
	storage.DedupFile
	FileURL    string `json:"fileUrl"`
	PreviewURL string `json:"previewUrl"`
}

type dedupGroupView struct {
	ID               int64             `json:"id"`
	ScanID           int64             `json:"scanId"`
	Hash             string            `json:"hash"`
	Size             int64             `json:"size"`
	Kind             string            `json:"kind"`
	FileCount        int               `json:"fileCount"`
	ReclaimableBytes int64             `json:"reclaimableBytes"`
	Status           string            `json:"status"`
	KeepPath         string            `json:"keepPath"`
	KeepByStrategy   map[string]string `json:"keepByStrategy"`
	FreedBytes       int64             `json:"freedBytes"`
	Error            string            `json:"error"`
	Files            []dedupFileView   `json:"files"`
}

type dedupScanView struct {
	storage.DedupScan
	Roots []string `json:"roots"`
}

type dedupListView struct {
	Scan     *dedupScanView   `json:"scan"`
	Groups   []dedupGroupView `json:"groups"`
	Total    int              `json:"total"`
	Page     int              `json:"page"`
	PageSize int              `json:"pageSize"`
	Counts   map[string]int   `json:"counts"`
}

func (s *Server) listDuplicates(w http.ResponseWriter, r *http.Request) {
	page := parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize := parsePositiveInt(r, "pageSize", 20, 1, 100)
	var scan *storage.DedupScan
	if value := strings.TrimSpace(r.URL.Query().Get("scanId")); value != "" {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的扫描编号"))
			return
		}
		item, err := s.store.GetDedupScan(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, fmt.Errorf("扫描结果不存在"))
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		scan = &item
	} else {
		item, err := s.store.LatestDedupScan(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		scan = item
	}
	view := dedupListView{Groups: []dedupGroupView{}, Counts: map[string]int{}, Page: page, PageSize: pageSize}
	if scan == nil {
		writeJSON(w, http.StatusOK, view)
		return
	}
	view.Scan = &dedupScanView{DedupScan: *scan, Roots: scan.RootList()}
	openOnly := r.URL.Query().Get("status") != "all"
	groups, total, err := s.store.ListDedupGroups(r.Context(), scan.JobID, openOnly, pageSize, (page-1)*pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	counts, err := s.store.DedupGroupCounts(r.Context(), scan.JobID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	view.Total, view.Counts = total, counts
	for _, group := range groups {
		item := dedupGroupView{
			ID: group.ID, ScanID: group.JobID, Hash: group.Hash, Size: group.Size, Kind: group.Kind,
			FileCount: group.FileCount, ReclaimableBytes: group.ReclaimableBytes, Status: group.Status,
			KeepPath: group.KeepPath, FreedBytes: group.FreedBytes, Error: group.Error,
			Files: make([]dedupFileView, 0, len(group.Files)),
		}
		item.KeepByStrategy = make(map[string]string, 4)
		for _, strategy := range []string{"referenced", "oldest", "newest", "shortest"} {
			item.KeepByStrategy[strategy] = storage.ChooseDedupKeeper(group.Files, strategy, "")
		}
		for _, file := range group.Files {
			fileURL := "/api/library/file?path=" + url.QueryEscape(file.Path)
			previewURL := fileURL
			if group.Kind == "video" && file.SampleDownloadID > 0 {
				previewURL = "/api/library/downloads/" + strconv.FormatInt(file.SampleDownloadID, 10) + "/preview"
			}
			item.Files = append(item.Files, dedupFileView{DedupFile: file, FileURL: fileURL, PreviewURL: previewURL})
		}
		view.Groups = append(view.Groups, item)
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) scanDuplicates(w http.ResponseWriter, r *http.Request) {
	job, err := s.createDedupJob(r, "scan", dedupScanTitle)
	if err != nil {
		var validation *storage.UserFacingError
		if errors.As(err, &validation) {
			writeError(w, validation.Status, err)
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	s.manager.Notify()
	s.publish(s.withMeta(r.Context(), jobs.Event{Type: "job.created", JobID: job.ID, Payload: job}))
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) cleanDuplicates(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ScanID   int64             `json:"scanId"`
		Strategy string            `json:"strategy"`
		GroupIDs []int64           `json:"groupIds"`
		Keep     map[string]string `json:"keep"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.ScanID <= 0 {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("缺少扫描编号"))
		return
	}
	switch req.Strategy {
	case "", "referenced", "oldest", "newest", "shortest", "manual":
	default:
		writeError(w, http.StatusBadRequest, storage.ErrValidation("无效的保留策略"))
		return
	}
	scan, err := s.store.GetDedupScan(r.Context(), req.ScanID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, fmt.Errorf("扫描结果不存在"))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if scan.Status == storage.DedupScanRunning {
		writeError(w, http.StatusConflict, storage.ErrValidation("扫描尚未完成，请稍后再清理"))
		return
	}
	manualKeep := make(map[int64]string, len(req.Keep))
	for key, value := range req.Keep {
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil || id <= 0 || strings.TrimSpace(value) == "" {
			continue
		}
		manualKeep[id] = value
	}
	if req.Strategy != "manual" {
		manualKeep = nil
	}
	job, planned, bytes, err := s.store.EnqueueDedupCleanup(r.Context(), req.ScanID, dedupCleanupTitle, req.GroupIDs, req.Strategy, manualKeep)
	if err != nil {
		var validation *storage.UserFacingError
		if errors.As(err, &validation) {
			writeError(w, validation.Status, err)
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	s.manager.Notify()
	s.publish(s.withMeta(r.Context(), jobs.Event{Type: "job.created", JobID: job.ID, Payload: job}))
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job, "groups": planned, "reclaimableBytes": bytes})
}

// createDedupJob 用 CreateJobs 的去重路径：同一扫描/清理已在队列中时返回 409，而不是
// 排入一条永远不会并行执行的任务。
func (s *Server) createDedupJob(r *http.Request, input, title string) (storage.Job, error) {
	created, err := s.store.CreateJobs(r.Context(), []storage.JobDraft{{
		Kind:   storage.JobKindMediaDedup,
		Input:  input,
		Title:  title,
		Source: storage.JobSourceManual,
	}})
	if err != nil {
		return storage.Job{}, err
	}
	if len(created) == 0 {
		return storage.Job{}, &storage.UserFacingError{Status: http.StatusConflict, Message: "同类去重任务已在队列中，请等待完成"}
	}
	return created[0], nil
}
