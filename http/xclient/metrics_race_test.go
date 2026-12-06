package xclient

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gomooth/framework/telemetry"
)

// TestMetricProviderSwapConcurrent OnProviderSet 回调重赋值计数器与出站请求热路径
// 读取并发（provider 装配期写入 vs 请求期读取）——`-race` 档守护无数据竞态。
func TestMetricProviderSwapConcurrent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	client := New()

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
				_, _ = client.R().Get(srv.URL)
			}
		}()
	}

	for i := 0; i < 100; i++ {
		telemetry.SetProvider(nil)
	}
	close(done)
	wg.Wait()
}
