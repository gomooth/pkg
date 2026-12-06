package jwt

import (
	"context"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"github.com/gomooth/framework/telemetry"
	"github.com/gomooth/pkg/http/httpcontext"
	"github.com/gomooth/pkg/http/jwt"
	"github.com/gomooth/xerror"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// 计数器原子指针：provider 装配期回调重赋值与请求热路径读取并发安全。
var (
	jwtOperationCounter    atomic.Pointer[metric.Int64Counter]
	jwtTokenRefreshCounter atomic.Pointer[metric.Int64Counter]
)

func init() {
	telemetry.OnProviderSet(func() {
		m := telemetry.Meter("jwt")
		c, _ := m.Int64Counter("jwt.operation")
		jwtOperationCounter.Store(&c)
		r, _ := m.Int64Counter("jwt.token.refresh")
		jwtTokenRefreshCounter.Store(&r)
	})
}

// addCount 计数写入（恒 +1）：原子指针取值快照，热路径零锁；
// 计数与维度语义不变。
func addCount(p *atomic.Pointer[metric.Int64Counter], ctx context.Context, attrs ...metric.AddOption) {
	if c := p.Load(); c != nil {
		(*c).Add(ctx, 1, attrs...)
	}
}

type IHandler interface {
	Handle() error
}

type handler struct {
	ctx *gin.Context
	opt *jwt.Option
}

func NewHandler(ctx *gin.Context, opt *jwt.Option) IHandler {
	return &handler{
		ctx: ctx,
		opt: opt,
	}
}

// Handle 鉴权处理
// 只负责验证是否登陆，不处理其他事务
func (h *handler) Handle() error {
	if h.opt == nil || h.opt.RoleConvert() == nil {
		addCount(&jwtOperationCounter, h.ctx.Request.Context(), metric.WithAttributes(
			attribute.String("handler", "stateless"),
			attribute.String("result", "parse_error"),
		))
		return xerror.NewXCode(jwt.ErrJWTTokenInvalid, "jwt: option is empty")
	}

	_, token, err := jwt.ParseTokenWithGinAndOption(h.ctx, h.opt)
	if err != nil {
		addCount(&jwtOperationCounter, h.ctx.Request.Context(), metric.WithAttributes(
			attribute.String("handler", "stateless"),
			attribute.String("result", "parse_error"),
		))
		return xerror.WrapWithXCode(err, jwt.ErrJWTTokenInvalid)
	}

	if token.IsExpired() {
		addCount(&jwtOperationCounter, h.ctx.Request.Context(), metric.WithAttributes(
			attribute.String("handler", "stateless"),
			attribute.String("result", "expired"),
		))
		return xerror.NewXCode(jwt.ErrJWTTokenExpired, "jwt: token expired")
	}

	if token.IsStateful() {
		addCount(&jwtOperationCounter, h.ctx.Request.Context(), metric.WithAttributes(
			attribute.String("handler", "stateless"),
			attribute.String("result", "parse_error"),
		))
		return xerror.NewXCode(jwt.ErrJWTTokenInvalid, "jwt: stateless token required, use JWTWith middleware")
	}

	user, err := token.GetUser(h.opt.RoleConvert())
	if err != nil {
		addCount(&jwtOperationCounter, h.ctx.Request.Context(), metric.WithAttributes(
			attribute.String("handler", "stateless"),
			attribute.String("result", "parse_error"),
		))
		return err
	}

	ensureUserInContext(h.ctx, user)

	addCount(&jwtOperationCounter, h.ctx.Request.Context(), metric.WithAttributes(
		attribute.String("handler", "stateless"),
		attribute.String("result", "success"),
	))
	return nil
}

// ensureUserInContext 将用户信息写入 httpcontext，若 context 不存在则自动创建。
// 若 stx 中已有用户信息则跳过（幂等），避免多个 JWT 中间件重复覆盖。
func ensureUserInContext(ctx *gin.Context, user *httpcontext.User) {
	var stx httpcontext.IHttpContext
	if v, ok := ctx.Get(httpcontext.ContextKey); ok {
		stx, _ = v.(httpcontext.IHttpContext)
	}
	if stx == nil {
		stx = httpcontext.NewContext()
	} else if stx.User() != nil {
		return
	}
	stx.SetUser(*user).StorageTo(ctx)
}
