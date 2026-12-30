# 第 5 章：运行中途改了工具、插了新话，怎么保证这一步不乱套？

到上一章为止，单个 Step 内部从发请求到工具容错都已经闭环。现在我们把视野放到更真实的交互环境里：Agent 不再是“用户说一句、干等它跑完、全程环境不变”的静态脚本，而是**一边跑，插件可能热重载工具；一边跑，用户随时可能发来新指令或中途纠偏**。

这两个看似普通的动态场景，会把最初骨架里留在内存里的两块状态撕开。

---

## 5.1 动态运行时的两类“步前失配”

### 问题 A：模型在提示词里看到的工具，和真正执行时查到的工具对不上

在早期做法里，工具注册表往往允许带动态条件（例如按某种状态决定工具是否可见），每走一步都要异步检查一圈条件；不同子系统（如程序化工具调用）还会各自拷贝一份工具绑定。

一旦支持运行期热更新，麻烦立刻出现：
- 组装 system prompt 和请求 `tools` 列表时，注册表里有 `[read_file, search]`；
- 模型正在思考的这几秒里，某个插件热重载，新增了 `deploy`，同时卸载了 `search`；
- 等模型返回 `tool-call`、进入 `ctx.tools.execute` 时，如果直接去查最新的全局注册表，可能出现荒诞的错位——模型在 prompt 里压根没见过 `deploy`，却因为猜测名字把一个刚加载的工具意外调通了；或者一个刚被替换成新版本的工具，参数结构已经和本步发给模型的 schema 不一致。

### 问题 B：用户排队和中途插话（steer）放在内存数组里，重启就丢，中断还会掉进缝隙

回头看第 1 章最早的实现：待处理的用户消息放在进程内存的队列里（`drainQueued` 等）。放进长任务后，三个漏洞接连暴露：

1. **进程重启，排队消息直接蒸发**：用户在 Agent 忙碌时排了两条后续指令，进程意外重启后，这两条还没来得及被消费的消息彻底没了。
2. **中途插话和普通用户消息分叉成两套体系**：如果给中途纠偏单独造一种 `steering/message` 事件，历史记录、视图渲染、压缩摘要全都得分开处理两种用户消息。
3. **最隐蔽的“认领缝隙”**：假设循环已经把用户消息从队列里取了出来（`claim`），正准备走步前钩子（例如组装提示词或做上下文压缩），还没来得及写入 `step/start`，进程突然中断了。此时消息**已经不在队列里了，但也还没变成正式的 `user/message` 写进日志**——重启之后，用户的这句话凭空消失了。

---

## 5.2 应该怎么设计：先看完整方案全景

这两个问题表面上一个是“工具”，一个是“用户输入”，本质上却是同一件事：**一切决定本步行为的动态输入，都要么在步前冻结成快照，要么沉淀成可重放的事件日志。**

先看全景设计，把两边的边界一次画透：

### 第一半：每步开始前冻结一份不可变的工具快照（`ToolStep`）

在组装 system prompt 之前，向工具注册表抓拍一张“此刻提供给当前 Agent 的工具清单”快照（`ToolStep`）。接下来这一整步里——无论是写进 prompt、发给模型的 `tools` schema，还是随后 `ctx.tools.execute` 查找执行体——全都以这份快照为唯一准绳。

如果步中真的发生了工具热变更，执行期查询采取非常清晰的**不对称规则**：
- **同时检查“当前注册表里还有它”且“本步快照声明过它”**（而且核对的是同一个定义对象引用）；
- 结果自然形成两条直觉上最安全的行为：
  - **工具被移除 → 立即生效**：注册表里查不到了，未启动的调用当场报错（`ToolNotFoundError` / `UNKNOWN_TOOL`），绝不去调一个已经下线的工具；
  - **工具被新增 → 延迟到下一步**：虽然注册表里有了，但本步快照没声明过，不会在本步被偷渡调用，等下一步重新抓拍快照时再正式对模型开放。

### 第二半：统一用户投递入口，用事件折叠出持久化的收件箱（`Inbox`）

不再把待发队列藏在进程内存里，也不再把中途插话单独做成异类事件（统一落盘为标准 `user/message`）。所有外部投递动作被压扁成两个简单的正交维度：
- **目标时机（`target`）**：是等这一轮彻底结束再进下一轮（`'next-turn'`），还是插进当前轮的下一步（`'next-step'`）？
- **是否唤醒（`wakeup`）**：如果 Agent 当前闲着，发这条消息要不要立刻把它叫醒干活？

