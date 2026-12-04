package limit

import (
	"log/slog"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gomooth/framework/telemetry"
	"go.opentelemetry.io/otel/metric"

	"github.com/ulule/limiter/v3"
)

// limitRejectedCounter 原子指针：provider 装配期重赋值与请求期读取并发安全。
var limitRejectedCounter atomic.Pointer[metric.Int64Counter]

func init() {
	telemetry.OnProviderSet(func() {
		m := telemetry.Meter("limit")
		c, _ := m.Int64Counter("limit.rejected")
		limitRejectedCounter.Store(&c)
	})
}

// config 限流件行为配置。
type config struct {
	// failOpenOnStoreErr 存储错误时放行（限流为软保护，不因存储故障连坐请求可用性）。
	failOpenOnStoreErr bool
}

// RateLimiterOption 限流件行为选项。
type RateLimiterOption func(*config)

// WithFailOpen 存储错误时放行并告警（fail-open）；默认 fail-closed 返回 500。
func WithFailOpen() RateLimiterOption {
	return func(cfg *config) { cfg.failOpenOnStoreErr = true }
}

// RateLimiter 创建限速器中间件
func RateLimiter(keyFn func(*gin.Context) string, limit *limiter.Limiter, opts ...RateLimiterOption) gin.HandlerFunc {
	cfg := config{}
	for _, opt := range opts {
		opt(&cfg)
	}

	return func(c *gin.Context) {
		key := keyFn(c)
		ctx, err := limit.Get(c, key)
		if err != nil {
			if cfg.failOpenOnStoreErr {
				slog.WarnContext(c.Request.Context(), "rate limiter store error, fail-open", "key", key, "err", err)
				c.Next()
				return
			}
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
				"error": "Internal server error",
			})
			return
		}
		if ctx.Reached {
			if p := limitRejectedCounter.Load(); p != nil {
				(*p).Add(c.Request.Context(), 1)
			}

			resetAt := time.Unix(ctx.Reset, 0)
			retryAfter := int64(resetAt.Sub(time.Now()).Seconds())

			c.Header("X-RateLimit-Limit", strconv.FormatInt(ctx.Limit, 10))
			c.Header("X-RateLimit-Remaining", strconv.FormatInt(ctx.Remaining, 10))
			c.Header("X-RateLimit-Reset", resetAt.Format(time.RFC1123))
			c.Header("Retry-After", strconv.FormatInt(retryAfter, 10))

			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error":       "Too many requests",
				"retry_after": retryAfter,
			})
			return
		}

		c.Next()
	}
}
