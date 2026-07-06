# 使用场景评估 — Gateway Forward 反向代理

评估日期: 2026-07-06

## 场景一：GitLab/CICD 反向代理

**配置参考**：`examples/gitlab-like.json`

**目标**：在 GitLab 前面挡一层，限流防刷、阻断 WebSocket 端点、缓存静态资源配额。

### 匹配度

| 需求 | 是否满足 | 说明 |
|------|---------|------|
| 按 path 路由到不同 upstream | ✅ | bindings + path_prefix 最长前缀匹配 |
| 阻断特定端点 (/-/cable) | ✅ | block 路由直接砍掉 |
| 对 /api/ 严格限流 | ✅ | policy routes 设定 capacity/refill 比例 |
| 静态资源低优先级限流 | ✅ | extensions 匹配 + 低 cost |
| Location 重写 | ✅ | 从 upstream host 重写为 public host |
| Host 透传 | ✅ | host_mode: incoming/upstream/public 三种模式 |
| WebSocket 支持 | ❌ | removeHopHeaders 删了 Upgrade，不会转发 WS 握手 |
| 大文件上传 | ⚠️ | 默认 30s ReadTimeout 对大文件不够 |

**结论**：✅ **核心功能全满足**，除了 WebSocket。GitLab 的 `/-/cable` 是 WS 端点——当前用 block 直接返回 204 砍掉了。如果要真正代理 WS，需要加 Upgrade header 白名单。

---

## 场景二：API 速率限制网关

**目标**：对外暴露 API，按客户端 IP + 路径限流。

### 匹配度

| 需求 | 是否满足 | 说明 |
|------|---------|------|
| 按 client_ip 限流 | ✅ | key_by: ["client_ip", "route"] |
| 不同 API 不同配额 | ✅ | policy.routes 支持不同 capacity/refill |
| 突发流量处理 | ✅ | token bucket 天然支持 burst（bucket 满时一次放多个请求） |
| 返回 Retry-After | ✅ | 429 时设 Retry-After: 1 |
| Gate 保护上游 | ✅ | max_active 控制并发连接数 |
| 拒掉慢客户端 | ✅ | gate wait timeout 超时返回 503 |
| 请求排队 FIFO? | ❌ | Gate 是 LIFO（后进先出），新请求挤掉旧请求 |

**LIFO 的争议**：LIFO gate 在 "新请求比旧请求更有价值" 的场景（如实时查询）是合适的。但在 API 限流场景，客户端通常期望 FIFO——先来先服务。LIFO 导致旧请求被 expired (409) 会让客户端重试，放大流量。

**结论**：✅ **功能满足**，但 LIFO 策略可能导致非预期行为。如果上游能处理并发，建议 `max_active` 设大、`max_waiting` 设小（甚至 0），尽量减少排队。

---

## 场景三：微服务内部网关

**目标**：多个内部服务（order、user、payment）统一入口，按 path 前缀分发。

### 匹配度

| 需求 | 是否满足 | 说明 |
|------|---------|------|
| 多 upstream 路由 | ✅ | multi-upstream + bindings |
| 每服务独立超时 | ✅ | upstreams[].timeout 各服务独立 |
| Host 透传 | ✅ | host_mode: "incoming" 保持原始 Host |
| gRPC 代理 | ⚠️ | ForceAttemptHTTP2=true 支持 HTTP/2，但 ModifyResponse 不会正确处理 gRPC trailers |
| 服务发现 | ❌ | upstream URL 静态配置，不支持 consul/etcd 动态发现 |
| 灰度发布 | ❌ | 不支持权重路由、header-based 路由 |
| 熔断 | ❌ | 上游失败不降级，直接 502 |

**结论**：🟡 **能用但不适合**。简单的 path-based 分发可以，但缺服务发现、权重路由、熔断。微服务网关建议用 Kong/APISIX 或 go-kit 自己搭。

---

## 场景四：公网 API 产品化部署

**目标**：对外提供 SaaS API，需要商业化级别的速率限制和可观测性。

### 匹配度

| 需求 | 是否满足 | 说明 |
|------|---------|------|
| 按 API key 限流 | ✅ | key_by: ["header:X-Api-Key", "route"] |
| 每个客户独立配额 | ✅ | key_by 组合维度决定桶颗粒度 |
| P50/P95/P99 延迟 | ✅ | LatencyTracker 每 1000 笔自动算 |
| Prometheus 集成 | ✅ | /_metrics Prometheus 格式 |
| 结构化日志 | ⚠️ | log.Printf 文本格式，不是 JSON |
| 配置热加载 | ❌ | 改限流规则必须重启 |
| TLS termination | ❌ | 假设前面有 nginx/ALB 做 TLS |
| 速率限制告警 | ❌ | 有指标但没集成告警规则 |
| 开发者 Portal | ❌ | 这不是个 API 管理平台，只是个代理 |

**结论**：🟡 **可以作为底层组件**。如果前面有 nginx 做 TLS + 域名路由，后面挂这个网关做速率限制和路由转发，搭配 Prometheus + Grafana 做监控，能跑。但要直接对外暴露还差一截。

---

## 场景五：高并发透传代理

**目标**：纯粹的请求透传，零改造，最高吞吐。

### 匹配度

| 需求 | 是否满足 | 说明 |
|------|---------|------|
| 零改造透传 | ✅ | 默认配置直接转发 |
| 高吞吐 | ✅ | ReverseProxy 复用 + chan buffer pool + 100 idle conns |
| 低延迟 | ✅ | O(n) 路由匹配，无反射无锁竞争 |
| 连接池效率 | ⚠️ | 每个 upstream 独立 Transport（100 idle），N 个 upstream 则有 N×100 空闲连接 |
| 压力测试 | ✅ | 15 分钟零错误（已测） |

**结论**：✅ **最适合的场景**。这个代理在"纯转发 + 简单限流"的场景下表现最好，复杂路由和协议转换不是它的设计目标。

---

## 综合评分矩阵

| 场景 | 匹配度 | 主要差距 | 推荐？ |
|------|--------|---------|-------|
| GitLab/CICD 前置代理 | 🟢 85% | WS 代理、上传超时 | ✅ 推荐 |
| API 速率限制网关 | 🟢 80% | LIFO vs FIFO、Retry-After 精度 | ✅ 推荐 |
| 微服务内部网关 | 🟡 60% | 服务发现、灰度、熔断 | ⚠️ 有条件 |
| 公网 API SaaS | 🟡 65% | JSON 日志、热加载、TLS | ⚠️ 有条件 |
| 高并发透传代理 | 🟢 90% | 连接池共享 | ✅ 推荐 |

---

## 核心发现

### 设计假设

这个代理的隐含假设是：
1. **前面有 nginx/ALB** 做 TLS termination 和域名路由
2. **upstream 是 HTTP 服务**（不是 gRPC，不是 TCP）
3. **配置相对静态**（不需要频繁修改）
4. **限流策略按 path + client_ip** 就够了

### 最不适合的

- **WebSocket/WSS 代理** — Hop headers 删了 Upgrade
- **gRPC 代理** — ModifyResponse 不理解 trailers
- **需要服务发现的场景** — 静态配置
- **需要 FIFO 排队的场景** — LIFO gate
- **配置频繁变化的场景** — 没有热加载

### 一句话总结

> **它是 GitLab 前置代理这个原始需求上长出来的通用化产物，最适合"HTTP 透传 + 按路径限流"的场景。想拿来做微服务网关或 API 管理平台，缺的东西还不少。**
