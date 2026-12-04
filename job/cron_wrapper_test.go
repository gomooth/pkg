package job

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/gomooth/framework/telemetry"
)

// testProvider 挂 SpanRecorder 的最小 telemetry.Provider（Meter/Logger 与
// noop 形态对齐），供用例断言 span 传播；Cleanup 经 SetProvider(nil) 复位。
type testProvider struct {
	tp *sdktrace.TracerProvider
}

func (p *testProvider) TracerProvider() trace.TracerProvider { return p.tp }
func (p *testProvider) MeterProvider() metric.MeterProvider {
	return metricnoop.NewMeterProvider()
}
func (p *testProvider) LoggerProvider() log.LoggerProvider { return nil }
func (p *testProvider) Shutdown(context.Context) error     { return nil }

// setupSpanRecorder 装配真 provider（SpanRecorder），返回 recorder；用例尾
// 复位全局为 noop，避免污染同进程其他用例。
func setupSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	telemetry.SetProvider(&testProvider{
		tp: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)),
	})
	t.Cleanup(func() { telemetry.SetProvider(nil) })

	return recorder
}

// mockCommandJob 用于测试的 mock 任务
type mockCommandJob struct {
	runFunc func(ctx context.Context, args ...string) error
}

func (m *mockCommandJob) Run(ctx context.Context, args ...string) error {
	if m.runFunc != nil {
		return m.runFunc(ctx, args...)
	}
	return nil
}

func TestCommandJob_Run_SucceedsOnFirstAttempt(t *testing.T) {
	var calls atomic.Int32
	job := &commandJob{
		jobName: "test-success",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				calls.Add(1)
				return nil
			},
		},
		maxRetry: 2,
	}

	job.Run()

	assert.Equal(t, int32(1), calls.Load(), "应只调用一次")
}

func TestCommandJob_Run_RetriesUpToMaxRetry(t *testing.T) {
	var calls atomic.Int32
	job := &commandJob{
		jobName: "test-retry",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				calls.Add(1)
				return errors.New("always fail")
			},
		},
		maxRetry: 2,
	}

	job.Run()

	// maxRetry=2 意味着最多 3 次尝试（1次初始 + 2次重试）
	assert.Equal(t, int32(3), calls.Load(), "应重试到 maxRetry 次数")
}

func TestCommandJob_Run_SucceedsAfterRetries(t *testing.T) {
	var calls atomic.Int32
	job := &commandJob{
		jobName: "test-retry-then-success",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				c := calls.Add(1)
				if c < 3 {
					return errors.New("fail before success")
				}
				return nil
			},
		},
		maxRetry: 3,
	}

	job.Run()

	// 第3次成功，不再重试
	assert.Equal(t, int32(3), calls.Load())
}

func TestCommandJob_Run_ContextCancellation(t *testing.T) {
	var calls atomic.Int32

	// 由于 commandJob.Run() 内部创建自己的 context，
	// 通过 timeout 方式触发 context 取消
	job := &commandJob{
		jobName: "test-timeout",
		job: &mockCommandJob{
			runFunc: func(innerCtx context.Context, args ...string) error {
				calls.Add(1)
				return errors.New("fail")
			},
		},
		maxRetry: 10,
		timeout:  1, // 1纳秒超时，几乎立即取消
	}

	job.Run()

	// 超时后应停止重试，调用次数应远小于 11
	assert.Less(t, calls.Load(), int32(11), "超时后应停止重试")
}

func TestCommandJob_Run_FailedSaverCalled(t *testing.T) {
	recorder := setupSpanRecorder(t)

	var saverCalled atomic.Int32
	var savedJobName string
	var savedErr error
	var savedSpanValid bool

	job := &commandJob{
		jobName: "test-failed-saver",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				return errors.New("always fail")
			},
		},
		maxRetry: 1,
		failedSaver: func(ctx context.Context, jobName string, in []string, err error) {
			saverCalled.Add(1)
			savedJobName = jobName
			savedErr = err
			savedSpanValid = trace.SpanContextFromContext(ctx).IsValid()
		},
	}

	job.Run()

	assert.Equal(t, int32(1), saverCalled.Load(), "failedSaver 应被调用")
	assert.Equal(t, "test-failed-saver", savedJobName)
	assert.Error(t, savedErr)
	assert.True(t, savedSpanValid, "failedSaver 收到的 ctx 应携带轮次 span")
	assert.NotEmpty(t, recorder.Ended(), "轮次 span 应被记录")
}

