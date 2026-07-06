# Gateway Reverse Proxy — Production Readiness Assessment

日期: 2026-07-06  
评估目标: `internal/proxy/http` (新架构, pipe.Pipeline + http.Service)  
代码路径: `G:/Program/go/gateway_forword/`

---

## 1. 配置说明

所有配置通过 JSON 文件加载，`config.LoadFile` 先加载默认值再 overlay 用户配置。`config.Validate()` 在启动前执行语义校验。

### 字段详解

#### `listen`

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `host` | string | `"127.0.0.1"` | 监听地址 |
| `port` | int | `8080` | 监听端口 |

#### `public` / `publics`

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `publics[].name` | string | `"default-public"` | 标识名，被 bindings 引用 |
| `publics[].base_url` | string | `"http://127.0.0.1:8080"` | 外部可见 URL (scheme + host)，用于 Location 重写和 X-Forwarded-* 注入 |

兼容模式: 只填 `public.base_url` (单节点), 默认名为 `"default-public"`。  
推荐多节点模式: 显式填写 `publics` 数组。

#### `upstream` / `upstreams`

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `upstreams[].name` | string | `"default-upstream"` | 标识名，被 bindings 引用 |
| `upstreams[].base_url` | string | `"http://127.0.0.1:8081"` | 上游服务 URL |
| `upstreams[].timeout` | string | `"30s"` | 请求超时，支持 Go duration 格式: `"30s"`, `"5m"`, `"1s500ms"` 等。也兼容纳秒整数 |

每个 upstream 自动创建独立 `http.Transport` (TLS握手超时/响应头超时/Dial超时 均由此值控制)。

#### `bindings`

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `public` | string | 必填 | 引用 `publics[].name` |
| `upstream` | string | 必填 | 引用 `upstreams[].name` |
| `path_prefix` | string | `"/"` | 路径匹配前缀，最长前缀优先 |
| `host_mode` | string | `"upstream"` | Host 头部策略: `"upstream"`(默认, 用上游 Host) / `"incoming"`(透传客户端 Host) / `"public"`(用 public base_url 的 Host) |

绑定按 `path_prefix` 长度降序匹配（最长前缀优先）。

#### `gate`

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `max_active` | int | `64` | 最大并发处理数 |
| `max_waiting` | int | `256` | 等待队列最大容量 |
| `wait` | string | `"5s"` | 请求在队列中的最长等待时间，超时返回 503 |

Gate 使用 LIFO 策略: 新来的等待者优先获得 slot，旧的等待者被标记为 Expired (返回 409)。

#### `limiter`

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `max_buckets` | int | `4096` | 最大 Token Bucket 数量，防止内存泄漏 |
| `idle_ttl` | string | `"5m"` | 桶空闲超时，超时后被后台 cleanup 循环回收 |
| `key_by` | []string | `["client_ip","route"]` | 桶的 key 组成维度。支持: `"client_ip"`, `"route"`, `"path"`, `"method"`, `"header:<name>"` |

key 用 `\x00` 拼接，相同 key 共享同一个桶。

#### `policy`

| 字段 | 类型 | 说明 |
|------|------|------|
| `default` | RouteConfig | 兜底路由，无 routes 匹配时使用 |
| `routes[]` | []RouteConfig | 路由规则，按配置顺序匹配(首个匹配胜出) |

##### RouteConfig

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `name` | string | 必填 | 路由名称 |
| `methods` | []string | `[]` | HTTP 方法白名单 (GET/POST/PUT 等) |
| `exact_path` | string | `""` | 精确路径匹配 |
| `path_prefix` | string | `""` | 路径前缀匹配 |
| `path_regex` | string | `""` | 正则路径匹配 |
| `extensions` | []string | `[]` | 文件后缀匹配，例如 `[".css", ".js"]` |
| `cost` | float64 | `1` | 每次请求消耗的 token 数 |
| `capacity` | float64 | `20` | Token Bucket 容量 |
| `refill_rate` | float64 | `3` | 每秒 token 补充速率 |
| `block` | bool | `false` | 是否直接拒绝(True = 不转发，直接返回 block_code) |
| `block_code` | int | `0` | Block 时返回的 HTTP 状态码 |
| `block_body` | string | `""` | Block 时返回的响应体 |

