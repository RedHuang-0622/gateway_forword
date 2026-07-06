# 前置审查报告 — Gateway Forward 反向代理

## 需求摘要

全面审查 `go-http-forward` 反向代理代码库，定位死锁、连接池管理缺陷、测试缺漏，并规划多网络协议适配的架构方案。

---

## 一、死锁分析 🔴

### 1.1 `ratelimit/limiter.go` — 关停序列中的潜在死锁窗口

**位置**：`internal/ratelimit/limiter.go:115-127` (`Close`) + `limiter.go:136-159` (`cleanupLoop`) + `limiter.go:162-171` (`CloseWithoutWait`)

**问题描述**：

`cancel()`（`main.go:59`）与 `service.Shutdown()` → `s.limiter.Close()` 之间存在竞态：

```
时间线：
T1: cancel() → root context 取消
T2: cleanupLoop 进入 case <-ctx.Done() → 调用 CloseWithoutWait() → 尝试 l.mu.Lock()
T3: 某个请求正在 Allow() 中，持有 l.mu，执行 cleanupLocked（遍历最多 4096 个 bucket）
T4: Shutdown() → s.limiter.Close() → 尝试 l.mu.Lock()  ← 与 T2 竞争同一把锁
T5: Allow() 释放 l.mu
T6: CleanupWithoutWait 或 Close 之一获取锁，另一个阻塞
```

虽然 `Allow()` 最终会释放锁（不会形成经典循环等待），但在高负载（4096 个活跃 bucket）场景下，`cleanupLocked` 遍历耗时可能导致秒级阻塞，使 `Close()` 和 `CloseWithoutWait()` 同时争抢 `l.mu`。

**更严重的场景**：如果 `cleanupLoop` 的 timer case 恰好在 `Close()` 获取锁之前已经进入了 `case <-timer.C:` 分支（但尚未获取 `l.mu`），执行顺序变为：

1. `Close()` 获取 `l.mu`，设 `closed=true`，`close(l.stop)`，释放锁
2. `cleanupLoop` timer case 获取 `l.mu`，检查 `!l.closed`（此时为 false），跳过清理
3. `timer.Reset(interval)` 重新激活定时器
4. 下一轮 select：`<-l.stop` 已关闭，返回，`close(l.done)`

这不会死锁，但 **timer 被不必要地重新激活**，延迟了 `cleanupLoop` 的退出。

**严重程度**：中等 — 高负载下 `Shutdown` 可能阻塞数秒。

### 1.2 `gate/gate.go` — `reject()` 与 `expireSupersededLocked()` 的状态竞态 ⚠️

**位置**：`internal/gate/gate.go:144-155` (`reject`) + `gate.go:157-172` (`expireSupersededLocked`)

**问题描述**：

`Enter` 中的 select 选择了 `ctx.Done()` 或 timer 后，调用 `reject(w, state)`。但此时 `Leave` 可能已通过 `expireSupersededLocked` 将 waiter 从列表中移除并设置了 `w.state = Expired`。`reject` 找不到 waiter 时，返回的是 `w.state`（已被设为 `Expired`），而非调用者期望的 `Timeout` 或 `Canceled`。

```go
// reject 的关键路径
func (g *LifoGate) reject(w *waiter, state State) Ticket {
    g.mu.Lock()
    defer g.mu.Unlock()
    for i, candidate := range g.waiters {
        if candidate == w {
            // 找到了 — 返回请求的状态
            ...
        }
    }
    // 没找到 — 返回的是别人设置的状态！
    return Ticket{Sequence: w.sequence, State: w.state}  // ← BUG
}
```

**后果**：调用者期望 `Canceled`，实际收到 `Expired`，行为不一致。

### 1.3 `gate/gate.go` — `Close()` 与 `notify` 的状态丢失

**位置**：`internal/gate/gate.go:129-142`

`Close()` 方法在持锁期间将 `waiters` 复制到局部变量并清空，释放锁后通过 `notify` 发送 `Closed`。但如果某个 waiter 的 timer 恰好在 `Close` 释放锁之后、`notify` 发送之前触发，`reject` 中找不到 waiter（列表已清空），返回 `w.state = Waiting`。调用者认为请求仍在等待中（`Rejected()` 对 `Waiting` 返回 false），不会正确处理。

---

## 二、连接池管理问题 🟡

### 2.1 `proxy/topology.go` — 每个 upstream 独立创建 Transport，无生命周期管理

**位置**：`internal/proxy/topology.go:109-124` (`newUpstreamFactory`) + `proxy.go:346-360` (`newTransport`)

