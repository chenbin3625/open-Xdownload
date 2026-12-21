package storage

import (
	"path/filepath"
	"runtime"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

// validateTrustedDownloadRoot 委托给 config.ValidateDownloadRoot，保持存储侧
// 四个环节（repair / seed / 登记 / 读取）与配置侧共享同一份安全判定逻辑。
func validateTrustedDownloadRoot(root string) error {
	return config.ValidateDownloadRoot(root)
}

// sameFilesystemPath 比较两个已 Clean 的绝对路径；Windows 文件系统大小写不敏感。
func sameFilesystemPath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return false
}
