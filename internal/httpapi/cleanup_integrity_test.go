package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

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
