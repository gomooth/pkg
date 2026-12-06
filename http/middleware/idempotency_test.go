package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newIdemTestEnv(t *testing.T) (*redis.Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return client, mr
}

func newIdemRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("App-Id", "app1")
	req.Header.Set("Idempotency-Key", "k1")
	return req
}

// TestIdempotencyReplay 同键同指纹二次请求回放首个响应（逐字节一致，不重执行 handler）。
func TestIdempotencyReplay(t *testing.T) {
	client, _ := newIdemTestEnv(t)

	calls := 0
	r := gin.New()
	r.POST("/submit", Idempotency(client), func(c *gin.Context) {
		calls++
		c.String(http.StatusOK, "first-ok")
	})

	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, newIdemRequest(http.MethodPost, "/submit", "payload"))
	require.Equal(t, http.StatusOK, w1.Code)
	require.Equal(t, "first-ok", w1.Body.String())
	require.Equal(t, 1, calls)

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, newIdemRequest(http.MethodPost, "/submit", "payload"))
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, w1.Body.String(), w2.Body.String())
	assert.Equal(t, 1, calls, "重复请求不应重执行业务 handler")
	assert.Empty(t, w2.Header().Get("Error-Code"), "回放非错误响应")
}

// TestIdempotencyFingerprintMismatch 同键异指纹：409 + 域码 10601。
func TestIdempotencyFingerprintMismatch(t *testing.T) {
	client, _ := newIdemTestEnv(t)

	r := gin.New()
	r.POST("/submit", Idempotency(client), func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, newIdemRequest(http.MethodPost, "/submit", "payload-a"))
	require.Equal(t, http.StatusOK, w1.Code)

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, newIdemRequest(http.MethodPost, "/submit", "payload-b"))
	assert.Equal(t, http.StatusConflict, w2.Code)
	assert.Equal(t, "10601", w2.Header().Get("Error-Code"))
}

// TestIdempotencyInProgress 在途键命中：409 + 10602；完成后在途键删除（重试走回放非处理中）。
func TestIdempotencyInProgress(t *testing.T) {
	client, mr := newIdemTestEnv(t)
	ctx := context.Background()

	// 预置在途键（模拟另一并发实例正在处理同键请求）
	inflight := "idem:inflight:app1:POST:/submit:k1"
	require.NoError(t, client.Set(ctx, inflight, "1", 30*time.Second).Err())

	calls := 0
	r := gin.New()
	r.POST("/submit", Idempotency(client), func(c *gin.Context) {
		calls++
		c.String(http.StatusOK, "ok")
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newIdemRequest(http.MethodPost, "/submit", "payload"))
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, "10602", w.Header().Get("Error-Code"))
	assert.Equal(t, 0, calls, "在途请求不应执行业务 handler")

	// 清掉预置键，走正常首次请求：完成后在途键应被删除
	require.NoError(t, client.Del(ctx, inflight).Err())
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, newIdemRequest(http.MethodPost, "/submit", "payload"))
	require.Equal(t, http.StatusOK, w2.Code)
	assert.False(t, mr.Exists(inflight), "完成后在途键应删除")

	// 重试同键：走回放而非在途 409
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, newIdemRequest(http.MethodPost, "/submit", "payload"))
	assert.Equal(t, http.StatusOK, w3.Code)
	assert.Equal(t, 1, calls)
}

// TestIdempotencySkipsAuthFailure 鉴权失败（401）不入缓存：同键重试正常执行。
func TestIdempotencySkipsAuthFailure(t *testing.T) {
	client, mr := newIdemTestEnv(t)

	calls := 0
	r := gin.New()
	r.POST("/submit", Idempotency(client), func(c *gin.Context) {
		calls++
		if calls == 1 {
			c.String(http.StatusUnauthorized, "denied")
			return
		}
		c.String(http.StatusOK, "allowed")
	})

	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, newIdemRequest(http.MethodPost, "/submit", "payload"))
	require.Equal(t, http.StatusUnauthorized, w1.Code)

	record := "idem:record:app1:POST:/submit:k1"
	assert.False(t, mr.Exists(record), "401 响应不应入缓存")

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, newIdemRequest(http.MethodPost, "/submit", "payload"))
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "allowed", w2.Body.String())
}

