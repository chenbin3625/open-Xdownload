package httpapi

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

const (
	maxExportZIPFiles = 500
	maxExportZIPBytes = 2 << 30 // 2 GiB
	maxExportTweets   = 2000
)

func (s *Server) exportMediaZIP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs     []int64 `json:"ids"`
		User    string  `json:"user"`
		Kind    string  `json:"kind"`
		Search  string  `json:"search"`
		Starred *bool   `json:"starred"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var records []storage.DownloadRecord
	if len(req.IDs) > 0 {
		limit := min(len(req.IDs), maxExportZIPFiles)
		fetched, err := s.store.GetDownloadsByIDs(r.Context(), req.IDs[:limit])
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		records = fetched
	} else {
		pageSize := min(storage.MaxLibraryPageSize, maxExportZIPFiles)
		filter := storage.LibraryFilter{
			Kind:    req.Kind,
			User:    req.User,
			Search:  req.Search,
			Starred: req.Starred,
		}
		for pageNum := 1; len(records) < maxExportZIPFiles; pageNum++ {
			if r.Context().Err() != nil {
				return
			}
			page, err := s.store.ListLibraryDownloadsPage(r.Context(), storage.LibraryPageOptions{
				Page:      pageNum,
				PageSize:  pageSize,
				Filter:    filter,
				Sort:      "date_desc",
				OmitUsers: true,
			})
			if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			if len(page.Items) == 0 {
				break
			}
			records = append(records, page.Items...)
			if pageNum >= page.Pagination.TotalPages {
				break
			}
		}
		if len(records) > maxExportZIPFiles {
			records = records[:maxExportZIPFiles]
		}
	}
	if len(records) == 0 {
		writeError(w, http.StatusNotFound, storage.ErrNotFound("没有可导出的媒体文件", nil))
		return
	}
	cfg, err := s.store.GetConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	ids := make([]int64, 0, len(records))
	for i := range records {
		if records[i].ID > 0 {
			ids = append(ids, records[i].ID)
		}
	}
	var assetsByID map[int64]map[config.AssetKind]string
	if len(ids) > 0 {
		assetsByID, err = s.store.DownloadAssetsBatch(r.Context(), ids)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}

	// 响应头延迟到第一个条目成功打开后再写：全部条目都取不到时返回 404，
	// 而不是一个零条目的 200 压缩包。写头之后任何错误都必须中断响应
	// （panic(http.ErrAbortHandler) 关闭连接），绝不能调用 zw.Close 写出完整
	// Central Directory 让客户端把截断包当成合法 ZIP。
	var zw *zip.Writer
	usedNames := map[string]int{}
	var totalWritten int64
	sawOversize := false
	for _, rec := range records {
		if r.Context().Err() != nil {
			if zw != nil {
				panic(http.ErrAbortHandler)
			}
			return
		}
		remaining := maxExportZIPBytes - totalWritten
		if remaining <= 0 {
			break
		}
		entry, ok := s.openExportEntry(r.Context(), rec, assetsByID[rec.ID], cfg.DownloadDir)
		if !ok {
			continue
		}
		if entry.size > remaining {
			// 超限文件直接跳过，绝不通过 LimitReader 截断成看似完整的条目。
			_ = entry.file.Close()
			sawOversize = true
			continue
		}
		if zw == nil {
			filename := fmt.Sprintf("open-xdownload-media-%s.zip", time.Now().UTC().Format("2006-01-02"))
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
			zw = zip.NewWriter(w)
		}
		base := sanitizeZIPPathSegment(path.Base(strings.ReplaceAll(entry.name, "\\", "/")))
		if base == "" {
			base = "media"
		}
		if userSeg := sanitizeZIPPathSegment(strings.TrimPrefix(rec.UserScreenName, "@")); userSeg != "" {
			base = userSeg + "/" + base
		}
		hdr := &zip.FileHeader{
			Name:     uniqueZIPEntryName(base, usedNames),
			Method:   zip.Store, // 图片/视频已压缩，Store 零 CPU 开销且更快
			Modified: entry.modified,
		}
		hdr.SetMode(0o644)
		entryWriter, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = entry.file.Close()
			log.Printf("exportMediaZIP: create header %q: %v", hdr.Name, err)
			panic(http.ErrAbortHandler)
		}
		// 多读 1 字节用于发现实际内容大于剩余配额（元数据与实际不一致）的情况。
		n, copyErr := io.Copy(entryWriter, io.LimitReader(entry.file, remaining+1))
		_ = entry.file.Close()
		totalWritten += n
		if copyErr != nil {
			log.Printf("exportMediaZIP: write entry %q: %v", hdr.Name, copyErr)
			panic(http.ErrAbortHandler)
		}
		if n > remaining {
			log.Printf("exportMediaZIP: entry %q exceeded remaining zip budget", hdr.Name)
			panic(http.ErrAbortHandler)
		}
	}
	if zw == nil {
		if sawOversize {
			writeError(w, http.StatusRequestEntityTooLarge, &storage.UserFacingError{
				Status:  http.StatusRequestEntityTooLarge,
				Message: "单个媒体文件超过 2 GiB 导出上限",
			})
			return
		}
		writeError(w, http.StatusNotFound, storage.ErrNotFound("所选媒体文件均不可读取", nil))
		return
	}
	if err := zw.Close(); err != nil {
		log.Printf("exportMediaZIP: close zip: %v", err)
		panic(http.ErrAbortHandler)
	}
}

type exportEntry struct {
	file     io.ReadCloser
	name     string
	size     int64
	modified time.Time
}

type rootFileReadCloser struct {
	file *os.File
	root *os.Root
}

func (c rootFileReadCloser) Read(p []byte) (int, error) {
	return c.file.Read(p)
}

func (c rootFileReadCloser) Seek(offset int64, whence int) (int64, error) {
	return c.file.Seek(offset, whence)
}

func (c rootFileReadCloser) Close() error {
	fileErr := c.file.Close()
	rootErr := c.root.Close()
	if fileErr != nil {
		return fileErr
	}
	return rootErr
}

// openExportEntry 与单文件下载接口一致：优先读取记录关联的版本化资产
// （本地/NAS/S3），资产不可用时再回退到 downloads.file_path 旧路径。
func (s *Server) openExportEntry(ctx context.Context, rec storage.DownloadRecord, assets map[config.AssetKind]string, downloadDir string) (exportEntry, bool) {
	for _, kind := range []config.AssetKind{config.AssetImage, config.AssetVideo} {
		assetID := assets[kind]
		if assetID == "" {
			continue
		}
		a, file, _, err := s.openAssetByID(ctx, assetID)
		if err != nil {
			continue
		}
		return exportEntry{file: file, name: path.Base(a.Key), size: a.Size, modified: a.CreatedAt}, true
	}
	archive, f, info, rel, err := s.openDownloadFileInfo(ctx, downloadDir, rec.FilePath)
	if err != nil {
		return exportEntry{}, false
	}
	return exportEntry{file: rootFileReadCloser{file: f, root: archive}, name: filepath.Base(rel), size: info.Size(), modified: info.ModTime()}, true
}

func sanitizeZIPPathSegment(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) || r == '/' || r == '\\' || r == 0 || strings.ContainsRune(`<>:"|?*`, r) {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	seg := strings.TrimSpace(b.String())
	// Windows 资源管理器/BUILTIN 解压拒绝尾随空格与点。
	seg = strings.TrimRight(seg, ". ")
	if seg == "" || seg == "." || seg == ".." {
		return ""
	}
	return seg
}

