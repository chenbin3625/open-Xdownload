package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func resizeDownGenericReference(src image.Image, maxDim int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	var dstW, dstH int
	if w >= h {
		dstW = maxDim
		dstH = max(1, h*maxDim/w)
	} else {
		dstH = maxDim
		dstW = max(1, w*maxDim/h)
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		sy := b.Min.Y + y*h/dstH
		for x := 0; x < dstW; x++ {
			sx := b.Min.X + x*w/dstW
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}

func TestResizeDownMaxDimFastPathsMatchGeneric(t *testing.T) {
	t.Parallel()

	t.Run("RGBA", func(t *testing.T) {
		src := image.NewRGBA(image.Rect(5, 7, 645, 507))
		for y := src.Rect.Min.Y; y < src.Rect.Max.Y; y++ {
			for x := src.Rect.Min.X; x < src.Rect.Max.X; x++ {
				src.SetRGBA(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 5), B: uint8((x + y) * 7), A: 0xff})
			}
		}
		got := resizeDownMaxDim(src, 480).(*image.RGBA)
		want := resizeDownGenericReference(src, 480)
		if !bytes.Equal(got.Pix, want.Pix) || got.Bounds() != want.Bounds() {
			t.Fatalf("RGBA fast resize differed from generic reference")
		}
	})

	t.Run("NRGBA", func(t *testing.T) {
		src := image.NewNRGBA(image.Rect(0, 0, 500, 720))
		for y := 0; y < 720; y++ {
			for x := 0; x < 500; x++ {
				var a uint8
				switch (x + y) % 3 {
				case 0:
					a = 0
				case 1:
					a = 0xff
				default:
					a = uint8(1 + (x*13+y*7)%254)
				}
				src.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 5), G: uint8(y * 3), B: uint8(x ^ y), A: a})
			}
		}
		got := resizeDownMaxDim(src, 480).(*image.RGBA)
		want := resizeDownGenericReference(src, 480)
		if !bytes.Equal(got.Pix, want.Pix) || got.Bounds() != want.Bounds() {
			t.Fatalf("NRGBA fast resize differed from generic reference")
		}
	})

	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444,
		image.YCbCrSubsampleRatio422,
		image.YCbCrSubsampleRatio420,
	} {
		t.Run(fmt.Sprintf("YCbCr_%v", ratio), func(t *testing.T) {
			src := image.NewYCbCr(image.Rect(0, 0, 800, 600), ratio)
			for i := range src.Y {
				src.Y[i] = uint8((i * 17) & 0xff)
			}
			for i := range src.Cb {
				src.Cb[i] = uint8((i*31 + 64) & 0xff)
				src.Cr[i] = uint8((i*47 + 128) & 0xff)
			}
			got := resizeDownMaxDim(src, 480).(*image.RGBA)
			want := resizeDownGenericReference(src, 480)
			if !bytes.Equal(got.Pix, want.Pix) || got.Bounds() != want.Bounds() {
				t.Fatalf("YCbCr(%v) fast resize differed from generic reference", ratio)
			}
		})
	}
}

