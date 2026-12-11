package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestDuplicateEndpointsScanListAndClean(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := storage.Open(filepath.Join(t.TempDir(), "dedup-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg, err := db.UpdateConfig(ctx, config.AppConfig{DownloadDir: root, MaxConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg
	first := filepath.Join(root, "author", "one.png")
	second := filepath.Join(root, "author", "two.png")
	for _, path := range []string{first, second} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("same image bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manager := jobs.NewManager(db, parser.NewService(), jobs.NewEventBus())
	// 直接写入扫描结果：本测试只验证 HTTP 契约，扫描算法由 internal/jobs 的测试覆盖。
	scanJob, err := db.CreateJob(ctx, storage.JobKindMediaDedup, "seed", "seed")
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len("same image bytes"))
	scan, err := db.BeginDedupScan(ctx, scanJob.ID, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	_ = scan
	if err := db.ReplaceDedupResults(ctx, scanJob.ID, []storage.DedupGroupDraft{{
		Hash: "hash-1", Size: size, Kind: "image",
		Files: []storage.DedupFile{
			{Path: first, Size: size, ModNS: 1, DownloadRefs: 1},
			{Path: second, Size: size, ModNS: 2},
		},
	}}, storage.DedupScan{Files: 2, Candidates: 2, Groups: 1, DuplicateFiles: 2, ReclaimableBytes: size}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(db, parser.NewService(), manager, jobs.NewEventBus())
	routes := authenticatedRoutes(t, server)

	request := newLoopbackRequest(http.MethodGet, "/api/library/duplicates", nil)
	response := httptest.NewRecorder()
	routes.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", response.Code, response.Body.String())
	}
	var list struct {
		Scan *struct {
			JobID  int64  `json:"jobId"`
			Status string `json:"status"`
		} `json:"scan"`
		Groups []struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
			Files  []struct {
				Path    string `json:"path"`
				FileURL string `json:"fileUrl"`
			} `json:"files"`
		} `json:"groups"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Scan == nil || list.Scan.JobID != scanJob.ID || list.Scan.Status != storage.DedupScanCompleted {
		t.Fatalf("scan = %+v", list.Scan)
	}
	if list.Total != 1 || len(list.Groups) != 1 || len(list.Groups[0].Files) != 2 {
		t.Fatalf("groups = %+v", list.Groups)
	}
	if !strings.HasPrefix(list.Groups[0].Files[0].FileURL, "/api/library/file?path=") {
		t.Fatalf("file url = %q", list.Groups[0].Files[0].FileURL)
	}

	// 清理请求：未指定分组时清理所有待处理分组，并创建 media_dedup 清理任务。
	body := `{"scanId":` + strconv.FormatInt(scanJob.ID, 10) + `,"strategy":"referenced"}`
	request = newLoopbackRequest(http.MethodPost, "/api/library/duplicates/clean", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	routes.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("clean status = %d: %s", response.Code, response.Body.String())
	}
	var cleaned struct {
		Groups int `json:"groups"`
		Job    struct {
			Kind  string `json:"kind"`
			Input string `json:"input"`
		} `json:"job"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &cleaned); err != nil {
		t.Fatal(err)
	}
	if cleaned.Groups != 1 || cleaned.Job.Kind != string(storage.JobKindMediaDedup) || cleaned.Job.Input != "clean:"+strconv.FormatInt(scanJob.ID, 10) {
		t.Fatalf("clean response = %+v", cleaned)
	}
	groups, _, err := db.ListDedupGroups(ctx, scanJob.ID, false, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if groups[0].Status != storage.DedupGroupPlanned || groups[0].KeepPath == "" {
		t.Fatalf("group after plan = %+v", groups[0])
	}

	// 相同扫描已有排队中的清理任务时，重复提交返回 409。
	request = newLoopbackRequest(http.MethodPost, "/api/library/duplicates/clean", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	routes.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("duplicate clean status = %d: %s", response.Code, response.Body.String())
	}

	// 扫描接口同样拒绝重复排队。
	request = newLoopbackRequest(http.MethodPost, "/api/library/duplicates/scan", strings.NewReader("{}"))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	routes.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("scan status = %d: %s", response.Code, response.Body.String())
	}
	request = newLoopbackRequest(http.MethodPost, "/api/library/duplicates/scan", strings.NewReader("{}"))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	routes.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("duplicate scan status = %d: %s", response.Code, response.Body.String())
	}

	// 无效策略与不存在的扫描编号。
	request = newLoopbackRequest(http.MethodPost, "/api/library/duplicates/clean", strings.NewReader(`{"scanId":`+strconv.FormatInt(scanJob.ID, 10)+`,"strategy":"unknown"}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	routes.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid strategy status = %d", response.Code)
	}
	request = newLoopbackRequest(http.MethodPost, "/api/library/duplicates/clean", strings.NewReader(`{"scanId":99999,"strategy":"referenced"}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	routes.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing scan status = %d", response.Code)
	}
}
