package job

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

type cronJobWrapper struct {
	maxRetry uint8         // 最大重试次数
	timeout  time.Duration // 整体重试循环超时，0 表示无超时

	panicHandler PanicHandlerFunc                                                  // panic 恢复处理器
	failedSaver  func(ctx context.Context, jobName string, in []string, err error) // 错误记录器（ctx 即轮次链路）

	log *slog.Logger
}

// NewCronJobWrapper 创建定时任务包装器，通过选项函数配置重试、超时、日志等
func NewCronJobWrapper(opts ...WrapperOption) IWrapper {
	cnf := &cronJobWrapperOption{}
	for _, opt := range opts {
		opt(cnf)
	}

	return &cronJobWrapper{
		maxRetry:     cnf.maxRetry,
		timeout:      cnf.timeout,
		panicHandler: cnf.panicHandler,
		failedSaver:  cnf.failedSaver,
		log:          cnf.log,
	}
}

// FromCommandJob 将 ICommandJob 转换为 cron.Job，支持重试和超时控制。
// name 为任务真名（进入指标 job_name 维度、span 名与日志），空串时回退
// 类型名（%T 去指针前缀）；适配器包装的任务必须传真名，否则指标维度恒为常量。
func (w *cronJobWrapper) FromCommandJob(ctx context.Context, name string, job ICommandJob, args ...string) cron.Job {
	if name == "" {
		name = "unknown"
		if job != nil {
			name = strings.Trim(fmt.Sprintf("%T", job), "*")
		}
	}

	return &commandJob{
		jobName:      name,
		job:          job,
		args:         args,
		maxRetry:     w.maxRetry,
		timeout:      w.timeout,
		ctx:          ctx,
		panicHandler: w.panicHandler,
		failedSaver:  w.failedSaver,
		log:          w.log,
	}
}
