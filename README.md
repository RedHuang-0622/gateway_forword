# go-http-forward

> 基于 Go 标准库的 HTTP 反向代理，带速率限制、请求排队和按路径路由。

## 概述

`go-http-forward` 是一个精简的 HTTP 反向代理，核心能力是**在转发前对请求做三层过滤**：路由匹配 → 速率限制 → 并发控制。适用场景是在一个 Web 服务（比如 GitLab）前面挡一层，保护它不被突发流量冲垮，同时按路径分配不同配额。

设计原则：
- **零外部依赖**——只依赖 Go 标准库 + `go.uber.org/goleak`（仅测试）
- **单二进制部署**——`go build` 一个文件扔服务器就能跑
- **协议无关核心**—— `internal/proxy/pipe` 包不依赖 HTTP，Gate/Limiter/Classifier 可被任意协议复用

## 架构

```
                        ┌─────────────────────────┐
                        │       http.Service       │
                        │  (HTTP 协议适配层)        │
                        │                          │
  HTTP Request ────────│  ServeHTTP                │
                        │   ├── serveLocal (/_healthz, /_readyz, /_metrics)
                        │   ├── pipe.Pipeline       │
                        │   │   ├── Classify        │  ← 确定路由策略
                        │   │   ├── Allow (限流)     │  ← Token bucket
                        │   │   └── Decision        │
                        │   ├── Gate.Enter/Leave    │  ← 并发控制
                        │   └── httpForwarder       │
                        │       └── ReverseProxy    │  ← 转发到 upstream
                        └─────────────────────────┘
                                   │
                        ┌─────────────────────────┐
                        │     pipe.Pipeline        │
                        │  (协议无关核心)           │
                        │                          │
                        │  Limiter (interface)      │
                        │  Classifier (interface)   │
                        │  Counters                 │
                        └─────────────────────────┘
```

### 模块划分

| 包 | 职责 | 依赖 |
|----|------|------|
| `internal/config` | JSON 配置加载与校验 | 无 |
| `internal/gate` | LIFO 请求排队与并发控制 | 无 |
| `internal/ratelimit` | Token Bucket 速率限制 | config, policy |
| `internal/policy` | 请求分类与路由策略 | config |
| `internal/metrics` | 并发安全计数器 + 延迟分位 | 无 |
| `internal/logging` | 按日期分片的文件日志 | 无 |
| `internal/proxy/pipe` | 协议无关的核心管线 | gate, ratelimit, policy, metrics |
| `internal/proxy/http` | HTTP 协议适配层 | pipe, config, gate, metrics |

## 快速开始

### 前置要求

- Go 1.24+
- 一个 HTTP 上游服务（用于测试）

### 安装

```bash
git clone <repo-url> && cd go-http-forward
go build -o bin/proxy ./cmd/proxy
```

### 运行

```bash
# 直接启动（使用默认配置，监听 127.0.0.1:8080，上游 127.0.0.1:8081）
./bin/proxy

# 使用配置文件
./bin/proxy -config examples/gitlab-like.json

# 使用命令行参数覆盖
./bin/proxy -listen-port 9090 -upstream-base-url http://10.0.0.1:8080 -timeout 10s
```

### 验证

```bash
# 健康检查
curl http://127.0.0.1:8080/_healthz
# → ok

# 就绪检查
curl http://127.0.0.1:8080/_readyz
# → ready

# Metrics
curl http://127.0.0.1:8080/_metrics
# → go_http_forward_build_info 1
# → go_http_forward_upstream_forwarded_total ...
```

## 配置

所有配置通过 JSON 文件加载，支持 CLI 参数覆盖。完整示例见 [`examples/gitlab-like.json`](./examples/gitlab-like.json)。

