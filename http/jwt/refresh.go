package jwt

import (
	"context"

	"github.com/gomooth/framework/xcode"
	"github.com/gomooth/xerror"
)

// ParseRefreshToken 校验 refresh token 字符串：签名与有效期（经 opt 密钥）、
// 类型必须为 refresh、且在 store 中有效（未被轮换/吊销）。
// 返回的 IToken 可用于提取用户信息（GetUser）。
func ParseRefreshToken(ctx context.Context, tokenStr string, opt *Option, store StatefulStore) (IToken, error) {
	if opt == nil || opt.Secret() == nil {
		return nil, xerror.NewXCode(xcode.ErrJWTSecretNotSet, "jwt: secret not set")
	}
	if store == nil {
		return nil, xerror.NewXCode(xcode.ErrJWTTokenInvalid, "jwt: refresh store not configured")
	}

	c, err := parseToken(tokenStr, opt.Secret(), opt.LegacySecrets(), opt.Leeway(), opt.SigningMethods())
	if err != nil {
		return nil, xerror.WrapWithXCode(err, xcode.ErrJWTTokenInvalid)
	}
	if c.Typ != TokenTypeRefresh {
		return nil, xerror.NewXCode(xcode.ErrJWTTokenInvalid, "jwt: not a refresh token")
	}

	tk := newTokenWith(c)
	tk.secret = opt.Secret()
	tk.leeway = opt.Leeway()

	if tk.IsExpired() {
		return nil, xerror.NewXCode(xcode.ErrJWTTokenExpired, "jwt: refresh token expired")
	}

	if err := store.Check(ctx, c.UserID, tokenStr); err != nil {
		return nil, xerror.WrapWithXCode(err, xcode.ErrJWTTokenInvalid)
	}

	return tk, nil
}

// ParseRefreshTokenLoose 仅校验 refresh token 本体（签名+类型+有效期），
// 不查 store——供刷新流程分步组合（先验本体、再查 store 判轮换/重放）。
func ParseRefreshTokenLoose(tokenStr string, opt *Option) (IToken, error) {
	if opt == nil || opt.Secret() == nil {
		return nil, xerror.NewXCode(xcode.ErrJWTSecretNotSet, "jwt: secret not set")
	}

	c, err := parseToken(tokenStr, opt.Secret(), opt.LegacySecrets(), opt.Leeway(), opt.SigningMethods())
	if err != nil {
		return nil, xerror.WrapWithXCode(err, xcode.ErrJWTTokenInvalid)
	}
	if c.Typ != TokenTypeRefresh {
		return nil, xerror.NewXCode(xcode.ErrJWTTokenInvalid, "jwt: not a refresh token")
	}

	tk := newTokenWith(c)
	tk.secret = opt.Secret()
	tk.leeway = opt.Leeway()

	if tk.IsExpired() {
		return nil, xerror.NewXCode(xcode.ErrJWTTokenExpired, "jwt: refresh token expired")
	}
	return tk, nil
}
