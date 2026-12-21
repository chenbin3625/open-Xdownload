package httpapi

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/go-chi/chi/v5"
)

// thumbnailFailures 记住无法生成缩略图的永久性失败（WebP/GIF 等未注册解码器、
// 超过像素上限、文件损坏），避免每次请求都重复打开源文件（S3 场景重复 GET）并解码。
var thumbnailFailures = &posterFailureCache{}

const maxThumbnailPixels = 40_000_000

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
	avatarDir := s.store.AvatarDir()
	absAvatarDir, err := filepath.Abs(avatarDir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	absEntryPath, err := filepath.Abs(entry.FilePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rel, err := filepath.Rel(filepath.Clean(absAvatarDir), filepath.Clean(absEntryPath))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(absAvatarDir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	if entry.ContentType != "" {
		w.Header().Set("Content-Type", entry.ContentType)
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	setMediaSecurityHeaders(w)
	http.ServeContent(w, r, filepath.Base(rel), info.ModTime(), f)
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

func serveThumbnailFile(w http.ResponseWriter, r *http.Request, thumbDir, thumbName string) bool {
	root, err := os.OpenRoot(thumbDir)
	if err != nil {
		return false
	}
	defer root.Close()
	f, err := root.Open(thumbName)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	setMediaSecurityHeaders(w)
	http.ServeContent(w, r, thumbName, info.ModTime(), f)
	return true
}

// thumbnailSource 是一次打开得到的缩略图源文件及其原始响应元数据。
// 解码失败时可直接复用同一文件回退原文件，避免本地二次打开与 S3 二次 GET。
type thumbnailSource struct {
	file        io.ReadSeekCloser
	name        string
	modTime     time.Time
	contentType string
	etag        string
}

func (s *Server) openThumbnailSource(ctx context.Context, recordFilePath string, assets map[config.AssetKind]string) (thumbnailSource, error) {
	if assetID := assets[config.AssetImage]; assetID != "" {
		a, file, _, err := s.openAssetByID(ctx, assetID)
		if err == nil {
			etag := ""
			if contentHash := strings.TrimSpace(a.ContentHash); contentHash != "" && !strings.ContainsAny(contentHash, "\"\r\n") {
				etag = `"` + contentHash + `"`
			}
			return thumbnailSource{
				file:        file,
				name:        path.Base(a.Key),
				modTime:     a.CreatedAt,
				contentType: strings.TrimSpace(a.ContentType),
				etag:        etag,
			}, nil
		}
	}
	cfg, err := s.store.GetConfig(ctx)
	if err != nil {
		return thumbnailSource{}, err
	}
	archive, srcFile, info, rel, err := s.openDownloadFileInfo(ctx, cfg.DownloadDir, recordFilePath)
	if err != nil {
		return thumbnailSource{}, err
	}
	return thumbnailSource{
		file:    rootFileReadCloser{file: srcFile, root: archive},
		name:    filepath.Base(rel),
		modTime: info.ModTime(),
	}, nil
}

func serveThumbnailSource(w http.ResponseWriter, r *http.Request, src thumbnailSource) {
	if src.contentType != "" {
		w.Header().Set("Content-Type", src.contentType)
	}
	if src.etag != "" {
		w.Header().Set("ETag", src.etag)
	}
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	setMediaSecurityHeaders(w)
	http.ServeContent(w, r, src.name, src.modTime, src.file)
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
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if record == nil {
		http.NotFound(w, r)
		return
	}
	assets, err := s.store.DownloadAssets(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	ext := strings.ToLower(filepath.Ext(record.FilePath))
	hasImageAsset := assets[config.AssetImage] != ""
	if !hasImageAsset && ext != ".jpg" && ext != ".jpeg" && ext != ".png" {
		s.serveDownloadPreviewWithRecord(w, r, record, assets)
		return
	}
	thumbDir := s.store.ThumbnailDir()
	thumbName := fmt.Sprintf("%d.jpg", id)
	thumbPath := filepath.Join(thumbDir, thumbName)
	if serveThumbnailFile(w, r, thumbDir, thumbName) {
		return
	}
	if r.Method == http.MethodHead {
		s.serveDownloadFileWithRecord(w, r, record, assets)
		return
	}
	if _, failed := thumbnailFailures.lookup(thumbPath); failed {
		// 已知该源文件无法生成缩略图（WebP/GIF/超大像素/损坏），直接回退原文件。
		s.serveDownloadFileWithRecord(w, r, record, assets)
		return
	}

	genCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	var leaderSource *thumbnailSource
	leader, genErr := s.thumbnailGroup().do(r.Context(), thumbPath, func() error {
		if info, statErr := os.Stat(thumbPath); statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return nil
		}
		limiter := s.thumbnailLimiter()
		if err := limiter.acquire(genCtx); err != nil {
			return err
		}
		defer limiter.release()

		src, err := s.openThumbnailSource(genCtx, record.FilePath, assets)
		if err != nil {
			return err
		}
		keepSource := false
		defer func() {
			if !keepSource {
				_ = src.file.Close()
			}
		}()

		imgCfg, _, cfgErr := image.DecodeConfig(src.file)
		if cfgErr != nil {
			thumbnailFailures.store(thumbPath, http.StatusUnsupportedMediaType, "源图片无法生成缩略图")
			keepSource = true
			leaderSource = &src
			return cfgErr
		}
		if imgCfg.Width <= 0 || imgCfg.Height <= 0 || int64(imgCfg.Width)*int64(imgCfg.Height) > maxThumbnailPixels {
			thumbnailFailures.store(thumbPath, http.StatusUnsupportedMediaType, "源图片尺寸超过缩略图上限")
			keepSource = true
			leaderSource = &src
			return fmt.Errorf("image dimensions exceed thumbnail limit: %dx%d", imgCfg.Width, imgCfg.Height)
		}
		if _, seekErr := src.file.Seek(0, io.SeekStart); seekErr != nil {
			return seekErr
		}
		img, _, decodeErr := image.Decode(src.file)
		if decodeErr != nil {
			thumbnailFailures.store(thumbPath, http.StatusUnsupportedMediaType, "源图片无法生成缩略图")
			keepSource = true
			leaderSource = &src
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
	if genErr == nil {
		thumbnailFailures.remove(thumbPath)
		if serveThumbnailFile(w, r, thumbDir, thumbName) {
			return
		}
		if r.Context().Err() != nil {
			return
		}
		s.serveDownloadFileWithRecord(w, r, record, assets)
		return
	}
	if r.Context().Err() != nil {
		// 等待者自身已取消：不再回退打开原图（避免无意义的 S3 双 GET / 后端读取）。
		if leaderSource != nil {
			_ = leaderSource.file.Close()
		}
		return
	}
	if leader && leaderSource != nil {
		defer leaderSource.file.Close()
		if _, seekErr := leaderSource.file.Seek(0, io.SeekStart); seekErr == nil {
			serveThumbnailSource(w, r, *leaderSource)
			return
		}
	}
	s.serveDownloadFileWithRecord(w, r, record, assets)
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
