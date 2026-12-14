package httpapi

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

const (
	maxExportZIPFiles = 500
	maxExportZIPBytes = 2 << 30 // 2 GiB
	maxExportTweets   = 2000
)

func (s *Server) exportMediaZIP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs          []int64 `json:"ids"`
		User         string  `json:"user"`
		Kind         string  `json:"kind"`
		Search       string  `json:"search"`
		Starred      *bool   `json:"starred"`
		TagID        int64   `json:"tagId"`
		CollectionID int64   `json:"collectionId"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	records := []storage.DownloadRecord{}
	if len(req.IDs) > 0 {
		limit := min(len(req.IDs), maxExportZIPFiles)
		fetched, err := s.store.GetDownloadsByIDs(r.Context(), req.IDs[:limit])
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		records = fetched
	} else {
		page, err := s.store.ListLibraryDownloadsPage(r.Context(), storage.LibraryPageOptions{
			Page:     1,
			PageSize: min(storage.MaxLibraryPageSize, maxExportZIPFiles),
			Filter: storage.LibraryFilter{
				Kind:         req.Kind,
				User:         req.User,
				Search:       req.Search,
				Starred:      req.Starred,
				TagID:        req.TagID,
				CollectionID: req.CollectionID,
			},
			Sort: "date_desc",
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		records = page.Items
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
	roots, _ := s.store.DownloadRoots(r.Context())
	if cfg.DownloadDir != "" {
		roots = append([]string{cfg.DownloadDir}, roots...)
	}

	filename := fmt.Sprintf("open-xdownload-media-%s.zip", time.Now().UTC().Format("2006-01-02"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	zw := zip.NewWriter(w)
	defer zw.Close()

	usedNames := map[string]int{}
	var totalWritten int64
	for _, rec := range records {
		if totalWritten >= maxExportZIPBytes {
			break
		}
		resolved, ok := resolvePathWithinRoots(rec.FilePath, roots)
		if !ok {
			continue
		}
		f, err := os.Open(resolved)
		if err != nil {
			continue
		}
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			_ = f.Close()
			continue
		}
		if totalWritten+info.Size() > maxExportZIPBytes && totalWritten > 0 {
			_ = f.Close()
			break
		}
		base := filepath.Base(resolved)
		if rec.UserScreenName != "" {
			base = rec.UserScreenName + "/" + base
		}
		entryName := uniqueZIPEntryName(base, usedNames)
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			_ = f.Close()
			continue
		}
		hdr.Name = entryName
		hdr.Method = zip.Store // 图片/视频已压缩，Store 零 CPU 开销且更快
		entryWriter, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = f.Close()
			continue
		}
		n, _ := io.Copy(entryWriter, f)
		totalWritten += n
		_ = f.Close()
	}
}

func uniqueZIPEntryName(name string, used map[string]int) string {
	lower := strings.ToLower(name)
	count := used[lower]
	used[lower] = count + 1
	if count == 0 {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	return fmt.Sprintf("%s_%d%s", stem, count, ext)
}

func resolvePathWithinRoots(target string, roots []string) (string, bool) {
	if strings.TrimSpace(target) == "" {
		return "", false
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", false
	}
	cleanTarget := filepath.Clean(absTarget)
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(absRoot), cleanTarget)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return cleanTarget, true
		}
	}
	return "", false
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

	bw := bufio.NewWriterSize(w, 32<<10)
	defer bw.Flush()

	exportedCount := min(page.Pagination.Total, maxExportTweets)
	switch format {
	case "json":
		if len(page.Items) == 0 {
			_, _ = bw.WriteString("[]\n")
			return
		}
		_, _ = bw.WriteString("[\n")
	case "markdown":
		writeTweetsMarkdownHeader(bw, exportedCount)
	case "html":
		writeTweetsHTMLHeader(bw)
	}

	written := 0
	for {
		items := page.Items
		if remaining := maxExportTweets - written; len(items) > remaining {
			items = items[:remaining]
		}
		if len(items) > 0 {
			s.enrichTweetsDownloads(r, items)
			for _, tw := range items {
				switch format {
				case "json":
					encoded, encErr := json.MarshalIndent(tw, "  ", "  ")
					if encErr != nil {
						continue
					}
					if written > 0 {
						_, _ = bw.WriteString(",\n")
					}
					_, _ = bw.WriteString("  ")
					_, _ = bw.Write(encoded)
				case "markdown":
					writeTweetMarkdownItem(bw, tw)
				case "html":
					writeTweetHTMLItem(bw, tw)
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
			break
		}
		page = nextPage
	}

	switch format {
	case "json":
		_, _ = bw.WriteString("\n]\n")
	case "html":
		_, _ = bw.WriteString("</body></html>")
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
	if len(tw.Tags) > 0 {
		names := make([]string, len(tw.Tags))
		for i, tg := range tw.Tags {
			names[i] = "#" + tg.Name
		}
		_, _ = w.WriteString("- **标签**: " + strings.Join(names, " ") + "\n")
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

func renderTweetsMarkdown(tweets []storage.ArchivedTweet) string {
	var b strings.Builder
	writeTweetsMarkdownHeader(&b, len(tweets))
	for _, tw := range tweets {
		writeTweetMarkdownItem(&b, tw)
	}
	return b.String()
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
	if tw.URL != "" {
		_, _ = w.WriteString(fmt.Sprintf(`<a href="%s" target="_blank" rel="noreferrer">原推文</a>`, html.EscapeString(tw.URL)))
	}
	_, _ = w.WriteString("</div></article>")
}

func renderTweetsHTML(tweets []storage.ArchivedTweet) string {
	var b strings.Builder
	writeTweetsHTMLHeader(&b)
	for _, tw := range tweets {
		writeTweetHTMLItem(&b, tw)
	}
	b.WriteString("</body></html>")
	return b.String()
}
