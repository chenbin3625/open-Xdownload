package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestExportMediaZIPSkipsOversizedFilesAndAbortsOnWriteError(t *testing.T) {
	ctx := t.Context()
	s, store, _, _, root := newExportZIPTestServer(t)
	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "zip", "zip")
	if err != nil {
		t.Fatal(err)
	}
	bigPath := filepath.Join(root, "huge.bin")
	bigFile, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := bigFile.Truncate(maxExportZIPBytes + 1); err != nil {
		_ = bigFile.Close()
		t.Skipf("sparse file unavailable: %v", err)
	}
	if err := bigFile.Close(); err != nil {
		t.Fatal(err)
	}
	bigRec, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID: job.ID, TweetID: "901", MediaURL: "https://pbs.twimg.com/media/huge.bin", FilePath: bigPath, Bytes: maxExportZIPBytes + 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	out := postExportZIP(s, fmt.Sprintf(`{"ids":[%d]}`, bigRec.ID))
	if out.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized-only export status=%d body=%s, want 413", out.Code, out.Body.String())
	}
	if strings.Contains(out.Header().Get("Content-Type"), "zip") {
		t.Fatalf("oversized-only export declared zip: %q", out.Header().Get("Content-Type"))
	}

	// 混入一个小文件：超限文件被跳过，小文件仍正常导出。
	smallPath := filepath.Join(root, "small.jpg")
	if err := os.WriteFile(smallPath, []byte("small-photo"), 0o600); err != nil {
		t.Fatal(err)
	}
	smallRec, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID: job.ID, TweetID: "902", MediaURL: "https://pbs.twimg.com/media/small.jpg", FilePath: smallPath, Bytes: 11,
	})
	if err != nil {
		t.Fatal(err)
	}
	out = postExportZIP(s, fmt.Sprintf(`{"ids":[%d,%d]}`, smallRec.ID, bigRec.ID))
	if out.Code != http.StatusOK {
		t.Fatalf("mixed export status=%d body=%s", out.Code, out.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Body.Bytes()), int64(out.Body.Len()))
	if err != nil || len(zr.File) != 1 {
		t.Fatalf("mixed zip entries=%d err=%v", len(zr.File), err)
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "small-photo" {
		t.Fatalf("mixed zip content=%q err=%v", data, err)
	}

	// 写头后底层写入失败必须 panic(http.ErrAbortHandler) 中断，不能补合法 ZIP 尾。
	failWriter := &failAfterHeaderWriter{header: http.Header{}}
	req := httptest.NewRequest(http.MethodPost, "/api/export/media-zip", strings.NewReader(fmt.Sprintf(`{"ids":[%d]}`, smallRec.ID)))
	req.Header.Set("Content-Type", "application/json")
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		s.exportMediaZIP(failWriter, req)
	}()
	if recovered != http.ErrAbortHandler {
		t.Fatalf("exportMediaZIP recovered = %v, want http.ErrAbortHandler", recovered)
	}
}

type failAfterHeaderWriter struct {
	header http.Header
	status int
	writes int
}

func (w *failAfterHeaderWriter) Header() http.Header { return w.header }
func (w *failAfterHeaderWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *failAfterHeaderWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return 0, errors.New("connection broken")
}

func TestExportTweetsSecondPageDBErrorDoesNotReturnTruncatedSuccess(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "export.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	job, err := store.CreateJob(ctx, storage.JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	text := strings.Repeat("export-payload-", 100)
	for i := 0; i < 101; i++ {
		tw := parser.TweetData{
			ID:        fmt.Sprintf("8%04d", i),
			Text:      text,
			CreatedAt: base.Add(-time.Duration(i) * time.Second),
			Author:    parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
		}
		if err := store.ArchiveTweet(ctx, job.ID, tw, "completed"); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(store, nil, nil, nil)
	rec := httptest.NewRecorder()
	closing := &closeOnFirstWriteRecorder{ResponseRecorder: rec, fn: func() { _ = store.Close() }}
	req := httptest.NewRequest(http.MethodGet, "/api/export/tweets?format=json", nil)
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		server.exportTweets(closing, req)
	}()
	if recovered != http.ErrAbortHandler {
		t.Fatalf("exportTweets recovered = %v, want http.ErrAbortHandler (status=%d)", recovered, rec.Code)
	}
	if strings.HasSuffix(rec.Body.String(), "\n]\n") {
		t.Fatalf("truncated export still wrote closing JSON footer")
	}
}

