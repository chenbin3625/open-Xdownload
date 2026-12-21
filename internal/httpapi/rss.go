package httpapi

import (
	"encoding/xml"
	"fmt"
	"html"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type rssFeed struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string    `xml:"title"`
	Link          string    `xml:"link"`
	Description   string    `xml:"description"`
	LastBuildDate string    `xml:"lastBuildDate"`
	Items         []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string        `xml:"title"`
	Link        string        `xml:"link"`
	GUID        rssGUID       `xml:"guid"`
	PubDate     string        `xml:"pubDate"`
	Author      string        `xml:"author,omitempty"`
	Description string        `xml:"description"`
	Enclosure   *rssEnclosure `xml:"enclosure,omitempty"`
}

type rssGUID struct {
	IsPermaLink string `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

func isTrustedProxyRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	host := extractRemoteHost(r.RemoteAddr)
	if host == "" {
		return false
	}
	return isTrustedLoginProxy(net.ParseIP(host))
}

func requestForwardedProtoHTTPS(r *http.Request) bool {
	if r == nil || !isTrustedProxyRequest(r) {
		return false
	}
	// 反向代理通常在既有值后追加观测协议，取最右侧（最近一跳代理）的值；
	// 最左侧可能是客户端伪造的原始头，不能采信。
	values := r.Header.Values("X-Forwarded-Proto")
	for i := len(values) - 1; i >= 0; i-- {
		parts := strings.Split(values[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			proto := strings.TrimSpace(parts[j])
			if proto == "" {
				continue
			}
			return strings.EqualFold(proto, "https")
		}
	}
	return false
}

func sanitizeHTTPHost(raw string) string {
	host := strings.TrimSpace(raw)
	if host == "" || len(host) > 255 {
		return "127.0.0.1"
	}
	if strings.ContainsAny(host, "/\\?#@\"'<>") || strings.ContainsFunc(host, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) {
		return "127.0.0.1"
	}
	if h, port, err := net.SplitHostPort(host); err == nil {
		p, pErr := strconv.Atoi(port)
		if h == "" || pErr != nil || p < 1 || p > 65535 {
			return "127.0.0.1"
		}
		// 方括号包裹的字面量（或含冒号的 host）必须是合法 IP，拒绝 [not-ip]:80
		// 这类能通过 SplitHostPort 但会污染 Origin/Link 的畸形主机。
		if strings.HasPrefix(host, "[") || strings.Contains(h, ":") {
			if net.ParseIP(h) == nil {
				return "127.0.0.1"
			}
		}
		return host
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		if net.ParseIP(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")) == nil {
			return "127.0.0.1"
		}
		return host
	}
	if strings.Contains(host, ":") {
		return "127.0.0.1"
	}
	return host
}

func (s *Server) serveTweetRSS(w http.ResponseWriter, r *http.Request) {
	filter, err := parseTweetFilterFromRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	limit := parsePositiveInt(r, "limit", 50, 1, 100)
	filter.Page = 1
	filter.PageSize = limit
	page, err := s.store.ListTweets(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	scheme := "http"
	if r.TLS != nil || requestForwardedProtoHTTPS(r) {
		scheme = "https"
	}
	origin := fmt.Sprintf("%s://%s", scheme, sanitizeHTTPHost(r.Host))
	title := "open-Xdownload 推文归档"
	if filter.Author != "" {
		title = fmt.Sprintf("@%s · open-Xdownload", strings.TrimPrefix(filter.Author, "@"))
	}
	items := make([]rssItem, 0, len(page.Items))
	for _, tw := range page.Items {
		summary := tw.Text
		if tw.Article != nil && tw.Article.Title != "" {
			summary = tw.Article.Title + "\n\n" + tw.Article.PlainText
		}
		itemTitle := fmt.Sprintf("@%s: %s", tw.Author.ScreenName, truncateRunes(strings.ReplaceAll(summary, "\n", " "), 80))
		link := origin + "/tweets?id=" + url.QueryEscape(tw.ID)
		if tw.URL != "" && isSafeHTTPURL(tw.URL) {
			link = strings.TrimSpace(tw.URL)
		}
		item := rssItem{
			Title: itemTitle,
			Link:  link,
			GUID: rssGUID{
				IsPermaLink: "false",
				Value:       "open-xdownload:tweet:" + tw.ID,
			},
			PubDate: tw.CreatedAt.UTC().Format(time.RFC1123Z),
			Author:  tw.Author.ScreenName,
			// RSS 阅读器会把 description 当 HTML 渲染：先做 HTML 转义，再由 encoding/xml
			// 做 XML 转义，避免推文文本里的标签/脚本被执行或普通 <T> 被吞掉。
			Description: html.EscapeString(summary),
		}
		if len(tw.Downloads) > 0 {
			dl := tw.Downloads[0]
			ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(dl.FilePath)))
			if ct == "" {
				ct = "application/octet-stream"
			}
			item.Enclosure = &rssEnclosure{
				URL:    origin + "/api/library/downloads/" + fmt.Sprintf("%d", dl.ID) + "/file",
				Length: dl.Bytes,
				Type:   ct,
			}
		}
		items = append(items, item)
	}
	feed := rssFeed{
		Version: "2.0",
		Channel: rssChannel{
			Title:         title,
			Link:          origin + "/tweets",
			Description:   "Local-first X / Twitter archive feed from open-Xdownload",
			LastBuildDate: time.Now().UTC().Format(time.RFC1123Z),
			Items:         items,
		},
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	_, _ = w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	_ = enc.Encode(feed)
}

func truncateRunes(s string, maxLen int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxLen {
		return string(runes)
	}
	return string(runes[:maxLen]) + "…"
}
