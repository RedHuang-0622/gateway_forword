# 与市面网关的差距分析

对比对象: **Nginx** (最简 HTTP 代理) / **Kong** (API 网关) / **Envoy** (现代代理)

---

## 1. 功能矩阵

| 功能 | 本项目 | Nginx | Kong | Envoy |
|------|--------|-------|------|-------|
| HTTP 反向代理 | ✅ | ✅ | ✅ | ✅ |
| 路径路由 | ✅ 静态 prefix | ✅ 静态 regex | ✅ 动态 | ✅ 动态 |
| 速率限制 | ✅ token bucket | ✅ ngx_http_limit_req | ✅ 插件 | ✅ 插件 |
| 并发控制 | ✅ LIFO gate | ❌ 无 | ❌ 无 | ❌ 无 |
| 健康检查 | ❌ 只有 /_healthz | ✅ 主动+被动 | ✅ 主动+被动 | ✅ 主动+被动 |
| 熔断 | ❌ | ❌ 原生不支持 | ✅ 插件 | ✅ cluster 级别 |
| 服务发现 | ❌ 静态配置 | ❌ 静态 + DNS | ✅ 多种后端 | ✅ xDS 协议 |
| 动态配置 | ❌ 需重启 | ❌ reload | ✅ Admin API | ✅ xDS |
| TLS termination | ❌ | ✅ | ✅ | ✅ |
| mTLS | ❌ | ✅ | ✅ | ✅ |
| WebSocket | ❌ | ✅ | ✅ | ✅ |
| gRPC | ❌ | ❌ 不支持 | ✅ 双向流 | ✅ 原生 |
| HTTP/2 | ✅ (转发) | ✅ | ✅ | ✅ |
| HTTP/3 | ❌ | ❌ | ❌ | ✅ |
| 可观测性 | ✅ Prometheus | ✅ status zone | ✅ Prometheus+Zipkin | ✅ OTel 全链路 |
| 结构化日志 | ❌ text 格式 | ❌ text 格式 | ✅ JSON | ✅ JSON |
| 管理 API | ❌ | ❌ | ✅ CRUD | ✅ xDS |
| 插件生态 | ❌ | ❌ 有限 | ✅ 100+ 插件 | ✅ WASM/Filter |
| 配置校验 | ✅ validate() | ✅ -t | ✅ declarative | ✅ xDS 验证 |
| 多协议 | HTTP only | HTTP + Mail + TCP | HTTP + TCP + gRPC + WS | HTTP + TCP + UDP + gRPC + ... |

---

## 2. 核心差距

### 差距一：动态配置（这个最致命）

Nginx 要 reload、你要重启、**Kong 和 Envoy 零停机**改路由和限流规则。

```
你的项目:  改路由 → vi config.json → kill -SIGTERM → 进程重启 → 丢 200ms 请求
Kong:       curl -X POST localhost:8001/routes → 立刻生效
Envoy:      xDS 控制面推送 → 立刻生效
```

这不是功能问题——**高可用场景下，重启就是事故。** 你的 `../gateway_forword` 跑在一个 GitLab 前面，重启意味着 GitLab 在那 200ms 内不可访问。如果是生产环境，10 次部署 = 2 秒停机。

### 差距二：健康检查 + 熔断

```
你的项目: /_healthz 返回 "ok\n"，不检查 upstream 死活
           /_readyz 返回 "ready\n"，也不检查
           上游挂了 → 请求硬怼 → 502 → 客户端重试
Kong:      主动健康检查：每 5s GET /health，连续失败 3 次标记 unhealthy，不再转发
           被动健康检查：连续 5 次 503，自动摘除
Envoy:     主动 + 被动 + 异常值检测（5 秒延迟飘高自动降级）
```

你的代理没有**自我保护**。上游挂了一个节点，请求还是分给它，直到超时才 502。高并发下这叫**连接雪崩**——上游响应变慢 → 请求堆积 → goroutine 泄漏 → 整个代理 OOM。

### 差距三：可观测性深度

```
你的项目:
  go_http_forward_blocked_total 1
  go_http_forward_latency_p99_seconds 0.042     ← 每 1000 笔算一次

Envoy:
  envoy_cluster_upstream_rq_total{envoy_cluster_name="...",response_code_class="5xx"} 42
  envoy_cluster_upstream_rq_time_bucket{le="0.005"} 1024     ← 直方图，精确 P99
  envoy_cluster_upstream_rq_retry 3
  envoy_cluster_upstream_cx_active 12
  envoy_cluster_upstream_rq_pending_total 7      ← 连接池等待队列
  tcp_downstream_connections_total 128
```

你的 latency 是**每 1000 笔算一次采样直方图**，Envoy 是**精确的 histogram bucket**。你的 counts 是**单调递增计数器**，Envoy 有**活跃连接数、待定请求数、重试次数**。出问题的时候，Envoy 的指标能直接告诉你"连接池满了"还是"上游响应慢了"，你的指标只能告诉你"有错误，但不知道在哪"。

### 差距四：多协议 + 可扩展性

```
你的项目: HTTP only
Kong:     HTTP + TCP + gRPC + WebSocket + Serverless
Envoy:    HTTP/1.1 + HTTP/2 + HTTP/3 + gRPC + TCP + UDP + MongoDB + MySQL + ...
```

你的 pipeline 接口可以接 gRPC，但**接入面（listener）接不进去**——因为这需要 `http.Server` 之外的东西。Envoy 是 listener → filter chain → cluster，任何协议都是一个 filter。你的架构是 listener → pipeline → forwarder，listener 只有一个（HTTP）。

### 差距五：API 管理（如果你把它当 API 网关卖）

Kong 能做但你不能做的事：
- 开发者 portal 自动生成 API 文档
- API key 自动签发 + 轮转
- OAuth2/OIDC 集成
- 请求/响应转换（JSON ↔ XML）
- 流量镜像
- 蓝绿部署
- 自定义插件（Lua/Python/WASM）

你只有一个 route + rate limit。这不是"差一点"，这是**差一个产品线**。

---

## 3. 你的位置

```
                      Kong/APISIX
                     /
Nginx ──────────────
                    \  Envoy
                     \
                      你的项目────→ 纯 HTTP 透传 + 限流
```

Nginx + Kong + Envoy 覆盖的是"通用代理 + API 管理 + 服务网格"的全频谱。你的项目覆盖的是一个**很窄的片段**——HTTP 透传 + 简单限流。

但话说回来：

| 维度 | 结论 |
|------|------|
| 该不该跟这些比？ | 不该。你的项目才几个人写、写了多久？ |
| 它有什么这些没有？ | **LIFO gate 主动淘汰**和**轻量级**（单二进制，无外部依赖） |
| 能不能上生产？ | 能，只要前面有 nginx 扛 TLS + 后面业务能接受重启级运维 |
| 跟 Kong 比最缺什么？ | **动态配置 + 主动健康检查**（加起来 3-4 天开发量） |

**最值得补的两个能力：**

1. **主动健康检查（2 天）** — 上游挂了自动摘掉，恢复后自动加回。这是"能跑"和"不会出事"的分界线。
2. **SIGHUP 配置重载（1 天）** — `kill -HUP` 重读配置，不要重启。这是"能跑"和"能运维"的分界线。

这两个加起来 3 天，补上之后你的项目在同量级产品里不算掉队。
