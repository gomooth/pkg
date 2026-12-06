package httpcache

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gomooth/framework/telemetry"
)

// TestMetricProviderSwapConcurrent OnProviderSet 回调重赋值计数器与请求热路径
// 读取并发（provider 装配期写入 vs 请求期读取）——`-race` 档守护无数据竞态。
func TestMetricProviderSwapConcurrent(t *testing.T) {
	mw, _ := newTestMiddleware(t,
		WithRoutePolicy("/api/data", false),
	)

	r := newEngineWithMiddleware(mw, func(r *gin.Engine) {
		r.GET("/api/data", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
	})

	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				w := httptest.NewRecorder()
				req, _ := http.NewRequest(http.MethodGet, "/api/data", nil)
				r.ServeHTTP(w, req)
			}
		}()
	}

	for i := 0; i < 100; i++ {
		telemetry.SetProvider(nil)
	}
	close(done)
	wg.Wait()
}