// TestIdempotencyNoKeyPassthrough 无键/非幂等方法直通（不触 Redis）。
func TestIdempotencyNoKeyPassthrough(t *testing.T) {
	client, mr := newIdemTestEnv(t)

	calls := 0
	r := gin.New()
	handler := func(c *gin.Context) {
		calls++
		c.String(http.StatusOK, "ok")
	}
	r.POST("/submit", Idempotency(client), handler)
	r.GET("/submit", Idempotency(client), handler)

	// 无幂等键的 POST
	req := httptest.NewRequest(http.MethodPost, "/submit", strings.NewReader("payload"))
	req.Header.Set("App-Id", "app1")
	r.ServeHTTP(httptest.NewRecorder(), req)

	// 带键的 GET（非幂等方法集）
	req2 := newIdemRequest(http.MethodGet, "/submit", "")
	r.ServeHTTP(httptest.NewRecorder(), req2)

	assert.Equal(t, 2, calls)
	assert.Empty(t, mr.Keys(), "直通请求不应产生任何 Redis 键")
}

// TestIdempotencyMaxBody 超限响应不缓存：二次命中 409 + 10603（判重不回放）。
func TestIdempotencyMaxBody(t *testing.T) {
	client, _ := newIdemTestEnv(t)

	r := gin.New()
	r.POST("/submit", Idempotency(client, WithIdempotencyMaxBody(4)), func(c *gin.Context) {
		c.String(http.StatusOK, "toolarge-response")
	})

	// 请求体保持 <= cap（响应超 cap 不缓存——maxBody 同时约束请求预读
	// 与响应回放两侧）
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, newIdemRequest(http.MethodPost, "/submit", "p"))
	require.Equal(t, http.StatusOK, w1.Code)

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, newIdemRequest(http.MethodPost, "/submit", "p"))
	assert.Equal(t, http.StatusConflict, w2.Code)
	assert.Equal(t, "10603", w2.Header().Get("Error-Code"))
}

// TestIdempotencyRedisErrFailOpen Redis 故障：放行不 500。
func TestIdempotencyRedisErrFailOpen(t *testing.T) {
	client, mr := newIdemTestEnv(t)

	calls := 0
	r := gin.New()
	r.POST("/submit", Idempotency(client), func(c *gin.Context) {
		calls++
		c.String(http.StatusOK, "ok")
	})

	mr.Close()

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newIdemRequest(http.MethodPost, "/submit", "payload"))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, calls)
}

// endlessReader 未知长度流（ContentLength=-1，走读上限分支）。
type endlessReader struct{}

func (e *endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

// TestIdempotencyBodyOverCapSkips 已知长度超限 body：跳过幂等直通
// （不缓冲、不触 Redis——预认证防全量缓冲，登录限流同款防线）。
func TestIdempotencyBodyOverCapSkips(t *testing.T) {
	client, mr := newIdemTestEnv(t)

	r := gin.New()
	r.POST("/submit", Idempotency(client, WithIdempotencyMaxBody(8)), func(c *gin.Context) {
		body, _ := io.ReadAll(c.Request.Body)
		c.String(http.StatusOK, "got:%d", len(body))
	})

	w := httptest.NewRecorder()
	req := newIdemRequest(http.MethodPost, "/submit", strings.Repeat("x", 100))
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "已知超限应直通执行 handler")
	assert.Equal(t, "got:100", w.Body.String(), "body 应完整未消费地到达 handler")
	assert.Empty(t, mr.Keys(), "跳过幂等不应产生 Redis 键")
}

// TestIdempotencyChunkedBodyOverCapRejected 未知长度读到上限：413
// （chunked 无法回退恢复，拒绝而非残缺透传）。
func TestIdempotencyChunkedBodyOverCapRejected(t *testing.T) {
	client, _ := newIdemTestEnv(t)

	r := gin.New()
	r.POST("/submit", Idempotency(client, WithIdempotencyMaxBody(8)), func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	req := newIdemRequest(http.MethodPost, "/submit", "")
	req.Body = io.NopCloser(&endlessReader{})
	req.ContentLength = -1

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "未知长度超限应 413")
}

// TestIdempotencyInflightTTLConfigurable 在途 TTL 可配：短 TTL 到期后在途
// 残留自然过期，同键请求不再 409 处理中。
func TestIdempotencyInflightTTLConfigurable(t *testing.T) {
	client, mr := newIdemTestEnv(t)
	ctx := context.Background()

	calls := 0
	r := gin.New()
	r.POST("/submit", Idempotency(client, WithIdempotencyInflightTTL(50*time.Millisecond)), func(c *gin.Context) {
		calls++
		c.String(http.StatusOK, "ok")
	})

	inflight := "idem:inflight:app1:POST:/submit:k1"
	require.NoError(t, client.Set(ctx, inflight, "1", 50*time.Millisecond).Err())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newIdemRequest(http.MethodPost, "/submit", "payload"))
	assert.Equal(t, http.StatusConflict, w.Code, "在途键命中应 409 处理中")

	mr.FastForward(60 * time.Millisecond)

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, newIdemRequest(http.MethodPost, "/submit", "payload"))
	assert.Equal(t, http.StatusOK, w2.Code, "在途 TTL 到期后应放行执行")
	assert.Equal(t, 1, calls)
}

