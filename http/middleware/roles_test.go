package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gomooth/pkg/http/httpcontext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testRole string

func (r testRole) String() string { return string(r) }

func setupRoleRouter() *gin.Engine {
	r := gin.New()
	r.Use(HttpContext())
	return r
}

func withUserContext(c *gin.Context, roles ...httpcontext.IRole) {
	stx := httpcontext.NewContext()
	stx.SetUser(httpcontext.User{
		ID:      1,
		Account: "test",
		Roles:   roles,
	})
	stx.StorageTo(c)
}

func TestWithRole_MatchingRole(t *testing.T) {
	r := setupRoleRouter()
	r.Use(func(c *gin.Context) {
		withUserContext(c, testRole("admin"))
		c.Next()
	})
	r.Use(WithRole(testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestWithRole_MultipleRoles(t *testing.T) {
	r := setupRoleRouter()
	r.Use(func(c *gin.Context) {
		withUserContext(c, testRole("editor"))
		c.Next()
	})
	r.Use(WithRole(testRole("admin"), testRole("editor")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestWithRole_NoMatchingRole(t *testing.T) {
	r := setupRoleRouter()
	r.Use(func(c *gin.Context) {
		withUserContext(c, testRole("viewer"))
		c.Next()
	})
	r.Use(WithRole(testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestWithRole_NoHttpContext(t *testing.T) {
	r := gin.New()
	r.Use(WithRole(testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestRoleFunc_MatchingRole(t *testing.T) {
	called := false
	handler := func(c *gin.Context) {
		called = true
		c.String(http.StatusOK, "handled")
	}

	r := setupRoleRouter()
	r.Use(func(c *gin.Context) {
		withUserContext(c, testRole("admin"))
		c.Next()
	})
	r.Use(RoleFunc(handler, testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "next")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.True(t, called, "handler should be called when role matches")
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestRoleFunc_NoMatchingRole(t *testing.T) {
	called := false
	handler := func(c *gin.Context) {
		called = true
	}

	r := setupRoleRouter()
	r.Use(func(c *gin.Context) {
		withUserContext(c, testRole("viewer"))
		c.Next()
	})
	r.Use(RoleFunc(handler, testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "next")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.False(t, called, "handler should not be called when role does not match")
	// 应进入下一个中间件
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestRoleFunc_NoHttpContext(t *testing.T) {
	called := false
	handler := func(c *gin.Context) {
		called = true
	}

	r := gin.New()
	r.Use(RoleFunc(handler, testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "next")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.False(t, called, "handler should not be called when no httpcontext")
	assert.Equal(t, http.StatusOK, w.Code)
}

// isRoleCountSpy 统计 IsRole 探测次数的上下文替身（嵌入接口补全其余方法）。
type isRoleCountSpy struct {
	httpcontext.IHttpContext
	calls int
}

func (s *isRoleCountSpy) IsRole(role httpcontext.IRole) bool {
	s.calls++
	return s.IHttpContext.IsRole(role)
}

// TestRoleFuncDoesNotGrowCapturedRoles 闭包内捕获的 variadic roles 不得
// 逐请求重赋增长：RoleFunc 若在闭包内对捕获的 roles 做 append 重赋，第 i 个
// 请求的探测序列会长至 i（无界内存增长 + 角色前缀越叠越长），探测循环
// 随之线性放大。构造：用户角色永不匹配迫使循环全量走完，经 IsRole 探测
// 次数观测——每请求探测次数必须恒定。
func TestRoleFuncDoesNotGrowCapturedRoles(t *testing.T) {
	const n = 50

	stx := httpcontext.NewContext()
	stx.SetUser(httpcontext.User{
		ID:      1,
		Account: "test",
		Roles:   []httpcontext.IRole{testRole("viewer")}, // 永不匹配：迫使探测循环全量走完
	})
	spy := &isRoleCountSpy{IHttpContext: stx}

	handlerCalls := 0
	handler := func(c *gin.Context) { handlerCalls++ }

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(httpcontext.ContextKey, spy)
		c.Next()
	})
	r.Use(RoleFunc(handler, testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "next")
	})

	for i := 0; i < n; i++ {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/test", nil)
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	}

	assert.Equal(t, n, spy.calls, "每请求角色探测次数应恒定（主角色 1 次）；捕获的 roles 重赋会致第 i 个请求探测 i 次、累计 %d 次", n*(n+1)/2)
	assert.Zero(t, handlerCalls, "角色不匹配时 handler 不应执行")
}

func TestRoleFuncAbort_MatchingRole(t *testing.T) {
	called := false
	handler := func(c *gin.Context) {
		called = true
		c.String(http.StatusOK, "handled")
	}

	nextCalled := false
	r := setupRoleRouter()
	r.Use(func(c *gin.Context) {
		withUserContext(c, testRole("admin"))
		c.Next()
	})
	r.Use(RoleFuncAbort(handler, testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		nextCalled = true
		c.String(http.StatusOK, "next")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.True(t, called, "handler should be called when role matches")
	assert.True(t, nextCalled, "next handler should also be called")
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestRoleFuncAbort_NoMatchingRole(t *testing.T) {
	called := false
	handler := func(c *gin.Context) {
		called = true
	}

	r := setupRoleRouter()
	r.Use(func(c *gin.Context) {
		withUserContext(c, testRole("viewer"))
		c.Next()
	})
	r.Use(RoleFuncAbort(handler, testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "next")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.False(t, called, "handler should not be called when role does not match")
	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestRoleFuncAbort_NoHttpContext(t *testing.T) {
	called := false
	handler := func(c *gin.Context) {
		called = true
	}

	r := gin.New()
	r.Use(RoleFuncAbort(handler, testRole("admin")))
	r.GET("/test", func(c *gin.Context) {
		c.String(http.StatusOK, "next")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.False(t, called, "handler should not be called when no httpcontext")
	assert.Equal(t, http.StatusForbidden, w.Code)
}