// uniqueZIPEntryName 返回未被占用的条目名并登记（大小写不敏感）。
// used 的键是已占用的名字，值是该原始名下一次尝试的后缀序号。
func uniqueZIPEntryName(name string, used map[string]int) string {
	lower := strings.ToLower(name)
	if _, taken := used[lower]; !taken {
		used[lower] = 1
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for n := max(used[lower], 1); ; n++ {
		candidate := fmt.Sprintf("%s_%d%s", stem, n, ext)
		key := strings.ToLower(candidate)
		if _, taken := used[key]; !taken {
			used[lower] = n + 1
			used[key] = 1
			return candidate
		}
	}
}

// byteCountWriter 记录是否已有字节真正写到 ResponseWriter，用于判断出错时
// 是否还能返回干净的 HTTP 错误响应，或必须中断连接。
type byteCountWriter struct {
	w       io.Writer
	written int64
}

func (w *byteCountWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.written += int64(n)
	return n, err
}

type stickyStringWriter struct {
	bw  *bufio.Writer
	err error
}

func (w *stickyStringWriter) WriteString(s string) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.bw.WriteString(s)
	if err != nil {
		w.err = err
	}
	return n, err
}

func (w *stickyStringWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.bw.Write(p)
	if err != nil {
		w.err = err
	}
	return n, err
}

func isSafeHTTPURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https")) && parsed.Host != ""
}