匹配引擎: `methods` + (`exact_path` / `path_prefix` / `path_regex` / `extensions` 的 OR 组合)。  
如果只填 `methods` 没有路径条件，则匹配该 method 的所有请求。  
`extensions` 匹配的模式是 `strings.HasSuffix(path, ext)`。

### 完整生产示例配置

```json
{
  "listen": {
    "host": "0.0.0.0",
    "port": 11451
  },
  "publics": [
    {
      "name": "gitlab-public",
      "base_url": "http://gitlab.example.com:11451"
    }
  ],
  "upstreams": [
    {
      "name": "gitlab-web",
      "base_url": "http://192.168.0.200",
      "timeout": "30s"
    }
  ],
  "bindings": [
    {
      "public": "gitlab-public",
      "upstream": "gitlab-web",
      "path_prefix": "/",
      "host_mode": "upstream"
    }
  ],
  "gate": {
    "max_active": 128,
    "max_waiting": 512,
    "wait": "10s"
  },
  "limiter": {
    "max_buckets": 4096,
    "idle_ttl": "5m",
    "key_by": ["client_ip", "route"]
  },
  "policy": {
    "default": {
      "name": "default",
      "cost": 1,
      "capacity": 300,
      "refill_rate": 50
    },
    "routes": [
      {
        "name": "gitlab-assets",
        "extensions": [".css", ".js", ".map", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".ico", ".woff", ".woff2", ".ttf", ".eot"],
        "cost": 0.2,
        "capacity": 1000,
        "refill_rate": 200
      },
      {
        "name": "gitlab-api",
        "path_prefix": "/api/",
        "cost": 1,
        "capacity": 200,
        "refill_rate": 40
      },
      {
        "name": "gitlab-internal-api",
        "path_prefix": "/-/",
        "cost": 1,
        "capacity": 200,
        "refill_rate": 40
      }
    ]
  },
  "logging": {
    "directory": "logs"
  }
}
```

---

## 2. 生产就绪检查清单

### 监控

| 检查项 | 状态 | 说明 | 证据 |
|--------|------|------|------|
| `/_metrics` 端点 | ✅ | Prometheus text/plain 格式，含 `go_http_forward_*` 计数器和 `go_http_forward_latency_p50/p95/p99_seconds` 延迟分位 | `service.go:164-178`, `metrics.go` |
| 计数器指标 | ✅ | `blocked_total`, `rate_limited_total`, `gate_rejected_total`, `route_miss_total`, `upstream_forwarded_total`, `upstream_errors_total` | `service.go` |
| 上游信息指标 | ✅ | `go_http_upstream_info{name,base_url,timeout}` 每个上游输出一条 | `topology.go:183-198` |
| 结构化日志 | ✅ | `outcome=blocked/rate_limited/gate_rejected/forwarded/upstream_error` 统一格式，含 method/path/client_ip/route/latency | `service.go:78-117` |
| 延迟追踪 | ✅ | `LatencyTracker` 每 1000 笔记录自动计算 p50/p95/p99 | `metrics.go:48-82` |

### 健康检查

| 检查项 | 状态 | 说明 | 证据 |
|--------|------|------|------|
| `/_healthz` | ✅ | 返回 `200 ok`，无阻塞立即响应 | `service.go:147` |
| `/_readyz` | ✅ | 返回 `200 ready`，无阻塞立即响应 | `service.go:149` |
| 本地端点绕过控制 | ✅ | 健康/就绪/指标端点不经过 Gate/Limiter/Classifier | `service.go:78` ServeHTTP 先走 serveLocal |

### 安全

| 检查项 | 状态 | 说明 | 证据 |
|--------|------|------|------|
| 连接池 TLS | ❌ | `http.Transport` 未配置 TLS 客户端证书或自定义 RootCAs。`TLSClientConfig` 为 nil。不支持 HTTPS 上游的 mTLS | `topology.go:126-140` |
| 客户端 IP 信任 | ⚠️ | `X-Forwarded-For` 从 `RemoteAddr` 追加，但未配置信任代理链白名单。如果前面有反向代理(如 nginx)，所有转发的 IP 都会被追加 | `service.go:242-253` |
| Hop-by-hop 头 | ✅ | `Connection`, `Keep-Alive`, `Proxy-Authenticate`, `TE`, `Trailer`, `Transfer-Encoding`, `Upgrade` 已被移除 | `service.go:304-317` |
| Location 重写 | ✅ | 将 Location 头中的 upstream host 重写为 public host，防止内部 URL 泄露 | `service.go:275-286` |
| 请求超时 | ✅ | `ReadHeaderTimeout=10s`, `ReadTimeout=30s`, `WriteTimeout=max(upstream.Timeout)+5s`, `IdleTimeout=60s` | `service.go:65-71` |

