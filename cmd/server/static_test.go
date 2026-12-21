package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/andybalholm/brotli"
)

const jsBody = "console.log('hello world');"

func testWebFS() http.FileSystem {
	return http.FS(fstest.MapFS{
		"index.html":       {Data: []byte("<!doctype html><html></html>")},
		"icon.svg":         {Data: []byte("<svg xmlns='http://www.w3.org/2000/svg'/>")},
		"assets/app.js":    {Data: []byte(jsBody)},
		"assets/app.css":   {Data: []byte("body{margin:0}")},
		"assets/image.png": {Data: []byte("not really a png but binary-ish")},
	})
}

// webAppHandler 与 newAssetCache 是仅测试使用的默认模式包装，生产入口直接选择带模式版本。
func webAppHandler(api http.Handler, fsys http.FileSystem, inject htmlInjector) http.Handler {
	return webAppHandlerWithMode(api, fsys, inject, false)
}

func newAssetCache(fsys http.FileSystem) *assetCache {
	return newAssetCacheWithMode(fsys, false)
}

func TestWebAppHandlerReturns404ForMissingStaticAssets(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing asset status = %d, want 404", response.Code)
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("SPA route status = %d, want 200", response.Code)
	}
}

func TestHashedAssetsAreCachedImmutably(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if got := response.Header().Get("Cache-Control"); got != hashedAssetCacheControl {
		t.Fatalf("asset Cache-Control = %q, want %q", got, hashedAssetCacheControl)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("asset status = %d, want 200", response.Code)
	}
}

func TestHtmlAndPublicFilesAreNotLongCached(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)
	for _, target := range []string{"/", "/icon.svg"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if got := response.Header().Get("Cache-Control"); got != htmlCacheControl {
			t.Fatalf("%s Cache-Control = %q, want %q", target, got, htmlCacheControl)
		}
	}
}

func TestGzipServesCompressedAssetWhenAccepted(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	if got := response.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if !stringsVaryIncludes(response.Header().Values("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q, want it to include Accept-Encoding", response.Header().Get("Vary"))
	}

	body, err := io.ReadAll(response.Result().Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if got := response.Header().Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Fatalf("Content-Length = %q, want %d (compressed size)", got, len(body))
	}
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer reader.Close()
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if string(decoded) != jsBody {
		t.Fatalf("decoded body = %q, want %q", decoded, jsBody)
	}
}

func TestGzipSkippedWithoutAcceptEncoding(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if response.Header().Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding = %q, want empty", response.Header().Get("Content-Encoding"))
	}
	if response.Body.String() != jsBody {
		t.Fatalf("body = %q, want raw %q", response.Body.String(), jsBody)
	}
}

func TestGzipSkippedForBinaryAssets(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	request := httptest.NewRequest(http.MethodGet, "/assets/image.png", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Header().Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding = %q, want empty for binary asset", response.Header().Get("Content-Encoding"))
	}
}

func TestGzipSkippedWhenRangeRequested(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	request.Header.Set("Range", "bytes=0-4")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Header().Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding = %q, want empty for range request", response.Header().Get("Content-Encoding"))
	}
}

func TestGzipServesCompressedIndexHtml(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if got := response.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := response.Header().Get("Cache-Control"); got != htmlCacheControl {
		t.Fatalf("Cache-Control = %q, want %q", got, htmlCacheControl)
	}
}

// decodeBody decodes a compressed response body into plain text based on the
// response's Content-Encoding header.
func decodeBody(t *testing.T, body []byte, encoding string) string {
	t.Helper()
	switch encoding {
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer reader.Close()
		decoded, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("gunzip: %v", err)
		}
		return string(decoded)
	case "br":
		reader := brotli.NewReader(bytes.NewReader(body))
		decoded, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("brotli read: %v", err)
		}
		return string(decoded)
	default:
		return string(body)
	}
}

