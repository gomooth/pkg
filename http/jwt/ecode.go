package jwt

import (
	"net/http"

	xc "github.com/gomooth/xerror/xcode"
)

// JWT 域错误码，号段 102xx（族平台 10 段内）。
var (
	// ErrJWTSecretNotSet JWT 密钥未设置。
	ErrJWTSecretNotSet = xc.NewWithHTTPStatus(10201, http.StatusInternalServerError, "JWT 密钥未设置")
	// ErrJWTTokenInvalid JWT 令牌无效。
	ErrJWTTokenInvalid = xc.NewWithHTTPStatus(10202, http.StatusUnauthorized, "JWT 令牌无效")
	// ErrJWTTokenExpired JWT 令牌已过期。
	ErrJWTTokenExpired = xc.NewWithHTTPStatus(10203, http.StatusUnauthorized, "JWT 令牌已过期")
	// ErrJWTTokenRevoked JWT 令牌已撤销。
	ErrJWTTokenRevoked = xc.NewWithHTTPStatus(10204, http.StatusUnauthorized, "JWT 令牌已撤销")
)

func init() {
	xc.Register(ErrJWTSecretNotSet, ErrJWTTokenInvalid, ErrJWTTokenExpired, ErrJWTTokenRevoked)
}