```json
{
  "listen": {
    "host": "127.0.0.1",
    "port": 8080
  },
  "publics": [
    {"name": "public", "base_url": "http://127.0.0.1:8080"}
  ],
  "upstreams": [
    {"name": "upstream", "base_url": "http://127.0.0.1:8081", "timeout": "30s"}
  ],
  "bindings": [
    {"public": "public", "upstream": "upstream", "path_prefix": "/"}
  ],
  "gate": {
    "max_active": 64,
    "max_waiting": 256,
    "wait": "5s"
  },
  "limiter": {
    "max_buckets": 4096,
    "idle_ttl": "5m",
    "key_by": ["client_ip", "route"]
  },
  "policy": {
    "default": {"name": "default", "cost": 1, "capacity": 20, "refill_rate": 3},
    "routes": [
      {"name": "api", "path_prefix": "/api/", "cost": 1, "capacity": 10, "refill_rate": 2},
      {"name": "asset", "extensions": [".css", ".js"], "cost": 0.2, "capacity": 60, "refill_rate": 10}
    ]
  }
}
```

**关键字段说明**：

| 字段 | 说明 |
|------|------|
| `listen` | 监听地址和端口 |
| `publics` | 外部可见节点，用于 Location 重写和 X-Forwarded-* 注入 |
| `upstreams` | 上游服务地址和超时（支持 `"30s"` 可读格式） |
| `bindings` | 将 public 节点绑定到 upstream，支持 `path_prefix` 最长前缀匹配 |
| `gate` | 并发控制：`max_active` 最大并行处理数，`wait` 排队超时时间 |
| `limiter` | Token bucket 限流：`key_by` 决定桶的维度（client_ip、route 等） |
| `policy` | 路由规则：`cost` 每次请求消耗的 token 数，`capacity` 桶容量，`refill_rate` 每秒补充数 |

`timeout`、`wait`、`idle_ttl` 等 Duration 字段支持 `"30s"`、`"5m"`、`"1s500ms"` 等人类可读格式，也兼容纳秒整数。

## 使用场景

### GitLab/CICD 前置代理（推荐，85% 匹配）

在 GitLab 前面挡一层，保护它不被突发流量冲垮：

- 阻断 WebSocket 端点（`/-/cable` 直接返回 204）
- 对 API 路径（`/api/v4/`）严格限流
- 静态资源（CSS/JS/PNG）低优先级、高配额
- Location 重写防止内部 URL 泄露

配置示例见 [`examples/gitlab-like.json`](./examples/gitlab-like.json)。

### API 速率限制网关（80% 匹配）

- 按客户端 IP + 路由维度限流
- 不同 API 不同配额（cost = 每次消耗的 token 数）
- Token bucket 天然支持突发流量

### 高并发透传代理（90% 匹配）

纯 HTTP 转发，零改造，适合在已有 Web 服务前面加一层安全垫。

详细场景分析见 [`docs/2026-07-06-pipeline-refactor/usage-scenarios.md`](./docs/2026-07-06-pipeline-refactor/usage-scenarios.md)。

## 与市面方案对比

| 维度 | go-http-forward | Nginx | Kong | Envoy |
|------|----------------|-------|------|-------|
| 部署方式 | 单二进制 | 包管理 / 容器 | 容器 + DB | 容器 + xDS |
| 配置方式 | JSON 文件 + CLI 参数 | 配置文件 | Admin API | xDS 动态 |
| 动态配置 | ❌ 需重启 | ❌ reload | ✅ 零停机 | ✅ 零停机 |
| 速率限制 | ✅ Token Bucket | ✅ ngx_http_limit_req | ✅ 插件 | ✅ 插件 |
| 并发控制 | ✅ LIFO 排队（独特） | ❌ | ❌ | ❌ |
| 主动健康检查 | ❌ | ✅ | ✅ | ✅ |
| TLS/mTLS | ❌ | ✅ | ✅ | ✅ |
| WebSocket | ❌ | ✅ | ✅ | ✅ |
| gRPC | ❌ | ❌ | ✅ | ✅ 原生 |
| 可观测性 | ✅ Prometheus + P50/P95/P99 | ✅ status zone | ✅ 多后端 | ✅ OTel |
| 代码体积 | ~2000 行 Go | ~30 万行 C | 插件 + Lua | ~50 万行 C++ |

