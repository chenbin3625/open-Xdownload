package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestSanitizeZIPPathSegmentAndSafeHTTPURL(t *testing.T) {
	if got := sanitizeZIPPathSegment("../../etc/passwd"); strings.Contains(got, "/") || strings.Contains(got, "\\") || got == ".." {
		t.Fatalf("unsafe zip segment: %q", got)
	}
	if got := sanitizeZIPPathSegment(".."); got != "" {
		t.Fatalf("expected empty segment for '..', got %q", got)
	}
	if got := sanitizeZIPPathSegment("alice\r\nbob"); strings.ContainsAny(got, "\r\n") {
		t.Fatalf("control chars remained in %q", got)
	}
	if !isSafeHTTPURL("https://x.com/alice/status/1") || !isSafeHTTPURL("http://example.com/a") {
		t.Fatal("expected http/https URLs to be allowed")
	}
	for _, bad := range []string{"javascript:alert(1)", "data:text/html,<script>", "vbscript:msgbox(1)", "ftp://example.com/a", ""} {
		if isSafeHTTPURL(bad) {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}

func TestExportMediaZIPSanitizesUserSegment(t *testing.T) {
	ctx := t.Context()
	s, store, doc, target, root := newExportZIPTestServer(t)
	j, err := store.CreateJob(ctx, storage.JobKindMediaURL, "u", "u")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, j.ID, parser.TweetData{
		ID:     "200",
		Author: parser.Author{ScreenName: "../evil\\path"},
	}, "completed"); err != nil {
		t.Fatal(err)
	}
	d, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID:    j.ID,
		TweetID:  "200",
		MediaURL: "https://pbs.twimg.com/media/abc.jpg",
		FilePath: filepath.Join(root, "abc.jpg"),
		Bytes:    5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(target.Root, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target.Root, "images", "abc.jpg"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateAsset(ctx, storage.Asset{
		ID: "asset-safe-zip", Kind: config.AssetImage, PolicyVersion: doc.Version,
		TargetID: target.ID, TargetVersion: target.Version, Key: "images/abc.jpg", Size: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LinkDownloadAsset(ctx, d.ID, config.AssetImage, a.ID); err != nil {
		t.Fatal(err)
	}
	out := postExportZIP(s, fmt.Sprintf(`{"ids":[%d]}`, d.ID))
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Body.Bytes()), int64(out.Body.Len()))
	if err != nil || len(zr.File) != 1 {
		t.Fatalf("zip err=%v len=%d", err, len(zr.File))
	}
	name := zr.File[0].Name
	if strings.Contains(name, "..") || strings.Contains(name, "\\") || strings.Count(name, "/") > 1 {
		t.Fatalf("zip entry escaped single user dir: %q", name)
	}
}

func TestSanitizeWebhookTestError(t *testing.T) {
	if got := sanitizeWebhookTestError(errors.New("HTTP 500: {\"secret\":\"leaked-body\"}")); got != "上游返回 HTTP 500" {
		t.Fatalf("got %q", got)
	}
	urlErr := &url.Error{Op: "Post", URL: "https://user:pass@hook.example/bot123:secret/send?token=xyz", Err: errors.New("dial tcp: connection refused")}
	if got := sanitizeWebhookTestError(urlErr); strings.Contains(got, "pass") || strings.Contains(got, "secret") || strings.Contains(got, "xyz") {
		t.Fatalf("leaked URL credentials: %q", got)
	}
	if got := sanitizeWebhookTestError(errors.New("bad token=supersecret123")); strings.Contains(got, "supersecret123") {
		t.Fatalf("leaked token: %q", got)
	}
	if got := sanitizeWebhookTestError(context.DeadlineExceeded); got != "请求超时" {
		t.Fatalf("timeout got %q", got)
	}
}

func TestListArchivedMediaRejectsZeroOrInvalidJobID(t *testing.T) {
	_, handler, _ := newLibraryTestServer(t)
	for _, raw := range []string{"0", "-5", "abc"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/api/archive/media?jobId="+raw, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("jobId=%s status=%d, want 400", raw, rec.Code)
		}
	}
}

func TestRSSUntrustedForwardedProtoAndHostSanitization(t *testing.T) {
	store, handler, _ := newLibraryTestServer(t)
	_ = store
	req := httptest.NewRequest(http.MethodGet, "/api/rss/tweets", nil)
	req.RemoteAddr = "198.51.100.10:12345"
	req.Host = "bad host/evil"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rss status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "<link>http://127.0.0.1/tweets</link>") {
		t.Fatalf("expected sanitized http://127.0.0.1 origin, got: %s", body)
	}
}

