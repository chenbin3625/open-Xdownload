package httpapi

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// 默认关闭 FxTwitter 外部回退，避免回退路径在测试中访问公网。
	_ = os.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", "off")
	os.Exit(m.Run())
}