这样日常用到的三种交互，只是同一入口 `send(message, target, wakeup)` 的三个参数组合：
- `followup(msg)` = `('next-turn', true)` —— 排到下一轮，空闲就开工；
- `steer(msg)` = `('next-step', true)` —— 插进当前轮的下一步纠偏，空闲就开工；
- `inject(msg)` = `('next-step', false)` —— 静默塞进下一步，不主动叫醒空闲的 Agent。

而队列和“认领缝隙”的持久化，全部靠追加一条 `agent/inbox/spliced` 事件并由折叠函数还原出来，内部维护两块状态：
- **`queues`**：`next-turn` 与 `next-step` 两条待发队列；
- **`claim`**：拆成 `pending`（刚认领、还没走到 `step/start`）与 `interrupted`（还没走到 `step/start` 就因中断结束轮次、留待下次重发）两个槽位：

```text
inbox.splice 入队   → queues 增加消息
preStep 调用 claim  → 消息从 queues 移入 claim.pending
  ├─ 正常走到 step/start         → claim.pending 清空（消息已正式进本步）
  ├─ 还没到 step/start 就崩溃中断 → turn/end(interrupted) 把 pending 挪进 claim.interrupted，下次恢复重发
  └─ 从父会话分叉（fork）         → 继承父会话 queues，但清空父会话未打开的 pending/interrupted
```

一条消息从被用户敲下回车到真正发给模型，全程没有任何一步会掉进内存黑洞。

---

## 5.3 落到 DeepSeek Harness 源码里怎么实现

我们分四个短切片，看这两套机制如何精确挂接到主干上。

### 5.3.1 抓拍与组装：`ToolStep.capture` 与 `preStep`

先看 `ToolStep` 本身——非常克制，只是一个把当前 `ToolDefinition` 列表锁进只读 `Map` 的不可变快照（`packages/core/tools/src/step.ts:15-32`）：

```ts
# packages/core/tools/src/step.ts:15-32
   15  export class ToolStep {
   16    private readonly entries: ReadonlyMap<string, ToolDefinition>
   17  
   18    private constructor(readonly agent: Agent, declarations: readonly ToolDefinition[]) {
   19      this.entries = new Map(declarations.map(definition => [definition.name, definition]))
   20    }
   21  
   22    static capture(tools: Pick<ToolRegistry, 'getAll'>, agent: Agent): ToolStep {
   23      return new ToolStep(agent, resolveToolList(tools.getAll(agent)))
   24    }
```

> （上段略去中间 JSDoc 注释，核心实现在 `step.ts:15-20, 30-32`。）

在主循环的 `preStep()` 中，它紧跟在 `inbox.claim` 和模型选择之后被捕获，并直接传给 `systemPrompt.assemble`（`packages/core/agent-loop/src/agent.ts:295-301`）：

```ts
# packages/core/agent-loop/src/agent.ts:295-301
  295      const claimed = this.inbox.claim(target, position.turn)
  296      const selection = this.model.current()
  297      if (selection === undefined) {
  298        throw new Error(`agent "${this.id}" has no provider/model: set AgentOptions.provider and AgentOptions.model or record a model selection`)
  299      }
  300      const toolStep = ToolStep.capture(this.loopCtx.tools, this)
  301      const assembly = await this.loopCtx.systemPrompt.assemble({ ...assembleContextFor(this, signal), modelSelection: selection, toolStep })
```

### 5.3.2 执行期双向校验：`ctx.tools.execute`

到了真正执行工具时，`ctx.tools.execute()` 把这张 `toolStep` 传进流水线的查找回调（`packages/core/tools/src/index.ts:553-572`）：

```ts
# packages/core/tools/src/index.ts:553-572
  553    async execute(input: ToolBatchInput): Promise<ToolBatchResult> {
  554      const root = this.selectRoot(input.agent)
  555      const pipeline = new ToolExecutionPipeline(this.ctx, {
  556        get: (name, scope, toolStep) => {
  557          const entry = this.callRoot(() => root.get(name, scope))
  558          return entry !== undefined && (toolStep?.declares(entry) ?? true) ? entry : undefined
  559        },
  560        reject: (exec) => {
  561          // Only a registered tool the root does not offer directly, such as a program binding, is refused.
  562          if (this.callRoot(() => root.get(exec.name, exec.agent)) !== undefined) return undefined
  563          if (this.getRegistration(exec.name, exec.agent) === undefined) return undefined
  564          // A step's declarations count only while the batch's root still offers them,
  565          // so a root replaced during the step cannot name the refused tool.
  566          const callable = exec.toolStep === undefined
  567            ? this.callRoot(() => root.getAll(exec.agent))
  568            : exec.toolStep.declarations.filter(entry => this.callRoot(() => root.get(entry.name, exec.agent)) === entry)
  569          return new ToolNotFoundError(exec.name, [...new Set(callable.map(entry => entry.name))])
  570        },
  571      })
  572      return executeToolBatch(input, pipeline)
```

