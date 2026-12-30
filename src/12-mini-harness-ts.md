# 第 12 章：Mini-Harness 实战（TypeScript 版五步递增构建）

看大型生产代码时，最容易分散注意力的往往不是核心算法，而是包裹在外围的插件容器、类型体操、磁盘编解码与错误包装。

这一章我们把 Cordis 插件容器与磁盘持久化全部剥掉，在仓库的 `examples/mini-harness/ts/` 目录下，用**零第三方依赖的原生 TypeScript**（直接通过 Node / Bun 运行，无需 `npm install`），沿着 Part I 第 1～5 章的演进顺序，把整套核心循环一层层搭起来，并给每一条架构不变量配上“反向破坏测试”。

> 如果你更熟悉 Go 语言，或想对照两种语言在并发、取消与不可变性上的实现差异，读完本章后可以直接继续阅读 [第 13 章：Mini-Harness 实战（Go 版五步递增构建）](13-mini-harness-go.md)。

---

## 12.1 目录结构与运行方式

TypeScript 版拆成 5 个逐层累积的递增目录，每一步都保留前一步的全部核心不变量，最终在 `step-05-toolstep-inbox` 中用一条端到端测试把五章机制串成一个整体：

```text
examples/mini-harness/ts/
├── package.json
├── step-01-loop/                        # 第 1 章：不可变只追加日志 + Turn/Step 循环
│   ├── harness.ts
│   └── harness.test.ts
├── step-02-surface/                     # 第 2 章：+ Surface 原子 plan/apply + sourceEventSeqs + 节点 0 保护
│   ├── harness.ts
│   └── harness.test.ts
├── step-03-reconstructable-request/     # 第 3 章：+ request/header + 规范对比 + 增量缓存 + deepFreeze
│   ├── harness.ts
│   └── harness.test.ts
├── step-04-tool-recovery/               # 第 4 章：+ 会话审批 + 四类决策 + 并发/排他屏障 + ToolCallRecovery
│   ├── harness.ts
│   └── harness.test.ts
└── step-05-toolstep-inbox/              # 第 5 章：+ ToolStep 引用快照 + 事件折叠 Inbox + 五步 E2E
    ├── harness.ts
    └── harness.test.ts
```

无参数直接执行 `.ts` 测试需要 **Node ≥ 22.18**（默认启用类型擦除）或 **Bun ≥ 1.2**；如果本地是 Node 22.6～22.17，可给 `node` 额外加上 `--experimental-strip-types`。在教程仓库根目录任选以下一种方式即可一次性跑完全部 14 个单测：

```sh
# 任选其一：npm / pnpm / bun / node 均可直接运行，无需 install
(cd examples/mini-harness/ts && npm test)
(cd examples/mini-harness/ts && pnpm test)
(cd examples/mini-harness/ts && bun test)       # Bun 原生测试运行器（或 bun run test 调用 Node）
(cd examples/mini-harness/ts && node --test 'step-*/*.test.ts')
```

接下来，你可以一边按步骤阅读代码拆解，一边单独跑对应目录的单测（例如 `node --test step-01-loop/harness.test.ts` 或 `bun test step-01-loop/harness.test.ts`）。

```mermaid
flowchart LR
    S1["step-01-loop\n不可变只追加 Session\n+ Turn/Step 循环"]
    S2["step-02-surface\n+ Surface 逻辑视图\n+ 原子 plan/apply"]
    S3["step-03-reconstructable-request\n+ request/header\n+ 增量缓存 + 规范对比"]
    S4["step-04-tool-recovery\n+ 会话审批 + 排他屏障\n+ 增量按序 + 悬空恢复"]
    S5["step-05-toolstep-inbox\n+ ToolStep 快照\n+ 折叠 Inbox + E2E"]

    S1 --> S2 --> S3 --> S4 --> S5
```

---

## 12.2 Step 01：不可变只追加日志与最小 Turn / Step 循环

对应目录：`examples/mini-harness/ts/step-01-loop/`

### 这一步要解决什么问题

第 1 章确立了整套架构的起点：**循环里不再维护一份独立可变的内存 `messages` 数组，所有状态变更都作为只追加事件写进 `Session`，发给模型的消息永远通过 `session.deriveMessages()` 从日志现算。**

