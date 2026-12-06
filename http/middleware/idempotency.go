package middleware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gomooth/pkg/http/restful"
	"github.com/gomooth/xerror"
	xc "github.com/gomooth/xerror/xcode"
	"github.com/redis/go-redis/v9"
)

// 幂等域错误码（号段 106xx，族平台 10 段内）。
var (
	// ErrIdempotencyFingerprintMismatch 同一键的请求内容不一致。
	ErrIdempotencyFingerprintMismatch = xc.NewWithHTTPStatus(10601, http.StatusConflict, "幂等键冲突：同一键的请求内容不一致")
	// ErrIdempotencyInProgress 同键请求处理中（首次尚未完成）。
	ErrIdempotencyInProgress = xc.NewWithHTTPStatus(10602, http.StatusConflict, "幂等请求处理中，请稍后重试")
	// ErrIdempotencyResultUnavailable 同键请求已完成但响应超限未缓存（判重不回放）。
	ErrIdempotencyResultUnavailable = xc.NewWithHTTPStatus(10603, http.StatusConflict, "幂等请求已完成，首次响应过大未缓存")
)

func init() {
	xc.Register(ErrIdempotencyFingerprintMismatch, ErrIdempotencyInProgress, ErrIdempotencyResultUnavailable)
}

const (
	// idemDefaultKeyHeader 幂等键请求头缺省名（RFC 6648：新自定义头不带
	// X- 前缀；同时与 IETF idempotency-key draft / Stripe 生态同名对齐）。
	idemDefaultKeyHeader = "Idempotency-Key"
	// idemDefaultWindow 幂等记录窗口缺省（24h）。
	idemDefaultWindow = 24 * time.Hour
	// idemDefaultMaxBody 可回放响应体上限缺省（1MB）。
	idemDefaultMaxBody = 1 << 20
	// idemInflightTTL 在途键 TTL（完成即删；TTL 仅作崩溃残留兜底）。
	idemInflightTTL = 30 * time.Second
	// idemInflightPrefix / idemRecordPrefix 键前缀（维度：appId+method+path+键）。
	idemInflightPrefix = "idem:inflight:"
	idemRecordPrefix   = "idem:record:"
)

type idempotencyConfig struct {
	keyHeader   string
	window      time.Duration
	methods     map[string]struct{}
	skipStatus  map[int]struct{}
	maxBody     int
	inflightTTL time.Duration
	responder   func(c *gin.Context, err error)
}

// IdempotencyOption 幂等件配置选项。
type IdempotencyOption func(*idempotencyConfig)

// WithIdempotencyKeyHeader 幂等键请求头名（缺省 Idempotency-Key）。
func WithIdempotencyKeyHeader(key string) IdempotencyOption {
	return func(cfg *idempotencyConfig) { cfg.keyHeader = key }
}

// WithIdempotencyWindow 幂等记录窗口（缺省 24h；挂载期定值）。
func WithIdempotencyWindow(d time.Duration) IdempotencyOption {
	return func(cfg *idempotencyConfig) { cfg.window = d }
}

// WithIdempotencyMethods 生效方法集（缺省 POST/PUT/DELETE）。
func WithIdempotencyMethods(methods ...string) IdempotencyOption {
	return func(cfg *idempotencyConfig) {
		cfg.methods = make(map[string]struct{}, len(methods))
		for _, m := range methods {
			cfg.methods[m] = struct{}{}
		}
	}
}

// WithIdempotencySkipStatus 不入缓存的响应状态集（缺省 401——鉴权失败不缓存，
// 防自我 401 重放与缓存污染）。
func WithIdempotencySkipStatus(status ...int) IdempotencyOption {
	return func(cfg *idempotencyConfig) {
		cfg.skipStatus = make(map[int]struct{}, len(status))
		for _, s := range status {
			cfg.skipStatus[s] = struct{}{}
		}
	}
}

// WithIdempotencyMaxBody 可回放响应体上限（缺省 1MB；超限只判重不回放；
// 同时约束请求体预读上限——已知长度超限跳过幂等、chunked 读到上限 413）。
func WithIdempotencyMaxBody(n int) IdempotencyOption {
	return func(cfg *idempotencyConfig) { cfg.maxBody = n }
}

// WithIdempotencyInflightTTL 在途键 TTL（缺省 30s；完成即删，TTL 仅作
// 崩溃残留兜底。业务 handler 可能超过 30s 时应显式调大——在途键过期后
// 同键重试将重新执行业务）。
func WithIdempotencyInflightTTL(d time.Duration) IdempotencyOption {
	return func(cfg *idempotencyConfig) { cfg.inflightTTL = d }
}