看最关键的第 557–558 行：`root.get(name, scope)` 查到当前注册表里的条目后，必须再经过 `toolStep?.declares(entry)` 核对**同一对象引用**。这样既实现了“移除立即失效”，又保证了“新增不会偷渡进当前步”，连构造报错里的可用工具提示列表（第 568 行）也严格取两者的交集。

### 5.3.3 统一投递入口：`send` / `followup` / `steer` / `inject`

看 `packages/core/agent-loop/src/agent.ts:168-187`，所有外部用户输入都从这里落成 `agent/inbox/spliced` 事件：

```ts
# packages/core/agent-loop/src/agent.ts:168-187
  168    send(message: UserMessage, target: InboxTarget, wakeup: boolean): void {
  169      // Waking input cannot join an aborted activity, so it starts the next turn.
  170      // Captured before the insertion so a reentrant cancel from a splice observer cannot reclassify it.
  171      const wakingAfterAbort = wakeup && this.phase.kind !== 'idle' && this.phase.abort.signal.aborted
  172      const resolvedTarget = wakingAfterAbort ? 'next-turn' : target
  173      this.inbox.splice(resolvedTarget, Infinity, 0, [message])
  174      if (wakeup) this.wakeDriver(wakingAfterAbort)
  175    }
  176  
  177    followup(input: UserMessage): void {
  178      this.send(input, 'next-turn', true)
  179    }
  180  
  181    steer(input: UserMessage): void {
  182      this.send(input, 'next-step', true)
  183    }
  184  
  185    inject(input: UserMessage): void {
  186      this.send(input, 'next-step', false)
  187    }
```

留意第 171–172 行这个容易踩坑的边界条件：如果当前正在跑的轮次已经进入取消收尾（`abort.signal.aborted` 为真），此时用户发了一条 `steer`（`wakeup = true`），它绝不能被塞进一个即将死掉的轮次里。因此 `send` 在写入 `splice` 之前就先判定 `wakingAfterAbort`，自动把它改派到 `'next-turn'`，等当前轮次收敛后再开启新一轮。

### 5.3.4 折叠状态机：`inboxProjectionDefinition`

最后看 `packages/core/agent-loop/src/inbox.ts:97-119`，四条 `case` 精准对应前面画过的 claim 生命周期：

```ts
# packages/core/agent-loop/src/inbox.ts:97-119
   97    apply(state: InboxProjectionState, event): InboxProjectionState {
   98      switch (event.type) {
   99        case 'agent/inbox/spliced':
  100          return foldInboxSplice(state, event)
  101        case 'step/start':
  102          if (state.claim.pending.length === 0) return state
  103          return { ...state, claim: { ...state.claim, pending: [] } }
  104        case 'turn/end': {
  105          const { pending, interrupted } = state.claim
  106          if (pending.length === 0 && interrupted.length === 0) return state
  107          return { ...state, claim: { pending: [], interrupted: event.data.reason.kind === 'interrupted' ? pending : [] } }
  108        }
  109        case 'session/end-seed': {
  110          // A fork inherits its parent's queue, never a claim the parent's turn left unopened.
  111          const { pending, interrupted } = state.claim
  112          if (event.data.inherited !== true || (pending.length === 0 && interrupted.length === 0)) return state
  113          return { ...state, claim: { pending: [], interrupted: [] } }
  114        }
  115        default:
  116          // Other Session events leave the inbox unchanged.
  117          return state
  118      }
  119    },
```

配合 `turn()` 异常路径里的 `this.inbox.returnClaims()`（在写 `turn/end` 前把实时报错未打开的认领退回队头），无论发生普通错误、主动取消、进程强杀还是会话分叉，每条待发消息的归属都能从日志里唯一推算出来。

---

## 5.4 代价与最后一道边界

把工具集快照化、把收件箱日志化，换来了严格的单步一致性，代价也一目了然：
- 步中新增的热更新工具不会立刻生效，最长延迟一个完整模型响应时间；
- 每走一步都要在 `preStep` 执行一次 `getAll(agent)` 和 `resolveToolList`；
- 收件箱状态机多了 `pending` 与 `interrupted` 两个槽位，排查“为什么某条消息没发出去”时，需要结合 `turn/end` 的结束原因顺着折叠规则看。

到这里，只要所有工具都来自**本地进程内部**，整套 Agent Runtime 已经非常稳固了。但现代编码 Agent 往往还要通过 **MCP（Model Context Protocol）** 连接外部进程或远程工具服务器——外部世界会断线重连、会随时推送整套工具列表变更、单个服务器还可能暴露几百个工具。

最后一章，我们看看如何把不可靠的外部 MCP 工具源安全地接入这套注册表体系。