听起来几十行就能写完，但在 JavaScript / TypeScript 里直接照抄很容易踩两个暗坑：
1. **浅拷贝引用泄漏**：如果 `append()` 直接保存调用方传入的 `data`，或者把日志里的内部事件对象直接返回给调用方，外部随手一句 `ev.data.content = 'mutated'` 就能悄悄篡改已经落盘的“不可变历史”；
2. **模型异常导致轮次不闭合**：`await model(...)` 一旦抛错，如果循环直接往外炸，日志里就会多出一条没有 `turn/end` 的孤立 `turn/start`。

### 核心实现拆解

先看 `Session.append()` 如何把入参、内部存储和返回值彻底隔离开来：

```ts
// examples/mini-harness/ts/step-01-loop/harness.ts
export function deepFreeze<T>(value: T): T {
  if (value !== null && typeof value === 'object' && !Object.isFrozen(value)) {
    Object.freeze(value)
    for (const v of Object.values(value as Record<string, unknown>)) {
      deepFreeze(v)
    }
  }
  return value
}

export class Session {
  private readonly log: SessionEvent[] = []

  append<T extends Record<string, unknown>>(type: EventType, data: T): SessionEvent<T> {
    // 先深拷贝脱离调用方引用，再递归冻结，阻止任何后续原地修改
    const event: SessionEvent<T> = deepFreeze({
      seq: this.log.length,
      type,
      data: structuredClone(data),
    })
    this.log.push(event)
    return event
  }
```

两步动作缺一不可：
- `structuredClone(data)` 切断了调用方手里原对象与日志内部对象的联系——就算调用方下一行改了原对象的嵌套字段，日志里的记录丝毫不受影响；
- `deepFreeze(...)` 让返回的 `event`（以及 `deriveMessages()` 返回的每条 `ChatMessage` 和外层数组）全部进入运行时只读状态，任何下游企图原地改字段都会立刻抛 `TypeError`。

再看 `runTurn()` 的异常边界与工具闭环：

```ts
// examples/mini-harness/ts/step-01-loop/harness.ts
  session.append('user/message', { content: userText })
  session.append('turn/start', {})

  try {
    while (true) {
      const reply = await model(session.deriveMessages())
      const calls = reply.toolCalls ?? []
      session.append('assistant/message', { content: reply.content, toolCalls: calls })

      if (calls.length === 0) {
        session.append('turn/end', { reason: 'completed' })
        return reply.content
      }
      // 顺序执行工具并追加 tool/call 与 tool/result ...
    }
  } catch (err) {
    session.append('turn/end', {
      reason: 'error',
      error: err instanceof Error ? err.message : String(err),
    })
    throw err
  }
```

