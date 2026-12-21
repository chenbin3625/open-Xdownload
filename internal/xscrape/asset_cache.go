package xscrape

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// assetCacheTTL 让同一冷启动或周期刷新窗口内的 xtid 与 queryId 发现共享首页 HTML 与 JS 响应，
	// 避免把 x.com 首页和相同 JS bundle 抓两遍。
	assetCacheTTL           = 2 * time.Minute
	maxAssetCacheEntries    = 32
	maxAssetCacheEntryBytes = 16 << 20
	maxAssetCacheTotalBytes = 64 << 20
)

type assetCacheEntry struct {
	status    int
	header    http.Header
	body      []byte
	expiresAt time.Time
}

type assetInflightCall struct {
	done   chan struct{}
	status int
	header http.Header
	body   []byte
	cached bool
	err    error
}

type assetCache struct {
	mu         sync.Mutex
	gen        uint64
	totalBytes int
	entries    map[string]*assetCacheEntry
	inflight   map[string]*assetInflightCall
}

func (c *assetCache) getLocked(key string, now time.Time) (*assetCacheEntry, bool) {
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expiresAt) {
		c.totalBytes -= len(entry.body)
		delete(c.entries, key)
		return nil, false
	}
	return entry, true
}

func (c *assetCache) putIfGen(key string, status int, header http.Header, body []byte, now time.Time, gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return false
	}
	if len(body) > maxAssetCacheEntryBytes || len(body) > maxAssetCacheTotalBytes {
		return false
	}
	if c.entries == nil {
		c.entries = make(map[string]*assetCacheEntry, 8)
	}
	for k, existing := range c.entries {
		if !now.Before(existing.expiresAt) {
			c.totalBytes -= len(existing.body)
			delete(c.entries, k)
		}
	}
	if existing, ok := c.entries[key]; ok {
		c.totalBytes -= len(existing.body)
		delete(c.entries, key)
	}
	for len(c.entries) >= maxAssetCacheEntries || (len(c.entries) > 0 && c.totalBytes+len(body) > maxAssetCacheTotalBytes) {
		var oldestKey string
		var oldestExp time.Time
		for k, existing := range c.entries {
			if oldestKey == "" || existing.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = existing.expiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		c.totalBytes -= len(c.entries[oldestKey].body)
		delete(c.entries, oldestKey)
	}
	// body 由 RoundTrip 经 io.ReadAll 独占分配且对外仅以只读 bytes.NewReader 暴露，无需二次拷贝。
	c.entries[key] = &assetCacheEntry{
		status:    status,
		header:    header,
		body:      body,
		expiresAt: now.Add(assetCacheTTL),
	}
	c.totalBytes += len(body)
	return true
}

func (c *assetCache) clear() {
	c.mu.Lock()
	c.gen++
	c.entries = nil
	c.inflight = nil
	c.totalBytes = 0
	c.mu.Unlock()
}

type cachingAssetTransport struct {
	engine *Engine
	proxy  string
	base   http.RoundTripper
}

func (e *Engine) assetRoundTripper(proxy string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return cachingAssetTransport{
		engine: e,
		proxy:  strings.TrimSpace(proxy),
		base:   base,
	}
}

func cachedHTTPResponse(req *http.Request, status int, header http.Header, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Status:        http.StatusText(status),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

func (t cachingAssetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.Method != http.MethodGet || req.URL == nil {
		return t.base.RoundTrip(req)
	}
	key := t.proxy + "\x00" + req.URL.String()
	cache := &t.engine.assets

	for attempt := 0; attempt < 2; attempt++ {
		now := t.engine.now()
		cache.mu.Lock()
		if cached, ok := cache.getLocked(key, now); ok {
			cache.mu.Unlock()
			return cachedHTTPResponse(req, cached.status, cached.header, cached.body), nil
		}
		if existing, ok := cache.inflight[key]; ok {
			cache.mu.Unlock()
			select {
			case <-existing.done:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			if existing.cached {
				return cachedHTTPResponse(req, existing.status, existing.header, existing.body), nil
			}
			if existing.err != nil {
				// 若 leader 因自身取消或超时中止而当前等待者仍存活，则允许重试一次自行发起请求。
				if (errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) && req.Context().Err() == nil && attempt == 0 {
					continue
				}
				return nil, existing.err
			}
			// 非 200 或超限流式响应未入缓存，回退直连。
			return t.base.RoundTrip(req)
		}

		call := &assetInflightCall{done: make(chan struct{})}
		if cache.inflight == nil {
			cache.inflight = make(map[string]*assetInflightCall, 8)
		}
		cache.inflight[key] = call
		gen := cache.gen
		cache.mu.Unlock()

		finished := false
		finish := func() {
			if finished {
				return
			}
			finished = true
			cache.mu.Lock()
			if cache.inflight[key] == call {
				delete(cache.inflight, key)
			}
			cache.mu.Unlock()
			close(call.done)
		}
		defer finish()

		resp, err := t.base.RoundTrip(req)
		if err != nil {
			call.err = err
			finish()
			return nil, err
		}
		if resp == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
			finish()
			return resp, nil
		}
		buf, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAssetCacheEntryBytes+1))
		if readErr != nil {
			_ = resp.Body.Close()
			call.err = readErr
			finish()
			return nil, readErr
		}
		if len(buf) <= maxAssetCacheEntryBytes {
			_ = resp.Body.Close()
			headerClone := resp.Header.Clone()
			if cache.putIfGen(key, resp.StatusCode, headerClone, buf, t.engine.now(), gen) {
				call.status = resp.StatusCode
				call.header = headerClone
				call.body = buf
				call.cached = true
			}
			finish()
			resp.Body = io.NopCloser(bytes.NewReader(buf))
			resp.ContentLength = int64(len(buf))
			return resp, nil
		}
		finish()
		origBody := resp.Body
		resp.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(buf), origBody),
			Closer: origBody,
		}
		return resp, nil
	}
	return t.base.RoundTrip(req)
}
