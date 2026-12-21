package xtid

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	stdhtml "html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	metaTagRE      = regexp.MustCompile(`(?is)<meta\b[^>]*>`)
	attrRE         = regexp.MustCompile(`(?is)([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>]+))`)
	animationSVGRE = regexp.MustCompile(`(?is)<svg\b[^>]*\bid\s*=\s*["']loading-x-anim-\d+["'][^>]*>`)
	svgEndRE       = regexp.MustCompile(`(?i)</svg>`)
	pathTagRE      = regexp.MustCompile(`(?is)<path\b[^>]*>`)
	scriptBlockRE  = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script>`)

	// 旧版 webpack 构建直接引用；新版 x-web 也用它命名签名 chunk。
	indicesFileRE = regexp.MustCompile(`(?:\.{0,2}/)?[\w./-]*?\b(?:ondemand\.s|sign\.o)[\w.-]*\.js`)
	// 签名 JS 里的 (e[38],16) 形式索引；多个连续出现时 Python 只保留最后一个捕获。
	keyByteIndicesRE = regexp.MustCompile(`(?:\(\w\[(\d{1,2})\],\s*16\))+`)

	assetURLRE             = regexp.MustCompile(`https?://[\w.-]+/(?:x-web/[\w./-]+|responsive-web/client-web/[\w./-]+)\.js`)
	legacyMainRE           = regexp.MustCompile(`/client-web/main\.([^."']+)\.js`)
	legacyHashMapRE        = regexp.MustCompile(`(?:^|[{,])\s*(\d+):\s*["']([0-9a-f]{7}|[0-9a-f]{16})["']`)
	legacyAnyMapRE         = regexp.MustCompile(`(?:^|[{,])\s*(\d+):\s*["']([A-Za-z][A-Za-z0-9._~-]{0,127})["']`)
	legacyHashValueRE      = regexp.MustCompile(`^(?:[0-9a-f]{7}|[0-9a-f]{16})$`)
	staticImportRE         = regexp.MustCompile(`(?:from\s*|import\s*)["'](\.{1,2}/[^"']+\.js)["']`)
	dynamicImportRE        = regexp.MustCompile("import\\s*\\(\\s*[`\"'](\\.{1,2}/[^`\"']+\\.js)[`\"']\\s*\\)")
	dynamicDefaultImportRE = regexp.MustCompile("import\\s*\\(\\s*[`\"'](\\.{1,2}/[^`\"']+\\.js)[`\"']\\s*\\)\\s*\\.then\\s*\\([^()]*\\.default\\s*\\(\\s*\\)\\s*\\)")

	nonDigitRE = regexp.MustCompile(`[^0-9]+`)
)

const legacyScriptBase = "https://abs.twimg.com/responsive-web/client-web/"

// parseAttrs 解析一个 HTML 开始标签的属性，属性名统一小写。
func parseAttrs(tag string) map[string]string {
	attrs := make(map[string]string)
	for _, m := range attrRE.FindAllStringSubmatch(tag, -1) {
		name := strings.ToLower(m[1])
		value := m[2]
		if value == "" {
			value = m[3]
		}
		if value == "" {
			value = m[4]
		}
		attrs[name] = stdhtml.UnescapeString(value)
	}
	return attrs
}

func parseVerificationKey(page []byte) ([]byte, error) {
	for pos := 0; pos < len(page); {
		loc := metaTagRE.FindIndex(page[pos:])
		if loc == nil {
			break
		}
		tag := page[pos+loc[0] : pos+loc[1]]
		pos += loc[1]
		attrs := parseAttrs(string(tag))
		if attrs["name"] != "twitter-site-verification" {
			continue
		}
		value := strings.TrimSpace(attrs["content"])
		if value == "" {
			return nil, errors.New("首页的 twitter-site-verification meta 缺少 content")
		}
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			// X 偶尔会省略 padding，这里宽松处理。
			decoded, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(value, "="))
			if err != nil {
				return nil, fmt.Errorf("twitter-site-verification 不是合法 base64: %w", err)
			}
		}
		if len(decoded) == 0 {
			return nil, errors.New("twitter-site-verification meta 解码后为空")
		}
		return decoded, nil
	}
	return nil, errors.New("首页缺少 twitter-site-verification meta")
}

// parseAnimationPaths 返回首页中所有 loading-x-anim SVG 的第二个 path 的 d 属性。
// 选择第二个 path 与参考实现的 g:first-child path:nth-child(2) 一致。
func parseAnimationPaths(page []byte) ([]string, error) {
	locs := animationSVGRE.FindAllIndex(page, -1)
	paths := make([]string, 0, len(locs))
	for _, loc := range locs {
		rest := page[loc[1]:]
		endLoc := svgEndRE.FindIndex(rest)
		if endLoc == nil {
			continue
		}
		block := rest[:endLoc[0]]
		tags := pathTagRE.FindAllIndex(block, 2)
		if len(tags) < 2 {
			continue
		}
		d := strings.TrimSpace(parseAttrs(string(block[tags[1][0]:tags[1][1]]))["d"])
		if d == "" {
			continue
		}
		paths = append(paths, d)
	}
	if len(paths) == 0 {
		return nil, errors.New("首页缺少 loading-x-anim 动画数据")
	}
	return paths, nil
}

