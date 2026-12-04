package xclient

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/gomooth/framework/telemetry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// TestNewInjectsTraceparent 活动 span 下出站请求自动携带 W3C traceparent。
func TestNewInjectsTraceparent(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("traceparent")
	}))
	t.Cleanup(srv.Close)

	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("test").Start(context.Background(), "outbound")
	defer span.End()

	client := New()
	_, err := client.R().SetContext(ctx).Get(srv.URL)
	require.NoError(t, err)

	sc := span.SpanContext()
	require.True(t, sc.IsValid())
	assert.True(t, strings.HasPrefix(got, "00-"+sc.TraceID().String()+"-"),
		"traceparent %q should carry trace id %s", got, sc.TraceID().String())
}

// TestNewNoSpanNoHeader 无有效 span 时零注入。
func TestNewNoSpanNoHeader(t *testing.T) {
	var got bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, got = r.Header["Traceparent"]
	}))
	t.Cleanup(srv.Close)

	client := New()
	_, err := client.R().Get(srv.URL)
	require.NoError(t, err)
	assert.False(t, got)
}

// TestNewTimeoutHonored 超时缺省可配且生效。
func TestNewTimeoutHonored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)

	client := New(WithTimeout(20 * time.Millisecond))
	_, err := client.R().Get(srv.URL)
	require.Error(t, err)
}

// TestNewRetry 重试参数与判定谓词生效（2 次重试后成功）。
func TestNewRetry(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	client := New(WithRetry(2, time.Millisecond, 5*time.Millisecond,
		func(resp *resty.Response, err error) bool {
			return err != nil || resp.StatusCode() >= 500
		}))

	resp, err := client.R().Get(srv.URL)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.Equal(t, int32(3), atomic.LoadInt32(&calls))
}

// TestNewMetricsCounted 出站指标计数（manual reader 收集 http.client.requests）。
func TestNewMetricsCounted(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	telemetry.SetProvider(telemetry.NewProvider(telemetry.WithMeterProvider(
		sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	)))
	t.Cleanup(func() { telemetry.SetProvider(nil) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	client := New()
	_, err := client.R().Get(srv.URL)
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "http.client.requests" {
				continue
			}
			found = true
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "http.client.requests 应为 Int64 Sum，实际 %T", m.Data)
			require.NotEmpty(t, sum.DataPoints)
			assert.GreaterOrEqual(t, sum.DataPoints[0].Value, int64(1))
		}
	}
	require.True(t, found, "reader 应收集到 http.client.requests")
}

// TestNewRetryDefaultPredicate nil 谓词取缺省判定（err 非空或状态 ≥500）。
func TestNewRetryDefaultPredicate(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	client := New(WithRetry(2, time.Millisecond, 5*time.Millisecond, nil))

	resp, err := client.R().Get(srv.URL)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.Equal(t, int32(3), atomic.LoadInt32(&calls), "nil 谓词应按缺省判定重试")
}

// TestNewTLSInsecureSkipVerify 自签证书服务端：跳过校验选项放行
// （三方接口非正式证书场景）；默认不放行。
func TestNewTLSInsecureSkipVerify(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	// 默认：自签证书被拒
	plain := New()
	_, err := plain.R().Get(srv.URL)
	require.Error(t, err, "默认应校验证书（自签被拒）")

	// 跳过校验：放行
	insecure := New(WithTLSInsecureSkipVerify())
	resp, err := insecure.R().Get(srv.URL)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
}

// TestNewTLSRootCAs 自定义受信 CA：自签证书入池后放行（不跳过校验）。
func TestNewTLSRootCAs(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	cert, err := x509.ParseCertificate(srv.Certificate().Raw)
	require.NoError(t, err)
	pool.AddCert(cert)

	client := New(WithTLSRootCAs(pool))
	resp, err := client.R().Get(srv.URL)
	require.NoError(t, err, "自签证书入受信池应放行（校验仍开启）")
	assert.Equal(t, http.StatusOK, resp.StatusCode())
}

// TestLoadCertPoolPEM PEM 文件加载受信池。
func TestLoadCertPoolPEM(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	pemFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(pemFile, pemData, 0o600))

	pool, err := LoadCertPool(pemFile)
	require.NoError(t, err)
	require.NotNil(t, pool)

	client := New(WithTLSRootCAs(pool))
	resp, err := client.R().Get(srv.URL)
	require.NoError(t, err, "PEM 入池后自签服务应放行")
	assert.Equal(t, http.StatusOK, resp.StatusCode())
}

// TestNewMetricsCounterReassignRaceFree provider 重赋值与计数读取并发
// （-race 口径：裸包级变量重赋值形态红，原子指针形态绿）。
func TestNewMetricsCounterReassignRaceFree(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	telemetry.SetProvider(telemetry.NewProvider(telemetry.WithMeterProvider(
		sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	)))
	t.Cleanup(func() { telemetry.SetProvider(nil) })

	client := New()
	req := client.R()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				countRequest(req, http.StatusOK)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			// 模拟运行期 provider 装配翻转（理论竞态窗口）
			telemetry.SetProvider(telemetry.NewProvider(telemetry.WithMeterProvider(
				sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
			)))
		}
	}()
	wg.Wait()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
}