func TestServeAssetIDResultReturns304BeforeOpeningObject(t *testing.T) {
	ctx := t.Context()
	s, store, doc, target, _ := newExportZIPTestServer(t)
	if _, err := store.CreateAsset(ctx, storage.Asset{
		ID: "asset-304", Kind: config.AssetImage, PolicyVersion: doc.Version,
		TargetID: target.ID, TargetVersion: target.Version, Key: "images/does-not-exist.jpg",
		Size: 100, ContentType: "image/jpeg", ContentHash: "deadbeef",
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/assets/asset-304", nil)
	req.Header.Set("If-None-Match", `"deadbeef"`)
	rec := httptest.NewRecorder()
	if !s.serveAssetIDResult(rec, req, "asset-304", true) {
		t.Fatal("expected serveAssetIDResult to return true for 304")
	}
	if rec.Code != http.StatusNotModified {
		t.Fatalf("status=%d, want 304", rec.Code)
	}
}

func TestStreamingResponseWriterFlushErrorAndReadFrom(t *testing.T) {
	base := httptest.NewRecorder()
	sw := newStreamingResponseWriter(base)
	n, err := sw.ReadFrom(strings.NewReader("streamed"))
	if err != nil || n != 8 || base.Body.String() != "streamed" {
		t.Fatalf("ReadFrom n=%d err=%v body=%q", n, err, base.Body.String())
	}
	if err := sw.FlushError(); err != nil {
		t.Fatalf("FlushError: %v", err)
	}
	if !isStreamingPath("/api/export/media-zip") || !isStreamingPath("/api/export/tweets") ||
		!isStreamingPath("/api/maintenance/backup") || !isStreamingPath("/api/rss/tweets") {
		t.Fatal("expected export/backup/rss routes in isStreamingPath")
	}
}

func TestServeDownloadThumbnailRejectsImageBombDimensions(t *testing.T) {
	store, handler, root := newLibraryTestServer(t)
	ctx := t.Context()
	// Minimal PNG header claiming 10000x10000 (100M pixels > 40M limit).
	bombPath := filepath.Join(root, "bomb.png")
	// Construct a tiny PNG header with IHDR 10000x10000.
	ihdr := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x27, 0x10, // width = 10000
		0x00, 0x00, 0x27, 0x10, // height = 10000
		0x08, 0x02, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, // CRC ignored by image.DecodeConfig
	}
	if err := os.WriteFile(bombPath, ihdr, 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "bomb", "bomb")
	if err != nil {
		t.Fatal(err)
	}
	dl, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID: job.ID, TweetID: "b1", MediaURL: "https://pbs.twimg.com/media/b.png", FilePath: bombPath, Bytes: int64(len(ihdr)),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, newLoopbackRequest(http.MethodGet, fmt.Sprintf("/api/library/downloads/%d/thumbnail", dl.ID), nil))
	if _, err := os.Stat(filepath.Join(store.ThumbnailDir(), fmt.Sprintf("%d.jpg", dl.ID))); err == nil {
		t.Fatal("oversized image bomb must not produce a cached thumbnail")
	}
	// HEAD request must not trigger thumbnail generation.
	headRec := httptest.NewRecorder()
	handler.ServeHTTP(headRec, newLoopbackRequest(http.MethodHead, fmt.Sprintf("/api/library/downloads/%d/thumbnail", dl.ID), nil))
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD fallback status=%d, want 200", headRec.Code)
	}
}
