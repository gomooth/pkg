package jwt

import (
	"context"
	"testing"

	"github.com/gomooth/pkg/http/httpcontext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseJWTUserSilentModeReturnsZeroUser 静默模式契约：
// GetUser 失败（此处经角色转换失败触发）且 SilentMode=true 时，
// 应返回非 nil 的零值 User 与 nil error——直接返回 (nil, nil) 会使
// 调用方读 user.ID 时 nil 解引用 panic（doc 声称 User.ID 可能为零，
// 即隐含非 nil 零值形态）。
func TestParseJWTUserSilentModeReturnsZeroUser(t *testing.T) {
	secret := []byte("silent-mode-secret-key-32b-ok!")

	// 签名有效、未过期的 token，携带一个角色——解析成功但角色转换失败，
	// 精确触发 GetUser 错误路径（静默分支的唯一入口）。
	user := httpcontext.User{
		ID:    1,
		Name:  "test",
		Roles: []httpcontext.IRole{testRole("admin")},
	}
	tk, err := NewTokenBuilder(secret, user).Build()
	require.Nil(t, err)
	tokenStr, err := tk.ToString(context.Background())
	require.Nil(t, err)

	opt := NewOption(secret, testRoleConvertErr, WithSilentMode(true))

	c := newTestGinContext()
	c.Request.Header.Set(AuthorizationHeaderKey, AuthorizationValue(tokenStr))

	parsedUser, err := ParseJWTUser(c, opt)
	require.Nil(t, err)
	require.NotNil(t, parsedUser, "静默模式应返回零值 User 而非 nil，调用方直接读 user.ID 会 panic")
	assert.Equal(t, uint(0), parsedUser.ID)
	assert.Empty(t, parsedUser.Account)
	assert.Empty(t, parsedUser.Name)
	assert.Empty(t, parsedUser.Roles)
	assert.Empty(t, parsedUser.IP)
	assert.Empty(t, parsedUser.Extend)
}