func TestBrotliPreferredOverGzip(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	request.Header.Set("Accept-Encoding", "gzip, deflate, br")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if got := response.Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("Content-Encoding = %q, want br", got)
	}
	if !stringsVaryIncludes(response.Header().Values("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q, want it to include Accept-Encoding", response.Header().Get("Vary"))
	}
	body, err := io.ReadAll(response.Result().Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if got := decodeBody(t, body, "br"); got != jsBody {
		t.Fatalf("decoded body = %q, want %q", got, jsBody)
	}
}

func TestBrotliRejectedFallsBackToGzip(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	request.Header.Set("Accept-Encoding", "br;q=0, gzip")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if got := response.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip after br;q=0", got)
	}
}

func TestBrotliIndexHtml(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept-Encoding", "br")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if got := response.Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("Content-Encoding = %q, want br", got)
	}
	body, err := io.ReadAll(response.Result().Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if got := decodeBody(t, body, "br"); got != "<!doctype html><html></html>" {
		t.Fatalf("decoded body = %q", got)
	}
}

func stringsVaryIncludes(values []string, needle string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.TrimSpace(part) == needle {
				return true
			}
		}
	}
	return false
}

func TestHashedAssetETagReturns304(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	request.Header.Set("Accept-Encoding", "br")
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, request)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag on first response")
	}
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", first.Code)
	}

	repeat := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	repeat.Header.Set("Accept-Encoding", "br")
	repeat.Header.Set("If-None-Match", etag)
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, repeat)
	if second.Code != http.StatusNotModified {
		t.Fatalf("revalidate status = %d, want 304", second.Code)
	}
	if second.Body.Len() != 0 {
		t.Fatalf("304 body should be empty, got %d bytes", second.Body.Len())
	}
}

func TestCompressedAssetBytesAreStableAcrossRequests(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	read := func() []byte {
		request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
		request.Header.Set("Accept-Encoding", "gzip, br")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if got := response.Header().Get("Content-Encoding"); got != "br" {
			t.Fatalf("Content-Encoding = %q, want br", got)
		}
		return response.Body.Bytes()
	}

	first := read()
	second := read()
	if !bytes.Equal(first, second) {
		t.Fatal("cached brotli body changed between requests")
	}
}

func gzipWithComment(body, comment string) []byte {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	writer.Header.Comment = comment
	_, _ = writer.Write([]byte(body))
	_ = writer.Close()
	return buf.Bytes()
}

func TestAssetCacheAccountsForLazyBodiesAndReplacements(t *testing.T) {
	files := fstest.MapFS{"assets/app.js.gz": {Data: gzipWithComment(jsBody, "first")}}
	cache := newAssetCache(http.FS(files))
	first, ok := cache.get("assets/app.js")
	if !ok || string(first.body("")) != jsBody {
		t.Fatal("sidecar-only asset did not decode")
	}
	if want := int64(len(first.gzip) + len(first.identity)); cache.bytes != want {
		t.Fatalf("cache bytes = %d, want %d including decoded identity", cache.bytes, want)
	}
	files["assets/app.js.gz"] = &fstest.MapFile{Data: gzipWithComment(jsBody+";console.log('new');", "replacement")}
	second, ok := cache.get("assets/app.js")
	if !ok || first == second || cache.bytes != int64(len(second.gzip)) {
		t.Fatalf("replacement left stale bytes in cache: %d", cache.bytes)
	}
	first.body("br")
	if cache.bytes != int64(len(second.gzip)) {
		t.Fatal("an evicted asset changed the cache budget")
	}
	second.body("br")
	if want := int64(len(second.identity) + len(second.gzip) + len(second.brotli)); cache.bytes != want {
		t.Fatalf("cache bytes = %d, want %d including generated brotli", cache.bytes, want)
	}
}

