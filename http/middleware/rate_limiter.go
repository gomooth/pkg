package middleware

import (
	"github.com/gin-gonic/gin"
	"github.com/gomooth/pkg/http/middleware/internal/limit"

	"github.com/ulule/limiter/v3"
)

// RateLimitOption 限速件选项（透传内部实现）。
type RateLimitOption = limit.RateLimiterOption

// WithRateLimitFailOpen 限流存储错误时放行并告警（fail-open：限流为软保护，
// 不因 Redis 等存储故障连坐请求可用性）；默认（不带本选项）fail-closed 返回 500。
func WithRateLimitFailOpen() RateLimitOption {
	return limit.WithFailOpen()
}

// RateLimit 限速
func RateLimit(key string, limiter *limiter.Limiter, opts ...RateLimitOption) gin.HandlerFunc {
	return limit.RateLimiter(func(*gin.Context) string {
		return key
	}, limiter, opts...)
}

// DynamicRateLimit 动态 key 限速，key 从请求上下文中提取
// 适用于按用户、按租户等维度的限流
func DynamicRateLimit(keyFn func(*gin.Context) string, limiter *limiter.Limiter, opts ...RateLimitOption) gin.HandlerFunc {
	return limit.RateLimiter(keyFn, limiter, opts...)
}

// IPRateLimit IP限速
func IPRateLimit(limiter *limiter.Limiter, opts ...RateLimitOption) gin.HandlerFunc {
	return limit.RateLimiter(func(c *gin.Context) string {
		return c.ClientIP()
	}, limiter, opts...)
}
