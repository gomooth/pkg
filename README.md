# pkg

Go 语言通用工具包，提供企业级应用开发的基础框架和工具库。主要配合 [gomooth/quick-server-template](https://github.com/gomooth/quick-server-template) 使用。

## 模块概览

| 模块 | 说明 |
|------|------|
| [http](./http/) | HTTP 服务：JWT 认证、Gin 中间件、RESTful 响应、XSS 防护、出站客户端 xclient |
| [job](./job/) | 定时任务：Cron 包装器、命令式任务（含自动重试） |
| [storage](./storage/) | 文件存储：公开/私有/临时文件管理，路径安全防护 |

## 安装

```bash
go get github.com/gomooth/pkg
```

要求 Go 1.27+。

## 快速开始

### HTTP 日志中间件（含敏感字段脱敏）

```go
r.Use(middleware.HttpLogger(middleware.HttpLoggerOption{
    Logger:    logger,
    OnlyError: false,
}))
```

### JWT 认证

```go
// 无状态模式
r.Use(middleware.JWTWith([]byte("your-secret-key"), roleConvert))

// 有状态模式（Redis 存储，支持 Token 吊销）
r.Use(middleware.JWTStatefulWith([]byte("your-secret-key"), roleConvert, jwtStore))
```

> 泛型 DAO / 重试 / Kafka 消费等已随仓拆分迁移至 [framework](https://github.com/gomooth/framework) 与 [mq-kafka](https://github.com/gomooth/mq-kafka)。

### 文件存储

```go
// 公开文件
p := storage.Public().AppendDir("avatars", "2024").SetName("photo.jpg")
path, _ := p.Path()    // storage/public/avatars/2024/photo.jpg
url, _ := p.URL()      // /storage/avatars/2024/photo.jpg

// 私有文件
d := storage.Disk("exports").AppendDir("reports").SetName("data.csv")
path, _ := d.Path()    // storage/exports/reports/data.csv
```

## 包文档

各子包提供独立的 README 文档：

### http — [README](./http/README.md)

| 子包 | 说明 |
|------|------|
| [httpcontext](./http/httpcontext/) | 请求上下文（用户信息、角色、追踪） |
| [httpmodel](./http/httpmodel/) | HTTP 数据模型（搜索/游标/统计请求） |
| [jwt](./http/jwt/) | JWT 认证（无状态/有状态双模式 + Leeway + HashFunc） |
| [middleware](./http/middleware/) | Gin 中间件（CORS/JWT/限流/日志/缓存/XSS/Session） |
| [restful](./http/restful/) | RESTful 标准响应 |
| [xss](./http/xss/) | XSS 防护策略 |

### job — [README](./job/README.md)

Cron 包装器、命令式任务（含自动重试 + 超时控制）

### storage — [README](./storage/README.md)

公开/私有/临时文件管理，路径安全防护

## 架构

```
pkg/
├── http/               # HTTP 相关
│   ├── httpcontext/    # 请求上下文（用户信息、角色、追踪）
│   ├── httpmodel/      # HTTP 数据模型（搜索/游标/统计请求）
│   ├── jwt/            # JWT 认证（无状态/有状态双模式）
│   ├── middleware/     # Gin 中间件（CORS/JWT/限流/日志/缓存/XSS/Session）
│   ├── restful/        # RESTful 标准响应
│   └── xss/            # XSS 防护策略
├── job/                # 定时任务
│   ├── cron_wrapper.go # Cron 包装器
│   └── job.go          # 命令式任务（自动重试 + 超时）
└── storage/            # 文件存储
    ├── public.go       # 公开文件（URL 生成）
    ├── storage.go      # 私有/临时文件
    └── type_vars.go    # 接口定义
```

## 设计模式

- **选项模式（Option Pattern）**：配置初始化，如 `WithMaxRetry(3)`
- **接口模式（Interface Pattern）**：关键功能提供接口，便于测试和扩展
- **仓库模式（Repository Pattern）**：泛型 DAO 已迁至 framework 仓（`dbrepo`）
- **中间件模式**：`middleware` 提供可插拔的 Gin 中间件
- **委托模式（Delegate Pattern）**：遥测委托 OTel 全局 Provider（framework/telemetry）

## 测试

```bash
go test ./...                 # 常规回归（默认形态，不含竞态检测）
go test -race ./...           # 全量竞态档
go test -race ./http/...      # 单域竞态档（按改动域收窄）
go test ./<pkg>/... -count=2  # 复跑幂等档（守护包级状态跨运行残留）
```

`-race` 竞态检测的 CPU 与耗时开销显著高于常规档，不作为默认门禁，按需在本地补跑。建议补跑的时机：

- 改动并发路径：共享计数器/原子指针、singleflight、goroutine 生命周期、锁边界、中间件共享状态
- 引入新的后台 goroutine、定时器或与共享存储（Redis、包级内存 map）交互的读写位置
- 发版前建议全量竞态档跑一次

竞态档与 `-count=2` 复跑档互补：前者抓数据竞态，后者抓跨运行的包级状态残留。

## License

MIT

## v0.5.0 迁移（mq 子树退役 → gomooth/mq 家族）

mq 已拆至独立五仓（`github.com/gomooth/mq` + `mq-kafka`/`mq-redis`/`mq-httpsqs`/`mq-rabbit`）。import 对照：

| 旧（pkg） | 新 |
|---|---|
| `github.com/gomooth/pkg/mq` | `github.com/gomooth/mq` |
| `github.com/gomooth/pkg/mq/internal/*` | `github.com/gomooth/mq/*`（八内核包平铺公开化） |
| `github.com/gomooth/pkg/mq/kafka` | `github.com/gomooth/mq-kafka` |
| `github.com/gomooth/pkg/mq/redis` | `github.com/gomooth/mq-redis` |
| `github.com/gomooth/pkg/mq/httpsqs` | `github.com/gomooth/mq-httpsqs` |

接口契约零变化；驱动 `NewProducer` 统一 `ProducerConfig` 形态、新增 `EngineFrom`（`NewEngine(cfg)`）。

## v0.6.0 迁移（framework 整树拆出 → gomooth/framework）

framework 15 包已拆至独立仓 `github.com/gomooth/framework`（含 app/cache/dbcache/dberror/dbmanager/dbquery/dbrepo/dbutil/logger/pager/retry/telemetry/validator/xcode）。import 唯一对照规则：

| 旧（pkg） | 新 |
|---|---|
| `github.com/gomooth/pkg/framework/<pkg>` | `github.com/gomooth/framework/<pkg>` |

pkg 现为纯三域仓（http/job/storage）；接口契约零变化。用法文档随迁：`gomooth/framework` 仓 README。