func TestCommandJob_Run_FailedSaverNotCalledOnSuccess(t *testing.T) {
	var saverCalled atomic.Int32

	job := &commandJob{
		jobName: "test-no-saver",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				return nil
			},
		},
		maxRetry: 2,
		failedSaver: func(ctx context.Context, jobName string, in []string, err error) {
			saverCalled.Add(1)
		},
	}

	job.Run()

	assert.Equal(t, int32(0), saverCalled.Load(), "成功时 failedSaver 不应被调用")
}

func TestCommandJob_Run_FailedSaverNil(t *testing.T) {
	// 确保 failedSaver 为 nil 时不 panic
	job := &commandJob{
		jobName: "test-nil-saver",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				return errors.New("fail")
			},
		},
		maxRetry:    1,
		failedSaver: nil,
	}

	assert.NotPanics(t, func() {
		job.Run()
	})
}

func TestFromCommandJob_ProducesValidCronJob(t *testing.T) {
	wrapper := NewCronJobWrapper()

	tests := []struct {
		name      string
		job       ICommandJob
		args      []string
		wantPanic bool
	}{
		{
			name:      "正常任务",
			job:       &mockCommandJob{},
			args:      []string{"arg1", "arg2"},
			wantPanic: false,
		},
		{
			name:      "无参数任务",
			job:       &mockCommandJob{},
			args:      nil,
			wantPanic: false,
		},
		{
			name:      "nil 任务通过 panic handler 恢复",
			job:       nil,
			args:      nil,
			wantPanic: false, // panic 被 recover 捕获,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cronJob := wrapper.FromCommandJob(ctx, "", tt.job, tt.args...)

			// 应实现 cron.Job 接口
			var _ cron.Job = cronJob

			if tt.wantPanic {
				assert.Panics(t, func() {
					cronJob.Run()
				})
			} else {
				assert.NotPanics(t, func() {
					cronJob.Run()
				})
			}
		})
	}
}

func TestFromCommandJob_WithWrapperOptions(t *testing.T) {
	var saverCalled atomic.Int32

	wrapper := NewCronJobWrapper(
		WrapWithMaxRetry(1),
		WrapWithFailedSaver(func(ctx context.Context, jobName string, in []string, err error) {
			saverCalled.Add(1)
		}),
	)

	ctx := context.Background()
	cronJob := wrapper.FromCommandJob(ctx, "", &mockCommandJob{
		runFunc: func(ctx context.Context, args ...string) error {
			return errors.New("fail")
		},
	}, "arg1")

	require.NotNil(t, cronJob)

	cronJob.Run()

	assert.Equal(t, int32(1), saverCalled.Load(), "通过 FromCommandJob 创建的任务应使用 wrapper 选项")
}

func TestFromCommandJob_JobName(t *testing.T) {
	wrapper := NewCronJobWrapper()
	ctx := context.Background()

	t.Run("non-nil job gets type name", func(t *testing.T) {
		cronJob := wrapper.FromCommandJob(ctx, "", &mockCommandJob{})
		require.NotNil(t, cronJob)

		cj, ok := cronJob.(*commandJob)
		require.True(t, ok)
		// 类型名应包含 mockCommandJob（去掉指针前缀）
		assert.Contains(t, cj.jobName, "mockCommandJob")
	})

	t.Run("nil job gets unknown name", func(t *testing.T) {
		cronJob := wrapper.FromCommandJob(ctx, "", nil)
		require.NotNil(t, cronJob)

		cj, ok := cronJob.(*commandJob)
		require.True(t, ok)
		assert.Equal(t, "unknown", cj.jobName)
	})
}

