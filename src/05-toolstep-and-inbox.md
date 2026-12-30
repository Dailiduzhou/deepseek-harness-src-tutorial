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

```mermaid
flowchart TD
    S["agent.send → inbox.splice\n写入 agent/inbox/spliced"] --> Q["进入 queues\n(next-turn / next-step)"]
    Q --> C["preStep 调用 inbox.claim()\n消息从 queues 移入 claim.pending"]
    C -- "正常走到 step/start" --> OK["清空 claim.pending\n消息已正式进入本步"]
    C -- "step/start 前崩溃中断" --> INT["turn/end (reason = interrupted)\npending 转入 claim.interrupted，恢复后重发"]
    C -- "从父会话分叉 (fork)" --> FK["session/end-seed (inherited = true)\n继承 queues，但清空未打开的 pending / interrupted"]
```

一条消息从被用户敲下回车到真正发给模型，全程没有任何一步会掉进内存黑洞。

---

## 5.3 落到 DeepSeek Harness 源码里怎么实现

同样地，我们用一个具体的动态现场把“收件箱”和“工具快照”两条线串成一次连贯的单步旅程：

> Agent 正在执行本轮第 1 步。就在第 2 步即将开始前：
> 1. 用户发来一条纠偏指令 `steer("别改测试文件，只修实现")`；
> 2. 第 2 步准备阶段里，注册表此刻提供 `[read_file, search]` 两个工具；
> 3. 模型正在思考这几秒，插件突然热更新：卸载了 `search`，新增了 `deploy`。

下面按真实发生的时间顺序，从用户按下回车一路跟拍到工具执行。

---

### 5.3.1 外部输入入队：`send` 如何统一三种投递并防住“取消竞态”

用户发出 `steer(...)` 时，入口落到 `packages/core/agent-loop/src/agent.ts:168-187`。所有外部投递方法都不直接操作内存数组，而是统一收敛到 `send()`，把队列修改写成一条 `agent/inbox/spliced` 事件：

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

除了把 `followup` / `steer` / `inject` 压成 `target × wakeup` 两个参数之外，第 171–172 行藏着一个非常真实的边界保护：
- 如果用户发 `steer` 的那一毫秒，当前这一轮其实刚刚被取消、正在中止收尾（`this.phase.abort.signal.aborted === true`），这条需要唤醒 Agent 的新指令绝不能塞进一个已经死掉的轮次里；
- 因此 `send()` 在执行 `inbox.splice` **之前**就先把 `wakingAfterAbort` 捕获下来，把它的落点自动改派为 `'next-turn'`——先捕获再插入，还能防止 `splice` 的同步观察者重入 `cancel()` 把这次分类改乱。

---

### 5.3.2 渡过“认领缝隙”：`inboxProjectionDefinition` 如何折叠队列与 `claim`

消息写成 `agent/inbox/spliced` 后，收件箱的真实状态完全由投影折叠器 `inboxProjectionDefinition` 从日志算出来（`packages/core/agent-loop/src/inbox.ts:101-123`）：

```ts
# packages/core/agent-loop/src/inbox.ts:101-123
  101    apply(state: InboxProjectionState, event): InboxProjectionState {
  102      switch (event.type) {
  103        case 'agent/inbox/spliced':
  104          return foldInboxSplice(state, event)
  105        case 'step/start':
  106          if (state.claim.pending.length === 0) return state
  107          return { ...state, claim: { ...state.claim, pending: [] } }
  108        case 'turn/end': {
  109          const { pending, interrupted } = state.claim
  110          if (pending.length === 0 && interrupted.length === 0) return state
  111          return { ...state, claim: { pending: [], interrupted: event.data.reason.kind === 'interrupted' ? pending : [] } }
  112        }
  113        case 'session/end-seed': {
  114          // A fork inherits its parent's queue, never a claim the parent's turn left unopened.
  115          const { pending, interrupted } = state.claim
  116          if (event.data.inherited !== true || (pending.length === 0 && interrupted.length === 0)) return state
  117          return { ...state, claim: { pending: [], interrupted: [] } }
  118        }
  119        default:
  120          // Other Session events leave the inbox unchanged.
  121          return state
  122      }
  123    },
```

顺着这四条 `case` 跟踪用户那条 `steer` 消息的完整命运：
1. **入队与认领（第 103–104 行）**：`send()` 落盘 splice 事件，把消息放进 `queues['next-step']`；随后进入第 2 步准备阶段时，`inbox.claim()` 再落一条 splice 事件，把消息从队列移进 `claim.pending`。
2. **正常跨过边界（第 105–107 行）**：一旦主循环顺利写出 `step/start`，说明这批消息已经正式进入第 2 步，第 107 行立刻把 `claim.pending` 清零。
3. **半路中断不丢消息（第 108–112 行）**：假如在 `claim()` 之后、`step/start` 之前突然翻车了——如果是实时报错，`turn()` 的异常路径会先调用 `this.inbox.returnClaims()` 把未打开的认领退回 `next-turn` 队头；如果是进程强杀、重启恢复写入 `turn/end` 且 `reason.kind === 'interrupted'`，第 111 行会把 `pending` 转存进 `claim.interrupted`，留给下一次恢复重发；若是其他正常/主动结束原因，则两个槽位一并清空。
4. **分叉隔离（第 113–118 行）**：从父会话分叉（`session/end-seed` 且 `inherited === true`）时，子会话可以继承父会话排队中的 `queues`，但绝不继承父会话未打开的 `pending` 或 `interrupted`，避免新分支凭空重发父分支中途认领的消息。

---

