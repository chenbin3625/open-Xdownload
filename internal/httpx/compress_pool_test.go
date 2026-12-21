package httpx

import (
	"bytes"
	"compress/gzip"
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
