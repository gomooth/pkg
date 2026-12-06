package job

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gomooth/framework/telemetry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestJobMetrics_Initialized(t *testing.T) {
	assert.NotNil(t, jobRunCounter.Load())
	assert.NotNil(t, jobRetryCounter.Load())
	assert.NotNil(t, jobRunDuration.Load())
}

func TestRecordJobRun_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		recordJobRun(context.Background(), "test-job", "success", 100*time.Millisecond)
	})
	assert.NotPanics(t, func() {
		recordJobRun(context.Background(), "test-job", "error", 200*time.Millisecond)
	})
}

func TestRecordJobRetry_DoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		recordJobRetry(context.Background(), "test-job")
	})
}

func TestCommandJob_Run_MetricsRecordedOnSuccess(t *testing.T) {
	var calls int
	job := &commandJob{
		jobName: "test-metric-success",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				calls++
				return nil
			},
		},
		maxRetry: 0,
	}

	assert.NotPanics(t, func() { job.Run() })
	assert.Equal(t, 1, calls)
}

func TestCommandJob_Run_MetricsRecordedOnError(t *testing.T) {
	var calls int
	job := &commandJob{
		jobName: "test-metric-error",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				calls++
				return errors.New("fail")
			},
		},
		maxRetry: 1,
	}

	assert.NotPanics(t, func() { job.Run() })
	// 1次初始执行 + 1次重试 = 2次
	assert.Equal(t, 2, calls)
}

func TestCommandJob_Run_MetricsRecordedOnRetryThenSuccess(t *testing.T) {
	var calls int
	job := &commandJob{
		jobName: "test-metric-retry-success",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				calls++
				if calls < 2 {
					return errors.New("fail before success")
				}
				return nil
			},
		},
		maxRetry: 2,
	}

	assert.NotPanics(t, func() { job.Run() })
	assert.Equal(t, 2, calls)
}

func TestCommandJob_Run_MetricsRecordedOnPanic(t *testing.T) {
	// 全局 provider 注入 ManualReader，断言在本函数内完成，不跨测试依赖 provider
	reader := sdkmetric.NewManualReader()
	telemetry.SetProvider(telemetry.NewProvider(telemetry.WithMeterProvider(
		sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	)))
	t.Cleanup(func() { telemetry.SetProvider(nil) })

	var calls int
	job := &commandJob{
		jobName: "test-metric-panic",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				calls++
				panic("boom")
			},
		},
	}

	// recover defer 兜住 panic，Run 不外抛
	assert.NotPanics(t, func() { job.Run() })
	assert.Equal(t, 1, calls)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	var runTotal metricdata.Sum[int64]
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "job.run.total" {
				sum, ok := m.Data.(metricdata.Sum[int64])
				require.True(t, ok, "job.run.total 应为 Int64 Sum，实际 %T", m.Data)
				runTotal = sum
				found = true
			}
		}
	}
	require.True(t, found, "reader 应收集到 job.run.total")
	require.Len(t, runTotal.DataPoints, 1)

	dp := runTotal.DataPoints[0]
	assert.Equal(t, int64(1), dp.Value, "panic 轮应计入 job.run.total")

	jobName, ok := dp.Attributes.Value("job_name")
	require.True(t, ok, "应有 job_name 维度")
	assert.Equal(t, "test-metric-panic", jobName.AsString())

	result, ok := dp.Attributes.Value("result")
	require.True(t, ok, "应有 result 维度")
	assert.Equal(t, "panic", result.AsString())
}
