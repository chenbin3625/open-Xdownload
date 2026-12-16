package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestJobArchiveRunsEndpoints(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	job, err := db.CreateJob(ctx, storage.JobKindFollowing, "owner", "following")
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"alice", "bob", "carol"} {
		media := 0
		if name == "alice" {
			media = 2
		}
		if err := db.RecordArchiveRun(ctx, storage.ArchiveRunUpdate{JobID: job.ID, UserID: strconv.Itoa(i + 1), ScreenName: name, Pipeline: "media", Status: storage.ArchiveRunCompleted, Media: media}); err != nil {
			t.Fatal(err)
		}
	}
	handler := authenticatedRoutes(t, NewServer(db, nil, nil, nil))
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, newLoopbackRequest(http.MethodGet, path, nil))
		return response
	}
	base := "/api/jobs/" + strconv.FormatInt(job.ID, 10) + "/archive-runs"

	response := get(base + "?page=2&pageSize=1&show=zero")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", response.Code, response.Body)
	}
	var page storage.ArchiveRunPage
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Items) != 1 || page.Page != 2 || page.Summary.Users != 3 || page.Summary.FirstZero != 2 {
		t.Fatalf("page = %+v", page)
	}

	if response := get(base + "?show=bogus"); response.Code != http.StatusBadRequest {
		t.Fatalf("bad show status = %d", response.Code)
	}
	if response := get("/api/jobs/999999/archive-runs"); response.Code != http.StatusNotFound {
		t.Fatalf("missing job status = %d", response.Code)
	}

	response = get(base + "/1")
	var history struct {
		Items []storage.ArchiveUserRun `json:"items"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &history) != nil || len(history.Items) != 1 || history.Items[0].Media != 2 {
		t.Fatalf("history status=%d body=%s", response.Code, response.Body)
	}
	if response := get(base + "/404"); response.Code != http.StatusNotFound {
		t.Fatalf("missing user status = %d", response.Code)
	}
}