```go
func newTransport(timeout time.Duration) *transportBundle {
    return &transportBundle{
        Transport: &http.Transport{
            MaxIdleConns:          100,
            IdleConnTimeout:       90 * time.Second,
            ...
        },
        Timeout: timeout,
    }
}
```

**问题**：
- 每个 upstream 创建一个独立的 `http.Transport`，每个维护最多 100 个空闲连接
- **没有 `CloseIdleConnections()` 调用** — `Shutdown`/`Close` 时不会清理这些连接
- 多个 upstream 配置时，空闲连接总数 = `N × MaxIdleConns`，可能耗尽文件描述符
- `Transport` 的 `DialContext` 中的 `KeepAlive: 30s` 与 `IdleConnTimeout: 90s` 搭配不合理 — keep-alive 远小于 idle timeout，连接会在 keep-alive 探测失败后才被清理

### 2.2 `proxy/proxy.go` — Buffer Pool 的静默丢弃

**位置**：`internal/proxy/proxy.go:275-287`

```go
func (s *Service) Put(buf []byte) {
    if cap(buf) != 32*1024 {  // ← 容量不匹配直接丢弃
        return
    }
    buf = buf[:32*1024]
    s.pool.Put(&buf)
}
```

**问题**：
- 如果 `httputil.ReverseProxy` 因任何原因传递了不同容量的 buffer，会被静默丢弃
- 丢弃的 buffer 不会被复用，依赖 GC 回收，长期运行可能引起内存抖动
- 应该使用 `sync.Pool` 的 `New` 函数保证一致性，Put 时不应做容量检查（或改为允许任意容量）

### 2.3 `proxy/proxy.go` — 每个请求创建新的 ReverseProxy 实例

**位置**：`internal/proxy/proxy.go:156-181`

```go
func (s *Service) forward(w http.ResponseWriter, r *http.Request) {
    ...
    proxy := &httputil.ReverseProxy{  // ← 每次请求新建
        Director: ...,
        ModifyResponse: ...,
        ErrorHandler: ...,
        BufferPool:   s,
        Transport:    upstream.Transport,
    }
    ...
}
```

**问题**：
- 每次请求创建三个闭包（`Director`、`ModifyResponse`、`ErrorHandler`）
- 闭包捕获的变量在堆上分配
- 高 QPS 下 GC 压力大
- **建议**：预创建 ReverseProxy 实例并按 upstream 缓存

---

## 三、其他代码缺陷 🟠

### 3.1 `main.go` — `defer cancel()` 与显式 `cancel()` 双重调用

**位置**：`cmd/proxy/main.go:37,59`

```go
root, cancel := context.WithCancel(context.Background())
defer cancel()  // ← 函数退出时调用

// ... 
cancel()  // ← 信号触发后显式调用
```

两次调用 `cancel()` 在语义上是合法的（幂等），但会使 cleanupLoop 的 `ctx.Done()` 触发两次 `CloseWithoutWait`（第二次因 `l.closed == true` 被跳过）。建议去掉显式调用，仅依赖 defer。

### 3.2 `config/config.go` — `ApplyFlags` 中 `max-active` 的判断逻辑不一致

**位置**：`internal/config/config.go:193-195`

```go
if fs.Lookup("max-active").Value.String() != "0" || flagProvided(args, "max-active") {
    cfg.Gate.MaxActive = *maxActive
}
```

与其他 flag 的判断方式不一致（其他 flag 使用 `*value != 0`），且调用了未公开的 `flagProvided` 函数。如果用户显式设置 `--max-active 0`，此判断会跳过覆盖（因为字符串是 "0"），但 0 值在 `Validate()` 中会被拒绝。

### 3.3 `gate/gate.go` — `notify` 使用非阻塞发送可能丢弃状态

**位置**：`internal/gate/gate.go:185-190`

```go
func notify(w *waiter, state State) {
    select {
    case w.ready <- state:
    default:  // ← 如果 channel 已满，状态被静默丢弃
    }
}
```

channel 缓冲大小为 1，如果 waiter 已收到一个通知但尚未消费，新的通知会被丢弃。这在 `expireSupersededLocked` + `Close` 双重通知场景下会导致状态丢失。

---

## 四、测试缺漏 📋