// WithIdempotencyResponder 冲突错误渲染器（缺省 Error-Code 头 + JSON 消息，
// 形态对齐 restful 错误响应核心；模板侧可注入经词条翻译的渲染）。
func WithIdempotencyResponder(fn func(c *gin.Context, err error)) IdempotencyOption {
	return func(cfg *idempotencyConfig) { cfg.responder = fn }
}

// idemRecord 幂等记录（Redis JSON 存储）。
type idemRecord struct {
	Fingerprint string `json:"fingerprint"`
	Status      int    `json:"status"`
	ContentType string `json:"contentType"`
	Body        []byte `json:"body,omitempty"`
	// TooLarge 首次响应超限未缓存（命中只判重，不回放）。
	TooLarge bool `json:"tooLarge,omitempty"`
}

// idemWriter 响应捕获（tee：业务响应照常下发，同时留档副本）。
type idemWriter struct {
	gin.ResponseWriter
	body *bytes.Buffer
}

func (w *idemWriter) Write(b []byte) (int, error) {
	w.body.Write(b)
	return w.ResponseWriter.Write(b)
}

func (w *idemWriter) WriteString(s string) (int, error) {
	w.body.WriteString(s)
	return w.ResponseWriter.WriteString(s)
}

// Idempotency 开放面幂等键中间件（Redis 判重/回放）：
//   - 生效条件：方法在集内且携带幂等键头，其余直通
//   - 同键同指纹：窗口内回放首个响应（状态码+body 逐字节一致）
//   - 同键异指纹：409（ErrIdempotencyFingerprintMismatch）
//   - 同键在途：409（ErrIdempotencyInProgress；完成即在途键删除）
//   - 跳过状态（缺省 401）不缓存；响应超限只判重不回放（ErrIdempotencyResultUnavailable）
//   - Redis 故障：fail-open（放行 + Warn——幂等保证让位于可用性，故障窗内
//     重复副作用可能发生，调用方自担重试节奏）
func Idempotency(client *redis.Client, opts ...IdempotencyOption) gin.HandlerFunc {
	cfg := idempotencyConfig{
		keyHeader:   idemDefaultKeyHeader,
		window:      idemDefaultWindow,
		methods:     map[string]struct{}{http.MethodPost: {}, http.MethodPut: {}, http.MethodDelete: {}},
		skipStatus:  map[int]struct{}{http.StatusUnauthorized: {}},
		maxBody:     idemDefaultMaxBody,
		inflightTTL: idemInflightTTL,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.responder == nil {
		cfg.responder = defaultIdempotencyResponder
	}

	return func(c *gin.Context) {
		key := c.GetHeader(cfg.keyHeader)
		if key == "" {
			c.Next()
			return
		}
		if _, ok := cfg.methods[c.Request.Method]; !ok {
			c.Next()
			return
		}

		ctx := c.Request.Context()
		appID := c.GetHeader("App-Id")
		dim := appID + ":" + c.Request.Method + ":" + c.Request.URL.Path + ":" + key
		recordKey := idemRecordPrefix + dim
		inflightKey := idemInflightPrefix + dim

		// 预认证请求体上限（幂等件挂签名验证之前——本件先于域鉴权件）：
		// 已知长度超限 → 跳过幂等直通（不消费 body、不触 Redis——防预认证
		// 全量缓冲，登录限流同款防线）；未知长度读到上限 → 413（chunked
		// 无法回退恢复，拒绝而非残缺透传）
		if c.Request.ContentLength > int64(cfg.maxBody) {
			slog.WarnContext(ctx, "idempotency skipped: request body over cap",
				"content_length", c.Request.ContentLength, "cap", cfg.maxBody)
			c.Next()
			return
		}
		body, ok := readAndRestoreBody(c, cfg.maxBody)
		if !ok {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{
				"error": "request body too large for idempotency",
			})
			return
		}
		fp := fingerprint(c.Request.Method, c.Request.URL.Path, c.Request.URL.RawQuery, body)

		// 已完成记录：回放或判重
		bs, err := client.Get(ctx, recordKey).Bytes()
		if err != nil && !errors.Is(err, redis.Nil) {
			slog.WarnContext(ctx, "idempotency store error, fail-open", "err", err)
			c.Next()
			return
		}
		if err == nil {
			var rec idemRecord
			if json.Unmarshal(bs, &rec) != nil {
				// 记录损坏：视为未命中，走首请求路径
			} else if rec.Fingerprint != fp {
				respondIdemError(c, cfg, ErrIdempotencyFingerprintMismatch)
				return
			} else if rec.TooLarge {
				respondIdemError(c, cfg, ErrIdempotencyResultUnavailable)
				return
			} else {
				c.Data(rec.Status, rec.ContentType, rec.Body)
				c.Abort()
				return
			}
		}

		// 在途判定：同键并发只有一方放行
		acquired, err := client.SetNX(ctx, inflightKey, "1", cfg.inflightTTL).Result()
		if err != nil {
			slog.WarnContext(ctx, "idempotency store error, fail-open", "err", err)
			c.Next()
			return
		}
		if !acquired {
			respondIdemError(c, cfg, ErrIdempotencyInProgress)
			return
		}

		// 放行业务并捕获响应
		cw := &idemWriter{ResponseWriter: c.Writer, body: &bytes.Buffer{}}
		c.Writer = cw
		c.Next()

		// skip 状态（缺省 401）不写记录：在途键删除后同键重试将重新执行
		// 业务。取舍——鉴权结果时效性强于幂等回放：401 可能因凭据/角色
		// 变化而转允许，缓存失败响应会把过期失败钉进窗口（防自我 401
		// 重放与缓存污染的既有语义维持不变）。
		if _, skip := cfg.skipStatus[cw.Status()]; skip {
			releaseIdemInflight(ctx, client, inflightKey)
			return
		}

		rec := idemRecord{
			Fingerprint: fp,
			Status:      cw.Status(),
			ContentType: cw.Header().Get("Content-Type"),
		}
		if cw.body.Len() > cfg.maxBody {
			rec.TooLarge = true
		} else {
			rec.Body = cw.body.Bytes()
		}

		payload, err := json.Marshal(rec)
		if err != nil {
			slog.WarnContext(ctx, "idempotency record marshal failed", "err", err)
			releaseIdemInflight(ctx, client, inflightKey)
			return
		}
		// 记录先行：写入即占位，窗口内同键重试读 record 命中即回放首个响应。
		// 若先删在途再写记录，两命令之间会留「无在途无记录」窗口，窗口内
		// 重试将重新执行业务（重复副作用）。
		if err := client.Set(ctx, recordKey, payload, cfg.window).Err(); err != nil {
			// 响应已发出：仅告警，幂等保证失效窗口留痕
			slog.WarnContext(ctx, "idempotency record write failed", "err", err)
		}

		// 在途键无论成败即删（TTL 仅崩溃残留兜底）；删于记录写入之后
		releaseIdemInflight(ctx, client, inflightKey)
	}
}