func TestServeDownloadThumbnailSingleflightAndServeContent(t *testing.T) {
	store, handler, root := newLibraryTestServer(t)
	ctx := context.Background()

	srcPath := filepath.Join(root, "large.jpg")
	srcImg := image.NewRGBA(image.Rect(0, 0, 1200, 900))
	for y := 0; y < 900; y++ {
		for x := 0; x < 1200; x++ {
			srcImg.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 120, A: 255})
		}
	}
	f, err := os.Create(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, srcImg, &jpeg.Options{Quality: 85}); err != nil {
		f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	job, err := store.CreateJob(ctx, storage.JobKindMediaURL, "thumb-test", "thumb-test")
	if err != nil {
		t.Fatal(err)
	}
	dl, err := store.CreateDownload(ctx, storage.DownloadRecord{
		JobID:    job.ID,
		TweetID:  "7001",
		MediaURL: "https://pbs.twimg.com/media/thumb.jpg",
		FilePath: srcPath,
		Bytes:    1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	const concurrent = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	recorders := make([]*httptest.ResponseRecorder, concurrent)
	for i := range concurrent {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, newLoopbackRequest(http.MethodGet, fmt.Sprintf("/api/library/downloads/%d/thumbnail", dl.ID), nil))
			recorders[idx] = rec
		}(i)
	}
	close(start)
	wg.Wait()

	var firstBody []byte
	var lastMod string
	for i, rec := range recorders {
		if rec.Code != http.StatusOK {
			t.Fatalf("req %d status = %d, want 200", i, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
			t.Fatalf("req %d Content-Type = %q, want image/jpeg", i, ct)
		}
		if cl := rec.Header().Get("Content-Length"); cl != strconv.Itoa(rec.Body.Len()) {
			t.Fatalf("req %d Content-Length = %q, want %d", i, cl, rec.Body.Len())
		}
		if lm := rec.Header().Get("Last-Modified"); lm == "" {
			t.Fatalf("req %d missing Last-Modified header", i)
		} else if lastMod == "" {
			lastMod = lm
		}
		decoded, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("req %d invalid JPEG: %v", i, err)
		}
		if decoded.Bounds().Dx() != 480 || decoded.Bounds().Dy() != 360 {
			t.Fatalf("req %d thumb dims = %v, want 480x360", i, decoded.Bounds())
		}
		if i == 0 {
			firstBody = rec.Body.Bytes()
		} else if !bytes.Equal(firstBody, rec.Body.Bytes()) {
			t.Fatalf("req %d returned different JPEG bytes from singleflight leader", i)
		}
	}

	// No leftover temporary files in thumbnail directory.
	leftovers, _ := filepath.Glob(filepath.Join(store.ThumbnailDir(), ".thumb-*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("leftover temp thumbnail files: %v", leftovers)
	}

	// Conditional 304 Not Modified works via http.ServeContent.
	condReq := newLoopbackRequest(http.MethodGet, fmt.Sprintf("/api/library/downloads/%d/thumbnail", dl.ID), nil)
	condReq.Header.Set("If-Modified-Since", lastMod)
	condRec := httptest.NewRecorder()
	handler.ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("conditional thumbnail status = %d, want 304", condRec.Code)
	}
}

func TestBootstrapSessionAndRouteScopedLoading(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "bootstrap.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := db.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateJob(ctx, storage.JobKindMediaURL, "https://example.com/a.mp4", "media"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateArchiveSchedule(ctx, storage.ArchiveSchedule{
		Name: "hourly", Enabled: true, IntervalMinutes: 60,
		Items: []storage.ArchiveScheduleItem{{Kind: storage.JobKindUser, Input: "alice"}},
	}); err != nil {
		t.Fatal(err)
	}

	api := NewServer(db, nil, nil, nil)
	token := testSession(t, api)

	parsePayload := func(route string) appBootstrap {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, route, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		out := string(api.InjectIndexHTML(req, []byte("<html><head></head></html>")))
		start := strings.Index(out, `id="app-bootstrap">`)
		end := strings.Index(out, "</script></head>")
		if start < 0 || end < 0 {
			t.Fatalf("route %s missing bootstrap script: %s", route, out)
		}
		var payload appBootstrap
		if err := json.Unmarshal([]byte(out[start+len(`id="app-bootstrap">`):end]), &payload); err != nil {
			t.Fatalf("route %s unmarshal: %v", route, err)
		}
		return payload
	}

	cases := []struct {
		route         string
		wantConfig    bool
		wantMeta      bool
		wantJobs      bool
		wantSchedules bool
	}{
		{"/", true, true, true, false},
		{"/tasks", true, true, true, false},
		{"/overview", true, true, true, false},
		{"/schedules", true, true, false, true},
		{"/gallery", true, true, false, false},
		{"/tweets", true, true, false, false},
		{"/settings", true, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.route, func(t *testing.T) {
			got := parsePayload(tc.route)
			if got.Session == nil || !got.Session.Configured || !got.Session.Authenticated || got.Session.Username != "test-owner" {
				t.Fatalf("route %s session = %+v", tc.route, got.Session)
			}
			if (got.Config != nil) != tc.wantConfig {
				t.Fatalf("route %s hasConfig=%v, want %v", tc.route, got.Config != nil, tc.wantConfig)
			}
			if (got.Meta != nil) != tc.wantMeta {
				t.Fatalf("route %s hasMeta=%v, want %v", tc.route, got.Meta != nil, tc.wantMeta)
			}
			if (got.Jobs != nil) != tc.wantJobs {
				t.Fatalf("route %s hasJobs=%v, want %v", tc.route, got.Jobs != nil, tc.wantJobs)
			}
			if (got.Schedules != nil) != tc.wantSchedules {
				t.Fatalf("route %s hasSchedules=%v, want %v", tc.route, got.Schedules != nil, tc.wantSchedules)
			}
		})
	}
}

