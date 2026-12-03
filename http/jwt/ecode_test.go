package jwt

import (
	"net/http"
	"testing"

	xc "github.com/gomooth/xerror/xcode"
)

// TestJWTEcodeCodes 锁定 JWT 域错误码三元组（码值/HTTP 状态/文案）
func TestJWTEcodeCodes(t *testing.T) {
	cases := []struct {
		name       string
		code       xc.XCode
		wantCode   int
		wantStatus int
		wantMsg    string
	}{
		{"ErrJWTSecretNotSet", ErrJWTSecretNotSet, 10201, http.StatusInternalServerError, "JWT 密钥未设置"},
		{"ErrJWTTokenInvalid", ErrJWTTokenInvalid, 10202, http.StatusUnauthorized, "JWT 令牌无效"},
		{"ErrJWTTokenExpired", ErrJWTTokenExpired, 10203, http.StatusUnauthorized, "JWT 令牌已过期"},
		{"ErrJWTTokenRevoked", ErrJWTTokenRevoked, 10204, http.StatusUnauthorized, "JWT 令牌已撤销"},
	}
	for _, c := range cases {
		if got := c.code.Code(); got != c.wantCode {
			t.Errorf("%s.Code() = %d, want %d", c.name, got, c.wantCode)
		}
		if got := c.code.HttpStatus(); got != c.wantStatus {
			t.Errorf("%s.HttpStatus() = %d, want %d", c.name, got, c.wantStatus)
		}
		if got := c.code.String(); got != c.wantMsg {
			t.Errorf("%s.String() = %q, want %q", c.name, got, c.wantMsg)
		}
	}
}

// TestJWTEcodeRegistered 断言四码已登记全局注册表（对已注册码再 Register 应 panic）
func TestJWTEcodeRegistered(t *testing.T) {
	for _, c := range []xc.XCode{ErrJWTSecretNotSet, ErrJWTTokenInvalid, ErrJWTTokenExpired, ErrJWTTokenRevoked} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("code %d not registered: Register did not panic on duplicate", c.Code())
				}
			}()
			xc.Register(c)
		}()
	}
}
