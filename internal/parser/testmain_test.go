package parser

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// 默认关闭外部 FxTwitter 请求，避免未显式配置本地测试服务的用例访问公网；
	// 需要测试 FxTwitter 的用例通过 t.Setenv 覆盖为本地 httptest 地址。
	_ = os.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", "off")
	os.Exit(m.Run())
}