// TestFromCommandJob_UsesProvidedName 传入真名时应使用注入名而非 %T 类型名
// （类型名对适配器包装的任务恒为常量，指标维度失效）。jobName 经 failedSaver
// 回调捕获断言，参考 TestCommandJob_Run_FailedSaver* 形态。
func TestFromCommandJob_UsesProvidedName(t *testing.T) {
	var savedJobName string

	wrapper := NewCronJobWrapper(
		WrapWithFailedSaver(func(ctx context.Context, jobName string, in []string, err error) {
			savedJobName = jobName
		}),
	)

	ctx := context.Background()
	cronJob := wrapper.FromCommandJob(ctx, "example.real-job", &mockCommandJob{
		runFunc: func(ctx context.Context, args ...string) error {
			return errors.New("fail")
		},
	})

	require.NotNil(t, cronJob)
	cronJob.Run()

	assert.Equal(t, "example.real-job", savedJobName, "应使用注入的真名而非类型名")
}

// TestFromCommandJob_EmptyNameFallsBackToType 空名时回退既有 %T 逻辑
// （去指针前缀的类型名），保持向后兼容。
func TestFromCommandJob_EmptyNameFallsBackToType(t *testing.T) {
	var savedJobName string

	wrapper := NewCronJobWrapper(
		WrapWithFailedSaver(func(ctx context.Context, jobName string, in []string, err error) {
			savedJobName = jobName
		}),
	)

	ctx := context.Background()
	cronJob := wrapper.FromCommandJob(ctx, "", &mockCommandJob{
		runFunc: func(ctx context.Context, args ...string) error {
			return errors.New("fail")
		},
	})

	require.NotNil(t, cronJob)
	cronJob.Run()

	assert.Contains(t, savedJobName, "mockCommandJob", "空名应回退为 %T 类型名")
}

func TestCommandJob_Run_WithArgs(t *testing.T) {
	var receivedArgs []string
	job := &commandJob{
		jobName: "test-args",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				receivedArgs = args
				return nil
			},
		},
		args:     []string{"hello", "world"},
		maxRetry: 0,
	}

	job.Run()

	assert.Equal(t, []string{"hello", "world"}, receivedArgs)
}

// ---------- WrapWithLogger 选项函数测试 ----------

func TestWrapWithLogger(t *testing.T) {
	t.Run("sets logger on cronJobWrapper", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))

		wrapper := NewCronJobWrapper(WrapWithLogger(logger))
		ctx := context.Background()
		cronJob := wrapper.FromCommandJob(ctx, "", &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				return nil
			},
		})
		require.NotNil(t, cronJob)

		cj, ok := cronJob.(*commandJob)
		require.True(t, ok)
		assert.NotNil(t, cj.log, "log 应被 WrapWithLogger 设置")
	})

	t.Run("logger outputs through injected logger", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		job := &commandJob{
			jobName:  "test-logger-output",
			job:      &mockCommandJob{},
			maxRetry: 0,
			log:      logger,
		}

		job.Run()

		assert.Contains(t, buf.String(), "test-logger-output", "日志应通过注入的 logger 输出")
		assert.Contains(t, buf.String(), "run starting", "应记录开始日志")
	})
}

// ---------- WrapWithTimeout 选项函数测试 ----------

func TestWrapWithTimeout(t *testing.T) {
	t.Run("d > 0 sets timeout", func(t *testing.T) {
		wrapper := NewCronJobWrapper(WrapWithTimeout(5 * time.Second))
		ctx := context.Background()
		cronJob := wrapper.FromCommandJob(ctx, "", &mockCommandJob{})

		cj, ok := cronJob.(*commandJob)
		require.True(t, ok)
		assert.Equal(t, 5*time.Second, cj.timeout, "timeout 应被设置为 5s")
	})

	t.Run("d == 0 does not set timeout", func(t *testing.T) {
		wrapper := NewCronJobWrapper(WrapWithTimeout(0))
		ctx := context.Background()
		cronJob := wrapper.FromCommandJob(ctx, "", &mockCommandJob{})

		cj, ok := cronJob.(*commandJob)
		require.True(t, ok)
		assert.Equal(t, time.Duration(0), cj.timeout, "d==0 时不应设置 timeout")
	})

	t.Run("timeout triggers DeadlineExceeded error path", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		job := &commandJob{
			jobName: "test-timeout-path",
			job: &mockCommandJob{
				runFunc: func(ctx context.Context, args ...string) error {
					return errors.New("fail")
				},
			},
			maxRetry: 10,
			timeout:  1 * time.Nanosecond,
			log:      logger,
		}

		job.Run()

		assert.Contains(t, buf.String(), "timed out", "超时时应记录 timed out 日志")
	})
}