注意两条小但关键的约定：
- 工具执行失败（未知工具名或 `fn` 抛错）不会中止整个 turn，而是把错误包装成 `isError: true` 的 `tool/result` 喂回模型，让模型自己决定是否修正参数重试；
- 真正的模型层失败（例如网络 503）会落入外层 `catch`，先补齐 `turn/end (reason: 'error')` 再向上抛错，保证每一条 `turn/start` 都有成对收尾。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/ts && node --test step-01-loop/harness.test.ts)
```

`step-01-loop/harness.test.ts` 包含 3 个用例：
1. **完整工具闭环**：Mock 模型第 1 步请求 `read_pkg`，第 2 步收到 `role: 'tool'` 且 `toolCallId === 'call_1'` 的派生消息后输出最终答案，断言完整事件序列 `system/message → user/message → turn/start → assistant/message → tool/call → tool/result → assistant/message → turn/end`；
2. **三向反篡改测试**：分别修改原始入参嵌套属性、修改 `append()` 返回的事件对象（断言抛 `TypeError`）、以及修改 `deriveMessages()` 数组和元素（断言抛 `TypeError`），确认内部日志纹丝不动；
3. **模型错误收口**：让 Mock 模型抛 `upstream 503`，断言异常透出且日志末尾自动落盘 `turn/end (reason: 'error')`。

### 与生产代码的距离

这一步为了聚焦只追加日志与最小循环，模型返回的是整段结果而非流式 chunk，且工具还是同步 `for` 循环串行执行的；此外所有消息一经写入就永远留在模型视角里——当对话变长需要压缩历史时，就必须进入 Step 02。

---

## 12.3 Step 02：Surface 逻辑视图与两段式原子校验

对应目录：`examples/mini-harness/ts/step-02-surface/`

### 这一步要解决什么问题

在 Step 01 里，`deriveMessages()` 直接从头到尾遍历 `this.log`。这带来第 2 章的矛盾：如果为了省上下文直接从 `this.log` 里删掉旧消息，事件溯源的不可变历史就被破坏了；可如果不删，历史只会越滚越大。

Step 02 保留 Step 01 的不可变日志与 `runTurn()`，把**物理日志 `log`** 和**模型逻辑视图 `Surface.nodes`** 正式拆开，并在写入总闸上立起四条硬规则：
1. **消息类事件必须显式声明 `surfaceOp`**（`append` 或 `replace`），非消息事件（如 `turn/start`、`tool/call`、`compaction/summary`）禁止带 `surfaceOp`；
2. **`sourceEventSeqs` 全量校验**：只要提供就不得为空、不得重复、每个序号都必须是严格早于当前 `seq` 的合法整数；做 `replace` 时还必须覆盖被遮蔽区间的每一个节点；
3. **节点 0 系统提示保护**：如果活跃视图的第一个节点是 `system/message`，只允许用另一条 `system/message` **单独替换节点 0**，绝不允许压缩摘要把系统提示一并吞掉；
4. **两段式原子提交（`plan / apply`）**：任何一条规则校验不通过，必须在改动 `this.log` 和 `this.nodes` **之前**抛错退出，绝不留下“日志多了半条、视图没更新”的撕裂现场。

### 核心实现拆解

先看 `Surface.plan()` 如何纯校验而不修改任何内部状态：

```ts
// examples/mini-harness/ts/step-02-surface/harness.ts
  // Phase 1: pure validation against current state; throws before any mutation.
  plan(event: SessionEvent, log: readonly SessionEvent[]): SurfacePlan {
    const isMessage = MESSAGE_TYPES.has(event.type)
    const sourceSet = validateSourceEventSeqs(event.sourceEventSeqs, event.seq)

    if (isMessage && !event.surfaceOp) {
      throw new Error(`message event "${event.type}" requires explicit surfaceOp`)
    }
    if (!isMessage && event.surfaceOp) {
      throw new Error(`non-message event "${event.type}" must not declare surfaceOp`)
    }
    if (!event.surfaceOp) {
      return { nextNodes: this.nodes, bumpGeneration: false }
    }
    if (event.surfaceOp.kind === 'append') {
      return { nextNodes: [...this.nodes, event.seq], bumpGeneration: false }
    }

    const { startSeq, endSeq } = event.surfaceOp
    const startIdx = this.nodes.indexOf(startSeq)
    const endIdx = this.nodes.indexOf(endSeq)
    if (startIdx < 0 || endIdx < 0 || startIdx > endIdx) {
      throw new Error(`invalid replace range [${startSeq}..${endSeq}]`)
    }

    const shadowedSeqs = this.nodes.slice(startIdx, endIdx + 1)
    // Protect system prompt at node 0: only a single-node system/message rewrite may replace it.
    if (startIdx === 0 && log[this.nodes[0]!]?.type === 'system/message') {
      if (event.type !== 'system/message' || shadowedSeqs.length !== 1) {
        throw new Error('node 0 system/message may be rewritten only by a system/message over that node alone')
      }
    }
    if (!sourceSet) {
      throw new Error('replace requires sourceEventSeqs covering every shadowed node')
    }
    for (const shadowed of shadowedSeqs) {
      if (!sourceSet.has(shadowed)) {
        throw new Error(`replace must cite shadowed seq ${shadowed} in sourceEventSeqs`)
      }
    }

    const nextNodes = [...this.nodes]
    nextNodes.splice(startIdx, shadowedSeqs.length, event.seq)
    return { nextNodes, bumpGeneration: true }
  }
```

而在 `Session.append()` 中，Phase 1 和 Phase 2 严格串行衔接：

```ts
// examples/mini-harness/ts/step-02-surface/harness.ts
    const plan = this.surface.plan(event, this.log)
    this.log.push(event)
    this.surface.apply(plan)
    return event
```

注意 `bumpGeneration` 的设计：普通 `append` 不会改变前面已经存在的节点，所以 `contentGeneration` 保持不变；只有发生 `replace` 时 `contentGeneration` 才会递增 `+1`。这个单调递增的版本号，正是下一章增量派生缓存与 `startsSeries` 的地基。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/ts && node --test step-02-surface/harness.test.ts)
```