func TestCompressJSONAllowsLibraryJSONAndStreamsMedia(t *testing.T) {
	for _, jsonPath := range []string{"/api/library/downloads", "/api/library/users"} {
		if isStreamingPath(jsonPath) {
			t.Fatalf("%s must NOT be treated as a streaming path", jsonPath)
		}
	}
	for _, streamPath := range []string{
		"/api/events",
		"/api/assets/abc",
		"/api/avatars/alice",
		"/api/library/file",
		"/api/library/downloads/1/file",
		"/api/library/downloads/1/preview",
		"/api/library/downloads/1/thumbnail",
	} {
		if !isStreamingPath(streamPath) {
			t.Fatalf("%s MUST be treated as a streaming path", streamPath)
		}
	}

	handler := compressJSON(http.HandlerFunc(jsonHandler))
	req := httptest.NewRequest(http.MethodGet, "/api/library/downloads", nil)
	req.Header.Set("Accept-Encoding", "br")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("/api/library/downloads Content-Encoding = %q, want br", got)
	}
	if decoded := decodeCompressed(t, rec.Body.Bytes(), "br"); !strings.Contains(decoded, `"payload"`) {
		t.Fatalf("unexpected decoded payload: %q", decoded[:min(80, len(decoded))])
	}
}

func TestExportTweetsStreamsAcrossCursorPages(t *testing.T) {
	store, handler, root := newLibraryTestServer(t)
	ctx := context.Background()

	// Empty export must return valid empty JSON array.
	emptyRec := httptest.NewRecorder()
	handler.ServeHTTP(emptyRec, newLoopbackRequest(http.MethodGet, "/api/export/tweets?format=json", nil))
	if emptyRec.Code != http.StatusOK || strings.TrimSpace(emptyRec.Body.String()) != "[]" {
		t.Fatalf("empty json export = %d %q", emptyRec.Code, emptyRec.Body.String())
	}

	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveBoth})
	if err != nil {
		t.Fatal(err)
	}
	const totalTweets = 125 // > 100 exportPageSize to exercise multiple cursor pages
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := range totalTweets {
		id := strconv.Itoa(10000 + i)
		if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{
			ID:        id,
			URL:       "https://x.com/alice/status/" + id,
			Text:      fmt.Sprintf("Tweet body #%d", i),
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
			Author:    parser.Author{ID: "u1", Name: "Alice", ScreenName: "alice"},
		}, "completed"); err != nil {
			t.Fatal(err)
		}
		if i == 0 || i == totalTweets-1 {
			if _, err := store.CreateDownload(ctx, storage.DownloadRecord{
				JobID:    job.ID,
				TweetID:  id,
				MediaURL: "https://pbs.twimg.com/media/" + id + ".jpg",
				FilePath: filepath.Join(root, id+".jpg"),
				Bytes:    128,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// JSON export
	jsonRec := httptest.NewRecorder()
	handler.ServeHTTP(jsonRec, newLoopbackRequest(http.MethodGet, "/api/export/tweets?format=json", nil))
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("json export status = %d", jsonRec.Code)
	}
	var exported []storage.ArchivedTweet
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &exported); err != nil {
		t.Fatalf("json export invalid JSON: %v", err)
	}
	if len(exported) != totalTweets {
		t.Fatalf("json exported %d tweets, want %d", len(exported), totalTweets)
	}
	// Default sort is desc: newest (10124) first, oldest (10000) last, both with downloads enriched.
	if exported[0].ID != strconv.Itoa(10000+totalTweets-1) || len(exported[0].Downloads) != 1 {
		t.Fatalf("first exported tweet = %s downloads=%d", exported[0].ID, len(exported[0].Downloads))
	}
	if exported[totalTweets-1].ID != "10000" || len(exported[totalTweets-1].Downloads) != 1 {
		t.Fatalf("last exported tweet = %s downloads=%d", exported[totalTweets-1].ID, len(exported[totalTweets-1].Downloads))
	}

	// Markdown export
	mdRec := httptest.NewRecorder()
	handler.ServeHTTP(mdRec, newLoopbackRequest(http.MethodGet, "/api/export/tweets?format=markdown", nil))
	if mdRec.Code != http.StatusOK {
		t.Fatalf("markdown export status = %d", mdRec.Code)
	}
	mdBody := mdRec.Body.String()
	if !strings.Contains(mdBody, fmt.Sprintf("count: %d\n", totalTweets)) {
		t.Fatalf("markdown frontmatter missing count: %d", totalTweets)
	}
	if got := strings.Count(mdBody, "## Alice (@alice)"); got != totalTweets {
		t.Fatalf("markdown tweet sections = %d, want %d", got, totalTweets)
	}

	// HTML export
	htmlRec := httptest.NewRecorder()
	handler.ServeHTTP(htmlRec, newLoopbackRequest(http.MethodGet, "/api/export/tweets?format=html", nil))
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("html export status = %d", htmlRec.Code)
	}
	htmlBody := htmlRec.Body.String()
	if got := strings.Count(htmlBody, "<article>"); got != totalTweets {
		t.Fatalf("html articles = %d, want %d", got, totalTweets)
	}
	if !strings.HasSuffix(htmlBody, "</body></html>") {
		t.Fatalf("html export missing closing tags")
	}
}

func TestDownloadBackupConcurrencyGuardAndContentLength(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "backup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv := NewServer(store, nil, nil, nil)
	handler := authenticatedRoutes(t, srv)

	// Simulate an in-progress backup: second request must receive 409 Conflict.
	release, conflictMsg := srv.tryBeginBackup()
	if release == nil {
		t.Fatalf("tryBeginBackup failed unexpectedly: %s", conflictMsg)
	}
	conflictRec := httptest.NewRecorder()
	handler.ServeHTTP(conflictRec, newLoopbackRequest(http.MethodGet, "/api/maintenance/backup", nil))
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("concurrent backup status = %d, want 409", conflictRec.Code)
	}
	release()

	// Normal backup succeeds and sets Content-Length via http.ServeContent.
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, newLoopbackRequest(http.MethodGet, "/api/maintenance/backup", nil))
	if okRec.Code != http.StatusOK {
		t.Fatalf("backup status = %d, want 200", okRec.Code)
	}
	if cl := okRec.Header().Get("Content-Length"); cl == "" || cl != strconv.Itoa(okRec.Body.Len()) {
		t.Fatalf("backup Content-Length = %q, body len = %d", cl, okRec.Body.Len())
	}
}