// releaseIdemInflight 删除在途键（TTL 仅作崩溃残留兜底；删除失败仅告警）。
func releaseIdemInflight(ctx context.Context, client *redis.Client, key string) {
	if err := client.Del(ctx, key).Err(); err != nil {
		slog.WarnContext(ctx, "idempotency inflight cleanup failed", "err", err)
	}
}

// respondIdemError 经渲染器出冲突错误。
func respondIdemError(c *gin.Context, cfg idempotencyConfig, code xc.XCode) {
	cfg.responder(c, xerror.NewXCode(code))
}

// defaultIdempotencyResponder 缺省渲染（restful 错误响应核心形态：码头 + JSON 消息）。
func defaultIdempotencyResponder(c *gin.Context, err error) {
	var e xerror.XError
	if errors.As(err, &e) {
		c.Header(restful.ErrorCodeHeaderKey, strconv.Itoa(e.ErrorCode()))
		c.AbortWithStatusJSON(e.HttpStatus(), gin.H{"message": e.Message()})
		return
	}
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"message": "internal error"})
}

// readAndRestoreBody 预读请求体并回填（幂等指纹计算用，业务侧无感）。
// 读取上限 limit：超限返回 ok=false（调用方 413——chunked 流无法回退，
// 拒绝而非残缺透传）；读取错误回填已读字节按成功处理（残缺 body 由
// handler 绑定兜底，登录限流同款语义）。
func readAndRestoreBody(c *gin.Context, limit int) ([]byte, bool) {
	b, err := io.ReadAll(io.LimitReader(c.Request.Body, int64(limit)+1))
	c.Request.Body = io.NopCloser(bytes.NewReader(b))
	if len(b) > limit {
		return nil, false
	}
	_ = err
	return b, true
}

// fingerprint 请求指纹：method+path+query+body 的 SHA-256（查询串属请求
// 内容——同键异 query 不回放；同键同指纹才回放）。
func fingerprint(method, path, rawQuery string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte("\n"))
	h.Write([]byte(path))
	h.Write([]byte("\n"))
	h.Write([]byte(rawQuery))
	h.Write([]byte("\n"))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}