`step-02-surface/harness.test.ts` 验证两条主线：
1. **正常改写与继续对话**：写入 `0..5` 共 6 条消息与一条不带 `surfaceOp` 的审计事件 `compaction/summary`（seq 6），再用 seq 7 的摘要消息替换 `[1..4]`——断言物理日志依然是完整的 8 条、活跃节点缩为 `[0, 7, 5]`、`contentGeneration` 变为 `1`；随后用单节点 `system/message` 替换节点 0（验证放行），再直接运行 Step 01 的 `runTurn()`，确认后续轮次看到的新系统提示词已是 `SYS-v2`；
2. **原子拒写矩阵**：依次构造 7 种非法写入（缺 `surfaceOp`、非消息事件带 `surfaceOp`、用 `user/message` 或跨节点 `system/message` 吞掉节点 0、空 `sourceEventSeqs: []`、重复 `[1, 1]`、引用未来序号 `[2]`、漏引被遮蔽节点 `[0]`），每次拒写后立即断言 `events().length`、`activeNodes()`、`contentGeneration` 全部毫发无损。

### 与生产代码的距离

生产版 `Surface` 还会额外追踪 `systemNodes` 索引（服务第 7 章的系统提示词重建）并与 `SessionMessageProjection` 配合支持第三方插件自定义消息类型；Step 02 把核心的两段式校验与换代计数完整保留了下来。

---

## 12.4 Step 03：请求纯函数、规范对比与增量派生缓存

对应目录：`examples/mini-harness/ts/step-03-reconstructable-request/`

### 这一步要解决什么问题

有了 `Surface` 之后，Step 02 每次调模型仍会从头遍历 `activeNodes()` 重新投影所有消息，而且日志里没有记录“当时发给模型的 `model`、`maxTokens` 和 `tools` 到底是什么”，进程一重启或中间件随手改了请求对象，日志就再也重建不出当时的真实请求。

Step 03 **完整保留 Step 02 的原子 `Surface.plan/apply`**，向上叠加第 3 章的四条核心不变量：
1. **`request/header` 四种触发原因**：`initial`（首次请求）、`resume`（新实例重启恢复）、`series`（`contentGeneration` 换代开启新消息系列，优先级高于 `change`）、`change`（配置或工具列表真实变化）；四者皆未触发时不重复落盘；
2. **规范化字段对比（`headersEqual`）**：不能简单用 `JSON.stringify(header)` 比对整个对象——JavaScript 对象属性插入顺序不同会导致语义完全相同的 schema 误触发伪 `change`，必须逐字段规范排序后再比；
3. **按 `contentGeneration` 增量缓存 `deriveMessages()`**：只要没有发生 `replace`，每次调用只投影自上次之后新追加的尾部节点；只有 `contentGeneration` 变化时才触发全量重建（用 `deriveRebuilds` 计数器量化观测）；
4. **失败重试与下游不可变隔离**：失败的模型尝试落为非消息事件 `assistant/attempt`（留在日志里审计，绝不进入 `deriveMessages()`）；返回给下游的 `ModelRequest` 全程 `deepFreeze`。

### 核心实现拆解

先看避免伪 `change` 的规范化对比与增量缓存：

```ts
// examples/mini-harness/ts/step-03-reconstructable-request/harness.ts
function canonicalStringify(value: unknown): string {
  if (value === null || typeof value !== 'object') return JSON.stringify(value)
  if (Array.isArray(value)) return `[${value.map(canonicalStringify).join(',')}]`
  const entries = Object.entries(value as Record<string, unknown>).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
  return `{${entries.map(([k, v]) => `${JSON.stringify(k)}:${canonicalStringify(v)}`).join(',')}}`
}

export function headersEqual(a: RequestHeader, b: RequestHeader): boolean {
  if (a.model !== b.model || a.maxTokens !== b.maxTokens) return false
  if (a.tools.length !== b.tools.length) return false
  for (let i = 0; i < a.tools.length; i++) {
    if (a.tools[i]!.name !== b.tools[i]!.name) return false
    if (canonicalStringify(a.tools[i]!.schema) !== canonicalStringify(b.tools[i]!.schema)) return false
  }
  return true
}
```

再看 `Session.deriveMessages()` 的增量游标与 `RequestBuilder.build()` 的状态转移：

```ts
// examples/mini-harness/ts/step-03-reconstructable-request/harness.ts
  deriveMessages(): readonly ChatMessage[] {
    const nodes = this.surface.activeNodes()
    if (this.derivedGen !== this.surface.contentGeneration || this.derivedCount > nodes.length) {
      this.derived = []
      this.derivedGen = this.surface.contentGeneration
      this.derivedCount = 0
      this.deriveRebuilds += 1
    }
    while (this.derivedCount < nodes.length) {
      const ev = this.log[nodes[this.derivedCount]!]!
      this.derived.push(this.project(ev))
      this.derivedCount += 1
    }
    return Object.freeze([...this.derived])
  }
```

