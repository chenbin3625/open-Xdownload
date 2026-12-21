package httpx

import (
	"bytes"
	"compress/gzip"
	"io"
	"sync"

	"github.com/andybalholm/brotli"
)

const maxPooledBufferCap = 256 << 10

// GzipWriterPool holds reusable level-4 gzip writers.
// Callers must Reset(dst) before use, Close() when done, and Reset(io.Discard) before Put
// so pooled writers do not retain references to caller response writers or buffers.
// Prefer AcquireGzipWriter and ReleaseGzipWriter.
var GzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, 4)
		return w
	},
}

// AcquireGzipWriter returns a level-4 gzip.Writer reset to write to dst.
func AcquireGzipWriter(dst io.Writer) *gzip.Writer {
	if dst == nil {
		dst = io.Discard
	}
	w := GzipWriterPool.Get().(*gzip.Writer)
	w.Reset(dst)
	return w
}

// ReleaseGzipWriter resets w to io.Discard so it detaches from dst and returns it to GzipWriterPool.
// Callers must Close() w before releasing it.
func ReleaseGzipWriter(w *gzip.Writer) {
	if w == nil {
		return
	}
	w.Reset(io.Discard)
	GzipWriterPool.Put(w)
}

// BrotliWriterPool holds reusable level-4 brotli writers.
// Callers must Reset(dst) before use, Close() when done, and Reset(io.Discard) before Put
// so pooled writers do not retain references to caller response writers or buffers.
// Prefer AcquireBrotliWriter and ReleaseBrotliWriter.
var BrotliWriterPool = sync.Pool{
	New: func() any {
		return brotli.NewWriterLevel(io.Discard, 4)
	},
}

// AcquireBrotliWriter returns a level-4 brotli.Writer reset to write to dst.
func AcquireBrotliWriter(dst io.Writer) *brotli.Writer {
	if dst == nil {
		dst = io.Discard
	}
	w := BrotliWriterPool.Get().(*brotli.Writer)
	w.Reset(dst)
	return w
}

// ReleaseBrotliWriter resets w to io.Discard so it detaches from dst and returns it to BrotliWriterPool.
// Callers must Close() w before releasing it.
func ReleaseBrotliWriter(w *brotli.Writer) {
	if w == nil {
		return
	}
	w.Reset(io.Discard)
	BrotliWriterPool.Put(w)
}

var bufferPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

// AcquireBuffer returns a reset bytes.Buffer from the shared pool.
func AcquireBuffer() *bytes.Buffer {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// ReleaseBuffer returns buf to the shared pool unless its capacity exceeds 256 KiB.
func ReleaseBuffer(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > maxPooledBufferCap {
		return
	}
	buf.Reset()
	bufferPool.Put(buf)
}