// parseAnimationRows 复刻参考实现：
//
//	dat = els[idx][9:].split("C")
//	[list(map(float, re.sub(r"[^\d]+", " ", x).split())) for x in dat]
func parseAnimationRows(d string) ([][]float64, error) {
	if len(d) < 9 {
		return nil, fmt.Errorf("动画 path 数据过短: %q", d)
	}
	parts := strings.Split(d[9:], "C")
	rows := make([][]float64, 0, len(parts))
	for _, part := range parts {
		fields := strings.Fields(nonDigitRE.ReplaceAllString(part, " "))
		row := make([]float64, 0, len(fields))
		for _, field := range fields {
			v, err := strconv.ParseFloat(field, 64)
			if err != nil {
				return nil, fmt.Errorf("解析动画数值 %q 失败: %w", field, err)
			}
			row = append(row, v)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func parseKeyByteIndices(js []byte) ([]int, error) {
	matches := keyByteIndicesRE.FindAllSubmatch(js, -1)
	if len(matches) == 0 {
		return nil, errors.New("签名 JS 中未找到 key byte 索引")
	}
	indices := make([]int, 0, len(matches))
	for _, m := range matches {
		v, err := strconv.Atoi(string(m[1]))
		if err != nil {
			return nil, fmt.Errorf("解析 key byte 索引 %q 失败: %w", m[1], err)
		}
		indices = append(indices, v)
	}
	return indices, nil
}

func matchesKeyByteIndices(js []byte) bool {
	return keyByteIndicesRE.Match(js)
}

func matchesIndicesFile(rawURL string) bool {
	return indicesFileRE.MatchString(rawURL)
}

// extractScriptURLs 提取首页引用的脚本地址，兼容两种旧 chunk 映射格式：
// 7 位与 16 位十六进制 hash（twscrape #327/#328 的修复）。
func extractScriptURLs(page []byte) []string {
	var urls []string
	seenURLs := make(map[string]struct{})
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		if _, ok := seenURLs[u]; ok {
			return
		}
		seenURLs[u] = struct{}{}
		urls = append(urls, u)
	}

	for _, u := range assetURLRE.FindAll(page, -1) {
		add(string(u))
	}

	if m := legacyMainRE.FindSubmatch(page); m != nil {
		add(legacyScriptBase + "main." + string(m[1]) + ".js")
	}

	blocks := legacyScriptBlocks(page)
	for _, block := range blocks {
		type hashEntry struct {
			id   string
			hash string
		}
		var hashes []hashEntry
		seen := make(map[string]struct{})
		for _, idx := range legacyHashMapRE.FindAllSubmatchIndex(block, -1) {
			if !hasLegacyMapTrailingDelim(block, idx[1]) {
				continue
			}
			id := string(block[idx[2]:idx[3]])
			hash := string(block[idx[4]:idx[5]])
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			hashes = append(hashes, hashEntry{id: id, hash: hash})
		}
		if len(hashes) == 0 {
			continue
		}
		names := make(map[string]string, len(hashes))
		for _, idx := range legacyAnyMapRE.FindAllSubmatchIndex(block, -1) {
			if !hasLegacyMapTrailingDelim(block, idx[1]) {
				continue
			}
			id := string(block[idx[2]:idx[3]])
			if _, ok := seen[id]; !ok {
				continue
			}
			nameBytes := block[idx[4]:idx[5]]
			name := string(nameBytes)
			if legacyHashValueRE.Match(nameBytes) || !isValidLegacyChunkName(name) {
				continue
			}
			existing, ok := names[id]
			if ok && !isLegacySigningChunkName(name) {
				continue
			}
			if ok && isLegacySigningChunkName(existing) {
				continue
			}
			names[id] = name
		}
		for _, h := range hashes {
			name := names[h.id]
			if name == "" {
				name = h.id
			}
			add(legacyScriptBase + name + "." + h.hash + "a.js")
		}
	}
	return urls
}

func legacyScriptBlocks(page []byte) [][]byte {
	matches := scriptBlockRE.FindAllSubmatch(page, -1)
	if len(matches) == 0 {
		return [][]byte{page}
	}
	blocks := make([][]byte, 0, len(matches))
	for _, m := range matches {
		if len(bytes.TrimSpace(m[1])) > 0 {
			blocks = append(blocks, m[1])
		}
	}
	return blocks
}

func hasLegacyMapTrailingDelim(text []byte, pos int) bool {
	for pos < len(text) {
		switch text[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
			continue
		case ',', '}', '<':
			return true
		default:
			return false
		}
	}
	return true
}

func isValidLegacyChunkName(name string) bool {
	if name == "" || strings.Contains(name, "..") || strings.HasSuffix(name, ".") {
		return false
	}
	return true
}

func isLegacySigningChunkName(name string) bool {
	return strings.HasPrefix(name, "ondemand.s") || strings.HasPrefix(name, "sign.o")
}

// chunkReferences 从脚本内容中提取相对 import，优先返回疑似签名 chunk：
// 当前 x-web 构建用 import("./sign.js").then(e => e.default()) 懒加载它。
func chunkReferences(body []byte, baseURL string) (priority, normal []string) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, nil
	}
	resolve := func(ref string) string {
		u, err := url.Parse(ref)
		if err != nil {
			return ""
		}
		return base.ResolveReference(u).String()
	}
	seenPriority := make(map[string]struct{})
	seenNormal := make(map[string]struct{})
	appendUnique := func(dst []string, seen map[string]struct{}, rawURL string) []string {
		if rawURL == "" {
			return dst
		}
		if _, ok := seen[rawURL]; ok {
			return dst
		}
		seen[rawURL] = struct{}{}
		return append(dst, rawURL)
	}

	for _, m := range dynamicDefaultImportRE.FindAllSubmatch(body, -1) {
		priority = appendUnique(priority, seenPriority, resolve(string(m[1])))
	}
	for _, m := range staticImportRE.FindAllSubmatch(body, -1) {
		normal = appendUnique(normal, seenNormal, resolve(string(m[1])))
	}
	for _, m := range dynamicImportRE.FindAllSubmatch(body, -1) {
		normal = appendUnique(normal, seenNormal, resolve(string(m[1])))
	}
	return priority, normal
}
