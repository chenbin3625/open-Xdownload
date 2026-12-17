package httpapi

import (
	"context"
	"encoding/json"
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

func TestBatchDeleteLibraryItems(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "media", "media")
	if err != nil {
		t.Fatal(err)
	}
	writeFile := func(path string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte("media"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	shared := writeFile(filepath.Join(root, "shared.jpg"))
	orphan := writeFile(filepath.Join(root, "legacy.jpg"))
	remove := writeFile(filepath.Join(root, "remove.jpg"))
	outside := writeFile(filepath.Join(t.TempDir(), "outside.jpg"))
	var ids []int64
	for _, name := range []string{"original", "first-share", "second-share"} {
		record, err := store.CreateDownload(ctx, storage.DownloadRecord{
			JobID: job.ID, TweetID: name, FilePath: shared, MediaURL: "https://pbs.twimg.com/media/" + name + ".jpg",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, record.ID)
	}

	handler := authenticatedRoutes(t, NewServer(store, nil, nil, nil))
	deleteBatch := func(payload string, status int) storage.DeleteResult {
		t.Helper()
		response := httptest.NewRecorder()
		request := newLoopbackRequest(http.MethodPost, "/api/library/downloads/batch-delete", strings.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("delete status=%d, want %d: %s", response.Code, status, response.Body.String())
		}
		var result storage.DeleteResult
		if status == http.StatusOK {
			if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	checkLists := func(total int) {
		t.Helper()
		page, err := store.ListLibraryDownloadsPage(ctx, storage.LibraryPageOptions{})
		if err != nil || page.Pagination.Total != total || len(page.Items) != total {
			t.Fatalf("paged list = %+v, err=%v, want %d items", page, err, total)
		}
		legacy, err := store.ListLibraryDownloads(ctx, 60)
		if err != nil || len(legacy) != total {
			t.Fatalf("legacy list = %+v, err=%v, want %d items", legacy, err, total)
		}
	}

	// Existing ID-only clients delete just the row they supplied.
	if res := deleteBatch(fmt.Sprintf(`{"ids":[%d]}`, ids[0]), http.StatusOK); res.DeletedRecords != 1 {
		t.Fatalf("ID-only delete = %+v", res)
	}
	// The paged list already deduplicates, whereas the legacy list has both shared rows.
	if page, err := store.ListLibraryDownloadsPage(ctx, storage.LibraryPageOptions{}); err != nil || page.Pagination.Total != 3 {
		t.Fatalf("list before delete = %+v, err=%v", page, err)
	}
	deleteBatch(fmt.Sprintf(`{"byPath":true,"orphanPaths":[%q],"deleteFiles":true}`, outside), http.StatusBadRequest)
	if res := deleteBatch(fmt.Sprintf(`{"byPath":true,"orphanPaths":[%q],"deleteFiles":true}`, shared), http.StatusOK); res.SkippedFiles != 1 || res.DeletedFiles != 0 {
		t.Fatalf("registered path supplied as orphan = %+v", res)
	}
	if res := deleteBatch(fmt.Sprintf(`{"byPath":true,"ids":[%d],"orphanPaths":[%q]}`, ids[1], orphan), http.StatusOK); res.DeletedRecords != 2 || res.DeletedFiles != 0 {
		t.Fatalf("mixed delete retaining files = %+v", res)
	}
	checkLists(1)
	if res := deleteBatch(fmt.Sprintf(`{"byPath":true,"orphanPaths":[%q],"deleteFiles":true}`, remove), http.StatusOK); res.DeletedFiles != 1 || res.SkippedFiles != 0 {
		t.Fatalf("orphan file delete = %+v", res)
	}
	checkLists(0)
	if _, err := os.Stat(remove); !os.IsNotExist(err) {
		t.Fatalf("removed file still present: %v", err)
	}
	for _, path := range []string{shared, orphan, outside} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("retained file %q: %v", path, err)
		}
	}
}
