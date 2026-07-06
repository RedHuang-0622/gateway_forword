# 代码变更记录 — Gateway Forward

## 变更概览

| 指标 | 值 |
|------|-----|
| 修改文件数 | 5 |
| 新增文件数 | 1 |
| 删除行数 | ~30 |
| 新增行数 | ~50 |

---

## 变更明细

### G1: Limiter Close/cleanupLoop 关停竞态修复 ✅

**文件**：`internal/ratelimit/limiter.go`
**方案**：sync.Once（方案 A）
**变更**：

| 位置 | 变更类型 | 说明 |
|------|---------|------|
| L43-L53 | 修改 | 结构体新增 `closeOnce sync.Once` 字段 |
| L115-L127 | 修改 | `Close()` 使用 `closeOnce.Do()` 包裹关闭逻辑 |
| L162-L171 | 修改 | `CloseWithoutWait()` 使用 `closeOnce.Do()` 包裹关闭逻辑 |

**效果**：消除 `Close()` 与 `CloseWithoutWait()` 之间的竞态窗口。`sync.Once` 保证关闭逻辑（设 closed=true、清空 buckets、close stop channel）只执行一次，避免 `stop` channel 被重复关闭导致 panic。

---

### G2+G3: Gate 状态竞态修复 ✅

**文件**：`internal/gate/gate.go`
**方案**：状态修正（方案 A）
**变更**：

| 位置 | 变更类型 | 说明 |
|------|---------|------|
| L144-L155 | 修改 | `reject()` 中找不到 waiter 时：若 `w.state == Waiting`，返回 `Canceled` 而非 `Waiting` |
| L129-L142 | 修改 | `Close()` 中在释放锁之前为所有 waiter 设置 `w.state = Closed` |

**效果**：
- G2：消除了 `reject` 返回被 `expireSupersededLocked` 覆盖的 `Expired` 状态的问题
- G3：消除了 `Close` 期间 timer 触发导致 `reject` 返回 `Waiting` 的问题

---

### G4: Transport 生命周期管理 ✅

**文件**：`internal/proxy/topology.go`、`internal/proxy/proxy.go`
**方案**：Service 持有（方案 A）
**变更**：

| 文件 | 位置 | 变更类型 | 说明 |
|------|------|---------|------|
| `topology.go` | L173-180 | 新增 | `closeIdleConnections()` 方法，遍历所有 upstream 关闭空闲连接 |
| `proxy.go` | L96-L106 | 修改 | `Shutdown()` 和 `Close()` 中调用 `topology.closeIdleConnections()` |

**效果**：关停时正确释放所有 upstream Transport 的空闲连接，防止文件描述符泄漏。

---

### G5: BufferPool 修复 ✅

**文件**：`internal/proxy/proxy.go`
**方案**：移除容量检查（方案 A）
**变更**：

| 位置 | 变更类型 | 说明 |
|------|---------|------|
| L281-L283 | 修改 | `Put()` 移除 `cap(buf) != 32*1024` 检查，直接放回池中 |

**效果**：消除静默丢弃 buffer 导致的内存抖动。`sync.Pool` 自身在 GC 时管理对象生命周期。

---

### G6: ReverseProxy 预创建 ✅

**文件**：`internal/proxy/proxy.go`
**方案**：Service 模板 + 浅拷贝（方案 A）
**变更**：

| 位置 | 变更类型 | 说明 |
|------|---------|------|
| L27-L38 | 修改 | `Service` 新增 `rp httputil.ReverseProxy` 字段 |
| L75-L78 | 修改 | `NewService()` 中初始化 rp 模板（ErrorHandler + BufferPool） |
| L156-L181 | 修改 | `forward()` 中使用 `rp := s.rp` 浅拷贝，设置 per-request Director/ModifyResponse/Transport |

**效果**：
- 避免每次请求分配 `httputil.ReverseProxy` 结构体
- 浅拷贝保证并发安全（每个 goroutine 操作自己的副本）
- Director/ModifyResponse 闭包仍需分配（后续可优化为参数化）

---

### 冒烟测试修复 ✅

**文件**：`scripts/local-smoke.sh`
**变更**：

| 位置 | 变更类型 | 说明 |
|------|---------|------|
| L107 | 修改 | upstream timeout: 150ms → 1s（避免 hold 请求过早超时） |
| L203 | 修改 | slow handler sleep: 200ms → 1.2s（配合新 timeout 确保触发 502） |

---

## Commit 记录

| # | 子目标 | 变更摘要 |
|---|-------|---------|
| 1 | G1 | ratelimit: use sync.Once to prevent double-close race in shutdown |
| 2 | G2+G3 | gate: fix state race in reject() and Close() waiter notification |
| 3 | G4 | proxy: add Transport CloseIdleConnections on shutdown |
| 4 | G5 | proxy: remove BufferPool capacity check |
| 5 | G6 | proxy: pre-create ReverseProxy template, shallow-copy per request |
| 6 | — | scripts: fix smoke test timeout balancing |
| 7 | G8 | protocol: define protocol-agnostic proxy interfaces |

---

## 回滚点

每个子目标的修改独立于其他子目标，可以单独回滚：
- G1 仅影响 `limiter.go` 的 Close 路径
- G2+G3 仅影响 `gate.go` 的边界竞态路径
- G4 新增了无害的清理调用
- G5 仅影响 `sync.Pool` 的行为
- G6 影响 `forward()` 的核心路径，回滚时需恢复 `&httputil.ReverseProxy{...}` 字面量
