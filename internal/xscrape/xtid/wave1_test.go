package xtid

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStaleWhileRevalidateReturnsImmediatelyAndInvalidateCancels(t *testing.T) {
	golden := loadGolden(t)
	fs := newFixtureServer(t)

	var mu sync.Mutex
	now := time.Unix(golden.Timestamp, 0)
	opts := options{
		now:      func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		randByte: func() byte { return golden.RandomByte },
	}
	gen := newWithOptions(fs.client(), fs.URL, testUserAgent, opts)
	path := golden.Cases[0].Path

	// Initial fetch populates cache.
	if _, err := gen.Generate(context.Background(), "GET", path); err != nil {
		t.Fatalf("initial Generate: %v", err)
	}

	// Replace "/" handler with one that blocks until canceled.
	started := make(chan struct{}, 1)
	var canceled atomic.Bool
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		canceled.Store(true)
	}))
	defer slowSrv.Close()

	gen.client = slowSrv.Client()
	gen.baseURL = slowSrv.URL
	gen.parsedBase, _ = url.Parse(slowSrv.URL)

	mu.Lock()
	now = now.Add(cacheTTL + time.Minute)
	mu.Unlock()

	start := time.Now()
	got, err := gen.Generate(context.Background(), "GET", path)
	if err != nil {
		t.Fatalf("stale-while-revalidate Generate: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty transaction id from stale cache")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("expected immediate stale return, took %v", elapsed)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("background refresh did not start")
	}

	gen.Invalidate()

	deadline := time.Now().Add(2 * time.Second)
	for !canceled.Load() {
		if time.Now().After(deadline) {
			t.Fatal("expected Invalidate to cancel in-flight fetch")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCrawlForIndicesRejectsSingleAndOutOfBoundsIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/single.js":
			_, _ = w.Write([]byte(`function f(e){return parseInt(e[12],16)}`))
		case "/oob.js":
			_, _ = w.Write([]byte(`function f(e){return parseInt(e[12],16)+parseInt(e[99],16)}`))
		case "/valid.js":
			_, _ = w.Write([]byte(`function f(e){return parseInt(e[3],16)+parseInt(e[15],16)}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gen := New(srv.Client(), srv.URL, testUserAgent)
	indices, err := gen.crawlForIndices(context.Background(), []string{
		srv.URL + "/single.js",
		srv.URL + "/oob.js",
		srv.URL + "/valid.js",
	}, 20)
	if err != nil {
		t.Fatalf("crawlForIndices: %v", err)
	}
	if len(indices) != 2 || indices[0] != 3 || indices[1] != 15 {
		t.Fatalf("indices = %v, want [3 15]", indices)
	}
}
