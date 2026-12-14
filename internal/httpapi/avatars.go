package httpapi

import (
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"
)

func (s *Server) serveAvatar(w http.ResponseWriter, r *http.Request) {
	screenName := strings.TrimPrefix(strings.TrimSpace(chi.URLParam(r, "screenName")), "@")
	if screenName == "" {
		http.NotFound(w, r)
		return
	}
	entry, err := s.store.GetAvatarCache(r.Context(), screenName)
	if err != nil || entry == nil || entry.FilePath == "" {
		http.NotFound(w, r)
		return
	}
	resolved, ok := resolvePathWithinRoots(entry.FilePath, []string{s.store.AvatarDir()})
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(resolved)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	if entry.ContentType != "" {
		w.Header().Set("Content-Type", entry.ContentType)
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	setMediaSecurityHeaders(w)
	http.ServeContent(w, r, filepath.Base(resolved), info.ModTime(), f)
}

var (
	fallbackThumbGroup   = &posterFetchSingleFlight{}
	fallbackThumbLimiter = make(countingSemaphore, 4)
)

func (s *Server) thumbnailGroup() *posterFetchSingleFlight {
	if s != nil && s.thumbGroup != nil {
		return s.thumbGroup
	}
	return fallbackThumbGroup
}

func (s *Server) thumbnailLimiter() countingSemaphore {
	if s != nil && s.thumbLimiter != nil {
		return s.thumbLimiter
	}
	return fallbackThumbLimiter
}

func serveThumbnailFile(w http.ResponseWriter, r *http.Request, thumbPath string) bool {
	f, err := os.Open(thumbPath)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	setMediaSecurityHeaders(w)
	http.ServeContent(w, r, filepath.Base(thumbPath), info.ModTime(), f)
	return true
}

// serveDownloadThumbnail 返回本地生成并缓存的 JPEG 缩略图（最大边 480px），
// 支持纯离线局域网浏览媒体库；非 JPEG/PNG 格式自动回退到已有预览或原文件端点。
func (s *Server) serveDownloadThumbnail(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	record, err := s.store.GetDownload(r.Context(), id)
	if err != nil || record == nil {
		http.NotFound(w, r)
		return
	}
	ext := strings.ToLower(filepath.Ext(record.FilePath))
	if ext != ".jpg" && ext != ".jpeg" && ext != ".png" {
		s.serveDownloadPreview(w, r)
		return
	}
	thumbDir := s.store.ThumbnailDir()
	thumbPath := filepath.Join(thumbDir, fmt.Sprintf("%d.jpg", id))
	if serveThumbnailFile(w, r, thumbPath) {
		return
	}

	genErr := s.thumbnailGroup().Do(r.Context(), thumbPath, func() error {
		if info, statErr := os.Stat(thumbPath); statErr == nil && !info.IsDir() && info.Size() > 0 {
			return nil
		}
		limiter := s.thumbnailLimiter()
		if err := limiter.acquire(r.Context()); err != nil {
			return err
		}
		defer limiter.release()

		cfg, err := s.store.GetConfig(r.Context())
		if err != nil {
			return err
		}
		srcPath, _, err := s.resolveDownloadPath(r.Context(), cfg.DownloadDir, record.FilePath)
		if err != nil {
			return err
		}
		srcFile, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		img, _, decodeErr := image.Decode(srcFile)
		_ = srcFile.Close()
		if decodeErr != nil {
			return decodeErr
		}
		thumb := resizeDownMaxDim(img, 480)
		if err := os.MkdirAll(thumbDir, 0o700); err != nil {
			return err
		}
		tmpFile, err := os.CreateTemp(thumbDir, ".thumb-*.tmp")
		if err != nil {
			return err
		}
		tmpPath := tmpFile.Name()
		if encErr := jpeg.Encode(tmpFile, thumb, &jpeg.Options{Quality: 80}); encErr != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return encErr
		}
		if closeErr := tmpFile.Close(); closeErr != nil {
			_ = os.Remove(tmpPath)
			return closeErr
		}
		if renameErr := os.Rename(tmpPath, thumbPath); renameErr != nil {
			_ = os.Remove(tmpPath)
			return renameErr
		}
		return nil
	})
	if genErr == nil && serveThumbnailFile(w, r, thumbPath) {
		return
	}
	s.serveDownloadFile(w, r)
}

func resizeDownMaxDim(src image.Image, maxDim int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxDim && h <= maxDim || w <= 0 || h <= 0 {
		return src
	}
	var dstW, dstH int
	if w >= h {
		dstW = maxDim
		dstH = max(1, h*maxDim/w)
	} else {
		dstH = maxDim
		dstW = max(1, w*maxDim/h)
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xs := make([]int, dstW)
	for x := 0; x < dstW; x++ {
		xs[x] = b.Min.X + x*w/dstW
	}

	switch s := src.(type) {
	case *image.YCbCr:
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + y*h/dstH
			dstRow := dst.Pix[y*dst.Stride:]
			yBase := (sy - s.Rect.Min.Y) * s.YStride
			for x, sx := range xs {
				yi := yBase + (sx - s.Rect.Min.X)
				ci := s.COffset(sx, sy)
				r, g, bl := color.YCbCrToRGB(s.Y[yi], s.Cb[ci], s.Cr[ci])
				di := x * 4
				dstRow[di+0] = r
				dstRow[di+1] = g
				dstRow[di+2] = bl
				dstRow[di+3] = 0xff
			}
		}
	case *image.RGBA:
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + y*h/dstH
			srcRow := s.Pix[(sy-s.Rect.Min.Y)*s.Stride:]
			dstRow := dst.Pix[y*dst.Stride:]
			for x, sx := range xs {
				si := (sx - s.Rect.Min.X) * 4
				di := x * 4
				dstRow[di+0] = srcRow[si+0]
				dstRow[di+1] = srcRow[si+1]
				dstRow[di+2] = srcRow[si+2]
				dstRow[di+3] = srcRow[si+3]
			}
		}
	case *image.NRGBA:
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + y*h/dstH
			srcRow := s.Pix[(sy-s.Rect.Min.Y)*s.Stride:]
			dstRow := dst.Pix[y*dst.Stride:]
			for x, sx := range xs {
				si := (sx - s.Rect.Min.X) * 4
				di := x * 4
				sa := srcRow[si+3]
				switch sa {
				case 0xff:
					dstRow[di+0] = srcRow[si+0]
					dstRow[di+1] = srcRow[si+1]
					dstRow[di+2] = srcRow[si+2]
					dstRow[di+3] = 0xff
				case 0:
					dstRow[di+0] = 0
					dstRow[di+1] = 0
					dstRow[di+2] = 0
					dstRow[di+3] = 0
				default:
					a := uint32(sa)
					dstRow[di+0] = uint8(((uint32(srcRow[si+0]) * 0x101 * a) / 0xff) >> 8)
					dstRow[di+1] = uint8(((uint32(srcRow[si+1]) * 0x101 * a) / 0xff) >> 8)
					dstRow[di+2] = uint8(((uint32(srcRow[si+2]) * 0x101 * a) / 0xff) >> 8)
					dstRow[di+3] = sa
				}
			}
		}
	default:
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + y*h/dstH
			for x, sx := range xs {
				dst.Set(x, y, src.At(sx, sy))
			}
		}
	}
	return dst
}