func TestAssetCacheEvictsWhenLazyBodyExceedsBudget(t *testing.T) {
	cache := newAssetCache(testWebFS())
	item, ok := cache.get("assets/app.js")
	if !ok {
		t.Fatal("asset not loaded")
	}
	cache.bytes = maxStaticCacheBytes
	if len(item.body("gzip")) == 0 {
		t.Fatal("active request lost its response body")
	}
	if len(cache.items) != 0 || cache.bytes != 0 {
		t.Fatalf("over-budget cache was retained: items=%d bytes=%d", len(cache.items), cache.bytes)
	}
}

func TestPrecompressedSidecarIsServedWithoutReencoding(t *testing.T) {
	sidecar := gzipWithComment(jsBody, "prebuilt")
	fsys := http.FS(fstest.MapFS{
		"index.html":       {Data: []byte("<!doctype html><html></html>")},
		"assets/app.js":    {Data: []byte(jsBody)},
		"assets/app.js.gz": {Data: sidecar},
	})
	handler := webAppHandler(http.NotFoundHandler(), fsys, nil)

	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", response.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(response.Body.Bytes(), sidecar) {
		t.Fatal("gzip body was re-encoded instead of using the sidecar")
	}

	direct := httptest.NewRecorder()
	handler.ServeHTTP(direct, httptest.NewRequest(http.MethodGet, "/assets/app.js.gz", nil))
	if direct.Code != http.StatusNotFound {
		t.Fatalf("sidecar URL status = %d, want 404", direct.Code)
	}
}

func TestSidecarOnlyAssetServesWithoutIdentityFile(t *testing.T) {
	sidecar := gzipWithComment(jsBody, "embed-slim")
	fsys := http.FS(fstest.MapFS{
		"index.html":       {Data: []byte("<!doctype html><html></html>")},
		"assets/app.js.gz": {Data: sidecar},
	})
	handler := webAppHandler(http.NotFoundHandler(), fsys, nil)

	gzipReq := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	gzipReq.Header.Set("Accept-Encoding", "gzip")
	gzipRes := httptest.NewRecorder()
	handler.ServeHTTP(gzipRes, gzipReq)
	if gzipRes.Code != http.StatusOK {
		t.Fatalf("gzip status = %d, want 200", gzipRes.Code)
	}
	if gzipRes.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", gzipRes.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(gzipRes.Body.Bytes(), sidecar) {
		t.Fatal("gzip body was re-encoded instead of using the sidecar")
	}

	identity := httptest.NewRecorder()
	handler.ServeHTTP(identity, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if identity.Code != http.StatusOK {
		t.Fatalf("identity status = %d, want 200", identity.Code)
	}
	if identity.Header().Get("Content-Encoding") != "" {
		t.Fatalf("identity Content-Encoding = %q, want empty", identity.Header().Get("Content-Encoding"))
	}
	if identity.Body.String() != jsBody {
		t.Fatalf("decompressed identity = %q, want %q", identity.Body.String(), jsBody)
	}

	ranged := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	ranged.Header.Set("Range", "bytes=0-4")
	ranged.Header.Set("Accept-Encoding", "gzip")
	rangeRes := httptest.NewRecorder()
	handler.ServeHTTP(rangeRes, ranged)
	if rangeRes.Code != http.StatusOK {
		t.Fatalf("sidecar-only range status = %d, want 200 (ignored)", rangeRes.Code)
	}
	if rangeRes.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("sidecar-only range Content-Encoding = %q, want gzip", rangeRes.Header().Get("Content-Encoding"))
	}
}

func TestInjectedIndexHTMLBypassesStaticETag(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), func(_ *http.Request, html []byte) []byte {
		return append(html, []byte(`<script type="application/json" id="app-bootstrap">{"ok":true}</script>`)...)
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if !strings.Contains(response.Body.String(), `id="app-bootstrap"`) {
		t.Fatalf("missing bootstrap: %s", response.Body.String())
	}
}

