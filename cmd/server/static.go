package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"hash/fnv"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/webui"
)

const (
	// hashedAssetCacheControl targets /assets/* which Vite emits with
	// content-hashed filenames. The bytes are immutable, so browsers and
	// intermediary caches can hold them for a year without revalidation —
	// a fresh index.html switches to new hashes automatically.
	hashedAssetCacheControl = "public, max-age=31536000, immutable"
	// htmlCacheControl forces browsers to revalidate index.html on every
	// navigation so newly shipped builds (with new asset hashes) are picked
	// up immediately, while still allowing ETag short-circuiting (304).
	htmlCacheControl = "no-cache"
)

// compressibleExt reports whether a file's content is a text-like asset that
// compresses well. Binary media (images/videos/woff2) are already compressed
// or must keep their raw byte ranges.
var compressibleExt = map[string]bool{
	".js":          true,
	".mjs":         true,
	".css":         true,
	".html":        true,
	".htm":         true,
	".svg":         true,
	".json":        true,
	".map":         true,
	".txt":         true,
	".xml":         true,
	".webmanifest": true,
}

type htmlInjector func(*http.Request, []byte) []byte

func withWebApp(api http.Handler, webDir string, inject htmlInjector) http.Handler {
	if fsys, ok := externalWebApp(webDir); ok {
		return webAppHandlerWithMode(api, fsys, inject, false)
	}
	if fsys, ok := webui.FileSystem(); ok {
		return webAppHandlerWithMode(api, fsys, inject, true)
	}
	return api
}

func externalWebApp(webDir string) (http.FileSystem, bool) {
	if webDir == "" {
		return nil, false
	}
	info, err := os.Stat(webDir)
	if err != nil || !info.IsDir() {
		return nil, false
	}
	fsys := http.Dir(webDir)
	if !fileExists(fsys, "index.html") {
		return nil, false
	}
	return fsys, true
}

// webAppCSP 约束 SPA 可加载的资源。构建产物中没有内联可执行脚本（bootstrap 注入
// 的是 <script type="application/json"> 数据块，不受 script-src 限制），因此
// script-src 可以收到 'self'。style-src 需要 'unsafe-inline'：antd 的 CSS-in-JS
// 会在运行时注入 <style>。媒体与图片需允许 twimg 以显示远端海报。
const webAppCSP = "default-src 'self'; " +
	"base-uri 'self'; " +
	"object-src 'none'; " +
	"frame-ancestors 'none'; " +
	"form-action 'self'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"font-src 'self' data:; " +
	"img-src 'self' data: blob: https://pbs.twimg.com https://*.twimg.com; " +
	"media-src 'self' blob: https://*.twimg.com; " +
	"connect-src 'self'"

func setWebAppSecurityHeaders(w http.ResponseWriter) {
	header := w.Header()
	header.Set("Content-Security-Policy", webAppCSP)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	// 禁止 iframe 嵌套，防止点击劫持。
	header.Set("X-Frame-Options", "DENY")
}

func webAppHandlerWithMode(api http.Handler, fsys http.FileSystem, inject htmlInjector, immutable bool) http.Handler {
	cache := newAssetCacheWithMode(fsys, immutable)
	fileServer := http.FileServer(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			api.ServeHTTP(w, r)
			return
		}
		setWebAppSecurityHeaders(w)
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		}
		// Sidecar 只给内容协商用，禁止直接下载 .br/.gz（错误 Content-Type）。
		if isCompressionSidecar(name) {
			http.NotFound(w, r)
			return
		}

		// Byte ranges apply to the identity file. Sidecar-only embed has no
		// identity on disk — ignore Range and serve the negotiated body.
		// Skip http.FileServer for index.html because FileServer redirects
		// .../index.html to ./ with 301, causing an infinite redirect loop on /.
		// Check Range and oversized mutable files BEFORE hitting assetCache so we
		// never buffer huge or ranged files into RAM.
		isIndexLike := name == "index.html" || strings.HasSuffix("/"+name, "/index.html")
		var preStat assetSource
		var hasPreStat bool
		if !isIndexLike && (!immutable || r.Header.Get("Range") != "") {
			if file, err := fsys.Open(name); err == nil {
				if info, statErr := file.Stat(); statErr == nil && !info.IsDir() {
					preStat = assetSource{size: info.Size(), modified: info.ModTime()}
					hasPreStat = true
				}
				_ = file.Close()
			}
			if hasPreStat && (r.Header.Get("Range") != "" || (!immutable && preStat.size > maxStaticAssetBytes)) {
				setCacheControl(w, name)
				rangeReq := r.Clone(r.Context())
				rangeReq.URL.Path = "/" + name
				fileServer.ServeHTTP(w, rangeReq)
				return
			}
		}

		compressible := compressibleExt[strings.ToLower(path.Ext(name))]
		encoding := ""
		if compressible {
			encoding = httpx.NegotiateEncoding(r.Header.Get("Accept-Encoding"), httpx.EncodingBrotli, httpx.EncodingGzip)
		}

		var pre *assetSource
		if hasPreStat {
			pre = &preStat
		}
		item, ok := cache.getWithEncoding(name, encoding, compressible, pre)
		if !ok {
			if strings.HasPrefix(name, "assets/") || contentTypeFor(name) != "" {
				http.NotFound(w, r)
				return
			}
			name = "index.html"
			compressible = true
			encoding = httpx.NegotiateEncoding(r.Header.Get("Accept-Encoding"), httpx.EncodingBrotli, httpx.EncodingGzip)
			item, ok = cache.getWithEncoding(name, encoding, true, nil)
			if !ok {
				http.NotFound(w, r)
				return
			}
		}
		if compressible {
			w.Header().Add("Vary", "Accept-Encoding")
		}

		if name == "index.html" && inject != nil && r.Method != http.MethodHead {
			identity := item.body("")
			injected := inject(r, identity)
			if len(injected) > 0 && !bytes.Equal(injected, identity) {
				serveInjectedHTML(w, r, injected, encoding)
				return
			}
		}

		serveAsset(w, r, name, item, encoding)
	})
}

