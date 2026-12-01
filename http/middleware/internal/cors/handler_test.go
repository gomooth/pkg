package cors

import (
	"slices"
	"testing"
)

// TestDefaultHeadersContainAuthorization 默认清单守护：Authorization（标准凭证头，
// 登录回发与自动续期依赖）从默认 allow/expose 清单被移除时必须红灯——
// 跨域浏览器带 Bearer 凭证请求被预检拒绝、JS 读不到续期回发头，均无其他测试可见。
func TestDefaultHeadersContainAuthorization(t *testing.T) {
	if !slices.Contains(defaultAllowHeaders, "Authorization") {
		t.Errorf("默认 allow 清单缺失 Authorization：跨域浏览器无法携带 Bearer 凭证，清单=%v", defaultAllowHeaders)
	}
	if !slices.Contains(defaultExposeHeaders, "Authorization") {
		t.Errorf("默认 expose 清单缺失 Authorization：浏览器 JS 无法读取登录回发/续期头，清单=%v", defaultExposeHeaders)
	}
}