```ts
// examples/mini-harness/ts/step-03-reconstructable-request/harness.ts
    const gen = session.surface.contentGeneration
    const hadPriorHeader = session.events().some((e) => e.type === 'request/header')
    const startsSeries =
      this.requestSurfaceGeneration !== undefined && this.requestSurfaceGeneration !== gen

    let reason: HeaderReason | undefined
    if (!this.lastHeader) {
      reason = hadPriorHeader ? 'resume' : 'initial'
    } else if (startsSeries) {
      reason = 'series'
    } else if (!headersEqual(this.lastHeader, header)) {
      reason = 'change'
    }
```

留意 `if / else if` 的判定优先级：
- 进程重启后新创建的 `RequestBuilder` 没有内存态 `this.lastHeader`，但扫描日志发现已有 `request/header`，因此自然判定为 `'resume'`；
- 如果一次压缩（`startsSeries === true`）恰好与 header 参数修改同时发生，`series` 优先落盘并带上 `startsSeries: true`，把“新消息系列起点”和“最新配置快照”一次交代清楚。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/ts && node --test step-03-reconstructable-request/harness.test.ts)
```

两个单测分别验证：
1. **完整请求头生命周期**：`initial` → 下游篡改 `req1.messages` / `req1.header` 抛 `TypeError` → 写入 `assistant/attempt` 且重排 header 与 schema 属性键名（断言不产生伪 `change`、`deriveRebuilds === 0`）→ 真实修改模型与 `maxTokens` 触发 `change` → `Surface.replace` + 同时修改 `maxTokens` 触发 `series` 且 `deriveRebuilds === 1` → 新建 `RequestBuilder` 模拟进程重启触发 `resume`；
2. **继承 Step 02 原子性回归**：对空 `Surface` 发起非法 `replace` 以及尝试吞掉节点 0，断言抛错后物理日志长度、活跃节点和 `contentGeneration` 均未被污染。

### 与生产代码的距离

真实仓库里 `agent.ts` 在工具增删时还会按需追加一条 `developer/message`（仅在包含新增工具时附带 `headerSeq`），并且请求头和消息还会经过 `agent/request` 只读观察事件；但最核心的“日志纯函数 + 增量缓存 + `startsSeries`”在 Step 03 已经 100% 落地。

---

## 12.5 Step 04：会话审批、并发与排他屏障及悬空恢复

对应目录：`examples/mini-harness/ts/step-04-tool-recovery/`

### 这一步要解决什么问题

前面三步把“发给模型的请求”锁牢了，Step 04 在完整保留 Step 03 的前提下，攻克第 4 章最容易出 bug 的执行半场——**工具不是纯函数**：
1. **审批必须绑定到具体 `Session` 且严格关在 turn 边界内**：不能拿 A 会话打开的轮次去替 B 会话审批；哪怕用户中途强行关闭 turn，`endTurn()` 也必须先取消所有等待中的审批、等它们的 `approval/decided` 落盘后，再写 `turn/end`，杜绝 `asked → turn/end → decided` 越界；
2. **四类 `PreToolDecision` 完整闭环 + 取消/异常绝不漏执行**：`preExecute` 返回 `allow` / `deny` / `cancel` / `ask`（未知决策默认 fail-closed 拒绝）；在准备前、准备后、获批后、拿到并发槽位后均复核 `signal.aborted`；用统一异常边界包住 `preExecute` 和 `execute`，哪怕钩子或工具体同步抛错，也必定补齐 `tool/result`，绝不留悬空 `tool/call`；
3. **参数只读隔离**：`call.arguments` 在进入 `preExecute` 之前先 `deepFreeze(structuredClone(...))`，策略钩子无法原地篡改工具实收参数，确保日志记录与工具入参一致；
4. **并发安全组 + 排他屏障 + 增量按模型顺序提交**：校验 `maxParallel` 必须是 `>= 1` 的整数；连续的 `concurrencySafe: true` 工具在上限内并发、遇到 `concurrencySafe: false`（如 `bash`）自动切出排他单调用组；每个工具一跑完立刻调用 `commitReady()` 推进 `committed` 游标按模型顺序写 `tool/result`；
5. **悬空恢复 `recoverDanglingToolCalls()`**：按日志里是否出现过 `tool/call`，精准区分 `TOOL_OUTCOME_UNKNOWN`（带 `sourceEventSeqs: [callSeq]`）与 `TOOL_NOT_STARTED`（无 `sourceEventSeqs`）。

### 核心实现拆解

先看绑定单一 `Session` 的 `ApprovalService` 如何用 `AbortSignal.any` 融合外部取消与轮次结束信号，并让 `endTurn()` 等待所有在途审批落盘：

```ts
// examples/mini-harness/ts/step-04-tool-recovery/harness.ts
  // 结束轮次前先中止并等待所有未决审批写出 approval/decided，再写 turn/end
  async endTurn(reason = 'completed'): Promise<void> {
    if (!this.turnOpen) throw new Error('no open turn to end')
    this.turnAbort?.abort()
    if (this.pending.size > 0) {
      await Promise.allSettled([...this.pending])
    }
    this.turnOpen = false
    this.turnAbort = undefined
    this.session.append('turn/end', { reason })
  }

  request(callId: string, toolName: string, reason: string, signal: AbortSignal): Promise<ApprovalOutcome> {
    if (!this.turnOpen || !this.turnAbort) {
      return Promise.reject(new Error('approval requested outside an active turn'))
    }
    const id = `apr_${this.nextId++}`
    this.session.append('approval/asked', { id, callId, toolName, reason })

    const combined = AbortSignal.any([signal, this.turnAbort.signal])
    const run = (async (): Promise<ApprovalOutcome> => {
      let outcome: ApprovalOutcome = 'unavailable'
      if (combined.aborted) {
        outcome = 'cancelled'
      } else if (this.answerer) {
        outcome = await new Promise<ApprovalOutcome>((resolve) => {
          const onAbort = () => resolve('cancelled')
          combined.addEventListener('abort', onAbort, { once: true })
          Promise.resolve()
            .then(() => this.answerer!({ id, callId, toolName, reason }, combined))
            .then(
              (ans) => {
                combined.removeEventListener('abort', onAbort)
                resolve(combined.aborted ? 'cancelled' : ans)
              },
              () => {
                combined.removeEventListener('abort', onAbort)
                resolve('unavailable')
              },
            )
        })
      }
      this.session.append('approval/decided', { id, callId, outcome })
      return outcome
    })()

    this.pending.add(run)
    run.finally(() => this.pending.delete(run))
    return run
  }