func serveInjectedHTML(w http.ResponseWriter, r *http.Request, html []byte, encoding string) {
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	header.Set("Content-Type", "text/html; charset=utf-8")
	// Vary 已由 webAppHandler 按可压缩扩展名统一添加；这里不再重复 Add，
	// 避免响应出现两行相同的 Vary。
	if encoding != "" {
		buf := httpx.AcquireBuffer()
		defer httpx.ReleaseBuffer(buf)
		if err := compressBytesInto(buf, html, encoding); err == nil {
			header.Set("Content-Encoding", encoding)
			header.Set("Content-Length", strconv.Itoa(buf.Len()))
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write(buf.Bytes())
			return
		}
	}
	header.Set("Content-Length", strconv.Itoa(len(html)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(html)
}

func serveAsset(w http.ResponseWriter, r *http.Request, name string, item *cachedAsset, encoding string) {
	body, etag := item.bodyAndETag(encoding)
	if body == nil {
		http.NotFound(w, r)
		return
	}
	header := w.Header()
	setCacheControl(w, name)
	if item.ctype != "" {
		header.Set("Content-Type", item.ctype)
	}
	header.Set("ETag", etag)
	if encoding != "" {
		header.Set("Content-Encoding", encoding)
	}
	if etagMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	header.Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(body)
}

func setCacheControl(w http.ResponseWriter, name string) {
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", hashedAssetCacheControl)
	} else {
		w.Header().Set("Cache-Control", htmlCacheControl)
	}
}

func etagMatch(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || strings.TrimPrefix(part, "W/") == strings.TrimPrefix(etag, "W/") {
			return true
		}
	}
	return false
}

// cachedAsset holds the raw file plus lazily compressed encodings. Hashed
// Vite assets are immutable for the process lifetime, so paying compression
// once (instead of on every request) is the dominant static-serving win:
// antd.js ~477KB Brotli is tens of milliseconds of CPU per hit without a cache.
type cachedAsset struct {
	mu       sync.RWMutex
	identity []byte
	gzip     []byte
	brotli   []byte
	ctype    string
	sources  [3]assetSource
	// etags 缓存"该表示实际发送的字节"对应的预格式化 ETag 字符串。
	etags map[string]string
	// cachedBytes 由 assetCache.mu 保护；onGrow 在表示惰性生成时更新预算。
	cachedBytes int64
	onGrow      func(int64)
}

type assetSource struct {
	size     int64
	modified time.Time
}

func (a *cachedAsset) hasSidecar(encoding string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	switch encoding {
	case httpx.EncodingBrotli:
		return len(a.brotli) > 0
	case httpx.EncodingGzip:
		return len(a.gzip) > 0
	default:
		return a.identity != nil
	}
}