| 类别 | 缺失项 | 说明 |
|------|--------|------|
| **并发测试** | Gate 并发 Enter/Leave | 当前 gate 测试只有串行场景，缺少多 goroutine 并发进入/离开的压力测试 |
| **并发测试** | Limiter 竞态 | `TestTokenBucketConcurrent` 只测试了 32 goroutine 同一 key 并发，未测试不同 key 场景、maxBuckets 边界 |
| **并发测试** | Shutdown 期间请求到达 | 未测试 `Shutdown` 调用后、`server.Shutdown` 完成前新请求的处理 |
| **并发测试** | `cancel()` + `Close()` 竞态 | `cleanupLoop` 的 ctx.Done 和 Close 同时触发的压力场景 |
| **集成测试** | 多 upstream 路由 | topology 的多 public/upstream/binding 组合测试仅覆盖基础路径 |
| **集成测试** | WebSocket 升级 | 未测试 WebSocket 升级请求的代理（Hop headers 被删除了 `Upgrade`） |
| **集成测试** | gRPC/HTTP2 代理 | `ForceAttemptHTTP2: true` 但未测试实际 HTTP/2 代理行为 |
| **边界测试** | Gate maxWaiting=0 | 未测试等待队列为 0 的边界情况 |
| **边界测试** | Limiter maxBuckets=1 | 仅基础测试，未测试清理后重新利用 bucket 的竞争 |
| **边界测试** | 超大请求体 | proxy 对大请求体的行为未验证 |
| **模糊测试** | 路由匹配 | 未测试恶意构造的 path/header 对 classifier 的影响 |
| **模糊测试** | 配置解析 | 畸形 JSON 配置的鲁棒性 |
| **性能测试** | 吞吐量基准 | 无 benchmark，无法评估闭包分配和 Transport 池化的影响 |
| **泄漏测试** | Goroutine 泄漏 | `cleanupLoop` 和 waiter goroutine 的生命周期未验证 |
| **泄漏测试** | 连接泄漏 | Transport 的连接关闭未验证 |
| **安全测试** | Host 头注入 | `director` 中 Host 改写无注入防护 |
| **安全测试** | X-Forwarded-For 伪造 | 客户端可发送伪造的 X-Forwarded-For 头，追加而非覆盖 |

---

## 五、网络协议装配方案（架构规划） 🔮

当前架构仅支持 HTTP/HTTPS 七层代理。要适配多种网络协议，需要引入协议抽象层。

### 5.1 当前架构

```
Client → [HTTP Server] → [Gate] → [Limiter] → [Policy/Route] → [ReverseProxy (HTTP)] → Upstream
```

所有组件都耦合在 HTTP 语义上（`http.Request`、`http.ResponseWriter`、`http.Header`）。

### 5.2 目标架构

```
Client → [Protocol Listener] → [Protocol Adapter] → [Gate] → [Limiter] → [Router] → [Protocol Adapter] → Upstream
                                      ↕
                              [Unified Request Context]
```

### 5.3 协议抽象层设计

建议引入以下接口：

```go
// 统一请求上下文，替代 http.Request
type ProxyRequest interface {
    Method() string
    Path() string
    RemoteAddr() string
    Header(key string) string
    Context() context.Context
    WithContext(ctx context.Context) ProxyRequest
}

// 统一响应写入器，替代 http.ResponseWriter
type ProxyResponseWriter interface {
    WriteHeader(status int)
    Write(data []byte) (int, error)
    Header() map[string][]string
}

// 协议适配器接口
type ProtocolAdapter interface {
    // 服务端：监听并接收连接
    Listen(ctx context.Context, addr string, handler ProxyHandler) error
    // 客户端：连接上游
    Dial(ctx context.Context, upstream string) (ProxyConnection, error)
}

// 代理连接
type ProxyConnection interface {
    Forward(req ProxyRequest, writer ProxyResponseWriter) error
    Close() error
}
```

### 5.4 改造范围

| 模块 | 改造内容 |
|------|---------|
| `internal/proxy/` | 新增 `protocol/` 子包，定义 `ProxyRequest`、`ProxyResponseWriter`、`ProtocolAdapter` 接口 |
| `internal/proxy/` | 新增 `protocol/http/` — 当前 HTTP 逻辑的适配实现 |
| `internal/proxy/` | 新增 `protocol/grpc/` — gRPC Handler 代理 |
| `internal/proxy/` | 新增 `protocol/tcp/` — TCP 四层透明代理（SNI 路由） |
| `internal/proxy/` | 新增 `protocol/websocket/` — WebSocket 升级代理 |
| `internal/gate/` | `Gate.Enter()` 需接受 `ProxyRequest` 替代 `context.Context` |
| `internal/ratelimit/` | `Limiter.Allow()` 需接受 `ProxyRequest` 替代 `policy.RequestInfo` |
| `internal/policy/` | `Classifier.Classify()` 接口需适配 |
| `internal/config/` | `BindingConfig` 需增加 `Protocol` 字段 |

### 5.5 实施建议