```

再看 `executeBatch` 如何把一批调用切分为“连续并发组 + 排他屏障”，并在每组内按游标 `committed` 增量按序提交：

```ts
// examples/mini-harness/ts/step-04-tool-recovery/harness.ts
  // 连续 concurrencySafe=true 合并为并行组；任意 false 单独成组形成排他屏障
  const groups: Array<{ parallel: boolean; items: ToolCall[] }> = []
  for (const call of calls) {
    const safe = tools[call.name]?.concurrencySafe === true
    const last = groups.at(-1)
    if (safe && last?.parallel) last.items.push(call)
    else groups.push({ parallel: safe, items: [call] })
  }
```

在每个执行组内部，`prepare` 依然按模型顺序串行推进（防止多个审批弹窗同时抢焦点），随后放进容量为 `limit`（并行组为 `maxParallel`，排他组为 `1`）的 `inFlight` 并发池；当组内发生取消或退出前，统一 `await Promise.allSettled([...inFlight])` 确保所有已启动任务都收口落盘。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/ts && node --test step-04-tool-recovery/harness.test.ts)
```

为了杜绝“靠 `setTimeout(5ms)` / `setTimeout(40ms)` 碰运气”造成的脆弱测试，Step 04 单测全部使用确定性的 `deferred()` Promise 闸门控制完成顺序，覆盖 4 个完整用例：
1. **并发上限 + 乱序完成按序提交 + 排他屏障**：3 个并发安全 `read`（`maxParallel: 2`）后跟 1 个排他 `bash`——先确认只启动了 `c1`、`c2`；放行 `c2` 后 `c3` 启动但 `tool/result` 仍为 0（绝不抢跑）；放行 `c1` 后 `c1`、`c2` 立刻按序提交；全部读完后 `bash` 在 `inFlight === 0` 时独占运行，最后逐条核对 `sourceEventSeqs` 指向各自 `tool/call.seq`；
2. **会话绑定审批矩阵**：验证轮外审批被拒、跨 Session 传入 `executeBatch` 被拒、`maxParallel: 0` 抛 `RangeError`、无应答器返回 `unavailable`，以及审批等待中被 `endTurn('interrupted')` 打断时严格产出 `turn/start → approval/asked → approval/decided(cancelled) → turn/end`；
3. **破坏性路径全收口**：验证 `preExecute` 返回 `cancel`、`preExecute` 抛错、`execute` 同步抛错、`preExecute` 试图原地修改参数（抛 `TypeError` 且工具实收原值）、以及 `preExecute` 等待期间触发 `abort` 后仍返回 `allow`——5 种场景下危险工具体均 **0 次执行**，且日志中全部配齐了准确错误码的 `tool/result`；
4. **断尾恢复精确分流**：模拟 `c1` 完成、`c2` 已落 `tool/call` 崩溃、`c3` 未启动，验证 `recoverDanglingToolCalls` 为 `c2` 产出 `TOOL_OUTCOME_UNKNOWN`（带 `sourceEventSeqs: [c2Call.seq]`），为 `c3` 产出 `TOOL_NOT_STARTED`（无 `sourceEventSeqs`）。

