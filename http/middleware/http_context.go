package middleware

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"syscall"

	"github.com/gin-gonic/gin"
	"github.com/gomooth/framework/telemetry"
	"github.com/gomooth/pkg/http/httpcontext"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// HttpContext 注入自定义上下文，同时自动创建 OTel Span 作为链路追踪入口。
//
// usage:
//
//	r.Use(middleware.HttpContext())
func HttpContext() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		// 取出 request body
		body, _ := ctx.GetRawData()

		// 创建 OTel Span
		tracer := telemetry.Tracer("http")
		spanName := fmt.Sprintf("%s %s", ctx.Request.Method, ctx.FullPath())
		if spanName == "" {
			spanName = fmt.Sprintf("%s %s", ctx.Request.Method, "unknown")
		}

		spanCtx, span := tracer.Start(
			ctx.Request.Context(), spanName,
			trace.WithAttributes(
				attribute.String("http.method", ctx.Request.Method),
				attribute.String("http.url", ctx.Request.URL.String()),
				attribute.String("http.scheme", ctx.Request.URL.Scheme),
				attribute.String("http.host", ctx.Request.Host),
			),
			trace.WithSpanKind(trace.SpanKindServer),
		)
		defer span.End()

		// panic 感知：handler panic 穿透时（本帧 defer 展开），把 span 标记为
		// Error 后 re-panic 交外层恢复件（如 Recovery）兜底响应。注册于状态
		// defer 之后（LIFO 最先执行）——顺序是正确性的关键：sdk 的 SetStatus
		// 单向性（数值低不覆盖高，Error=1 不能覆盖已设的 Ok=2）要求 Error 先
		// 落；panicked 标志再防后执行的状态 defer 用未写出的旧状态覆盖。
		// 静默族 panic 不标 Error（与恢复件降级 Warn 的口径一致）。
		panicked := false

		// defer 记录响应状态码
		defer func() {
			if panicked {
				return
			}
			span.SetAttributes(attribute.Int("http.status_code", ctx.Writer.Status()))
			if ctx.Writer.Status() >= 400 {
				span.SetStatus(codes.Error, http.StatusText(ctx.Writer.Status()))
			} else {
				span.SetStatus(codes.Ok, "")
			}
		}()
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				if !isQuietPanicValue(r) {
					// 故障 panic：span 标记 Error + 记录外层恢复件的 500 终态。
					// exception 事件不在此记：sdk v1.47 的 End() 对 panic 展开中
					// 调用的 defer span.End() 内置 recover-记录-再抛（自动落
					// panic 原值的 exception 事件），此处再 RecordError 即双计。
					span.SetStatus(codes.Error, fmt.Sprintf("panic: %v", r))
					span.SetAttributes(attribute.Int("http.status_code", http.StatusInternalServerError))
				}
				// 静默族（断连 EPIPE/ECONNRESET、哨兵 ErrAbortHandler）非故障：
				// 不标 Error（与恢复件的 Warn 短行口径一致）、span 状态保持未设
				//（Unset）——外层不写 500、无状态码可记。sdk 内置事件不受控，
				// 属 sdk 行为非本层语义。
				panic(r)
			}
		}()

		// 替换 request context 为包含 span 的 context
		ctx.Request = ctx.Request.WithContext(spanCtx)

		// 创建 httpContext
		stx := httpcontext.NewContext(
			httpcontext.WithParent(spanCtx),
			httpcontext.WithRawRequestBody(body),
		)

		// 重新写入 request body
		ctx.Request.Body = io.NopCloser(bytes.NewBuffer(body))

		// 注册自定义上下文
		ctx.Set(httpcontext.ContextKey, stx)

		ctx.Next()
	}
}

// isQuietPanicValue 静默族 panic 判定：断连（EPIPE/ECONNRESET）或哨兵
// （ErrAbortHandler）——非故障形态，恢复件侧降级 Warn 短行、span 侧不标
// Error（消费方与模板 httpserver.Recovery 的同集判定保持一致）。
func isQuietPanicValue(r any) bool {
	err, ok := r.(error)
	if !ok {
		return false
	}
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, http.ErrAbortHandler)
}
