package httpapi

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// listArchiveScheduleRuns 分页返回定时归档计划的执行记录、任务明细和累计统计。
func (s *Server) listArchiveScheduleRuns(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	page := parsePositiveInt(r, "page", 1, 1, 1000000)
	pageSize := parsePositiveInt(r, "pageSize", 10, 1, 100)
	result, err := s.store.ListArchiveScheduleRuns(r.Context(), id, page, pageSize)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("计划不存在", err))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// cleanupArchiveScheduleRuns 清理计划已完成的执行明细与日志，保留累计统计，
// 不删除任务、已归档的推文、下载记录或媒体文件。
func (s *Server) cleanupArchiveScheduleRuns(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	result, err := s.store.CleanupArchiveScheduleRuns(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, storage.ErrNotFound("计划不存在", err))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.publish(jobs.Event{
		Type: "archive_schedule.runs_cleaned",
		Payload: map[string]any{
			"id":          id,
			"deletedRuns": result.DeletedRuns,
			"deletedJobs": result.DeletedJobs,
		},
	})
	writeJSON(w, http.StatusOK, result)
}