func TestStaticResponseBoundaries(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPost, "/", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api", http.StatusNotFound},
		{http.MethodGet, "/users/example.name", http.StatusOK},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(tc.method, tc.path, nil))
			if response.Code != tc.status {
				t.Fatalf("status = %d, want %d", response.Code, tc.status)
			}
		})
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(method, "/assets/app.js", nil))
		if !stringsVaryIncludes(response.Header().Values("Vary"), "Accept-Encoding") {
			t.Errorf("%s identity response lacks Vary", method)
		}
	}
}

func TestExternalStaticAssetsRefreshAfterRebuild(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "index.html")
	if err := os.WriteFile(file, []byte("old index"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler := webAppHandler(http.NotFoundHandler(), http.Dir(dir), nil)
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/", nil))
	if err := os.WriteFile(file, []byte("rebuilt index with new assets"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/", nil))
	if second.Body.String() != "rebuilt index with new assets" || second.Header().Get("ETag") == first.Header().Get("ETag") {
		t.Fatalf("stale rebuilt asset: %s", second.Body.String())
	}
}

func TestInvalidSidecarDoesNotServeEmptySuccess(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), http.FS(fstest.MapFS{
		"index.html.gz": {Data: []byte("invalid gzip")},
	}), nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code == http.StatusOK {
		t.Fatalf("invalid sidecar returned success: %q", response.Body.String())
	}
}

func TestETagMatchAcceptsWeakAndWildcard(t *testing.T) {
	for _, header := range []string{`W/"abc"`, `"other", W/"abc"`, "*"} {
		if !etagMatch(header, `"abc"`) {
			t.Errorf("etagMatch(%q) = false", header)
		}
	}
}

// 外部 webDir 部分重建（identity 已更新、.gz 还是旧的）时：
// ETag 必须与当前实际发送的字节对应，且同一个 ETag 不能对应两份内容。
func TestStaleSidecarKeepsETagAndBodyConsistent(t *testing.T) {
	dir := t.TempDir()
	assets := filepath.Join(dir, "assets")
	if err := os.MkdirAll(assets, 0o700); err != nil {
		t.Fatal(err)
	}
	identityPath := filepath.Join(assets, "s.js")
	sidecarPath := identityPath + ".gz"
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>idx</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identityPath, []byte("AAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecarPath, gzipBytes(t, []byte("AAAA")), 0o600); err != nil {
		t.Fatal(err)
	}
	handler := webAppHandler(http.NotFoundHandler(), http.Dir(dir), nil)

	fetch := func(acceptEncoding string) (string, string) {
		request := httptest.NewRequest(http.MethodGet, "/assets/s.js", nil)
		if acceptEncoding != "" {
			request.Header.Set("Accept-Encoding", acceptEncoding)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Body.String(), response.Header().Get("ETag")
	}

	firstBody, firstETag := fetch("")
	if firstBody != "AAAA" {
		t.Fatalf("first body = %q", firstBody)
	}

	// 只改 identity，.gz 保持旧内容：identity 请求必须返回新字节，ETag 必须变化。
	if err := os.WriteFile(identityPath, []byte("BBBBBBBBBBBBBBBB"), 0o600); err != nil {
		t.Fatal(err)
	}
	secondBody, secondETag := fetch("")
	if secondBody != "BBBBBBBBBBBBBBBB" {
		t.Fatalf("identity request served stale sidecar bytes: %q", secondBody)
	}
	if secondETag == firstETag {
		t.Fatalf("ETag did not change with identity: %s", secondETag)
	}

	// 压缩表示继续使用 sidecar（内容仍是旧的 AAAA），但它有自己的 ETag，
	// 不能与 identity 的新 ETag 相同 —— 否则同一 ETag 会对应两份内容。
	gzipBody, gzipETag := fetch("gzip")
	if gzipBody == "" || gzipETag == secondETag {
		t.Fatalf("compressed representation shares identity ETag: body=%q etag=%s", gzipBody, gzipETag)
	}
	// 再次请求同一表示，ETag/body 必须稳定。
	againBody, againETag := fetch("gzip")
	if againBody != gzipBody || againETag != gzipETag {
		t.Fatalf("compressed representation unstable: %q/%s -> %q/%s", gzipBody, gzipETag, againBody, againETag)
	}

	// sidecar 追上后，压缩表示的 ETag 必须变化（旧 ETag 不再对应新内容）。
	if err := os.WriteFile(sidecarPath, gzipBytes(t, []byte("BBBBBBBBBBBBBBBB")), 0o600); err != nil {
		t.Fatal(err)
	}
	rebuiltBody, rebuiltETag := fetch("gzip")
	if rebuiltBody == "" || rebuiltETag == gzipETag {
		t.Fatalf("etag unchanged after rebuild: %q/%s", rebuiltBody, rebuiltETag)
	}
}

// 注入 HTML 的响应只应有一行 Vary（handler 已按可压缩扩展名添加）。
func TestInjectedHTMLHasSingleVary(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>idx</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	inject := func(_ *http.Request, identity []byte) []byte {
		return append(identity, []byte("<!--injected-->")...)
	}
	handler := webAppHandler(http.NotFoundHandler(), http.Dir(dir), inject)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := len(response.Header().Values("Vary")); got != 1 {
		t.Fatalf("Vary header lines = %d (%v), want 1", got, response.Header().Values("Vary"))
	}
}

func gzipBytes(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func BenchmarkServeHashedJSBrotli(b *testing.B) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)
	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	request.Header.Set("Accept-Encoding", "gzip, deflate, br")
	// Warm the cache so the benchmark measures the hit path (production steady state).
	warm := httptest.NewRecorder()
	handler.ServeHTTP(warm, request)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			b.Fatalf("status = %d", response.Code)
		}
	}
}