type closeOnFirstWriteRecorder struct {
	*httptest.ResponseRecorder
	once sync.Once
	fn   func()
}

func (w *closeOnFirstWriteRecorder) Write(p []byte) (int, error) {
	w.once.Do(w.fn)
	return w.ResponseRecorder.Write(p)
}

func TestThumbnailNegativeCacheAndCanceledWaiterDoesNotFallback(t *testing.T) {
	t.Run("unsupported_format_negative_cache", func(t *testing.T) {
		ctx := context.Background()
		store, handler, root := newLibraryTestServer(t)
		badPath := filepath.Join(root, "bad.jpg")
		badBytes := []byte("GIF89a-not-decoded-by-thumbnail")
		if err := os.WriteFile(badPath, badBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "bad", "bad")
		if err != nil {
			t.Fatal(err)
		}
		rec, err := store.CreateDownload(ctx, storage.DownloadRecord{
			JobID: job.ID, TweetID: "x1", MediaURL: "https://pbs.twimg.com/media/bad.jpg", FilePath: badPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		url := fmt.Sprintf("/api/library/downloads/%d/thumbnail", rec.ID)
		for i := 0; i < 2; i++ {
			resp := doRequest(t, handler, http.MethodGet, url, "", nil)
			if resp.Code != http.StatusOK || resp.Body.String() != string(badBytes) {
				t.Fatalf("request %d thumbnail fallback status=%d body=%q", i, resp.Code, resp.Body.String())
			}
		}
		thumbPath := filepath.Join(store.ThumbnailDir(), fmt.Sprintf("%d.jpg", rec.ID))
		if _, ok := thumbnailFailures.lookup(thumbPath); !ok {
			t.Fatal("decode failure was not stored in thumbnail negative cache")
		}
		if _, err := os.Stat(thumbPath); !os.IsNotExist(err) {
			t.Fatalf("undecodable source produced thumbnail file: %v", err)
		}
		thumbnailFailures.remove(thumbPath)
	})

	t.Run("canceled_waiter_skips_fallback", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		store, err := storage.Open(filepath.Join(t.TempDir(), "thumb-cancel.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
			t.Fatal(err)
		}
		server := NewServer(store, nil, nil, nil)
		server.thumbLimiter = make(countingSemaphore, 1)
		handler := authenticatedRoutes(t, server)

		imgPath := filepath.Join(root, "ok.jpg")
		imgFile, err := os.Create(imgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := jpeg.Encode(imgFile, image.NewRGBA(image.Rect(0, 0, 32, 24)), nil); err != nil {
			_ = imgFile.Close()
			t.Fatal(err)
		}
		if err := imgFile.Close(); err != nil {
			t.Fatal(err)
		}
		job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "ok", "ok")
		if err != nil {
			t.Fatal(err)
		}
		rec, err := store.CreateDownload(ctx, storage.DownloadRecord{
			JobID: job.ID, TweetID: "x2", MediaURL: "https://pbs.twimg.com/media/ok.jpg", FilePath: imgPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		thumbURL := fmt.Sprintf("/api/library/downloads/%d/thumbnail", rec.ID)
		server.thumbLimiter <- struct{}{}

		leaderDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			leaderRec := httptest.NewRecorder()
			handler.ServeHTTP(leaderRec, newLoopbackRequest(http.MethodGet, thumbURL, nil))
			leaderDone <- leaderRec
		}()
		time.Sleep(50 * time.Millisecond)

		waiterCtx, cancel := context.WithCancel(context.Background())
		waiterReq := newLoopbackRequest(http.MethodGet, thumbURL, nil).WithContext(waiterCtx)
		waiterRec := httptest.NewRecorder()
		waiterDone := make(chan struct{})
		go func() {
			defer close(waiterDone)
			handler.ServeHTTP(waiterRec, waiterReq)
		}()
		time.Sleep(50 * time.Millisecond)
		cancel()
		select {
		case <-waiterDone:
		case <-time.After(2 * time.Second):
			t.Fatal("canceled singleflight waiter did not return promptly")
		}
		if waiterRec.Body.Len() != 0 {
			t.Fatalf("canceled waiter fell back to original file: body=%q", waiterRec.Body.String())
		}
		<-server.thumbLimiter // 释放并发名额让 leader 完成
		select {
		case leaderRec := <-leaderDone:
			if leaderRec.Code != http.StatusOK || leaderRec.Header().Get("Content-Type") != "image/jpeg" {
				t.Fatalf("leader thumbnail status=%d ct=%q", leaderRec.Code, leaderRec.Header().Get("Content-Type"))
			}
		case <-time.After(3 * time.Second):
			t.Fatal("leader thumbnail request did not finish")
		}
	})
}

func TestCompressJSONGuardsEncodingETagAndBufferReset(t *testing.T) {
	t.Run("existing_content_encoding_not_recompressed", func(t *testing.T) {
		payload := []byte(`{"payload":"` + strings.Repeat("x", 2048) + `"}`)
		handler := compressJSON(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
		req.Header.Set("Accept-Encoding", "br")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		if !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("response body was recompressed or altered")
		}
	})

	t.Run("etag_weakened_when_compressed", func(t *testing.T) {
		handler := compressJSON(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"abc123"`)
			writeJSON(w, http.StatusOK, map[string]any{"payload": strings.Repeat("x", 2048)})
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
		}
		if got := rec.Header().Get("ETag"); got != `W/"abc123"` {
			t.Fatalf("ETag = %q, want weak W/\"abc123\"", got)
		}
	})

	t.Run("overflow_write_error_resets_buffer", func(t *testing.T) {
		base := &failingWriteHeaderRecorder{header: http.Header{}}
		writer := newSniffCompressWriter(base, "gzip", false)
		defer writer.release()
		writer.Header().Set("Content-Type", "application/json")
		if _, err := writer.Write([]byte(`{"start":`)); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(bytes.Repeat([]byte("a"), maxBufferedJSON+1)); err == nil {
			t.Fatal("expected overflow write error from failing underlying writer")
		}
		if writer.buffer.Len() != 0 {
			t.Fatalf("buffer not cleared after overflow write error: len=%d", writer.buffer.Len())
		}
		writer.Flush()
		if base.body.Len() != 0 {
			t.Fatalf("buffer content re-emitted after failure: %q", base.body.String())
		}
	})

	t.Run("streaming_flush_error_uses_response_controller", func(t *testing.T) {
		rec := httptest.NewRecorder()
		wrapped := &nonFlushingWrapper{ResponseWriter: rec}
		sw := newStreamingResponseWriter(wrapped)
		if err := sw.FlushError(); err != nil {
			t.Fatalf("FlushError through Unwrap = %v, want nil", err)
		}
		if !rec.Flushed {
			t.Fatal("underlying flusher was not invoked via ResponseController")
		}
	})
}

type failingWriteHeaderRecorder struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (w *failingWriteHeaderRecorder) Header() http.Header { return w.header }
func (w *failingWriteHeaderRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *failingWriteHeaderRecorder) Write(p []byte) (int, error) {
	return 0, errors.New("write failed")
}

type nonFlushingWrapper struct {
	http.ResponseWriter
}

func (w *nonFlushingWrapper) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