### 与生产代码的距离

生产版 `ToolCallRecovery` 是实时挂在 `session/event` 上的增量观察者（重启和分叉时离线重放同一状态机），而这里用函数式扫描演示了完全等价的日志折叠逻辑；两者遵守的错误码与引用不变量一模一样。

---

## 12.6 Step 05：ToolStep 快照、事件折叠 Inbox 与五步端到端串联

对应目录：`examples/mini-harness/ts/step-05-toolstep-inbox/`

### 这一步要解决什么问题

最后一步直接 `import` 复用 Step 04 的完整内核，把第 5 章解决“运行中途动态变化”的两块拼图接上去，形成真正可运行的五步完整 Mini-Harness：
1. **`ToolStep` 单步不可变快照（引用身份校验）**：步初抓拍此刻可见工具的只读映射；运行中途如果卸载了旧工具、或者用同名的新对象实例替换了旧工具，当前步通过 `this.registry.get(name) === entry` 立刻察觉并拒绝调用；而步中新注册的工具压根不在本步快照里，自然推迟到下一步生效；
2. **事件折叠式 `DurableInbox` 完整状态机**：
   - 投递路由：`followup` 进 `next-turn`，`steer` / `inject` 进 `next-step`（但如果当前正在中止中，`steer` 自动改派到 `next-turn`，避免在中止瞬间被丢弃）；
   - **认领顺序与上游 `inbox.ts:201-206` 对齐**：`claim('next-turn')` 必须**先排空全部 `next-step` 消息，再弹最多一条 `next-turn` 消息**；
   - **退回与恢复去重**：如果认领后该步/该轮未成功开启，调用 `returnClaims()` 把消息退回原队列队头；如果进程中断进入 `interrupted`，重启恢复调用 `restoreInterrupted()` 按 `receiptId` 去重放回队头并清空 `interrupted`——重复调用 `restoreInterrupted()` 绝不产生重复投递；
   - **Fork 隔离**：`fork()` 写入 `session/end-seed`，只继承排队中的 `queues`，强制清空父会话未打开的 `pending` 与 `interrupted`。

### 核心实现拆解

先看 `ToolStep` 用极短代码守住“移除/替换立即生效、新增延后到下一步”：

```ts
// examples/mini-harness/ts/step-05-toolstep-inbox/harness.ts
export class ToolStep {
  private readonly entries: ReadonlyMap<string, ToolDefinition>
  private readonly registry: ToolRegistry

  static capture(registry: ToolRegistry): ToolStep {
    return new ToolStep(registry.snapshot(), registry)
  }

  // 必须同时满足：在本步快照里声明过，且此刻仍是注册表里同一个对象引用
  resolve(name: string): ToolDefinition | undefined {
    const entry = this.entries.get(name)
    if (!entry) return undefined
    return this.registry.get(name) === entry ? entry : undefined
  }
}
```

再看 `DurableInbox.claim()` 的双队列优先合并与 `foldInbox` 的 `restored` 去重逻辑：

```ts
// examples/mini-harness/ts/step-05-toolstep-inbox/harness.ts
  // Matches production inbox.ts: claim('next-turn') drains ALL next-step messages first,
  // then pops at most ONE next-turn message.
  claim(kind: InboxQueue): InboxMessage[] {
    const state = this.projection()
    let picked: InboxMessage[]
    if (kind === 'next-step') {
      picked = [...state.queues['next-step']]
    } else {
      picked = [
        ...state.queues['next-step'],
        ...(state.queues['next-turn'].length > 0 ? [state.queues['next-turn'][0]!] : []),
      ]
    }
    if (picked.length > 0) {
      this.log.push({ type: 'agent/inbox/claimed', receiptIds: picked.map((m) => m.receiptId) })
    }
    return picked
  }
```