func TestRangeRequestOnIndexOrSPARouteDoesNotRedirect(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><html>index</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "index.html"), []byte("<!doctype html><html>sub</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler := webAppHandler(http.NotFoundHandler(), http.Dir(dir), nil)

	for _, target := range []string{"/", "/settings", "/sub/index.html"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Range", "bytes=0-10")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code == http.StatusMovedPermanently || res.Code == http.StatusFound {
			t.Fatalf("Range on %s triggered redirect %d -> %q", target, res.Code, res.Header().Get("Location"))
		}
		if res.Code != http.StatusOK {
			t.Fatalf("Range on %s status = %d, want 200", target, res.Code)
		}
	}
}

func TestInjectedIndexHTMLOmitsETagWithNoStore(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), func(_ *http.Request, html []byte) []byte {
		return append(html, []byte(`<script id="b">{}</script>`)...)
	})
	firstReq := httptest.NewRequest(http.MethodGet, "/", nil)
	firstReq.Header.Set("Accept-Encoding", "gzip")
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, firstReq)
	if first.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", first.Code)
	}
	if got := first.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if etag := first.Header().Get("ETag"); etag != "" {
		t.Fatalf("no-store injected HTML should omit ETag, got %q", etag)
	}
}

func TestZeroByteIdentityFileIsServedAsEmpty200(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), http.FS(fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><html></html>")},
		"empty.txt":  {Data: []byte{}},
	}), nil)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/empty.txt", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("zero-byte file status = %d, want 200", res.Code)
	}
	if res.Body.Len() != 0 {
		t.Fatalf("zero-byte file body = %q", res.Body.String())
	}
}

type countingFS struct {
	base  http.FileSystem
	opens atomic.Int64
	gate  chan struct{}
}

func (f *countingFS) Open(name string) (http.File, error) {
	f.opens.Add(1)
	if f.gate != nil && name == "assets/app.js" {
		<-f.gate
	}
	return f.base.Open(name)
}

