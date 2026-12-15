package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestCleanupQueueRejectsWithoutExpandingPlan(t *testing.T) {
	ctx := t.Context()
	s, _, root := newLibraryTestServer(t)
	j, err := s.CreateJob(ctx, storage.JobKindMediaDedup, "seed", "seed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.BeginDedupScan(ctx, j.ID, []string{root}); err != nil {
		t.Fatal(err)
	}
	var drafts []storage.DedupGroupDraft
	for _, name := range []string{"one", "two"} {
		drafts = append(drafts, storage.DedupGroupDraft{Hash: name, Size: 1, Kind: "image", Files: []storage.DedupFile{{Path: name + "中.png", Size: 1, ModNS: 1000000000000000000}, {Path: name + "bb.png", Size: 1, ModNS: 1000000000000000001}}})
	}
	if err := s.ReplaceDedupResults(ctx, j.ID, drafts, storage.DedupScan{Files: 4, Candidates: 4, Groups: 2, DuplicateFiles: 4, ReclaimableBytes: 2}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(s, parser.NewService(), jobs.NewManager(s, parser.NewService(), jobs.NewEventBus()), jobs.NewEventBus())
	w := httptest.NewRecorder()
	server.listDuplicates(w, httptest.NewRequest("GET", "/", nil))
	var list dedupListView
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Groups) != 2 {
		t.Fatal(w.Body.String(), err)
	}
	g := list.Groups[0]
	if g.KeepByStrategy["shortest"] != g.Files[1].Path || g.KeepByStrategy["oldest"] != g.Files[0].Path {
		t.Fatal(g.KeepByStrategy)
	}
	post := func(group dedupGroupView, want int) storage.Job {
		req := httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"scanId":%d,"groupIds":[%d],"strategy":"shortest","keep":{"%d":%q}}`, j.ID, group.ID, group.ID, group.Files[0].Path)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.cleanDuplicates(w, req)
		if w.Code != want {
			t.Fatalf("want %d: %d %s", want, w.Code, w.Body.String())
		}
		var result struct {
			Job storage.Job `json:"job"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Job
	}
	first := post(g, http.StatusAccepted)
	post(list.Groups[1], http.StatusConflict)
	gs, err := s.PlannedDedupGroups(ctx, j.ID)
	if err != nil || len(gs) != 1 || gs[0].ID != g.ID || gs[0].KeepPath != g.KeepByStrategy["shortest"] {
		t.Fatalf("groups=%+v err=%v", gs, err)
	}
	first.Status = storage.JobCanceled
	if err := s.UpdateJob(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := post(list.Groups[1], http.StatusAccepted)
	gs, err = s.PlannedDedupGroups(ctx, j.ID, second.ID)
	if err != nil || len(gs) != 1 || gs[0].ID != list.Groups[1].ID {
		t.Fatalf("groups=%+v err=%v", gs, err)
	}
	second.Status = storage.JobCanceled
	if err := s.UpdateJob(ctx, second); err != nil {
		t.Fatal(err)
	}
	jobs := make([]storage.JobDraft, storage.MaxQueuedJobs-1)
	for i := range jobs {
		jobs[i] = storage.JobDraft{Kind: storage.JobKindUser, Input: fmt.Sprint(i)}
	}
	if _, err := s.CreateJobs(ctx, jobs); err != nil {
		t.Fatal(err)
	}
	post(g, http.StatusTooManyRequests)
	gs, err = s.PlannedDedupGroups(ctx, j.ID, first.ID)
	if err != nil || len(gs) != 1 || gs[0].KeepPath != g.KeepByStrategy["shortest"] {
		t.Fatal(gs, err)
	}
}

func TestImportDisabledConfigAndOfflineVideoPoster(t *testing.T) {
	ctx := t.Context()
	db, handler, root := newLibraryTestServer(t)
	_, err := db.UpdateConfig(ctx, config.AppConfig{DownloadDir: root, WriteMetadataSidecar: true, OfflineThumbnails: true, ArchiveFilter: &config.ArchiveFilter{MinBytes: 100}})
	if err != nil {
		t.Fatal(err)
	}
	job, err := db.CreateJob(ctx, storage.JobKindMediaURL, "clip", "clip")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "clip.mp4")
	if err := os.WriteFile(path, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := db.CreateDownload(ctx, storage.DownloadRecord{JobID: job.ID, FilePath: path, Bytes: 5, MediaURL: "https://video.twimg.com/clip.mp4", PreviewURL: "https://pbs.twimg.com/media/clip.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, newLoopbackRequest(http.MethodGet, fmt.Sprintf("/api/library/downloads/%d/preview", r.ID), nil))
	if w.Code != http.StatusNotFound {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"version":1,"offlineThumbnails":"bad"}`, 400},
		{`{"version":1,"offlineThumbnails":false,"writeMetadataSidecar":false}`, 200},
	} {
		req := newLoopbackRequest(http.MethodPost, "/api/maintenance/import-config", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	cfg, err := db.GetConfig(ctx)
	if err != nil || cfg.OfflineThumbnails || cfg.WriteMetadataSidecar || cfg.ArchiveFilter != nil || cfg.ArchiveFilterJSON != "" {
		t.Fatalf("settings not reset: %v %v %v %v", cfg.OfflineThumbnails, cfg.WriteMetadataSidecar, cfg.ArchiveFilter, err)
	}
}