### 部署

| 检查项 | 状态 | 说明 | 证据 |
|--------|------|------|------|
| Graceful shutdown | ✅ | `SIGINT/SIGTERM` → `svc.Shutdown(ctx)` → 10s 超时关闭。`Close()` 先关闭 Gate/Limiter/空闲连接再关 Server | `main.go:53-68` |
| 配置热加载 | ❌ | 需要重启进程。配置在 `main()` 中一次性加载，无 `SIGHUP` 或文件 watch 机制 | `main.go:22-28` |
| 无根运行 | ✅ | 不绑定特权端口（默认 8080），无需 root | `config.go:139` |
| 日志轮转 | ⚠️ | 按日期分片 (`logs/gateway/2026-07-06.log`)，但不处理日志文件大小增长或压缩归档 | `logging.go` |
| 单二进制部署 | ✅ | `go build ./cmd/proxy` 输出单一可执行文件 | `cmd/proxy/main.go` |

### 测试

| 检查项 | 状态 | 说明 | 证据 |
|--------|------|------|------|
| 单元测试覆盖 | ✅ 核心包 | `config: 67.3%`, `gate: 92.0%`, `policy: 94.0%`, `ratelimit: 79.0%`, `metrics: 95.3%`, `logging: 81.2%`, `proxy/http: 84.6%` | go test 输出 |
| pipe 包单元测试 | ❌ | `pipe: 0.0%` — 新重构的 pipeline 包无测试 | go test 输出 |
| 集成测试 | ✅ | `proxy/http/service_test.go` 含端到端 forward/redirect/block/rate-limit/timeout/shutdown/gate-LIFO/host-mode 测试 | `service_test.go` |
| Data race 检测 | ✅ | `-race` 全部通过，gate 包有并发不变性测试 (32 goroutines, 50ms 高强度) | `gate_test.go:83-201` |
| 泄漏检测 | ✅ | 所有测试文件注册 `goleak.VerifyTestMain(m)` | 各 `*_test.go` |
| Smoke 脚本 | ✅ | `scripts/local-smoke.sh` 覆盖全流程 | `local-smoke.sh` |
| 压力测试脚本 | ✅ | `scripts/stress-15m.sh` 15分钟高压力测试 | `stress-15m.sh` |

### 性能

| 检查项 | 状态 | 说明 | 证据 |
|--------|------|------|------|
| 连接池 | ✅ | `MaxIdleConns=100`, `IdleConnTimeout=90s`, `ForceAttemptHTTP2=true` | `topology.go:128-136` |
| ReverseProxy 复用 | ✅ | 模板 `httputil.ReverseProxy` 浅拷贝，每请求设置 Director/ModifyResponse/Transport | `forwarder.go:89-96` |
| Buffer Pool | ✅ | 32KB channel-based buffer pool (128 容量)，GC 友好 | `forwarder.go:47-62` |
| 并发安全 | ✅ | 所有共享状态使用 `sync.Mutex`, `sync.Once` 保护；race detector 10x 通过 | 测试结果 |
| 路由解析性能 | ✅ | `topology.resolve()` O(n) 扫描 bindings，按 `MaxIdleConns` 降序排序，无锁读 | `topology.go:142-158` |

### 运维

| 检查项 | 状态 | 说明 | 证据 |
|--------|------|------|------|
| 错误处理 | ✅ | 502 (上游超时/错误), 499 (客户端取消), 409 (请求被淘汰), 503 (队列满/关闭中), 429 (限流) | `service.go:103-117, 206-221` |
| 请求路由失败 | ✅ | 无匹配 binding 时返回 502 "No upstream binding matched request" | `service.go:80-81` |
| 连接关闭安全 | ✅ | `closeIdleConnections()` 在 Shutdown/Close 时清理所有上游连接 | `topology.go:174-180` |
| Limiter 关闭安全 | ✅ | `sync.Once` 确保 cleanup goroutine 不被双重关闭 | `ratelimit.go:116-124` |

