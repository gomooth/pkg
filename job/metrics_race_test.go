package job

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gomooth/framework/telemetry"
)

// TestMetricProviderSwapConcurrent OnProviderSet 回调重赋值指标与任务执行热路径
// 读取并发（provider 装配期写入 vs 执行期读取）——`-race` 档守护无数据竞态。
func TestMetricProviderSwapConcurrent(t *testing.T) {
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
				recordJobRun(context.Background(), "race-probe", "success", time.Millisecond)
				recordJobRetry(context.Background(), "race-probe")
			}
		}()
	}

	for i := 0; i < 100; i++ {
		telemetry.SetProvider(nil)
	}
	close(done)
	wg.Wait()
}