### 5.3.3 汇合点 `preStep`：认领完消息，紧接着冻结本步的 `ToolStep` 快照

现在第 1 步结束，主循环进入第 2 步的 `preStep()`（`packages/core/agent-loop/src/agent.ts:295-301`）——用户输入线和工具快照线正好在这里交汇：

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

看这 7 行的严格先后顺序：
1. 第 295 行先通过 `this.inbox.claim(...)` 认领待投递消息（其中新轮启动调用 `claim('next-turn', ...)` 时会先排空全部 `next-step` 消息，再取最多一条 `next-turn` 消息，见 `packages/core/agent-loop/src/inbox.ts:201-206`；步间则直接认领 `next-step`）；
2. 第 296–299 行锁定本步的模型选择；
3. 第 300 行立刻调用 `ToolStep.capture(this.loopCtx.tools, this)`，把此刻注册表提供给该 Agent 的 `[read_file, search]` 冻结进不可变快照，紧接着第 301 行把这份 `toolStep` 传给 `systemPrompt.assemble`。

`ToolStep` 自身的实现极其克制（`packages/core/tools/src/step.ts:15-20, 30-32`）：构造时把 `resolveToolList(tools.getAll(agent))` 存进私有的 `ReadonlyMap<string, ToolDefinition>`，对外只提供只读查询与声明列表。自此以后，第 2 步发给模型的提示词、请求 `tools` schema、以及接下来的工具执行全部只认这一份快照。

---

### 5.3.4 执行期防线：`ctx.tools.execute` 如何做到“移除即生效、新增等下步”

现在回到开头场景的第三幕：第 2 步请求已经发出去，模型正在思考的这几秒，插件热更新把 `search` 卸载了、把 `deploy` 加进了注册表。紧接着模型返回了工具调用，主循环带着第 300 行抓拍的那份 `toolStep` 进入 `ctx.tools.execute`（`packages/core/tools/src/index.ts:553-572`）：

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

把刚才发生的热更新事件代入第 556–570 行，结果清晰得像一道数学题：
- **模型尝试调用被卸载的 `search`**：第 557 行 `root.get('search', scope)` 返回 `undefined`——**移除立即生效**，不会去执行一个已经下线的工具，直接进入未知工具错误路径。
- **模型猜测并尝试调用刚新增的 `deploy`**：虽然第 557 行 `root.get('deploy', scope)` 查到了新条目，但第 558 行 `toolStep.declares(entry)` 核对的是**快照里保存的同一 `ToolDefinition` 对象引用**，返回 `false`——**新增延迟到下一步**，本步绝不允许未声明的工具偷渡执行。
- **同名工具在步中被热替换成新版本**：因为引用不再相等，`toolStep.declares(entry)` 同样返回 `false`，防止新旧 schema 错配。
- **连报错提示里的“可用工具列表”也严守交集（第 566–569 行）**：当构造 `ToolNotFoundError` 告诉模型“你还可以调哪些工具”时，只列出“快照声明过 **且** 当前 root 仍然提供同一引用”的工具（在例子里只剩 `['read_file']`），绝不把已下线的 `search` 或尚未声明的 `deploy` 漏给模型。

---

## 5.4 代价、动手验证与最后一道边界

把工具集快照化、把收件箱日志化，换来了严格的单步一致性，代价也一目了然：
- 步中新增的热更新工具不会立刻生效，最长延迟一个完整模型响应时间；
- 每走一步都要在 `preStep` 执行一次 `getAll(agent)` 和 `resolveToolList`；
- 收件箱状态机多了 `pending` 与 `interrupted` 两个槽位，排查“为什么某条消息没发出去”时，需要结合 `turn/end` 的结束原因顺着折叠规则看。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证 `Inbox` 事件投影与 claim 恢复，以及 `ToolStep` 在步中热更新时的双向过滤行为：

```sh
pnpm vitest run packages/core/agent-loop/tests/inbox-projection.spec.ts packages/core/agent-loop/tests/tool-updates.spec.ts
```

<details>
<summary>思考题 1：为什么工具热更新采用“移除立即生效、新增延迟到下一步”的不对称策略，而不是两者都延迟或两者都立即生效？</summary>

如果移除也延迟到下一步，说明模型会去调用一个插件已经卸载、底层资源可能已释放的死工具；如果新增也立即生效，模型在当前步的 `request/header` 和 prompt 里压根没声明过这个工具，却能靠猜名字偷渡调通，直接打破了“模型声明集与可执行集一致”的不变量。通过 `root.get(...)` 与 `toolStep.declares(entry)` 取交集，刚好同时守住两条安全边界。

</details>

<details>
<summary>思考题 2：在 <code>inboxProjectionDefinition</code> 里，为什么 <code>session/end-seed</code> 分叉时保留父会话的 <code>queues</code>，却要清空 <code>claim.pending</code> 和 <code>claim.interrupted</code>？</summary>

`queues` 里是尚未被任何轮次认领的排队消息，分叉出来的子分支可以继续消费；而 `claim.pending` / `claim.interrupted` 属于父会话某次半途而废的轮次认领态，子会话分叉后开启的是全新的独立执行线，不应把父分支未打开轮次的残留认领凭空重发一遍。

</details>

---

到这里，只要所有工具都来自**本地进程内部**，整套 Agent Runtime 已经非常稳固了。但现代编码 Agent 往往还要通过 **MCP（Model Context Protocol）** 连接外部进程或远程工具服务器——外部世界会断线重连、会随时推送整套工具列表变更、单个服务器还可能暴露几百个工具。

最后一章，我们看看如何把不可靠的外部 MCP 工具源安全地接入这套注册表体系。
