# 解决方案计划 — Gateway Forward

## O0: 历史经验参考

> 🔍 搜索范围: memory/ + docs/*/

**首次探索** — 本项目无历史 dev-goal 记录。本次 L 阶段将为此场景沉淀第一份经验。

---

## O1-O3: 多方案对比

以下按 P0 → P1 → P2 优先级，对每个问题给出 ≥2 种方案并做定性对比。

---

### P0-1: Limiter Close/cleanupLoop 关停竞态

#### 方案 A：`sync.Once` 替代 mutex+flag 双重检查（推荐）

**核心思路**：用 `sync.Once` 保证关闭逻辑只执行一次，消除 `Close()` 和 `CloseWithoutWait()` 之间的竞态。

```go
type TokenBucketLimiter struct {
    mu         sync.Mutex
    closeOnce  sync.Once
    closed     chan struct{}   // 替代 bool + stop chan
    // ...
}
```

变更点：
- `closed bool` + `stop chan` + `done chan` → `closed chan struct{}`
- `Close()` 和 `CloseWithoutWait()` 都通过 `closeOnce.Do(func() { close(l.closed); ... })` 执行
- `cleanupLoop` 的 select 用 `<-l.closed` 替代 `<-l.stop`
- `Allow()` 用 `select { case <-l.closed: return ...; default: }` 替代 `l.closed` bool

#### 方案 B：原子操作 + 单 channel

**核心思路**：用 `atomic.Bool` 标记关闭状态，单一 `done` channel 通知。

```go
type TokenBucketLimiter struct {
    mu     sync.Mutex
    closed atomic.Bool
    done   chan struct{}
    // ...
}
```

**定性对比**：

| 维度 | 方案 A (sync.Once) | 方案 B (atomic) |
|------|-------------------|-----------------|
| 耦合度 | ✅ 低 — Once 是标准库惯用法 | ✅ 低 |
| 内聚性 | ✅ 关闭逻辑集中在 Once.Do 闭包 | ⚠️ 关闭状态和通知分离 |
| 可测试性 | ✅ 容易验证仅执行一次 | ✅ 容易验证 |
| 实现成本 | ✅ 低 — 删除 ~10 行，新增 ~5 行 | ✅ 低 |
| 改动面 | `limiter.go` 约 20 行 | `limiter.go` 约 15 行 |
| 可回滚性 | ✅ 可回滚 | ✅ 可回滚 |
| **推荐** | ✅ — 更符合 Go 惯用法 | |

---

### P0-2: Gate reject/expireSupersededLocked 状态竞态

#### 方案 A：reject 返回原始请求状态（推荐）

**核心思路**：`reject` 的职责是取消一个正在等待的请求。如果 waiter 已被其他地方处理（如 expireSupersededLocked），`reject` 应尊重那个结果而非返回自己的状态。

实际改动：将 `reject` 中 "找不到 waiter 返回 w.state" 改为 "找不到 waiter 返回 w.state，但需确保 w.state 不是初始 Waiting"。

```go
func (g *LifoGate) reject(w *waiter, state State) Ticket {
    g.mu.Lock()
    defer g.mu.Unlock()
    for i, candidate := range g.waiters {
        if candidate == w {
            g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
            w.state = state
            return Ticket{Sequence: w.sequence, State: state}
        }
    }
    // waiter 已被其他路径处理，返回其最终状态
    // 如果仍是 Waiting（Close 场景），统一返回 Closed
    if w.state == Waiting {
        return Ticket{Sequence: w.sequence, State: Closed}
    }
    return Ticket{Sequence: w.sequence, State: w.state}
}
```

#### 方案 B：waiter 引入 atomic 状态

**核心思路**：用 `atomic.Value` 存储 waiter 状态，所有路径通过 CAS 更新，确保只有一个 winner。

```go
type waiter struct {
    sequence int64
    state    atomic.Value  // State
    ready    chan State
}
```

**定性对比**：

| 维度 | 方案 A (状态修正) | 方案 B (atomic) |
|------|-------------------|-----------------|
| 耦合度 | ✅ 低 | ✅ 低 |
| 内聚性 | ✅ waiter 管理逻辑集中在 gate | ⚠️ 状态分散在 mutex + atomic |
| 可测试性 | ✅ 容易构造竞态场景 | ⚠️ 需要更精细的并发测试 |
| 实现成本 | ✅ 低 — 修改 3 行 | ⚠️ 中 — 重构 waiter 结构 |
| 改动面 | `gate.go` 5 行 | `gate.go` 30+ 行 |
| 可回滚性 | ✅ 可回滚 | ✅ 可回滚 |
| **推荐** | ✅ — 最小改动，精准修复 | |

---

### P0-3: Transport 生命周期管理

#### 方案 A：Service 统一管理 Transport 清理（推荐）

**核心思路**：`Service` 持有所有 `transportBundle` 引用，`Shutdown/Close` 时遍历关闭。

```go
type Service struct {
    // ...
    transports []*transportBundle  // 新增
}

func (s *Service) Shutdown(ctx context.Context) error {
    s.gate.Close()
    s.limiter.Close()
    for _, t := range s.transports {
        t.CloseIdleConnections()
    }
    return s.server.Shutdown(ctx)
}
```

#### 方案 B：transportBundle 自注册到全局 registry

**核心思路**：`newTransport` 将 bundle 注册到全局 `TransportRegistry`，Shutdown 时清空。

**定性对比**：

| 维度 | 方案 A (Service 持有) | 方案 B (全局 registry) |
|------|----------------------|----------------------|
| 耦合度 | ✅ Service 拥有 Transport 是合理的 | ❌ 全局状态，隐式依赖 |
| 可测试性 | ✅ 直接访问 Service.transports | ❌ 需要重置全局状态 |
| 实现成本 | ✅ 低 — 新增 1 字段 + 3 行 | ⚠️ 中 — 新类型 |
| **推荐** | ✅ | |

---

### P1-1: BufferPool 修复

#### 方案 A：移除容量检查（推荐）

**核心思路**：`sync.Pool` 本身管理内存，不需要容量检查。任何从 `Get` 返回的 buffer 都可以安全地放回。

```go
func (s *Service) Put(buf []byte) {
    // 直接放回，sync.Pool 会在 GC 时清理不用的对象
    s.pool.Put(&buf)
}
```

#### 方案 B：增加 New 时的容量一致性保证

不推荐 — 过度设计。`sync.Pool` 的 `New` 函数已经保证了从 pool 获取的对象格式一致。

---

### P1-2: ReverseProxy 预创建

#### 方案 A：按 upstream 缓存（推荐）

**核心思路**：在 `upstreamNode` 中存储预创建的 `*httputil.ReverseProxy`。

```go
type upstreamNode struct {
    Name      string
    BaseURL   *url.URL
    Timeout   time.Duration
    Transport *transportBundle
    Proxy     *httputil.ReverseProxy  // 预创建
}
```

在 `newUpstreamFactory` 中创建，`forward` 方法直接使用 `upstream.Proxy`，仅通过 `r.WithContext(ctx)` 注入超时。

---

### P2: 协议装配架构设计

#### 接口定义

```go
// internal/proxy/protocol/protocol.go

// ProxyRequest 统一请求上下文，解耦 HTTP 依赖
type ProxyRequest interface {
    Method() string
    Path() string
    RemoteAddr() string
    GetHeader(key string) string
    Context() context.Context
    WithContext(ctx context.Context) ProxyRequest
}

// ProxyResponseWriter 统一响应写入器
type ProxyResponseWriter interface {
    WriteHeader(status int)
    Write(data []byte) (int, error)
    SetHeader(key, value string)
}

// ProtocolAdapter 协议适配器 — 服务端监听 + 客户端拨号
type ProtocolAdapter interface {
    // Name 返回协议名称（http, grpc, tcp, websocket）
    Name() string
    // Listen 启动服务端监听
    Listen(ctx context.Context, addr string, handler ProxyHandler) error
    // Dial 连接上游
    Dial(ctx context.Context, upstream string) (ProxyConnection, error)
}

// ProxyHandler 协议无关的请求处理函数
type ProxyHandler func(req ProxyRequest, w ProxyResponseWriter)

// ProxyConnection 上游连接抽象
type ProxyConnection interface {
    Forward(req ProxyRequest, writer ProxyResponseWriter) error
    Close() error
}
```

#### HTTP Adapter（当前逻辑迁移目标）

```
internal/proxy/protocol/
├── protocol.go          ← 接口定义
├── http/
│   ├── adapter.go       ← HTTP ProtocolAdapter 实现
│   ├── request.go       ← http.Request → ProxyRequest 适配
│   └── response.go      ← http.ResponseWriter → ProxyResponseWriter 适配
└── tcp/
    └── adapter.go       ← TCP/SNI 透明代理（Phase 3）
```

#### 迁移路径

```
Phase 1 (本次): 定义接口 + HTTP adapter 包装现有逻辑（不改行为）
Phase 2:        Gate/Limiter/Policy 接受 ProxyRequest（接口解耦）
Phase 3:        TCP/SNI 四层代理 adapter
Phase 4:        gRPC handler 代理 adapter
Phase 5:        WebSocket 升级代理 adapter
```

---

## 推荐方案总览

| 优先级 | 子目标 | 选定方案 | 改动文件 | 预估行数 |
|--------|-------|---------|---------|---------|
| P0 | G1 Limiter 关停竞态 | sync.Once | limiter.go | -10/+8 |
| P0 | G2 Gate 状态竞态 | 状态修正 | gate.go | -0/+5 |
| P0 | G3 Gate Close 状态丢失 | 状态修正 | gate.go | -0/+3 |
| P0 | G4 Transport 生命周期 | Service 持有 | proxy.go, topology.go | -0/+12 |
| P1 | G5 BufferPool 修复 | 移除容量检查 | proxy.go | -3/+1 |
| P1 | G6 ReverseProxy 预创建 | upstream 缓存 | proxy.go, topology.go | -20/+15 |
| P1 | G7 并发/竞态/泄漏测试 | 新增测试文件 | *_test.go | +200 |
| P2 | G8 协议装配架构 | 接口 + HTTP adapter | protocol/, http/ | +150 |

**最大风险**：G6 ReverseProxy 预创建可能影响现有 Host rewrite 行为（取决于闭包捕获的变量是否在预创建时固化）。

**缓解措施**：Director 闭包每次从 `r.Context()` 中提取动态参数，而非在创建时固化。

---

## 实施顺序

```
G1 (Limiter) ──┐
G2 (Gate)    ──┼── 并行（独立模块）──┐
G3 (Gate)    ──┘                    │
G4 (Transport) ─────────────────────┤
                                     ├── G5 (BufferPool) ── G6 (ReverseProxy) ── G7 (Tests) ── G8 (Protocol)
G4 依赖 topology.go 的结构变更       │
G5/G6 依赖 proxy.go 的同一函数       │
G7 依赖 G1-G6 全部完成               │
G8 不依赖代码变更（纯新增文件）       │
```