func (a *cachedAsset) ensureIdentity() []byte {
	if a.identity != nil {
		return a.identity
	}
	if len(a.brotli) > 0 {
		a.identity = decompressBytes(a.brotli, httpx.EncodingBrotli)
		if a.identity != nil && a.onGrow != nil {
			a.onGrow(int64(len(a.identity)))
		}
		return a.identity
	}
	if len(a.gzip) > 0 {
		a.identity = decompressBytes(a.gzip, httpx.EncodingGzip)
		if a.identity != nil && a.onGrow != nil {
			a.onGrow(int64(len(a.identity)))
		}
		return a.identity
	}
	return nil
}

func (a *cachedAsset) body(encoding string) []byte {
	a.mu.RLock()
	switch encoding {
	case httpx.EncodingBrotli:
		if len(a.brotli) > 0 {
			b := a.brotli
			a.mu.RUnlock()
			return b
		}
	case httpx.EncodingGzip:
		if len(a.gzip) > 0 {
			b := a.gzip
			a.mu.RUnlock()
			return b
		}
	default:
		if a.identity != nil {
			b := a.identity
			a.mu.RUnlock()
			return b
		}
	}
	a.mu.RUnlock()

	a.mu.Lock()
	defer a.mu.Unlock()
	switch encoding {
	case httpx.EncodingBrotli:
		if len(a.brotli) == 0 {
			id := a.ensureIdentity()
			if id == nil {
				return nil
			}
			compressed, err := compressBytesChecked(id, encoding)
			if err != nil {
				return nil
			}
			a.brotli = compressed
			if a.onGrow != nil {
				a.onGrow(int64(len(a.brotli)))
			}
		}
		return a.brotli
	case httpx.EncodingGzip:
		if len(a.gzip) == 0 {
			id := a.ensureIdentity()
			if id == nil {
				return nil
			}
			compressed, err := compressBytesChecked(id, encoding)
			if err != nil {
				return nil
			}
			a.gzip = compressed
			if a.onGrow != nil {
				a.onGrow(int64(len(a.gzip)))
			}
		}
		return a.gzip
	default:
		return a.ensureIdentity()
	}
}

// bodyAndETag 返回要发送的字节与该字节对应的 ETag。两者由同一次 body() 结果派生，
// 因此不会出现 ETag 与 body 不是同一版本的问题。
func (a *cachedAsset) bodyAndETag(encoding string) ([]byte, string) {
	body := a.body(encoding)
	if body == nil {
		return nil, ""
	}
	a.mu.RLock()
	if etag, ok := a.etags[encoding]; ok {
		a.mu.RUnlock()
		return body, etag
	}
	a.mu.RUnlock()

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.etags == nil {
		a.etags = make(map[string]string, 3)
	}
	if etag, ok := a.etags[encoding]; ok {
		return body, etag
	}
	hasher := fnv.New64a()
	_, _ = hasher.Write(body)
	sum := hasher.Sum64()
	var etag string
	if encoding == "" {
		etag = fmt.Sprintf(`"%x"`, sum)
	} else {
		etag = fmt.Sprintf(`"%x-%s"`, sum, encoding)
	}
	a.etags[encoding] = etag
	return body, etag
}

type assetLoadCall struct {
	done    chan struct{}
	item    *cachedAsset
	sources [3]assetSource
	ok      bool
}

type assetCache struct {
	fsys      http.FileSystem
	immutable bool
	mu        sync.RWMutex
	items     map[string]*cachedAsset
	inflight  map[string]*assetLoadCall
	bytes     int64
}

func newAssetCacheWithMode(fsys http.FileSystem, immutable bool) *assetCache {
	return &assetCache{
		fsys:      fsys,
		immutable: immutable,
		items:     make(map[string]*cachedAsset),
		inflight:  make(map[string]*assetLoadCall),
	}
}

func (c *assetCache) get(name string) (*cachedAsset, bool) {
	return c.getWithEncoding(name, "", compressibleExt[strings.ToLower(path.Ext(name))], nil)
}

func (c *assetCache) getWithEncoding(name, encoding string, compressible bool, preStat *assetSource) (*cachedAsset, bool) {
	if c.immutable {
		return c.getImmutable(name)
	}
	return c.getMutable(name, encoding, compressible, preStat)
}

func (c *assetCache) getImmutable(name string) (*cachedAsset, bool) {
	c.mu.RLock()
	if item, ok := c.items[name]; ok {
		c.mu.RUnlock()
		return item, true
	}
	c.mu.RUnlock()

	c.mu.Lock()
	if item, ok := c.items[name]; ok {
		c.mu.Unlock()
		return item, true
	}
	if call, ok := c.inflight[name]; ok {
		c.mu.Unlock()
		<-call.done
		return call.item, call.ok
	}
	call := &assetLoadCall{done: make(chan struct{})}
	if c.inflight == nil {
		c.inflight = make(map[string]*assetLoadCall)
	}
	c.inflight[name] = call
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.inflight[name] == call {
			delete(c.inflight, name)
		}
		c.mu.Unlock()
		close(call.done)
	}()

	item, ok := c.loadAsset(name, [3]assetSource{}, true, true)
	if !ok {
		return nil, false
	}
	stored := c.storeItem(name, item)
	call.item = stored
	call.ok = true
	return stored, true
}

