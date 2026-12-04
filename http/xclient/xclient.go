// Package xclient 提供预接线出站 HTTP 客户端（resty 封装）。
// 内置（不可关）：W3C 链路注入（无有效 span 零副作用）、出站指标计数、
// 错误路径日志；可配：超时、重试、BaseURL、固定头。
package xclient

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sync/atomic"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/gomooth/framework/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
)

// requestCounter 原子指针：provider 装配期重赋值与请求期读取并发安全
// （裸包级变量重赋值在 -race 下实锤竞态）。
var requestCounter atomic.Pointer[metric.Int64Counter]

func init() {
	telemetry.OnProviderSet(func() {
		m := telemetry.Meter("xclient")
		c, _ := m.Int64Counter("http.client.requests")
		requestCounter.Store(&c)
	})
}

// defaultTimeout 出站请求超时缺省。
const defaultTimeout = 10 * time.Second

type options struct {
	timeout   time.Duration
	baseURL   string
	headers   map[string]string
	retryCnt  int
	retryWait time.Duration
	retryMax  time.Duration
	retryable func(*resty.Response, error) bool

	// tlsInsecureSkipVerify 跳过证书校验（三方接口非正式证书场景）
	tlsInsecureSkipVerify bool
	// tlsRootCAs 自定义受信 CA 池（自签证书入池后正常校验放行）
	tlsRootCAs *x509.CertPool
}

// Option 客户端配置选项。
type Option func(*options)

// WithTimeout 请求超时（缺省 10s）。
func WithTimeout(d time.Duration) Option {
	return func(o *options) { o.timeout = d }
}

// WithBaseURL 基础 URL（相对路径请求拼接用）。
func WithBaseURL(u string) Option {
	return func(o *options) { o.baseURL = u }
}

// WithHeader 固定请求头（可多次调用追加）。
func WithHeader(key, value string) Option {
	return func(o *options) { o.headers[key] = value }
}

// WithTLSInsecureSkipVerify 跳过 TLS 证书校验（三方接口自签/非正式证书
// 场景——仅用于可信内网或调试，中间人风险自担；生产优先用
// WithTLSRootCAs 入池受信）。
func WithTLSInsecureSkipVerify() Option {
	return func(o *options) { o.tlsInsecureSkipVerify = true }
}

// WithTLSRootCAs 自定义受信 CA 证书池（自签证书经 LoadCertPool 入池，
// 校验保持开启）。
func WithTLSRootCAs(pool *x509.CertPool) Option {
	return func(o *options) { o.tlsRootCAs = pool }
}

// LoadCertPool 从 PEM 证书文件加载受信池（多文件按序合并）。
func LoadCertPool(pemPaths ...string) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	for _, path := range pemPaths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("xclient: read cert %s: %w", path, err)
		}
		if ok := pool.AppendCertsFromPEM(data); !ok {
			return nil, fmt.Errorf("xclient: no valid certificate in %s", path)
		}
	}
	return pool, nil
}

// WithRetry 客户端级重试：count 次重试、退避区间 [wait, maxWait]、
// retryable 判定谓词（err 非空或谓词真即重试）。缺省不重试。
func WithRetry(count int, wait, maxWait time.Duration, retryable func(*resty.Response, error) bool) Option {
	return func(o *options) {
		o.retryCnt = count
		o.retryWait = wait
		o.retryMax = maxWait
		o.retryable = retryable
	}
}

// New 构造预接线的出站客户端。链路注入与出站指标恒生效；
// 调用方仍可用 resty 原生 API（SetContext 携带链路 ctx 即自动传播）。
func New(opts ...Option) *resty.Client {
	o := options{
		timeout: defaultTimeout,
		headers: make(map[string]string),
	}
	for _, opt := range opts {
		opt(&o)
	}

	client := resty.New()
	client.SetTimeout(o.timeout)
	if o.baseURL != "" {
		client.SetBaseURL(o.baseURL)
	}
	for k, v := range o.headers {
		client.SetHeader(k, v)
	}
	if o.tlsInsecureSkipVerify || o.tlsRootCAs != nil {
		client.SetTLSClientConfig(&tls.Config{
			InsecureSkipVerify: o.tlsInsecureSkipVerify, //nolint:gosec // 显式选项：调用方声明信任边界
			RootCAs:            o.tlsRootCAs,
		})
	}

	if o.retryCnt > 0 {
		retryable := o.retryable
		if retryable == nil {
			// 缺省判定：请求出错或 5xx 响应（err 非空或状态 ≥500）
			retryable = func(resp *resty.Response, err error) bool {
				return err != nil || resp.StatusCode() >= 500
			}
		}
		client.SetRetryCount(o.retryCnt)
		client.SetRetryWaitTime(o.retryWait)
		client.SetRetryMaxWaitTime(o.retryMax)
		client.AddRetryCondition(resty.RetryConditionFunc(retryable))
	}

	// 链路注入：请求 ctx 中的活动 span 经 W3C TraceContext 注入请求头
	client.OnBeforeRequest(func(_ *resty.Client, r *resty.Request) error {
		propagation.TraceContext{}.Inject(r.Context(), propagation.HeaderCarrier(r.Header))
		return nil
	})

	// 出站指标：响应完成计数（注：SetDoNotParseResponse 的原始流请求不触发
	// resty OnAfterResponse 钩子，该路径无指标——resty 钩子边界）
	client.OnAfterResponse(func(_ *resty.Client, r *resty.Response) error {
		countRequest(r.Request, r.StatusCode())
		return nil
	})

	// 出站指标 + 错误日志：请求失败（网络/超时等）
	client.OnError(func(r *resty.Request, err error) {
		countRequest(r, 0)
		slog.WarnContext(r.Context(), "xclient request error",
			"method", r.Method, "url", r.URL, "err", err)
	})

	return client
}

// countRequest 出站请求指标（方法/主机/状态码维度）。
func countRequest(r *resty.Request, status int) {
	host := "unknown"
	if u, err := url.Parse(r.URL); err == nil && u.Host != "" {
		host = u.Host
	}
	if p := requestCounter.Load(); p != nil {
		(*p).Add(r.Context(), 1,
			metric.WithAttributes(
				attribute.String("http.request.method", r.Method),
				attribute.String("server.address", host),
				attribute.Int("http.response.status_code", status),
			),
		)
	}
}