// ---------- WrapWithPanicHandler 选项函数测试 ----------

func TestWrapWithPanicHandler(t *testing.T) {
	t.Run("non-nil handler is called on panic via wrapper option", func(t *testing.T) {
		var handlerCalled atomic.Int32
		var recoveredVal any

		handler := func(r any) {
			handlerCalled.Add(1)
			recoveredVal = r
		}

		wrapper := NewCronJobWrapper(WrapWithPanicHandler(handler))
		ctx := context.Background()
		cronJob := wrapper.FromCommandJob(ctx, "", &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				panic("test panic value")
			},
		})

		cj, ok := cronJob.(*commandJob)
		require.True(t, ok)
		assert.NotNil(t, cj.panicHandler, "通过 WrapWithPanicHandler 设置的 handler 应存在")

		assert.NotPanics(t, func() {
			cronJob.Run()
		})

		assert.Equal(t, int32(1), handlerCalled.Load(), "panicHandler 应被调用")
		assert.Equal(t, "test panic value", recoveredVal, "应接收到 panic 值")
	})

	t.Run("non-nil handler is called on panic via direct construction", func(t *testing.T) {
		var handlerCalled atomic.Int32
		var recoveredVal any

		handler := func(r any) {
			handlerCalled.Add(1)
			recoveredVal = r
		}

		job := &commandJob{
			jobName: "test-panic-handler",
			job: &mockCommandJob{
				runFunc: func(ctx context.Context, args ...string) error {
					panic("test panic value")
				},
			},
			maxRetry:     0,
			panicHandler: handler,
		}

		assert.NotPanics(t, func() {
			job.Run()
		})

		assert.Equal(t, int32(1), handlerCalled.Load(), "panicHandler 应被调用")
		assert.Equal(t, "test panic value", recoveredVal, "应接收到 panic 值")
	})

	t.Run("nil handler does not affect default behavior", func(t *testing.T) {
		wrapper := NewCronJobWrapper(WrapWithPanicHandler(nil))
		ctx := context.Background()
		cronJob := wrapper.FromCommandJob(ctx, "", &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				panic("test panic")
			},
		})

		cj, ok := cronJob.(*commandJob)
		require.True(t, ok)
		assert.Nil(t, cj.panicHandler, "nil handler 不应设置 panicHandler")

		// 不应 panic（默认 recover 捕获）
		assert.NotPanics(t, func() {
			cronJob.Run()
		})
	})

	t.Run("panic without handler logs error", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		job := &commandJob{
			jobName: "test-panic-no-handler",
			job: &mockCommandJob{
				runFunc: func(ctx context.Context, args ...string) error {
					panic("oops")
				},
			},
			maxRetry: 0,
			log:      logger,
		}

		job.Run()

		assert.Contains(t, buf.String(), "panic", "无 panicHandler 时应记录 panic 日志")
		assert.Contains(t, buf.String(), "oops", "日志应包含 panic 值")
	})
}

// ---------- logf 分支覆盖测试 ----------

func TestLogf_WithLogger(t *testing.T) {
	t.Run("debug level", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		job := commandJob{jobName: "log-test", log: logger}
		job.logf(context.Background(), "debug", "debug message %d", 1)
		assert.Contains(t, buf.String(), "debug message 1")
	})

	t.Run("info level", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		job := commandJob{jobName: "log-test", log: logger}
		job.logf(context.Background(), "info", "info message %d", 2)
		assert.Contains(t, buf.String(), "info message 2")
	})

	t.Run("warn level", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		job := commandJob{jobName: "log-test", log: logger}
		job.logf(context.Background(), "warn", "warn message %d", 3)
		assert.Contains(t, buf.String(), "warn message 3")
	})

	t.Run("error level", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		job := commandJob{jobName: "log-test", log: logger}
		job.logf(context.Background(), "error", "error message %d", 4)
		assert.Contains(t, buf.String(), "error message 4")
	})

	t.Run("err level alias", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		job := commandJob{jobName: "log-test", log: logger}
		job.logf(context.Background(), "err", "err alias message")
		assert.Contains(t, buf.String(), "err alias message")
	})
}