func (c *assetCache) statFile(name string) assetSource {
	if file, err := c.fsys.Open(name); err == nil {
		var src assetSource
		if info, err := file.Stat(); err == nil && !info.IsDir() {
			src = assetSource{size: info.Size(), modified: info.ModTime()}
		}
		_ = file.Close()
		return src
	}
	return assetSource{}
}

func (c *assetCache) mutableHitValid(item *cachedAsset, sources [3]assetSource, encoding string) bool {
	if item.sources[0] != sources[0] {
		return false
	}
	switch encoding {
	case httpx.EncodingGzip:
		if item.sources[1] != sources[1] {
			return false
		}
		if sources[1].size > 0 && !item.hasSidecar(httpx.EncodingGzip) {
			return false
		}
	case httpx.EncodingBrotli:
		if item.sources[2] != sources[2] {
			return false
		}
		if sources[2].size > 0 && !item.hasSidecar(httpx.EncodingBrotli) {
			return false
		}
	default:
		if sources[0].modified.IsZero() && sources[0].size == 0 {
			if item.sources[1] != sources[1] || item.sources[2] != sources[2] {
				return false
			}
		}
	}
	return true
}

func (c *assetCache) getMutable(name, encoding string, compressible bool, preStat *assetSource) (*cachedAsset, bool) {
	var sources [3]assetSource
	if preStat != nil {
		sources[0] = *preStat
	} else {
		sources[0] = c.statFile(name)
	}
	loadGzip := false
	loadBrotli := false
	hasIdentityOnDisk := sources[0].size > 0 || !sources[0].modified.IsZero()
	if compressible {
		if encoding == httpx.EncodingGzip || !hasIdentityOnDisk {
			sources[1] = c.statFile(name + ".gz")
			loadGzip = sources[1].size > 0
		}
		if encoding == httpx.EncodingBrotli || !hasIdentityOnDisk {
			sources[2] = c.statFile(name + ".br")
			loadBrotli = sources[2].size > 0
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		c.mu.RLock()
		if item, ok := c.items[name]; ok && c.mutableHitValid(item, sources, encoding) {
			c.mu.RUnlock()
			return item, true
		}
		c.mu.RUnlock()

		c.mu.Lock()
		if item, ok := c.items[name]; ok && c.mutableHitValid(item, sources, encoding) {
			c.mu.Unlock()
			return item, true
		}
		if call, ok := c.inflight[name]; ok {
			c.mu.Unlock()
			<-call.done
			if call.sources == sources {
				return call.item, call.ok
			}
			continue
		}
		call := &assetLoadCall{done: make(chan struct{}), sources: sources}
		if c.inflight == nil {
			c.inflight = make(map[string]*assetLoadCall)
		}
		c.inflight[name] = call
		c.mu.Unlock()

		defer func() {
			c.mu.Lock()
			if c.inflight[name] == call {
				delete(c.inflight, name)
			}
			c.mu.Unlock()
			close(call.done)
		}()

		item, ok := c.loadAsset(name, sources, loadGzip, loadBrotli)
		if !ok {
			return nil, false
		}
		stored := c.storeItem(name, item)
		call.item = stored
		call.ok = true
		return stored, true
	}

	item, ok := c.loadAsset(name, sources, loadGzip, loadBrotli)
	if !ok {
		return nil, false
	}
	return c.storeItem(name, item), true
}

func (c *assetCache) loadAsset(name string, sources [3]assetSource, loadGzip, loadBrotli bool) (*cachedAsset, bool) {
	identity, hasIdentity := readOptional(c.fsys, name)
	var gzipBody []byte
	var hasGzip bool
	if loadGzip {
		gzipBody, hasGzip = readOptional(c.fsys, name+".gz")
		if len(gzipBody) == 0 {
			gzipBody = nil
			hasGzip = false
		}
	}
	var brotliBody []byte
	var hasBrotli bool
	if loadBrotli {
		brotliBody, hasBrotli = readOptional(c.fsys, name+".br")
		if len(brotliBody) == 0 {
			brotliBody = nil
			hasBrotli = false
		}
	}
	if !hasIdentity && !hasGzip && !hasBrotli {
		return nil, false
	}
	// identity 文件存在时始终保留（即使有 sidecar）：identity 请求必须返回 identity
	// 文件的真实字节，否则 sidecar 陈旧时会用旧内容回答新 identity 的请求。
	// 内嵌资源没有 identity 文件（sync 脚本按设计删除），因此不会额外占 RSS。
	item := &cachedAsset{
		identity:    identity,
		gzip:        gzipBody,
		brotli:      brotliBody,
		ctype:       contentTypeFor(name),
		sources:     sources,
		cachedBytes: int64(len(identity) + len(gzipBody) + len(brotliBody)),
	}
	item.onGrow = func(delta int64) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.items[name] != item {
			return
		}
		item.cachedBytes += delta
		c.bytes += delta
		if c.bytes > maxStaticCacheBytes {
			clear(c.items)
			c.bytes = 0
		}
	}
	return item, true
}