---

## 3. 上线前必须做（P0）

| # | 事项 | 说明 | 来源 |
|---|------|------|------|
| 1 | **为 pipe 包编写单元测试** | `internal/proxy/pipe/pipeline.go` 覆盖率为 0%。`Handle()` 方法含 classify/rate-limit 逻辑，需无 HTTP 依赖的独立测试。至少覆盖: block 分支、rate_limit 分支、allow 分支 | `pipe/pipeline.go` |
| 2 | **确认 metrics 前缀与 Prometheus 采集一致** | 当前前缀 `go_http_forward_*`，确保运维 Prometheus 配置中 scrape 的 metrics_path 和 job_name 匹配 | `service.go:337` |
| 3 | **确认 log 输出到标准位置** | 当前 logger 写 stdout + 可选文件。生产环境需确认日志采集 agent (Filebeat/Loki) 的读取路径 | `main.go:71-88` |
| 4 | **验证 gate 参数合理性** | `max_active` 和 `max_waiting` 根据上游处理能力调优。建议起点: `max_active=128`, `max_waiting=512`, `wait=10s` 并观测指标调整 | — |

## 4. 上线前建议做（P1）

| # | 事项 | 说明 | 工时 |
|---|------|------|------|
| 1 | **配置热加载** | 监听 `SIGHUP` 或文件变化，reload config / topology / policy。当前只能重启 | 2-3d |
| 2 | **TLS/mTLS 支持** | `http.Transport` 支持 `TLSClientConfig` (RootCAs/ClientCert)。仅当上游为 HTTPS 时需要 | 1d |
| 3 | **X-Forwarded-For 信任链** | 配置受信代理 IP 列表，只从信任源提取真实客户端 IP | 0.5d |
| 4 | **日志压缩/轮转** | 当前按日期分片但不压缩。建议用 `lumberjack` 或系统 logrotate | 0.5d |
| 5 | **结构化 JSON 日志** | 当前使用 `log.Printf()` 输出文本。建议迁至 `slog` JSON handler 或 zerolog 以便日志系统索引 | 1d |
| 6 | **配置变更验证 CLI** | 提供 `-validate` 模式，只加载并校验配置而不启动服务 | 0.5d |
| 7 | **`/_readyz` 增加上游探活** | 当前 readyz 只返回 status OK，不检查 upstream 是否可达 | 0.5d |
| 8 | **增加限流命中率告警指标** | `rate_limited_total / (upstream_forwarded_total + rate_limited_total)` 超过阈值时告警 | 0.5d |
| 9 | **增加上游延迟 P99 告警** | LatencyTracker 已有 P99，但需要暴露为 Prometheus 告警规则 | 0.5d |
| 10 | **移除旧 `internal/proxy/proxy.go`** | 该文件含旧架构的 `Service`、`topology`、`forward` 等代码，重名包会引起混淆。确认无引用后删掉 | 0.5d |

---

## 5. 预计工期

| 类别 | 事项 | 工时 |
|------|------|------|
| P0 | pipe 包单元测试 | 0.5d |
| P0 | 生产适配 (metrics/log/gate 调优) | 0.5d |
| P1 | 配置热加载 | 2-3d |
| P1 | TLS/mTLS | 1d |
| P1 | X-Forwarded-For 信任链 | 0.5d |
| P1 | 日志压缩/轮转 | 0.5d |
| P1 | JSON 结构化日志 | 1d |
| P1 | 配置验证 CLI | 0.5d |
| P1 | readyz 上游探活 | 0.5d |
| P1 | 告警规则 (限流命中率/延迟) | 0.5d |
| P1 | 清理旧 proxy.go | 0.5d |
| **总计** | | **8.0 - 9.0d** |

---

## 总结

当前 Gateway 反向代理核心功能就绪度高，监控/健康检查/性能/并发安全方面表现良好，**可以上线但需先完成 P0 项**。主要风险点:

1. **`pipe` 包零测试覆盖** — 是当前最大风险，三层处理(block/rate-limit/allow)无单元测试保障
2. **无配置热加载** — 运维灵活性受限，配置变更必须重启进程
3. **无 TLS 支持** — 如果上游或客户端要求 HTTPS/mTLS，当前架构不满足

其余监控、健康检查、Graceful Shutdown、连接池复用、竞态安全等均为 **生产就绪状态**。
