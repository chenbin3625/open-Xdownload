package jobs

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// 现有任务测试依赖本地代理/桩数据源；默认关闭 FxTwitter 外部回退，避免测试访问公网。
	_ = os.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", "off")
	os.Exit(m.Run())
}