func (s *Server) exportTweets(w http.ResponseWriter, r *http.Request) {
	filter, err := parseTweetFilterFromRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "markdown"
	}
	if format != "markdown" && format != "html" && format != "json" {
		writeError(w, http.StatusBadRequest, storage.ErrValidation("导出格式仅支持 markdown、html 或 json"))
		return
	}

	const exportPageSize = 100
	filter.CursorMode = true
	filter.Cursor = ""
	filter.Page = 1
	filter.PageSize = exportPageSize
	page, err := s.store.ListTweets(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	stamp := time.Now().UTC().Format("2006-01-02")
	switch format {
	case "json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="open-xdownload-tweets-%s.json"`, stamp))
	case "markdown":
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="open-xdownload-tweets-%s.md"`, stamp))
	case "html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="open-xdownload-tweets-%s.html"`, stamp))
	}

	tracker := &byteCountWriter{w: w}
	bw := bufio.NewWriterSize(tracker, 32<<10)
	sw := &stickyStringWriter{bw: bw}

	// abortOnMidStreamError 在已经向客户端写出部分响应时中断连接，避免输出
	// 看起来完整（闭合 JSON 数组 / </html>）但实际被截断的 200 响应。
	abortOnMidStreamError := func() {
		if tracker.written > 0 {
			panic(http.ErrAbortHandler)
		}
	}

	exportedCount := min(page.Pagination.Total, maxExportTweets)
	switch format {
	case "json":
		if len(page.Items) == 0 {
			_, _ = sw.WriteString("[]\n")
			if sw.err != nil {
				log.Printf("exportTweets: write empty json: %v", sw.err)
				return
			}
			if err := bw.Flush(); err != nil {
				log.Printf("exportTweets: flush empty json: %v", err)
			}
			return
		}
		_, _ = sw.WriteString("[\n")
	case "markdown":
		writeTweetsMarkdownHeader(sw, exportedCount)
	case "html":
		writeTweetsHTMLHeader(sw)
	}
	if sw.err != nil {
		log.Printf("exportTweets: write header: %v", sw.err)
		return
	}

	written := 0
	for {
		if r.Context().Err() != nil {
			abortOnMidStreamError()
			return
		}
		items := page.Items
		if remaining := maxExportTweets - written; len(items) > remaining {
			items = items[:remaining]
		}
		if len(items) > 0 {
			if format == "json" {
				s.enrichTweetsDownloads(r, items)
			}
			for _, tw := range items {
				if r.Context().Err() != nil {
					abortOnMidStreamError()
					return
				}
				switch format {
				case "json":
					encoded, encErr := json.MarshalIndent(tw, "  ", "  ")
					if encErr != nil {
						continue
					}
					if written > 0 {
						_, _ = sw.WriteString(",\n")
					}
					_, _ = sw.WriteString("  ")
					_, _ = sw.Write(encoded)
				case "markdown":
					writeTweetMarkdownItem(sw, tw)
				case "html":
					writeTweetHTMLItem(sw, tw)
				}
				if sw.err != nil {
					log.Printf("exportTweets: write item: %v", sw.err)
					return
				}
				written++
			}
		}
		if written >= maxExportTweets || !page.HasMore || page.NextCursor == "" {
			break
		}
		filter.Cursor = page.NextCursor
		filter.PageSize = min(exportPageSize, maxExportTweets-written)
		nextPage, nextErr := s.store.ListTweets(r.Context(), filter)
		if nextErr != nil {
			log.Printf("exportTweets: list next page: %v", nextErr)
			// 不能静默 break 后补上闭合符返回 200：已写出的部分响应直接中断，
			// 尚未写出任何字节时返回干净的 500。
			if tracker.written > 0 {
				panic(http.ErrAbortHandler)
			}
			w.Header().Del("Content-Disposition")
			w.Header().Del("Content-Type")
			writeError(w, http.StatusInternalServerError, nextErr)
			return
		}
		page = nextPage
	}

	switch format {
	case "json":
		_, _ = sw.WriteString("\n]\n")
	case "html":
		_, _ = sw.WriteString("</body></html>")
	}
	if sw.err != nil {
		log.Printf("exportTweets: write footer: %v", sw.err)
		return
	}
	if err := bw.Flush(); err != nil {
		log.Printf("exportTweets: flush: %v", err)
	}
}

func writeTweetsMarkdownHeader(w io.StringWriter, count int) {
	_, _ = w.WriteString("---\n")
	_, _ = w.WriteString("generator: open-Xdownload\n")
	_, _ = w.WriteString("exported_at: " + time.Now().UTC().Format(time.RFC3339) + "\n")
	_, _ = w.WriteString("count: " + strconv.Itoa(count) + "\n")
	_, _ = w.WriteString("---\n\n")
	_, _ = w.WriteString("# X 推文归档导出\n\n")
}