// TestIdempotencyQueryInFingerprint 指纹含查询串（查询参数属请求内容）：
// 同键同 body 异 query → 409；同 query → 回放。
func TestIdempotencyQueryInFingerprint(t *testing.T) {
	client, _ := newIdemTestEnv(t)

	calls := 0
	r := gin.New()
	r.POST("/submit", Idempotency(client), func(c *gin.Context) {
		calls++
		c.String(http.StatusOK, "ok")
	})

	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, newIdemRequest(http.MethodPost, "/submit?flag=a", "payload"))
	require.Equal(t, http.StatusOK, w1.Code)

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, newIdemRequest(http.MethodPost, "/submit?flag=a", "payload"))
	assert.Equal(t, http.StatusOK, w2.Code, "同键同 query 应回放")
	assert.Equal(t, 1, calls)

	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, newIdemRequest(http.MethodPost, "/submit?flag=b", "payload"))
	assert.Equal(t, http.StatusConflict, w3.Code, "同键异 query 应 409（指纹含查询串）")
	assert.Equal(t, "10601", w3.Header().Get("Error-Code"))
}

// inWindowRetryHook 在首个请求的 DEL inflight 落地后、中间件发出下一条命令
// （写记录）前，同步注入一次同键重试。钩子本身即屏障：中间件 goroutine
// 阻塞在钩子内，重试被钉死在「在途已删、记录未写」的窗口内执行——
// 无 sleep、无竞猜，窗口是确定性构造出来的。
type inWindowRetryHook struct {
	inflightKey string
	retry       func()
	fired       bool
}

func (h *inWindowRetryHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *inWindowRetryHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *inWindowRetryHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.matchInflightDel(cmd) {
			err := next(ctx, cmd) // DEL 先落地：在途键自此不存在
			if !h.fired {
				h.fired = true
				h.retry() // 中间件仍阻塞在本钩子内：重试恰发生在窗口内
			}
			return err
		}
		return next(ctx, cmd)
	}
}

func (h *inWindowRetryHook) matchInflightDel(cmd redis.Cmder) bool {
	args := cmd.Args()
	if len(args) != 2 {
		return false
	}
	name, _ := args[0].(string)
	key, _ := args[1].(string)
	return strings.EqualFold(name, "del") && key == h.inflightKey
}

// TestIdempotencyRecordWriteCoversInflightWindow 记录写入必须先于在途键删除：
// 若先删在途再写记录，两条命令之间存在「无在途无记录」窗口，窗口内同键
// 重试会重新执行业务（重复副作用）。构造：经 go-redis 钩子拦截首个请求的
// DEL inflight——DEL 落地后、中间件继续（写记录）前同步注入同键重试——
// 此刻重试要么读到已写记录回放首个响应，要么（倒序时）读到空记录重新执行。
func TestIdempotencyRecordWriteCoversInflightWindow(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	retryClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close(); _ = retryClient.Close() })

	calls := 0
	r := gin.New()
	r.POST("/submit", Idempotency(client), func(c *gin.Context) {
		calls++
		c.String(http.StatusOK, "first-ok")
	})

	var retryW *httptest.ResponseRecorder
	hook := &inWindowRetryHook{
		inflightKey: "idem:inflight:app1:POST:/submit:k1",
		retry: func() {
			retryW = httptest.NewRecorder()
			r.ServeHTTP(retryW, newIdemRequest(http.MethodPost, "/submit", "payload"))
		},
	}
	client.AddHook(hook)

	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, newIdemRequest(http.MethodPost, "/submit", "payload"))
	require.Equal(t, http.StatusOK, w1.Code)
	require.Equal(t, "first-ok", w1.Body.String())

	require.NotNil(t, retryW, "窗口内重试应被注入（DEL inflight 钩子命中）")
	assert.Equal(t, 1, calls, "窗口内同键重试应回放首个响应而非重执行业务 handler")
	assert.Equal(t, http.StatusOK, retryW.Code)
	assert.Equal(t, w1.Body.String(), retryW.Body.String(), "窗口内重试应回放首个响应（逐字节一致）")
}
