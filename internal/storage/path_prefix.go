package storage

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// pathCaseInsensitiveProbe 是可变探测入口，便于测试在大小写敏感文件系统上模拟
// Windows/macOS 的行为；生产代码只读调用，不会修改。
var pathCaseInsensitiveProbe = filesystemPathCaseInsensitive

// isPathCaseInsensitive 判断 path 所在文件系统是否大小写不敏感。
// Windows 恒为不敏感；其他系统通过翻转已存在路径组件的 ASCII 大小写并比较
// os.SameFile 探测（兼容挂载的 FAT/NTFS/exFAT 等大小写不敏感卷）。
func isPathCaseInsensitive(path string) bool {
	return pathCaseInsensitiveProbe(path)
}

func filesystemPathCaseInsensitive(path string) bool {
	if runtime.GOOS == "windows" {
		return true
	}
	clean := filepath.Clean(path)
	for {
		info, err := os.Stat(clean)
		if err == nil {
			base := filepath.Base(clean)
			alt := swapASCIICase(base)
			if alt != base {
				altInfo, altErr := os.Stat(filepath.Join(filepath.Dir(clean), alt))
				return altErr == nil && os.SameFile(info, altInfo)
			}
			// 当前组件没有 ASCII 字母，无法探测；继续向上找有字母的已存在组件。
		}
		parent := filepath.Dir(clean)
		if parent == clean {
			break
		}
		clean = parent
	}
	// macOS 默认卷大小写不敏感；路径完全不存在且无法探测时按默认行为处理。
	return runtime.GOOS == "darwin"
}

func swapASCIICase(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	changed := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			c -= 'a' - 'A'
			changed = true
		case c >= 'A' && c <= 'Z':
			c += 'a' - 'A'
			changed = true
		}
		b.WriteByte(c)
	}
	if !changed {
		return s
	}
	return b.String()
}

// asciiLowerPath 只对 ASCII A-Z 做小写，与 SQLite 内置 lower() 保持一致。
func asciiLowerPath(s string) string {
	needs := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			needs = true
			break
		}
	}
	if !needs {
		return s
	}
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// pathPrefixRangeFor 返回目录前缀查询的 [lo, hi) 区间。大小写不敏感模式下
// 区间和 SQL 列都使用 ASCII lower；大小写敏感模式保持原有 BINARY 索引范围。
func pathPrefixRangeFor(dir string, caseInsensitive bool) (string, string) {
	prefix := strings.TrimRight(filepath.Clean(dir), `/\`) + string(filepath.Separator)
	if caseInsensitive {
		prefix = asciiLowerPath(prefix)
	}
	upper := prefix[:len(prefix)-1] + string(prefix[len(prefix)-1]+1)
	return prefix, upper
}

// pathPrefixMatchSQL 生成与 pathPrefixRangeFor 配套的前缀范围谓词。
func pathPrefixMatchSQL(column string, caseInsensitive bool) string {
	if caseInsensitive {
		return "lower(" + column + ") >= ? AND lower(" + column + ") < ?"
	}
	return column + " >= ? AND " + column + " < ?"
}

// pathMatchKey 为路径集合查找生成匹配键：大小写不敏感时统一为小写正斜杠形式，
// 否则保持原样以区分大小写敏感文件系统上的不同文件。
func pathMatchKey(path string, caseInsensitive bool) string {
	if caseInsensitive {
		return libraryMatchPath(path)
	}
	return path
}
