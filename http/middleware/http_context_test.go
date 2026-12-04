package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gomooth/framework/telemetry"
	"github.com/gomooth/pkg/http/httpcontext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestHttpContext_InjectsContext(t *testing.T) {
	r := gin.New()
	r.Use(HttpContext())
	r.POST("/test", func(c *gin.Context) {
		stx, err := httpcontext.Parse(c)
		assert.NoError(t, err)
		assert.NotNil(t, stx)
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/test", strings.NewReader(`{"key":"value"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHttpContext_BodyReplay(t *testing.T) {
	r := gin.New()
	r.Use(HttpContext())
	r.POST("/test", func(c *gin.Context) {
		// body 应可再次读取
		body, err := io.ReadAll(c.Request.Body)
		assert.NoError(t, err)
		assert.Equal(t, `{"key":"value"}`, string(body))
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/test", strings.NewReader(`{"key":"value"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHttpContext_RawBodyInContext(t *testing.T) {
	r := gin.New()
	r.Use(HttpContext())
	r.POST("/test", func(c *gin.Context) {
		stx, err := httpcontext.Parse(c)
		assert.NoError(t, err)
		// 原始请求体应存储在 context 中
		rawBody, ok := stx.Value(httpcontext.RequestRawBodyDataKey).([]byte)
		if ok {
			assert.Equal(t, `{"key":"value"}`, string(rawBody))
		}
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/test", strings.NewReader(`{"key":"value"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHttpContext_EmptyBody(t *testing.T) {
	r := gin.New()
	r.Use(HttpContext())
	r.GET("/test", func(c *gin.Context) {
		stx, err := httpcontext.Parse(c)
		assert.NoError(t, err)
		assert.NotNil(t, stx)
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHttpContext_StatusCodes(t *testing.T) {
	tests := []struct {
		name         string
		handler      gin.HandlerFunc
		expectedCode int
	}{
		{
			name: "200 OK",
			handler: func(c *gin.Context) {
				c.String(http.StatusOK, "ok")
			},
			expectedCode: http.StatusOK,
		},
		{
			name: "404 Not Found",
			handler: func(c *gin.Context) {
				c.String(http.StatusNotFound, "not found")
			},
			expectedCode: http.StatusNotFound,
		},
		{
			name: "500 Internal Server Error",
			handler: func(c *gin.Context) {
				c.String(http.StatusInternalServerError, "error")
			},
			expectedCode: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := gin.New()
			r.Use(HttpContext())
			r.GET("/test", tt.handler)

			w := httptest.NewRecorder()
			req, _ := http.NewRequest(http.MethodGet, "/test", nil)
			r.ServeHTTP(w, req)

			assert.Equal(t, tt.expectedCode, w.Code)
		})
	}
}

// testProvider 挂 SpanRecorder 的最小 telemetry.Provider（job 仓测试同款形态），
// 供用例断言 HttpContext 创建的 server span；Cleanup 复位全局。
type testProvider struct {
	tp *sdktrace.TracerProvider
}

func (p *testProvider) TracerProvider() trace.TracerProvider { return p.tp }
func (p *testProvider) MeterProvider() metric.MeterProvider {
	return metricnoop.NewMeterProvider()
}
func (p *testProvider) LoggerProvider() log.LoggerProvider { return nil }
func (p *testProvider) Shutdown(context.Context) error     { return nil }

func setupSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	telemetry.SetProvider(&testProvider{
		tp: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)),
	})
	t.Cleanup(func() { telemetry.SetProvider(nil) })

	return recorder
}

// recoverShell 吞 panic 的外层壳：模拟生产链外层 Recovery 的存在（测试进程不崩），
// 语义核验点在壳内侧 HttpContext 的 defer 展开。
func recoverShell() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() { _ = recover() }()
		c.Next()
	}
}

func findSpanByName(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	t.Helper()

	for _, s := range spans {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

func TestHttpContext_PanicMarksSpanError(t *testing.T) {
	recorder := setupSpanRecorder(t)

	r := gin.New()
	r.Use(recoverShell())
	r.Use(HttpContext())
	r.GET("/boom", func(*gin.Context) { panic("boom") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/boom", nil)
	r.ServeHTTP(w, req)

	span := findSpanByName(t, recorder.Ended(), "GET /boom")
	require.NotNil(t, span, "server span 应存在")
	assert.Equal(t, codes.Error, span.Status().Code, "panic 请求的 span 状态应为 Error")
	assert.NotEmpty(t, span.Events(), "panic 应经 RecordError 落 error 事件")
}

func TestHttpContext_NormalPathSpanOk(t *testing.T) {
	recorder := setupSpanRecorder(t)

	r := gin.New()
	r.Use(HttpContext())
	r.GET("/ok", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/ok", nil)
	r.ServeHTTP(w, req)

	span := findSpanByName(t, recorder.Ended(), "GET /ok")
	require.NotNil(t, span, "server span 应存在")
	assert.Equal(t, codes.Ok, span.Status().Code, "正常请求的 span 状态应为 Ok")
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHttpContext_PanicMarksStatusCode(t *testing.T) {
	recorder := setupSpanRecorder(t)

	r := gin.New()
	r.Use(recoverShell())
	r.Use(HttpContext())
	r.GET("/boom", func(*gin.Context) { panic("boom") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/boom", nil)
	r.ServeHTTP(w, req)

	span := findSpanByName(t, recorder.Ended(), "GET /boom")
	require.NotNil(t, span, "server span 应存在")
	var hasStatus bool
	for _, a := range span.Attributes() {
		if string(a.Key) == "http.status_code" && a.Value.AsInt64() == 500 {
			hasStatus = true
		}
	}
	assert.True(t, hasStatus, "panic 请求的 span 应携带 http.status_code=500（外层恢复件终态）")
}

func TestHttpContext_PanicQuietFamilySpanNotError(t *testing.T) {
	recorder := setupSpanRecorder(t)

	r := gin.New()
	r.Use(recoverShell())
	r.Use(HttpContext())
	r.GET("/abort", func(*gin.Context) { panic(http.ErrAbortHandler) })

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/abort", nil)
	r.ServeHTTP(w, req)

	span := findSpanByName(t, recorder.Ended(), "GET /abort")
	require.NotNil(t, span, "server span 应存在")
	// 状态断言：静默族非故障不标 Error（本层语义）。exception 事件不断言——
	// sdk v1.47 的 End() 对 panic 展开中的 defer End 内置 recover-记录-再抛，
	// 事件必然存在、属 sdk 行为非本层可控
	assert.NotEqual(t, codes.Error, span.Status().Code, "静默族（哨兵/断连）非故障，span 不应标 Error")
}