func (c *assetCache) storeItem(name string, item *cachedAsset) *cachedAsset {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.items[name]; ok && (c.immutable || existing.sources == item.sources) {
		return existing
	}
	if previous := c.items[name]; previous != nil {
		c.bytes -= previous.cachedBytes
	}
	itemBytes := item.cachedBytes
	if c.bytes+itemBytes > maxStaticCacheBytes {
		clear(c.items)
		c.bytes = 0
	} else if _, exists := c.items[name]; !exists && len(c.items) >= 128 {
		for k, evicted := range c.items {
			c.bytes -= evicted.cachedBytes
			delete(c.items, k)
			break
		}
	}
	c.items[name] = item
	c.bytes += itemBytes
	return item
}

func isCompressionSidecar(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".br")
}

// maxStaticAssetBytes 是单个静态资源解压后的上限。超过此值的 sidecar 按损坏处理，
// 防止极小压缩包解压打爆内存（外部 --web-dir 场景）。正常 SPA 产物远小于此值。
const maxStaticAssetBytes = 32 << 20 // 32 MiB
const maxStaticCacheBytes = 256 << 20

func readOptional(fsys http.FileSystem, name string) ([]byte, bool) {
	file, err := fsys.Open(name)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || stat.IsDir() {
		return nil, false
	}
	if stat.Size() > maxStaticAssetBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxStaticAssetBytes+1))
	if err != nil || int64(len(data)) > maxStaticAssetBytes {
		return nil, false
	}
	if data == nil {
		data = []byte{}
	}
	return data, true
}

func contentTypeFor(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ctype := mime.TypeByExtension(ext); ctype != "" {
		return ctype
	}
	switch ext {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".json", ".webmanifest":
		return "application/json"
	default:
		return ""
	}
}

func decompressBytes(data []byte, encoding string) []byte {
	if len(data) == 0 {
		return nil
	}
	switch encoding {
	case httpx.EncodingGzip:
		reader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil
		}
		defer reader.Close()
		decoded, err := io.ReadAll(io.LimitReader(reader, maxStaticAssetBytes+1))
		if err != nil || int64(len(decoded)) > maxStaticAssetBytes {
			return nil
		}
		return decoded
	case httpx.EncodingBrotli:
		decoded, err := io.ReadAll(io.LimitReader(brotli.NewReader(bytes.NewReader(data)), maxStaticAssetBytes+1))
		if err != nil || int64(len(decoded)) > maxStaticAssetBytes {
			return nil
		}
		return decoded
	default:
		return nil
	}
}

func compressBytesInto(dst *bytes.Buffer, data []byte, encoding string) error {
	switch encoding {
	case httpx.EncodingBrotli:
		bw := httpx.BrotliWriterPool.Get().(*brotli.Writer)
		bw.Reset(dst)
		defer func() {
			bw.Reset(io.Discard)
			httpx.BrotliWriterPool.Put(bw)
		}()
		if _, err := bw.Write(data); err != nil {
			_ = bw.Close()
			return err
		}
		return bw.Close()
	default:
		gz := httpx.GzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(dst)
		defer func() {
			gz.Reset(io.Discard)
			httpx.GzipWriterPool.Put(gz)
		}()
		if _, err := gz.Write(data); err != nil {
			_ = gz.Close()
			return err
		}
		return gz.Close()
	}
}

func compressBytesChecked(data []byte, encoding string) ([]byte, error) {
	var buf bytes.Buffer
	if err := compressBytesInto(&buf, data, encoding); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func fileExists(fsys http.FileSystem, name string) bool {
	if name == "" {
		return false
	}
	file, err := fsys.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	stat, err := file.Stat()
	return err == nil && !stat.IsDir()
}
