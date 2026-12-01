package cors

import (
	"log/slog"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"

	"github.com/gomooth/pkg/http/jwt"
	"github.com/gomooth/pkg/http/restful"
	"github.com/gomooth/utils/sliceutil"
)

type handler struct {
	allowOriginFunc  func(origin string) bool
	allowCredentials *bool // nil 使用默认值 true
	allowMethods     []string
	allowHeaders     []string
	exposeHeaders    []string
	maxAge           time.Duration
}

// defaultAllowHeaders 默认允许的跨域请求头（Authorization 为标准凭证头——
// 删除须同步改守护测试 TestDefaultHeadersContainAuthorization）。
var defaultAllowHeaders = []string{
	"Origin", "Content-Type", "Accept", "User-Agent", "Cookie", "Authorization",
	"X-Requested-With",
}

// defaultExposeHeaders 默认暴露给浏览器 JS 的响应头（Authorization 服务消费者
// 自定义凭证回发、New-Token 服务无状态续期回发——删除须同步改守护测试）。
var defaultExposeHeaders = []string{
	"Authorization", jwt.TokenRefreshHeaderKey, "Content-MD5",
	// 分页响应头
	restful.HasMoreHeaderKey, restful.TotalCountHeaderKey, restful.PageInfoHeaderKey, restful.PageLinkHeaderKey,
	// 错误码
	restful.ErrorCodeHeaderKey, restful.ErrorDataHeaderKey,
}

func New(opts ...Option) gin.HandlerFunc {
	h := &handler{
		allowOriginFunc: nil, // 默认未设置，将输出警告
		allowMethods:    []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		// copy 起步：option 均为 append 语义，直接引用共享 var 会被写穿污染
		allowHeaders:  append([]string(nil), defaultAllowHeaders...),
		exposeHeaders: append([]string(nil), defaultExposeHeaders...),
		maxAge:        12 * time.Hour,
	}

	for _, opt := range opts {
		opt(h)
	}

	// 未设置 AllowOriginFunc 时，默认拒绝跨域请求（同源策略）
	if h.allowOriginFunc == nil {
		slog.Warn("cors: no AllowOriginFunc configured, defaulting to same-origin policy. Use WithCORSAllowOriginFunc to specify allowed origins")
		h.allowOriginFunc = func(origin string) bool {
			return false
		}
	}

	return cors.New(h.getCORSConfig())
}

// isWildcardOriginFunc 检查 AllowOriginFunc 是否为通配（对所有 origin 返回 true）
func (ch handler) isWildcardOriginFunc() bool {
	if ch.allowOriginFunc == nil {
		return false
	}
	return ch.allowOriginFunc("https://evil.com") && ch.allowOriginFunc("https://attacker.net")
}

func (ch handler) getCORSConfig() cors.Config {
	credentials := true
	if ch.allowCredentials != nil {
		credentials = *ch.allowCredentials
	}

	if credentials && ch.isWildcardOriginFunc() {
		slog.Warn("cors: AllowCredentials=true with wildcard AllowOriginFunc is a CSRF risk. Consider restricting allowed origins or disabling credentials.")
	}

	return cors.Config{
		AllowOriginFunc:  ch.allowOriginFunc,
		AllowMethods:     sliceutil.Unique(ch.allowMethods),
		AllowHeaders:     sliceutil.Unique(ch.allowHeaders),
		AllowCredentials: credentials,
		ExposeHeaders:    sliceutil.Unique(ch.exposeHeaders),
		MaxAge:           ch.maxAge,
	}
}