最后看 `runMiniHarnessTurn()` 如何把 1～5 章全部串成一次真实执行循环：
1. 调用 `inbox.claim('next-turn')` 认领开轮消息（若已中止则 `returnClaims` 退回，否则落 `user/message` 并 `consume`）；
2. 调用 `approval.beginTurn()` 开启轮次；
3. 每步先 `inbox.claim('next-step')` 吸收步中插话 → `ToolStep.capture(registry)` 冻结本步工具快照 → `builder.build(session, header)` 产出不可变请求并落 `request/header` → 调模型 → 调 `executeBatch(..., tools: toolStep.toLiveToolMap())` 执行审批、并发与排他屏障；
4. 轮次结束或抛错统一走 `await approval.endTurn(...)` 收口。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/ts && node --test step-05-toolstep-inbox/harness.test.ts)
```

3 个单测覆盖从单点到全链路：
1. **`ToolStep` 热更新矩阵**：同时测试步中卸载 `search`、用同名新对象 `readV2` 替换 `readV1`、新增 `deploy`，断言本步三者均不可调，下一步 `capture` 后 `readV2` 与 `deploy` 正式上线；
2. **`DurableInbox` 完整状态机**：验证 `inject` + 两条 `followup` 排队时 `claim('next-turn')` 返回 `[inject, follow1]` → `returnClaims` 退回队头 → 重新认领后 `markInterrupted` → `fork()` 仅继承队列余项且清零 `pending`/`interrupted` → 连续两次调用 `restoreInterrupted()` 验证第 2 次为空操作（无重复投递）；
3. **五步端到端串联测试**：在一次真实 `runMiniHarnessTurn` 里同时触发：Inbox 开轮投递 → `read`（并发）+ `shell`（触发审批 + 排他屏障）→ 步中 `steer` 插话与热新增 `summarize` 工具（导致第 2 步 `request/header` 记下 `change`）→ 轮后执行 `Surface.replace` 压缩并验证下一次请求落盘 `reason: 'series'`。

---

## 12.7 动手挑战与思考题

建议顺手在 `examples/mini-harness/ts/` 里改几行代码验证手感：
1. 在 `step-04-tool-recovery/harness.test.ts` 里新增一条“并行组运行中途触发 `AbortController.abort()` 时，已启动的 `c1` 等待完成并落盘、尚未启动的 `c3` 直接记 `TOOL_CANCELLED`”的确定性测试；
2. 思考下面两道题：

<details>
<summary>思考题 1：在 <code>step-04-tool-recovery</code> 中，为什么每个工具完成时就推进 <code>committed</code> 游标把 <code>tool/result</code> 追加到内存日志，而不是等整批全部跑完再一次性追加？这在“协作式取消”和“进程突发崩溃”下分别有什么意义？</summary>

1. **协作式取消下**：批次中途触发 `AbortSignal` 时，调度器会等已经启动的在途工具收口，但实时推进 `committed` 能让订阅 `Session` 事件的 UI、观察者与检查点第一时间拿到早序调用的结果，不必干等慢工具。
2. **进程突发崩溃下（若接入真实磁盘持久化）**：只要 `call_1` 跑完并立刻追加刷盘，随后 `call_2` 运行到一半进程被 `SIGKILL` 杀掉时，日志里已经保全了 `call_1` 的真实结果；重启后 `ToolCallRecovery` 只需为 `call_2` 补 `TOOL_OUTCOME_UNKNOWN`，不会把早已成功的 `call_1` 误判为结果未知。

</details>

<details>
<summary>思考题 2：在 TypeScript 里，为什么 <code>step-03</code> 要手写 <code>canonicalStringify</code> 逐字段比较，而不能直接用 <code>JSON.stringify(a) === JSON.stringify(b)</code>？</summary>

JavaScript 对象的 `JSON.stringify` 会按属性插入顺序输出键名：`{ a: 1, b: 2 }` 与 `{ b: 2, a: 1 }` 语义完全等价，但 `JSON.stringify` 产物不同。如果直接拿它比对 `request/header`，插件或序列化层只要改变了 schema 字段的构造顺序，就会在日志里制造出大量毫无意义的 `reason: 'change'` 冗余记录。按键名排序做规范化序列化，才能把“真正的配置变更”和“属性顺序抖动”区分开。

</details>

---

用 TypeScript 走完一遍核心内核后，下一章我们换一门完全不同风格的静态并发语言——**Go**，看看同一套五步架构不变量在没有 `deepFreeze`、但拥有 `sync.RWMutex`、`context.Context`、`channel`、`select` 和原生 `-race` 竞态检测器的世界里，会长出怎样截然不同的工程表达。