func writeTweetMarkdownItem(w io.StringWriter, tw storage.ArchivedTweet) {
	_, _ = w.WriteString(fmt.Sprintf("## %s (@%s)\n\n", tw.Author.Name, tw.Author.ScreenName))
	_, _ = w.WriteString(fmt.Sprintf("- **时间**: %s\n", tw.CreatedAt.UTC().Format("2006-01-02 15:04:05 UTC")))
	_, _ = w.WriteString(fmt.Sprintf("- **链接**: %s\n", tw.URL))
	if tw.Metrics != nil {
		_, _ = w.WriteString(fmt.Sprintf("- **互动**: 赞 %d · 转发 %d · 回复 %d · 浏览 %d\n", tw.Metrics.Likes, tw.Metrics.Retweets, tw.Metrics.Replies, tw.Metrics.Views))
	}
	_, _ = w.WriteString("\n")
	if tw.Text != "" {
		_, _ = w.WriteString(tw.Text + "\n\n")
	}
	if tw.Article != nil {
		_, _ = w.WriteString("### " + tw.Article.Title + "\n\n")
		if tw.Article.PlainText != "" {
			_, _ = w.WriteString(tw.Article.PlainText + "\n\n")
		}
	}
	if tw.Poll != nil && len(tw.Poll.Choices) > 0 {
		_, _ = w.WriteString("**投票快照**:\n")
		for _, ch := range tw.Poll.Choices {
			_, _ = w.WriteString(fmt.Sprintf("- %s: %d 票\n", ch.Label, ch.Votes))
		}
		_, _ = w.WriteString("\n")
	}
	for _, dl := range tw.Downloads {
		_, _ = w.WriteString(fmt.Sprintf("- 媒体文件: `%s`\n", dl.FilePath))
	}
	_, _ = w.WriteString("\n---\n\n")
}

func writeTweetsHTMLHeader(w io.StringWriter) {
	_, _ = w.WriteString(`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>open-Xdownload 推文归档</title><style>
:root{color-scheme:light dark}body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;max-width:780px;margin:0 auto;padding:24px 16px;line-height:1.6}
article{border:1px solid color-mix(in srgb,currentColor 16%,transparent);border-radius:12px;padding:16px 20px;margin-bottom:16px}
header{display:flex;justify-content:space-between;gap:12px;margin-bottom:8px;font-size:14px;opacity:.85}
.body{white-space:pre-wrap;word-break:break-word;margin:8px 0}.meta{font-size:12px;opacity:.7;margin-top:8px}.pill{display:inline-block;padding:2px 8px;border-radius:999px;font-size:12px;border:1px solid color-mix(in srgb,currentColor 20%,transparent);margin-right:6px}
</style></head><body><h1>open-Xdownload 推文归档</h1>`)
}

func writeTweetHTMLItem(w io.StringWriter, tw storage.ArchivedTweet) {
	_, _ = w.WriteString("<article><header><strong>")
	_, _ = w.WriteString(html.EscapeString(tw.Author.Name))
	_, _ = w.WriteString(" @")
	_, _ = w.WriteString(html.EscapeString(tw.Author.ScreenName))
	_, _ = w.WriteString("</strong><time>")
	_, _ = w.WriteString(html.EscapeString(tw.CreatedAt.UTC().Format("2006-01-02 15:04 UTC")))
	_, _ = w.WriteString("</time></header><div class=\"body\">")
	_, _ = w.WriteString(html.EscapeString(tw.Text))
	_, _ = w.WriteString("</div>")
	if tw.Article != nil && (tw.Article.Title != "" || tw.Article.PlainText != "") {
		_, _ = w.WriteString("<h3>" + html.EscapeString(tw.Article.Title) + "</h3><div class=\"body\">" + html.EscapeString(tw.Article.PlainText) + "</div>")
	}
	if tw.Poll != nil && len(tw.Poll.Choices) > 0 {
		_, _ = w.WriteString("<ul>")
		for _, ch := range tw.Poll.Choices {
			_, _ = w.WriteString(fmt.Sprintf("<li>%s (%d)</li>", html.EscapeString(ch.Label), ch.Votes))
		}
		_, _ = w.WriteString("</ul>")
	}
	_, _ = w.WriteString("<div class=\"meta\">")
	if tw.Metrics != nil {
		_, _ = w.WriteString(fmt.Sprintf("❤ %d · ↻ %d · 💬 %d · 👁 %d · ", tw.Metrics.Likes, tw.Metrics.Retweets, tw.Metrics.Replies, tw.Metrics.Views))
	}
	if tw.URL != "" && isSafeHTTPURL(tw.URL) {
		_, _ = w.WriteString(fmt.Sprintf(`<a href="%s" target="_blank" rel="noreferrer">原推文</a>`, html.EscapeString(strings.TrimSpace(tw.URL))))
	}
	_, _ = w.WriteString("</div></article>")
}