1. **Phase 1**：定义 `ProxyRequest` / `ProxyResponseWriter` 接口，将现有 HTTP 逻辑包装为 HTTP adapter
2. **Phase 2**：Gateway/Gate/Limiter/Policy 解耦，仅依赖接口
3. **Phase 3**：新增 TCP/SNI 四层代理（最简单，无需协议解析，仅做连接转发）
4. **Phase 4**：新增 gRPC handler 代理（需要 HTTP/2 和 protobuf 感知）
5. **Phase 5**：新增 WebSocket 代理（HTTP Upgrade + 双向流）

---

## 六、影响文件清单

| 文件路径 | 修改类型 | 具体位置 | 修改原因 |
|---------|---------|---------|---------|
| `internal/ratelimit/limiter.go` | 修改 | L115-L127, L136-L159 | 修复 Close/cleanupLoop 关停竞态 |
| `internal/gate/gate.go` | 修改 | L144-L155, L185-L190 | 修复 reject 状态丢失和 notify 静默丢弃 |
| `internal/proxy/proxy.go` | 修改 | L156-L181, L275-L287 | 预创建 ReverseProxy 实例；修复 BufferPool |
| `internal/proxy/topology.go` | 修改 | L109-L124 | 增加 Transport 生命周期管理（CloseIdleConnections） |
| `cmd/proxy/main.go` | 修改 | L37, L59 | 清理双重 cancel() 调用 |
| `internal/config/config.go` | 修改 | L193-L195 | 统一 flag 判断逻辑 |
| `internal/proxy/protocol/` | **新增** | 整个目录 | 协议抽象层接口和 HTTP adapter |
| `internal/proxy/proxy_test.go` | 修改 | 整体 | 新增并发/泄漏/WebSocket 测试 |
| `internal/gate/gate_test.go` | 修改 | 整体 | 新增并发 Enter/Leave/Close 测试 |
| `internal/ratelimit/limiter_test.go` | 修改 | 整体 | 新增 Close 竞态测试 |

## 七、依赖分析

### 上游依赖
- `cmd/proxy/main.go` → `internal/proxy`, `internal/config`, `internal/logging`
- `internal/proxy` → `internal/config`, `internal/gate`, `internal/ratelimit`, `internal/policy`, `internal/metrics`
- `internal/gate` — 无内部依赖
- `internal/ratelimit` → `internal/policy`, `internal/config`
- `internal/policy` → `internal/config`

### 下游影响
- 任何对 `Limiter`、`Gate` 接口的修改会影响 `proxy.Service`
- 协议抽象层的引入将影响所有 proxy 下游模块
- `config` 结构体变更会影响所有 `internal/` 包

## 八、风险预估

| 风险 | 概率 | 严重程度 | 说明 |
|------|------|---------|------|
| Shutdown 阻塞 | 中 | 高 | 高负载 + 大量 bucket 时，cleanupLocked 遍历耗时导致关停超时 |
| 连接泄漏 | 高 | 中 | Transport 从未调用 CloseIdleConnections，长时间运行 fd 耗尽 |
| Gate 状态不一致 | 低 | 中 | reject/Close 的竞态窗口极窄，但后果是请求状态错误 |
| Buffer 内存抖动 | 高 | 低 | Pool Put 静默丢弃导致分配压力，影响 GC 延迟 |
| 协议扩展破坏现有逻辑 | 中 | 高 | 引入协议抽象层可能改动核心链路，需要充足测试覆盖 |

## 九、建议方案

### 立即修复（P0）
1. **修复 Limiter 关停序列**：使用 `sync.Once` 或 atomic flag 替代 `l.closed` + mutex 双重检查
2. **修复 Gate 状态丢失**：`reject` 中找不到 waiter 时不应返回可能被修改的 `w.state`
3. **增加 Transport 清理**：在 `Service.Shutdown/Close` 中遍历所有 upstream Transport 调用 `CloseIdleConnections()`

### 短期改进（P1）
4. **预创建 ReverseProxy**：在 `newUpstreamFactory` 中创建并按 upstream 缓存
5. **改进 BufferPool**：移除容量检查，依赖 `sync.Pool` 自身管理
6. **补充并发测试**：Gate 并发 Enter/Leave、Limiter Close 竞态

### 中长期规划（P2）
7. **协议抽象层**：按 Phase 1-5 逐步实施，HTTP adapter 先行保证不破坏现有功能
8. **TCP/SNI 透明代理**：四层代理优先级最高（实现简单，价值大）

---

> **审查完成日期**：2026-07-06
> **审查范围**：全量代码 + 测试
> **待确认**：请确认上述发现，特别是死锁分析和协议装配方案，确认后将进入 devplan 阶段