> go-http-forward 的优势是**极简**（2000 行代码，零外部依赖）和 **LIFO gate 主动淘汰**（新请求挤掉旧请求，不被慢客户端拖死）。劣势是**缺少动态配置、健康检查和多协议支持**。
>
> 详细对比见 [`docs/2026-07-06-pipeline-refactor/vs-market.md`](./docs/2026-07-06-pipeline-refactor/vs-market.md)。

## 开发

### 项目结构

```
├── cmd/proxy/main.go              # 入口
├── internal/
│   ├── config/                    # 配置加载与校验
│   ├── gate/                      # LIFO 请求排队
│   ├── ratelimit/                 # Token Bucket 限流
│   ├── policy/                    # 请求分类与路由
│   ├── metrics/                   # 计数器和延迟分位
│   ├── logging/                   # 日志
│   └── proxy/
│       ├── pipe/                  # 协议无关核心管线
│       └── http/                  # HTTP 协议适配
├── examples/                      # 配置示例
├── scripts/                       # 运维脚本
└── docs/                          # 设计文档
```

### 构建

```bash
go build ./cmd/proxy
```

### 测试

```bash
# 全量测试 + race 检测 + 覆盖率
go test -race -count=3 -cover ./...

# 冒烟测试（启动完整上下游，验证 12 个检查点）
bash scripts/local-smoke.sh

# 15 分钟压力测试
bash scripts/stress-15m.sh
```

### 测试覆盖

| 包 | 覆盖率 | 说明 |
|----|--------|------|
| `gate` | 92% | 含并发不变性测试（32 goroutine） |
| `ratelimit` | 79% | 含 Close 竞态测试（10 轮） |
| `policy` | 94% | 路径/扩展/正则匹配 |
| `metrics` | 95% | 含延迟分位计算测试 |
| `proxy/pipe` | 92% | 协议无关核心单元测试 |
| `proxy/http` | 85% | 端到端集成测试 |

所有测试包都注册了 `goleak.VerifyTestMain`，确保无 goroutine 泄漏。

## 生产部署

### 前置条件

1. 代理前建议有 nginx/ALB 做 TLS termination
2. `max_active` 按上游处理能力调优（建议起始值 128）
3. 确认 Prometheus 采集 `/ _metrics` 端点

### 检查清单

- [ ] 监控：`/_metrics` 端点已配置到 Prometheus 采集
- [ ] 健康：`/_healthz`、`/_readyz` 已配置到 K8s/lb 探活
- [ ] 限流：按业务容量调优 `policy.routes[].capacity` / `refill_rate`
- [ ] 并发：`gate.max_active` 不超过上游最大连接数
- [ ] 日志：确认日志采集 agent 读取路径
- [ ] 关停：确认 SIGTERM 后 10s 内优雅退出

完整生产就绪评估见 [`docs/2026-07-06-pipeline-refactor/production-readiness.md`](./docs/2026-07-06-pipeline-refactor/production-readiness.md)。

## 文档

| 文档 | 说明 |
|------|------|
| [`front-review.md`](./docs/2026-07-06-gateway-forward-fix/front-review.md) | 初始代码审查报告 |
| [`plan.md`](./docs/2026-07-06-gateway-forward-fix/plan.md) | 修复方案设计 |
| [`usage-scenarios.md`](./docs/2026-07-06-pipeline-refactor/usage-scenarios.md) | 使用场景评估 |
| [`vs-market.md`](./docs/2026-07-06-pipeline-refactor/vs-market.md) | 市面方案对比 |
| [`production-readiness.md`](./docs/2026-07-06-pipeline-refactor/production-readiness.md) | 生产就绪评估 |

## 许可

MIT
