package job

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/gomooth/framework/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const meterName = "github.com/gomooth/pkg/job"

// 指标原子指针：provider 装配期回调重赋值与任务执行热路径读取并发安全。
var (
	jobRunCounter   atomic.Pointer[metric.Int64Counter]
	jobRetryCounter atomic.Pointer[metric.Int64Counter]
	jobRunDuration  atomic.Pointer[metric.Float64Histogram]
)

func init() {
	telemetry.OnProviderSet(func() {
		m := telemetry.Meter(meterName)
		run, _ := m.Int64Counter("job.run.total", metric.WithDescription("Total job executions"))
		jobRunCounter.Store(&run)
		retry, _ := m.Int64Counter("job.run.retry", metric.WithDescription("Job retry attempts"))
		jobRetryCounter.Store(&retry)
		duration, _ := m.Float64Histogram("job.run.duration",
			metric.WithDescription("Job execution duration"),
			metric.WithUnit("s"))
		jobRunDuration.Store(&duration)
	})
}

// recordJobRun 计数与直方图写入：原子指针取值快照，热路径零锁；
// 计数与维度语义不变。
func recordJobRun(ctx context.Context, jobName, result string, duration time.Duration) {
	attrs := metric.WithAttributes(
		attribute.String("job_name", jobName),
		attribute.String("result", result),
	)
	if c := jobRunCounter.Load(); c != nil {
		(*c).Add(ctx, 1, attrs)
	}
	if h := jobRunDuration.Load(); h != nil {
		(*h).Record(ctx, duration.Seconds(), attrs)
	}
}

func recordJobRetry(ctx context.Context, jobName string) {
	if c := jobRetryCounter.Load(); c != nil {
		(*c).Add(ctx, 1, metric.WithAttributes(
			attribute.String("job_name", jobName),
		))
	}
}