func TestAssetCacheImmutableFastPathAndSingleflight(t *testing.T) {
	cfs := &countingFS{base: testWebFS()}
	cache := newAssetCacheWithMode(cfs, true)

	first, ok := cache.get("assets/app.js")
	if !ok || string(first.body("")) != jsBody {
		t.Fatalf("initial immutable get failed: ok=%v", ok)
	}
	opensAfterWarm := cfs.opens.Load()
	if opensAfterWarm == 0 {
		t.Fatal("expected initial miss to open underlying FS")
	}

	// Subsequent hits must not touch the underlying FS at all.
	for range 20 {
		got, ok := cache.get("assets/app.js")
		if !ok || got != first {
			t.Fatalf("immutable cache hit mismatch: ok=%v", ok)
		}
	}
	if after := cfs.opens.Load(); after != opensAfterWarm {
		t.Fatalf("immutable cache hit performed %d extra Open calls, want 0", after-opensAfterWarm)
	}

	// Concurrent misses on the same key must coalesce via singleflight.
	gate := make(chan struct{})
	gatedFS := &countingFS{base: testWebFS(), gate: gate}
	sfCache := newAssetCacheWithMode(gatedFS, true)
	const workers = 12
	var wg sync.WaitGroup
	results := make([]*cachedAsset, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			item, ok := sfCache.get("assets/app.js")
			if !ok {
				t.Errorf("worker %d got !ok", idx)
				return
			}
			results[idx] = item
		}(i)
	}
	close(gate)
	wg.Wait()
	for i := 1; i < workers; i++ {
		if results[i] != results[0] {
			t.Fatalf("worker %d got distinct cachedAsset instance", i)
		}
	}
	// Each loadAsset reads "", ".gz", ".br" (3 opens total) — must not multiply by workers.
	if opens := gatedFS.opens.Load(); opens > 3 {
		t.Fatalf("concurrent misses opened FS %d times, want <= 3 (singleflight)", opens)
	}
}

func TestServeInjectedHTMLPooledCompression(t *testing.T) {
	handler := webAppHandlerWithMode(http.NotFoundHandler(), testWebFS(), func(_ *http.Request, html []byte) []byte {
		return append(html, []byte(`<script type="application/json" id="app-bootstrap">`+strings.Repeat(`"x":1,`, 200)+`</script>`)...)
	}, true)
	for _, enc := range []string{"br", "gzip"} {
		for range 4 {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Accept-Encoding", enc)
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != http.StatusOK || res.Header().Get("Content-Encoding") != enc {
				t.Fatalf("enc=%s code=%d got=%q", enc, res.Code, res.Header().Get("Content-Encoding"))
			}
			decoded := decodeBody(t, res.Body.Bytes(), enc)
			if !strings.Contains(decoded, `id="app-bootstrap"`) {
				t.Fatalf("enc=%s decoded missing bootstrap", enc)
			}
		}
	}
}