func TestLogf_WithoutLogger(t *testing.T) {
	t.Run("no panic with nil logger debug", func(t *testing.T) {
		job := commandJob{jobName: "log-test", log: nil}
		assert.NotPanics(t, func() {
			job.logf(context.Background(), "debug", "no logger debug")
		})
	})

	t.Run("no panic with nil logger info", func(t *testing.T) {
		job := commandJob{jobName: "log-test", log: nil}
		assert.NotPanics(t, func() {
			job.logf(context.Background(), "info", "no logger info")
		})
	})

	t.Run("no panic with nil logger warn", func(t *testing.T) {
		job := commandJob{jobName: "log-test", log: nil}
		assert.NotPanics(t, func() {
			job.logf(context.Background(), "warn", "no logger warn")
		})
	})

	t.Run("no panic with nil logger error", func(t *testing.T) {
		job := commandJob{jobName: "log-test", log: nil}
		assert.NotPanics(t, func() {
			job.logf(context.Background(), "error", "no logger error")
		})
	})

	t.Run("no panic with nil logger err alias", func(t *testing.T) {
		job := commandJob{jobName: "log-test", log: nil}
		assert.NotPanics(t, func() {
			job.logf(context.Background(), "err", "no logger err")
		})
	})
}

// ---------- commandJob.Run 边界路径测试 ----------

func TestCommandJob_Run_PanicRecoveryWithHandler(t *testing.T) {
	var handlerCalled atomic.Int32
	var recoveredVal any

	job := &commandJob{
		jobName: "test-panic-recover",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				panic("boom")
			},
		},
		maxRetry: 0,
		panicHandler: func(r any) {
			handlerCalled.Add(1)
			recoveredVal = r
		},
	}

	assert.NotPanics(t, func() {
		job.Run()
	})

	assert.Equal(t, int32(1), handlerCalled.Load(), "panicHandler 应被调用一次")
	assert.Equal(t, "boom", recoveredVal)
}

func TestCommandJob_Run_ContextDeadlineExceeded(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// 使用极短超时 + 阻塞式 job 来触发 DeadlineExceeded
	job := &commandJob{
		jobName: "test-deadline-exceeded",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				// 等待 context 超时
				<-ctx.Done()
				return ctx.Err()
			},
		},
		maxRetry: 1,
		timeout:  10 * time.Millisecond,
		log:      logger,
	}

	job.Run()

	assert.Contains(t, buf.String(), "timed out", "应记录超时日志")
}

func TestCommandJob_Run_ContextCancelled(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctx, cancel := context.WithCancel(context.Background())
	// 立即取消 context
	cancel()

	job := &commandJob{
		jobName: "test-cancelled",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				return context.Canceled
			},
		},
		maxRetry: 1,
		ctx:      ctx,
		log:      logger,
	}

	job.Run()

	assert.Contains(t, buf.String(), "cancelled", "应记录取消日志")
}

// TestCommandJob_Run_FailedSaverCtxSurvivesCancel 超时取消的轮次：failedSaver
// 收到的 ctx 不应带取消——失败落库等收尾动作须照常可执行（WithoutCancel：
// 保留链路值、剥离取消传播）。v0.4.0 回归：轮次 ctx 取消时传原 ctx，落库
// 静默失败（失败记录恰在最需要留痕的超时/停机路径丢失）。
func TestCommandJob_Run_FailedSaverCtxSurvivesCancel(t *testing.T) {
	var gotCtxErr error
	var gotJobName string

	job := &commandJob{
		jobName: "test-saver-cancel",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				<-ctx.Done() // 等待超时取消
				return ctx.Err()
			},
		},
		maxRetry: 0,
		timeout:  10 * time.Millisecond,
		failedSaver: func(ctx context.Context, jobName string, in []string, err error) {
			gotCtxErr = ctx.Err()
			gotJobName = jobName
		},
	}

	job.Run()

	assert.Equal(t, "test-saver-cancel", gotJobName, "failedSaver 应被调用（超时失败）")
	assert.NoError(t, gotCtxErr, "failedSaver ctx 应剥离取消（WithoutCancel），落库才可执行")
}

