package jwt

import (
	"github.com/gin-gonic/gin"
	"github.com/gomooth/pkg/http/httpcontext"
	"github.com/gomooth/xerror"
)

// ParseJWTUser 解析 jwt User 信息。
// 静默模式（SilentMode=true）下用户信息解析失败时返回零值 User（非 nil）与
// nil error（User.ID 为零）；非静默模式解析失败返回 (nil, err)。
func ParseJWTUser(ctx *gin.Context, opt *Option) (*httpcontext.User, error) {
	if opt == nil || opt.RoleConvert() == nil {
		return nil, xerror.NewXCode(ErrJWTTokenInvalid, "jwt: option is empty")
	}

	_, tk, err := ParseTokenWithSecret(ctx, opt.Secret(), opt.LegacySecrets()...)
	if err != nil {
		return nil, xerror.WrapWithXCode(err, ErrJWTTokenInvalid)
	}

	if tk.IsExpired() {
		return nil, xerror.NewXCode(ErrJWTTokenExpired, "jwt: token expired")
	}

	user, err := tk.GetUser(opt.RoleConvert())
	if err != nil {
		if !opt.SilentMode() {
			return nil, err
		}
		// 静默模式：吞掉错误但不得返回 nil 指针——调用方会直接读 user.ID，
		// (nil, nil) 形态等于埋 nil 解引用 panic，返回零值 User 对齐 doc 契约
		return &httpcontext.User{}, nil
	}

	return user, nil
}