func brotliBytes(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := brotli.NewWriter(&buf)
	if _, err := writer.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type readCountingFile struct {
	http.File
	reads *atomic.Int64
}

func (f *readCountingFile) Read(p []byte) (int, error) {
	f.reads.Add(1)
	return f.File.Read(p)
}

type readCountingFS struct {
	base  http.FileSystem
	reads atomic.Int64
}

func (f *readCountingFS) Open(name string) (http.File, error) {
	file, err := f.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &readCountingFile{File: file, reads: &f.reads}, nil
}

// 回归测试 [C1]：并发请求同一个带 sidecar 的可变资源（同时触发 getMutable 校验与
// body() 惰性压缩/解压及 onGrow），不得出现 cachedAsset.mu <-> assetCache.mu 死锁或竞态。
func TestGetMutableConcurrentGzipBrotliNoDeadlock(t *testing.T) {
	payload := []byte(strings.Repeat("console.log('concurrent-static-asset');", 64))
	gzSidecar := gzipBytes(t, payload)
	brSidecar := brotliBytes(t, payload)

	for iter := range 25 {
		fsys := http.FS(fstest.MapFS{
			"index.html":        {Data: []byte("<!doctype html><html></html>")},
			"assets/both.js":    {Data: payload},
			"assets/both.js.gz": {Data: gzSidecar},
			"assets/both.js.br": {Data: brSidecar},
			// 只有 .gz sidecar：br 与 identity 请求会惰性解压/压缩并触发 onGrow，
			// 在修复前会与 getMutable -> mutableHitValid 形成 AB-BA 死锁。
			"assets/gzonly.js":    {Data: payload},
			"assets/gzonly.js.gz": {Data: gzSidecar},
			"assets/pure.js.gz":   {Data: gzSidecar},
		})
		cache := newAssetCacheWithMode(fsys, false)

		const workers = 12
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				targets := []string{"assets/both.js", "assets/gzonly.js", "assets/pure.js"}
				encs := []string{"br", "gzip", ""}
				for step := range 20 {
					name := targets[(id+step)%len(targets)]
					enc := encs[(id+step)%len(encs)]
					item, ok := cache.getWithEncoding(name, enc, true, nil)
					if !ok || item == nil {
						t.Errorf("iter=%d worker=%d name=%s enc=%s: cache miss", iter, id, name, enc)
						return
					}
					body, etag := item.bodyAndETag(enc)
					if len(body) == 0 || etag == "" {
						t.Errorf("iter=%d worker=%d name=%s enc=%s: empty body/etag", iter, id, name, enc)
						return
					}
				}
			}(w)
		}
		close(start)
		wg.Wait()
	}
}

// 回归测试 [M3]：交替请求 br / gzip / identity 时，canonical sources 应把两个 sidecar
// 一次装入同一个 cachedAsset，交替请求全部命中缓存，不发生颠簸重载。
func TestMutableCacheAlternatingSidecarsNoThrashing(t *testing.T) {
	gzSidecar := gzipWithComment(jsBody, "prebuilt-gz")
	brSidecar := brotliBytes(t, []byte(jsBody))
	rcfs := &readCountingFS{
		base: http.FS(fstest.MapFS{
			"index.html":       {Data: []byte("<!doctype html><html></html>")},
			"assets/app.js":    {Data: []byte(jsBody)},
			"assets/app.js.gz": {Data: gzSidecar},
			"assets/app.js.br": {Data: brSidecar},
		}),
	}
	cache := newAssetCacheWithMode(rcfs, false)

	first, ok := cache.getWithEncoding("assets/app.js", "br", true, nil)
	if !ok {
		t.Fatal("initial br load failed")
	}
	readsAfterInitial := rcfs.reads.Load()
	if readsAfterInitial == 0 {
		t.Fatal("expected initial load to read files")
	}
	if !first.hasGzipSidecar || !first.hasBrotliSidecar {
		t.Fatalf("expected both sidecars loaded: hasGz=%v hasBr=%v", first.hasGzipSidecar, first.hasBrotliSidecar)
	}

	for _, enc := range []string{"gzip", "br", "", "gzip", "br", ""} {
		got, ok := cache.getWithEncoding("assets/app.js", enc, true, nil)
		if !ok {
			t.Fatalf("enc=%q returned !ok", enc)
		}
		if got != first {
			t.Fatalf("enc=%q thrashed cache and created a new cachedAsset", enc)
		}
	}
	if after := rcfs.reads.Load(); after != readsAfterInitial {
		t.Fatalf("alternating encodings performed %d extra Read calls, want 0", after-readsAfterInitial)
	}
	if !bytes.Equal(first.body("gzip"), gzSidecar) {
		t.Fatal("gzip representation did not use prebuilt .gz sidecar")
	}
	if !bytes.Equal(first.body("br"), brSidecar) {
		t.Fatal("br representation did not use prebuilt .br sidecar")
	}
}

