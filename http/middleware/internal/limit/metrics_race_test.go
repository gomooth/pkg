package limit

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gomooth/framework/telemetry"
	"github.com/ulule/limiter/v3"
	"github.com/ulule/limiter/v3/drivers/store/memory"
)

// TestMetricProviderSwapConcurrent OnProviderSet 回调重赋值计数器与请求热路径
// 读取并发（provider 装配期写入 vs 请求期读取）——`-race` 档守护无数据竞态。
func TestMetricProviderSwapConcurrent(t *testing.T) {
	rate, err := limiter.NewRateFromFormatted("1-M")
	if err != nil {
		t.Fatal(err)
	}
	handler := RateLimiter(func(c *gin.Context) string { return "race-key" }, limiter.New(memory.NewStore(), rate))

	r := gin.New()
	r.Use(handler)
	r.GET("/test", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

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
				req, _ := http.NewRequest(http.MethodGet, "/test", nil)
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
