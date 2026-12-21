package httpx

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

func TestCompressPoolPruneAndValidateProxyRedaction(t *testing.T) {
	buf := AcquireBuffer()
	buf.WriteString("hello")
	ReleaseBuffer(buf)

	oversized := bytes.NewBuffer(make([]byte, 0, maxPooledBufferCap+1))
	ReleaseBuffer(oversized)

	gz := GzipWriterPool.Get().(*gzip.Writer)
	var gzOut bytes.Buffer
	gz.Reset(&gzOut)
	_, _ = gz.Write([]byte("compress-me"))
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	GzipWriterPool.Put(gz)

	br := BrotliWriterPool.Get().(*brotli.Writer)
	var brOut bytes.Buffer
	br.Reset(&brOut)
	_, _ = br.Write([]byte("compress-me"))
	if err := br.Close(); err != nil {
		t.Fatal(err)
	}
	BrotliWriterPool.Put(br)

	err := ValidateProxyURL("http://user:topsecret@bad host:8080")
	if err == nil || strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), "user") {
		t.Fatalf("ValidateProxyURL leaked credentials: %v", err)
	}

	counter := trafficCounterFor("http://127.0.0.1:19999")
	counter.rx.Add(42)
	_, err = Transport("http://127.0.0.1:19999")
	if err != nil {
		t.Fatal(err)
	}
	PruneProxies(nil)
	if rx, tx := PeekTraffic("http://127.0.0.1:19999"); rx != 0 || tx != 0 {
		t.Fatalf("expected pruned traffic counter, got rx=%d tx=%d", rx, tx)
	}
	transportsMu.RLock()
	_, exists := transports["http://127.0.0.1:19999"]
	transportsMu.RUnlock()
	if exists {
		t.Fatal("expected pruned proxy transport to be removed")
	}
}

func TestAcquireAndReleaseGzipAndBrotliWritersDetachDestination(t *testing.T) {
	ReleaseGzipWriter(nil)
	ReleaseBrotliWriter(nil)

	var gzOut bytes.Buffer
	gz := AcquireGzipWriter(&gzOut)
	if _, err := gz.Write([]byte("hello-gzip")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	gzLenBeforeRelease := gzOut.Len()
	ReleaseGzipWriter(gz)
	// Re-acquire directly from the pool without Reset; writer must be attached to io.Discard, not gzOut.
	gzReused := GzipWriterPool.Get().(*gzip.Writer)
	_, _ = gzReused.Write([]byte("should-not-write-to-gzOut"))
	_ = gzReused.Close()
	ReleaseGzipWriter(gzReused)
	if gzOut.Len() != gzLenBeforeRelease {
		t.Fatalf("ReleaseGzipWriter did not detach destination buffer")
	}
	gr, err := gzip.NewReader(&gzOut)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || string(decoded) != "hello-gzip" {
		t.Fatalf("gzip roundtrip = %q, err=%v", decoded, err)
	}

	var brOut bytes.Buffer
	br := AcquireBrotliWriter(&brOut)
	if _, err := br.Write([]byte("hello-brotli")); err != nil {
		t.Fatal(err)
	}
	if err := br.Close(); err != nil {
		t.Fatal(err)
	}
	brLenBeforeRelease := brOut.Len()
	ReleaseBrotliWriter(br)
	brReused := BrotliWriterPool.Get().(*brotli.Writer)
	_, _ = brReused.Write([]byte("should-not-write-to-brOut"))
	_ = brReused.Close()
	ReleaseBrotliWriter(brReused)
	if brOut.Len() != brLenBeforeRelease {
		t.Fatalf("ReleaseBrotliWriter did not detach destination buffer")
	}
	decoded, err = io.ReadAll(brotli.NewReader(&brOut))
	if err != nil || string(decoded) != "hello-brotli" {
		t.Fatalf("brotli roundtrip = %q, err=%v", decoded, err)
	}
}