// 回归测试：HEAD / 在启用 HTML 注入时应与 GET / 返回一致的响应头（no-store、无 ETag、
// 相同 Content-Length 与 Content-Encoding），且不发送响应体。
func TestHeadIndexHTMLMatchesInjectedGETHeaders(t *testing.T) {
	inject := func(_ *http.Request, html []byte) []byte {
		return append(html, []byte(`<script type="application/json" id="app-bootstrap">{"ready":true}</script>`)...)
	}
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), inject)

	for _, acceptEncoding := range []string{"", "gzip", "br"} {
		t.Run("enc="+acceptEncoding, func(t *testing.T) {
			getReq := httptest.NewRequest(http.MethodGet, "/", nil)
			if acceptEncoding != "" {
				getReq.Header.Set("Accept-Encoding", acceptEncoding)
			}
			getRes := httptest.NewRecorder()
			handler.ServeHTTP(getRes, getReq)

			headReq := httptest.NewRequest(http.MethodHead, "/", nil)
			if acceptEncoding != "" {
				headReq.Header.Set("Accept-Encoding", acceptEncoding)
			}
			headRes := httptest.NewRecorder()
			handler.ServeHTTP(headRes, headReq)

			if headRes.Code != http.StatusOK || getRes.Code != http.StatusOK {
				t.Fatalf("status GET=%d HEAD=%d, want 200", getRes.Code, headRes.Code)
			}
			if headRes.Body.Len() != 0 {
				t.Fatalf("HEAD response must have empty body, got %d bytes", headRes.Body.Len())
			}
			if got := headRes.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("HEAD Cache-Control = %q, want no-store", got)
			}
			if etag := headRes.Header().Get("ETag"); etag != "" {
				t.Fatalf("HEAD injected HTML must omit ETag, got %q", etag)
			}
			for _, hdr := range []string{"Cache-Control", "Content-Type", "Content-Encoding", "Content-Length"} {
				if headRes.Header().Get(hdr) != getRes.Header().Get(hdr) {
					t.Fatalf("header %s mismatch: HEAD=%q GET=%q", hdr, headRes.Header().Get(hdr), getRes.Header().Get(hdr))
				}
			}
			if !stringsVaryIncludes(headRes.Header().Values("Vary"), "Accept-Encoding") {
				t.Fatalf("HEAD Vary = %v, want Accept-Encoding", headRes.Header().Values("Vary"))
			}
		})
	}
}

// 回归测试：Range 旁路路径对可压缩扩展名也应设置 Vary: Accept-Encoding，二进制资源不设置。
func TestRangeRequestSetsVaryOnCompressibleAssets(t *testing.T) {
	handler := webAppHandler(http.NotFoundHandler(), testWebFS(), nil)

	jsReq := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	jsReq.Header.Set("Accept-Encoding", "gzip")
	jsReq.Header.Set("Range", "bytes=0-4")
	jsRes := httptest.NewRecorder()
	handler.ServeHTTP(jsRes, jsReq)
	if jsRes.Header().Get("Content-Encoding") != "" {
		t.Fatalf("Range Content-Encoding = %q, want empty", jsRes.Header().Get("Content-Encoding"))
	}
	if !stringsVaryIncludes(jsRes.Header().Values("Vary"), "Accept-Encoding") {
		t.Fatalf("Range on compressible asset missing Vary: Accept-Encoding, got %v", jsRes.Header().Values("Vary"))
	}

	pngReq := httptest.NewRequest(http.MethodGet, "/assets/image.png", nil)
	pngReq.Header.Set("Accept-Encoding", "gzip")
	pngReq.Header.Set("Range", "bytes=0-4")
	pngRes := httptest.NewRecorder()
	handler.ServeHTTP(pngRes, pngReq)
	if stringsVaryIncludes(pngRes.Header().Values("Vary"), "Accept-Encoding") {
		t.Fatalf("Range on binary asset should not set Vary: Accept-Encoding, got %v", pngRes.Header().Values("Vary"))
	}
}