// TestCommandJob_Run_FailedSaverPanicIsolated 落库回调自身 panic 时与主轮次
// 指标隔离：job.run.total 恰一次 result=error，saver panic 不再触发 panic 计数
// （防同轮次 error+panic 双计）。
func TestCommandJob_Run_FailedSaverPanicIsolated(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	telemetry.SetProvider(telemetry.NewProvider(telemetry.WithMeterProvider(
		sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	)))
	t.Cleanup(func() { telemetry.SetProvider(nil) })

	job := &commandJob{
		jobName: "test-saver-panic",
		job: &mockCommandJob{
			runFunc: func(ctx context.Context, args ...string) error {
				return errors.New("job failed")
			},
		},
		failedSaver: func(ctx context.Context, jobName string, in []string, err error) {
			panic("saver boom")
		},
	}

	assert.NotPanics(t, func() { job.Run() })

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
	require.Len(t, runTotal.DataPoints, 1, "落库回调 panic 时同轮次应恰计一次")

	result, ok := runTotal.DataPoints[0].Attributes.Value("result")
	require.True(t, ok, "应有 result 维度")
	assert.Equal(t, "error", result.AsString(), "应为 error 计数（非 panic 双计）")
	assert.Equal(t, int64(1), runTotal.DataPoints[0].Value)
}

// captureHandler 捕获日志调用与传播 ctx 的测试 handler：断言 panic 日志经
// ErrorContext 携带 span 上下文（trace_id 传播的直证形态）。
type captureHandler struct {
	entries []captureEntry
}

type captureEntry struct {
	ctx    context.Context
	record slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(ctx context.Context, r slog.Record) error {
	h.entries = append(h.entries, captureEntry{ctx: ctx, record: r.Clone()})
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func TestCronJob_PanicLogsStackAndTrace(t *testing.T) {
	recorder := setupSpanRecorder(t)

	h := &captureHandler{}
	job := &commandJob{
		jobName: "test-panic-log",
		job: &mockCommandJob{
			runFunc: func(context.Context, ...string) error { panic("boom") },
		},
		maxRetry: 0,
		log:      slog.New(h),
	}

	job.Run()

	// 日志形态：panic 值 + stack 属性 + ErrorContext 传播的 span ctx
	var panicEntry *captureEntry
	for i := range h.entries {
		if h.entries[i].record.Level == slog.LevelError && strings.Contains(h.entries[i].record.Message, "panic") {
			panicEntry = &h.entries[i]
		}
	}
	require.NotNil(t, panicEntry, "应有 panic 的 Error 级日志")

	var hasPanicVal, hasStack bool
	panicEntry.record.Attrs(func(a slog.Attr) bool {
		if a.Key == "panic" && a.Value.String() == "boom" {
			hasPanicVal = true
		}
		if a.Key == "stack" && strings.Contains(a.Value.String(), "goroutine") {
			hasStack = true
		}
		return true
	})
	assert.True(t, hasPanicVal, "panic 日志应含 panic 值属性")
	assert.True(t, hasStack, "panic 日志应含堆栈属性")

	sc := trace.SpanContextFromContext(panicEntry.ctx)
	assert.True(t, sc.IsValid(), "panic 日志的 ctx 应携带有效 span（ErrorContext 传播）")

	// span 形态：job span 状态 Error
	var span sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		if s.Name() == "test-panic-log" {
			span = s
		}
	}
	require.NotNil(t, span, "job 轮次 span 应存在")
	assert.Equal(t, codes.Error, span.Status().Code, "panic 轮次 span 状态应为 Error")
}
