package jobs

import (
	"context"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/httpx"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

const (
	// posterFetchTimeout bounds a single poster image fetch.
	posterFetchTimeout = 20 * time.Second
	// maxPosterBytes caps the poster image size；name=small 缩略图通常 <100KB。
	maxPosterBytes = 10 << 20
	// posterSuffix 是视频/GIF 海报文件相对媒体文件的固定后缀。
	posterSuffix = ".preview.jpg"
)

// ensureVideoPoster 为单条视频/GIF 记录补齐 preview_url 与本地海报文件。归档重新
// 遇到已下载媒体时会附带本次解析读到的海报地址调用本函数。返回 fetched（本次抓到了海报）、
// skipped（无需处理或海报已存在）。所有失败只记日志，绝不影响归档任务本身。
func (m *Manager) ensureVideoPoster(ctx context.Context, cfg config.AppConfig, target filestore.Store, record *storage.DownloadRecord, freshPreviewURL string) (fetched bool, skipped bool) {
	if record == nil || record.ID <= 0 || ctx.Err() != nil {
		return false, true
	}
	if !isVideoLikePath(record.FilePath) {
		return false, true
	}
	posterURL := strings.TrimSpace(freshPreviewURL)
	if posterURL == "" || isVideoLikePath(posterURL) {
		if record.PreviewURL != "" && !isVideoLikePath(record.PreviewURL) {
			// 沿用解析得到的真实海报地址（media_url_https），不得用推导值覆盖。
			posterURL = record.PreviewURL
		} else {
			posterURL = storage.VideoPreviewURL(record.MediaURL)
		}
	}
	m.updateVideoPreviewURL(ctx, record, posterURL)
	if posterURL == "" || target.Type() != config.StorageLocal {
		return false, true
	}
	posterPath := record.FilePath + posterSuffix
	exists, err := target.Exists(ctx, posterPath)
	if err != nil || exists {
		return false, true
	}
	posterProxyURL, proxyErr := m.selectMediaProxy(cfg, false)
	if proxyErr != nil {
		log.Printf("backfill video poster %s: %v", record.FilePath, proxyErr)
		return false, false
	}
	if err := savePosterImage(ctx, posterProxyURL, posterURL, posterPath); err != nil {
		log.Printf("backfill video poster %s: %v", record.FilePath, err)
		return false, false
	}
	return true, false
}

// isVideoLikePath reports whether value looks like a video/GIF media path or
// URL（X 的 GIF 实际落地为 mp4，同样纳入海报回填范围）。
func isVideoLikePath(value string) bool {
	switch strings.ToLower(filepath.Ext(strings.SplitN(value, "?", 2)[0])) {
	case ".mp4", ".mov", ".m4v", ".webm", ".ogv", ".gif":
		return true
	default:
		return false
	}
}

// savePosterImage fetches an image over HTTP（代理感知）and publishes it
// atomically to destPath. 预览图地址只允许 twimg.com：即便 downloads 表被篡改，
// 也不能把本服务变成任意地址的抓取代理；重定向同样限定在 twimg.com。var 间接引用
// 便于测试注入。
var savePosterImage = func(ctx context.Context, proxyURL string, rawURL string, destPath string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !httpx.IsTwimgHost(parsed.Hostname()) {
		return fmt.Errorf("预览图地址无效")
	}
	client := httpx.Client(proxyURL, posterFetchTimeout)
	httpx.RestrictRedirects(client, httpx.IsTwimgHost)
	return fetchPosterImage(ctx, client, rawURL, destPath, maxPosterBytes)
}

// fetchPosterImage 下载 rawURL 并原子发布到 destPath。超过 maxBytes 时报错且不发布：
// 截断的图片一旦落盘，之后会因文件已存在而被永久沿用。
func fetchPosterImage(ctx context.Context, client *http.Client, rawURL string, destPath string, maxBytes int64) error {
	fetchCtx, cancel := context.WithTimeout(ctx, posterFetchTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", xapi.UserAgent)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	contentType := response.Header.Get("Content-Type")
	mediaType, _, parseErr := mime.ParseMediaType(contentType)
	if parseErr != nil || !strings.HasPrefix(strings.ToLower(mediaType), "image/") {
		return fmt.Errorf("内容类型无效: %s", contentType)
	}
	temporary, err := os.CreateTemp(filepath.Dir(destPath), ".preview-*.jpg")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	written, err := httpx.CopyLimited(temporary, response.Body, maxBytes)
	if err != nil {
		_ = temporary.Close()
		_ = os.Remove(temporaryPath)
		return err
	}
	if written == 0 {
		_ = temporary.Close()
		_ = os.Remove(temporaryPath)
		return fmt.Errorf("预览图为空")
	}
	if err = temporary.Close(); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	if err = os.Rename(temporaryPath, destPath); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	return nil
}

func (m *Manager) updateVideoPreviewURL(ctx context.Context, record *storage.DownloadRecord, posterURL string) {
	if record == nil || record.ID <= 0 || posterURL == "" || isVideoLikePath(posterURL) || posterURL == record.PreviewURL {
		return
	}
	if err := m.store.UpdateDownloadPreviewURL(ctx, record.ID, posterURL); err != nil {
		log.Printf("backfill download %d preview url: %v", record.ID, err)
		return
	}
	record.PreviewURL = posterURL
}
