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
// Callers must Reset(dst) before use, Close() before returning, and Put the writer back.
var GzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, 4)
		return w
	},
}

// BrotliWriterPool holds reusable level-4 brotli writers.
// Callers must Reset(dst) before use, Close() before returning, and Put the writer back.
var BrotliWriterPool = sync.Pool{
	New: func() any {
		return brotli.NewWriterLevel(io.Discard, 4)
	},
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
