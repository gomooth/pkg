package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/gomooth/framework/retry"
	"github.com/gomooth/framework/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type commandJob struct {
	jobName string
	job     ICommandJob
	args    []string

	maxRetry uint8         // 最大重试次数
	timeout  time.Duration // 整体重试循环超时，0 表示无超时

	ctx          context.Context  // 任务上下文，从 cron wrapper 传入
	panicHandler PanicHandlerFunc // panic 恢复处理器
	failedSaver  func(ctx context.Context, jobName string, in []string, err error)

	log *slog.Logger
}

func (j commandJob) Run() {
	start := time.Now()

	tracer := telemetry.Tracer("job")

	// 使用 job 自身的 ctx，若未设置则回退到 Background
	parentCtx := j.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	ctx, span := tracer.Start(parentCtx, j.jobName,
		trace.WithAttributes(
			attribute.String("job.name", j.jobName),
			attribute.String("job.type", "cron"),
		),
		trace.WithSpanKind(trace.SpanKindInternal),
	)
	defer span.End()

	// 轮次日志置于 span 创建之后：ctx 即轮次链路（行尾自动注入 trace_id）
	j.logf(ctx, "debug", "[job] %s run starting", j.jobName)
	defer j.logf(ctx, "debug", "[job] %s run end", j.jobName)

	// panic 恢复（置于 span 创建之后：recover 闭包引用 span ctx 做 panic 轮
	// 指标归因；真正的 panic 源（job 执行体）都在 span 创建之后，恢复覆盖不变）
	defer func() {
		if r := recover(); r != nil {
			// span 标记：panic 轮次的链路侧错误可见（RecordError 事件 +
			// Error 状态；注册序在本 defer 先于 span.End() 执行，覆盖有效）
			span.RecordError(fmt.Errorf("panic: %v", r))
			span.SetStatus(codes.Error, fmt.Sprintf("panic: %v", r))
			if j.panicHandler != nil {
				j.panicHandler(r)
			} else {
				// ErrorContext：ctx 即轮次 span ctx——链路开启时行尾自动
				// 带 trace_id/span_id；stack 供 panic 现场回溯
				msg := "[job] " + j.jobName + " panic"
				attrs := []any{"panic", r, "stack", string(debug.Stack())}
				if j.log != nil {
					j.log.ErrorContext(ctx, msg, attrs...)
				} else {
					slog.ErrorContext(ctx, msg, attrs...)
				}
			}
			// panic 轮归因：计入 job.run.total{result=panic}
			recordJobRun(ctx, j.jobName, "panic", time.Since(start))
		}
	}()

	cfg := retry.Config{
		MaxAttempts: uint(j.maxRetry) + 1,
		Strategy:    &retry.LinearDelay{Base: 1e9},
	}

	var cancel context.CancelFunc
	if j.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, j.timeout)
		defer cancel()
	}

	lastErr := retry.Do(ctx, cfg, func(attempt uint) error {
		// 每次重试前再次检查 context，避免无效执行
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := j.job.Run(ctx, j.args...)
		if err != nil {
			// 记录重试指标（不含首次执行）
			if attempt > 0 {
				recordJobRetry(ctx, j.jobName)
			}
			// 区分 job 自身错误和 context 取消
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				j.logf(ctx, "warn", "[job] %s cancelled (attempt %d/%d): %v", j.jobName, attempt+1, cfg.MaxAttempts, ctx.Err())
			} else {
				j.logf(ctx, "warn", "[job] %s run failed (attempt %d/%d): %+v", j.jobName, attempt+1, cfg.MaxAttempts, err)
			}
		}
		return err
	})

	duration := time.Since(start)
	if lastErr != nil {
		span.RecordError(lastErr)
		span.SetStatus(codes.Error, lastErr.Error())
		recordJobRun(ctx, j.jobName, "error", duration)
		if errors.Is(lastErr, context.DeadlineExceeded) {
			j.logf(ctx, "error", "[job] %s timed out after %v", j.jobName, j.timeout)
		} else if errors.Is(lastErr, context.Canceled) {
			j.logf(ctx, "error", "[job] %s cancelled", j.jobName)
		} else {
			j.logf(ctx, "error", "[job] %s run failed after %d attempts: %+v", j.jobName, cfg.MaxAttempts, lastErr)
		}
		if j.failedSaver != nil {
			// WithoutCancel：超时/停机取消的轮次 ctx 剥离取消传播、保留链路
			// 值（span 父子关系不丢）——失败落库等收尾动作在已取消 ctx 下必须
			// 仍可执行（失败记录恰在超时/停机路径最需留痕）
			//
			// 落库回调自身的 panic 就地隔离：回调故障不属 job 运行结果，
			// 冒泡进外层 recover 会把已计 error 的轮次再计一次 panic（双计）
			func() {
				defer func() {
					if r := recover(); r != nil {
						j.logf(ctx, "error", "[job] %s failedSaver panic: %v", j.jobName, r)
					}
				}()
				j.failedSaver(context.WithoutCancel(ctx), j.jobName, j.args, lastErr)
			}()
		}
	} else {
		span.SetStatus(codes.Ok, "")
		recordJobRun(ctx, j.jobName, "success", duration)
	}
}

// logf 轮次日志（ctx 透传：携带轮次 span 时行尾自动注入 trace_id）。
func (j commandJob) logf(ctx context.Context, level string, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	comp := slog.String("component", "job")

	if j.log == nil {
		switch level {
		case "debug":
			slog.DebugContext(ctx, msg, comp)
		case "info":
			slog.InfoContext(ctx, msg, comp)
		case "warn":
			slog.WarnContext(ctx, msg, comp)
		case "error", "err":
			slog.ErrorContext(ctx, msg, comp)
		}
		return
	}

	switch level {
	case "debug":
		j.log.DebugContext(ctx, msg, comp)
	case "info":
		j.log.InfoContext(ctx, msg, comp)
	case "warn":
		j.log.WarnContext(ctx, msg, comp)
	case "error", "err":
		j.log.ErrorContext(ctx, msg, comp)
	}
}
