package httpapi

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func newExportZIPTestServer(t *testing.T) (*Server, *storage.Store, config.StorageDocument, config.StorageTarget, string) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv(config.EnvDownloadDir, root)
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	doc, err := store.SaveStorageDocument(ctx, config.DefaultStorage(root))
	if err != nil {
		t.Fatal(err)
	}
	_, target, err := doc.Rule(config.AssetImage)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, storageVersions: map[int64]config.StorageDocument{doc.Version: doc}}
	return s, store, doc, target, root
}

func postExportZIP(s *Server, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/api/export/media-zip", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	s.exportMediaZIP(out, request)
	return out
}

// 资产迁移后 downloads.file_path 旧路径失效，ZIP 导出应与单文件下载一样从资产读取。
func TestExportMediaZIPReadsMigratedAsset(t *testing.T) {
	ctx := t.Context()
	s, store, doc, target, root := newExportZIPTestServer(t)
	j, err := store.CreateJob(ctx, storage.JobKindMediaURL, "legacy", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	d, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: j.ID, TweetID: "10", MediaURL: "https://pbs.twimg.com/media/abc.jpg", FilePath: filepath.Join(root, "old.jpg"), Bytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(target.Root, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target.Root, "images", "new.jpg"), []byte("photo"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateAsset(ctx, storage.Asset{ID: "asset1", Kind: config.AssetImage, PolicyVersion: doc.Version, TargetID: target.ID, TargetVersion: target.Version, Key: "images/new.jpg", Size: 5})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LinkDownloadAsset(ctx, d.ID, config.AssetImage, a.ID); err != nil {
		t.Fatal(err)
	}
	single := httptest.NewRecorder()
	if !s.serveDownloadAsset(single, httptest.NewRequest(http.MethodGet, "/file", nil), d.ID, false) || single.Body.String() != "photo" {
		t.Fatalf("前置条件：单文件下载应成功, code=%d body=%q", single.Code, single.Body.String())
	}

	out := postExportZIP(s, fmt.Sprintf(`{"ids":[%d]}`, d.ID))
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Body.Bytes()), int64(out.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 1 {
		t.Fatalf("ZIP 条目数=%d, 期望 1", len(zr.File))
	}
	if zr.File[0].Name != "new.jpg" {
		t.Errorf("条目名=%q, 期望 new.jpg", zr.File[0].Name)
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "photo" {
		t.Errorf("条目内容=%q, 期望 photo", data)
	}
}

// 所有条目都取不到时，不应返回一个零条目的 200 成功包。
func TestExportMediaZIPAllMissingIsNotSuccess(t *testing.T) {
	ctx := t.Context()
	s, store, _, _, root := newExportZIPTestServer(t)
	j, err := store.CreateJob(ctx, storage.JobKindMediaURL, "legacy", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	d, err := store.CreateDownload(ctx, storage.DownloadRecord{JobID: j.ID, TweetID: "10", MediaURL: "https://pbs.twimg.com/media/gone.jpg", FilePath: filepath.Join(root, "gone.jpg"), Bytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	out := postExportZIP(s, fmt.Sprintf(`{"ids":[%d]}`, d.ID))
	if out.Code == http.StatusOK {
		t.Fatalf("全部文件缺失时返回了 200, content-type=%s len=%d", out.Header().Get("Content-Type"), out.Body.Len())
	}
	if ct := out.Header().Get("Content-Type"); strings.Contains(ct, "zip") {
		t.Errorf("错误响应不应声明为 zip: %s", ct)
	}
}

func TestUniqueZIPEntryNameRegistersGeneratedNames(t *testing.T) {
	reported := map[string]int{}
	got := []string{
		uniqueZIPEntryName("image.jpg", reported),
		uniqueZIPEntryName("image.jpg", reported),
		uniqueZIPEntryName("image_1.jpg", reported),
	}
	if want := []string{"image.jpg", "image_1.jpg", "image_1_1.jpg"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got %v, want %v", got, want)
	}

	used := map[string]int{}
	inputs := []string{"image.jpg", "image.jpg", "image_1.jpg", "IMAGE.jpg", "image_1.jpg"}
	seen := map[string]bool{}
	for _, in := range inputs {
		got := uniqueZIPEntryName(in, used)
		if seen[strings.ToLower(got)] {
			t.Fatalf("输入 %v 产生重复条目名 %q", inputs, got)
		}
		seen[strings.ToLower(got)] = true
	}
}
