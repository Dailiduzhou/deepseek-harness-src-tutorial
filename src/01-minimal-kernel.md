# 第 1 章：什么是 Agent Harness？从极简编码助手的骨架说起

在聊任何架构之前，我们先退回到最原始的起点：大模型本身能做什么、不能做什么，以及为什么我们需要一个叫做 **Harness** 的东西套在它外面。

---

## 1.1 先搞懂一件事：LLM API 本质上是无状态的

很多人第一次写大模型应用时，容易把模型当成一个“一直开着的聊天进程”，以为发一句话它自己就记住了。其实恰恰相反，**绝大多数 LLM HTTP API 都是完全无状态的**。

每一次你向模型发起请求，都必须把到目前为止的所有上下文重新打包成一份 JSON 发过去。一份典型的带工具调用能力的 LLM API 请求，核心由三部分组成：

```json
{
  "model": "deepseek-chat",
  "max_tokens": 4096,
  "tools": [
    {
      "name": "read_file",
      "description": "读取指定路径的文件内容",
      "parameters": {
        "type": "object",
        "properties": { "path": { "type": "string" } },
        "required": ["path"]
      }
    }
  ],
  "messages": [
    { "role": "system", "content": "你是一个编码助手……" },
    { "role": "user", "content": "帮我看看 package.json 里有哪些脚本" }
  ]
}
```

这里有三个后面反复会用到的关键要素：

1. **模型与采样参数**（`model`、`max_tokens` 等）：决定谁来回答、如何生成。
2. **工具清单**（`tools`）：告诉模型“我给你配了哪些手脚”，每个工具都有名称、描述和参数结构（JSON Schema）。注意：**模型自己不会真的去读文件**，它只是知道有这么一个函数名和参数格式。
3. **消息列表**（`messages`）：按时间排列的对话记录，包含系统提示词（`system`）、用户输入（`user`）、模型回复（`assistant`）以及工具执行结果（`tool`）。

发出去之后，模型返回的结果通常不会等整段话全写完才一次性吐出，而是通过 **流式响应（streaming）** 一点一点推回来——每一个小片段就是一个流式块（chunk）。把这些片段拼起来，得到的 `assistant` 消息里可能包含普通文本，也可能包含一个或多个结构化的 **工具调用请求（`tool-call`）**：

```json
{
  "role": "assistant",
  "content": [
    { "type": "text", "text": "我先读取一下 package.json。" },
    { "type": "tool-call", "id": "call_01", "name": "read_file", "arguments": "{\"path\":\"package.json\"}" }
  ]
}
```

收到这条响应后，模型的工作就停了。它只是提出了一个请求：“请帮我调用 `read_file("package.json")`”。接下来必须由你的本地程序真正去读磁盘，把结果包装成一条 `tool` 消息（带上对应的 `call_01`），追加到 `messages` 末尾，**再次发起一次完整的 LLM API 请求**。模型看到文件内容后，如果还需要改代码或跑测试，就会继续吐出新的 `tool-call`；直到它不再请求工具、只输出文本回答，这一轮交互才算结束。

---

## 1.2 什么是 Harness？看 `pi` coding agent 的极简骨架

理解了上面这个往返过程，**Harness（套索 / 驱动框架）** 的含义就一目了然了。

大语言模型就像一匹很有力量但没有眼睛和手的马：它只能读输入文本、吐输出文本。**Harness 就是套在模型外面的那套运转程序**——它负责维护对话历史、把工具声明塞进请求、接住模型的流式输出、真正在本机执行文件读写或终端命令、把执行结果喂回模型，并在用户打断、出错、重启时把整个过程稳稳托住。

想看清一个编码 Agent 的最纯骨架，像 **`pi` coding agent** 这样的极简编码助手是极好的参照物。它剥掉了花哨的多层包装，把一个能真正干活的编码 Agent 还原成了极其直白的骨架：

- **一组极小的核心工具**：通常就围绕读文件、写/改文件、执行命令这几把基础扳手；
- **一份不断增长的 `messages` 列表** + 一份系统提示词；
- **一个朴素的循环**：

```mermaid
flowchart TD
    U["用户发来一句话"] --> M["把用户消息放进 messages"]
    M --> L["1. 发给 LLM API\n(model, 采样参数, tools, messages)"]
    L --> R["2. 流式接收回复，拼出 assistant 消息并追加进 messages"]
    R --> C{"3. 回复里包含 tool-call 吗？"}
    C -- "否" --> E["本轮结束，等待用户下一句话"]
    C -- "是" --> T["依次执行工具，将 tool-result 追加进 messages"]
    T --> L
```

用这样几十行逻辑构成的骨架，你已经可以让模型读代码、改 bug、跑测试、看报错再继续改——一个真正能干活的编码助手就已经跑起来了。

---

## 1.3 当极简骨架走向生产：为什么光靠一个 `messages` 数组不够？

在单人本地短对话里，上面那套内存 `messages` 数组 + `while` 循环非常好用。但只要把它放进长生命周期的真实工作流，四个现实问题会接踵而至：

- **上下文窗口是有限的**：连续读了几十个文件和超长日志后，`messages` 塞不下下一次请求了，必须压缩旧历史——但同时又不能销毁原始记录，因为界面展示、审计排查、回溯分叉全都要看原文。
- **程序会崩溃，会话要能接着跑（resume）或分叉（fork）**：如果所有状态都只活在内存数组里，终端一关或者进程异常退出，刚才跑了 30 步的上下文就丢了；就算你把 `messages` 存成了 JSON 文件，也还原不出当时的模型参数、工具列表以及中断现场。
- **工具执行不是纯函数**：工具可能要删文件（需要人审批）、可能一次并发五个（需要提速但不能乱序）、可能跑到一半断电（留下没结果的悬空调用），甚至工具本身来自随时会断线的外部 MCP 服务器。
- **用户不会等一轮跑完才说话**：Agent 正在连续执行十几个步骤，用户突然发现方向偏了，想立刻发一条纠偏指令插进下一步。

面对这四个问题，DeepSeek Harness 选择了一条贯穿全系统的底层设计原则：

> **把“一次 LLM 调用 + 若干工具调用”这个有状态、可中断、可出错的循环，变成一条只追加的事件日志：每次发给模型的请求都是这条日志的纯函数，崩溃、分叉、压缩之后仍能从日志重建任意一次请求的字节。**

这句话值得多读一遍。它意味着：后面我们要加入的全部能力——历史压缩、中途插话、人工审批、并行工具、外部工具热更新——**本质上都是在日志末尾追加新事件，而不是去直接修改内存里的某个旧状态**。

---

## 1.4 最小内核：先认识 5 个核心概念与 4 个扩展原语

为了不让细节淹没主线，我们现在只需要建立 5 个核心概念的轮廓（它们的具体机制会在后续章节逐一展开）：

| 概念 | 通俗理解 | 负责什么 |
|---|---|---|
| **Session（会话日志）** | 一条只追加的事件数组，每条事件按写入顺序获得从 `0` 开始连续递增的编号 `seq` | 整个系统的唯一事实源；任何写入先校验再落盘，随后同步通知观察者 |
| **Turn 与 Step（轮与步）** | **Turn（一轮）** = 用户发出输入直到模型彻底停下来；**Step（一步）** = 一次 LLM 请求 + 它触发的全部工具调用 | 一轮里可以包含很多步；这两层边界决定了状态结算与故障收口的粒度 |
| **Surface（模型可见视图）** | 记录“当前日志里哪些 `seq` 应该拼成发给模型的 `messages`”的有序列表 | 把“物理上发生过什么”和“模型此刻看到什么”分开，支撑不删日志的历史改写 |
| **Inbox（收件箱）** | 暂存待发送用户消息的队列，分“等下一轮再发”和“插进下一步发”两条通道 | 承接外部输入，不直接往日志里乱塞，而是在合适的边界由循环认领 |
| **ToolDefinition 与批执行** | 工具的声明（名称、参数、执行体）以及统一的批量调度入口 | 负责把模型吐出的 `tool-call` 变成日志里的成对记录：`tool/call` 与 `tool/result` |

另外，后文源码切片里会高频出现 4 个来自底层插件框架的调用原语。这里花 30 秒先看一眼速查表，后面再遇到就不再打断主线重复解释：

| 原语 | 30 秒理解 | 典型例子 |
|---|---|---|
| **`ctx.<service>`** | 挂在上下文 `ctx` 上的核心服务入口，模块间通过它互相调用 | `ctx.tools`、`ctx.sessions`、`ctx.llm` |
| **`ctx.emit(event, ...)`** | 只读广播：单向通知订阅者“某件事发生了”，不改主流程返回值 | `agent/turn-start`、`session/event` |
| **`ctx.waterfall(event, ..., fallback)`** | 串行拦截链：插件按顺序接力拦截、改写或短路决策，无人接管则执行末尾默认回调 | `agent/pre-step`、`tools/pre-execute` |
| **`scopeTarget(service, agent)`** | 单 Agent 作用域定位器：把事件派发或工具查找限定到指定 `agent` 实例，避免多 Agent 互相串扰 | `scopeTarget(this.tools, exec.agent)` |

先看一眼 `Session` 最核心的写入入口（`packages/core/session-store/src/index.ts:367-380`），感受一下“只追加日志”在代码里有多朴素：

```ts
# packages/core/session-store/src/index.ts:367-380
  367    append(
  368      type: SessionEventType | readonly SessionEventInput[],
  369      data?: SessionEventMap[SessionEventType],
  370      ...opts: [opts?: SurfaceIntent]
  371    ): SessionEvent | readonly SessionEvent[] {
  372      if (typeof type !== 'string') return this.#appendEvents(type)
  373      this.publicationEntry()
  374      const snapshot = snapshotAppend(type, data, opts[0], `session event "${type}"`)
  375      // Payload getters can detach the Session while the snapshots are read.
  376      const entry = this.publicationEntry()
  377      const event = createAppendEvent(snapshot, SessionSeq(this.log.length))
  378      this.commit(event, entry)
  379      return event
  380    }
```

这段 14 行的函数只做三件事：
1. 把调用方传入的事件载荷先拍成一份脱离原引用的快照（`snapshotAppend`），避免外部后续偷偷改对象；
2. 用当前日志长度 `this.log.length` 作为下一条事件的连续序号 `seq`；
3. 交给 `this.commit(event, entry)` 校验、追加进 `this.log`、持久化并通知观察者。

---

## 1.5 最早的循环长什么样？

有了上面这层背景，再看 DeepSeek Harness 最早版本的循环实现，你会发现它和 `pi` coding agent 的极简骨架几乎一模一样，只是把内存数组里的 `messages.push(...)` 换成了 `session.append(...)`。

> 注：本节两段 `packages/agent-loop/src/loop.ts` 摘录取自仓库早期历史快照（用于呈现重构前的起点）；在当前基线 `a27af8b272` 中，循环实现已迁入 `packages/core/agent-loop/src/agent.ts`，从第 2 章起全部源码切片均对应当前基线。

假设用户刚输入了第 1.1 节那句话——“帮我看看 package.json 里有哪些脚本”。先看一轮对话的入口代码，它是怎么把这条输入推进日志并启动步进循环的：

```ts
# 最早版本的 packages/agent-loop/src/loop.ts:53-66
   53      // Drain queued messages into the session — they trigger this turn.
   54      const queued = agent.inbox.drainQueued()
   55      const trigger: TurnTrigger = { kind: 'message', source: queued[0]!.source }
   56      for (const message of queued) {
   57        session.append('user/message', { content: message.content, source: message.source })
   58      }
   59
   60      session.append('turn/start', { turn, trigger })
   61      ctx.emit('agent/turn-start', agent, turn)
   62
   63      let reason: TurnEndReason = { kind: 'completed' }
   64      let step = 0
   65
   66      while (true) {
```

这 14 行非常直白：
1. 第 54–58 行把收件箱里攒着的用户消息一次性取出来（`drainQueued()`），逐条作为 `user/message` 写进 `Session` 日志；
2. 第 60–61 行写入 `turn/start` 并通过 `ctx.emit` 广播一轮开始的只读通知；
3. 第 66 行进入 `while (true)`，每一圈就是一步（Step）。

进入循环体后，它会先调用 `session.deriveMessages()` 把日志里的事件翻译成 LLM API 要的 `messages` 数组，拼上模型配置发出去并接住流式回复。拿到这一步完整的 `message` 后，代码紧接着处理工具调用：

```ts
# 最早版本的 packages/agent-loop/src/loop.ts:167-182
  167    message = await ctx.waterfall('agent/step-result', agent, turn, step, message, async () => message)
  168
  169    // --- Tool execution (sequential; parallel execution is a TODO) ---
  170    const toolCalls = message.content.filter(block => block.type === 'tool-call')
  171    for (const call of toolCalls) {
  172      session.append('tool/call', { turn, step, callId: call.id, name: call.name, arguments: call.arguments })
  173      let parsedArguments: unknown
  174      try {
  175        parsedArguments = call.arguments ? JSON.parse(call.arguments) : {}
  176      } catch {
  177        parsedArguments = call.arguments
  178      }
  179      const result = await ctx.tools.execute({
  180        callId: call.id,
  181        name: call.name,
  182        arguments: parsedArguments,
```

顺着这十几行也能一眼看清它的运行方式：
- 第 167 行把本步模型回复过一遍 `agent/step-result` 拦截链（`ctx.waterfall`）；
- 第 170–178 行从模型回复里筛出所有 `tool-call` 块，按顺序逐个先把调用记成 `tool/call` 事件，再把字符串参数 `JSON.parse` 成对象；
- 第 179 行随后 `await ctx.tools.execute(...)` 依次等待每个工具执行完毕（正如第 169 行注释所写，这时连并发执行都还是一个 TODO），把结果记回日志后进入下一圈循环，直到模型不再请求工具为止。

仔细看，这个最早的实现虽然朴素，却已经悄悄立下了两条贯穿全书的种子原则：
- **流式块本身就是重放记录**：模型推回来的原始流式片段直接落盘，不靠事后拼凑。
- **消息由日志派生（`session.deriveMessages()`）**：循环本身不再手工维护一份容易跑偏的内存 `messages` 副本。

---

## 1.6 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试（无需 API Key），验证 `Session.append` 顺序写盘以及基础循环行为：

```sh
pnpm vitest run packages/core/session-store/tests/append.spec.ts packages/core/agent-loop/tests/loop.spec.ts
```

<details>
<summary>思考题 1：既然直接持久化一份 <code>messages.json</code> 也能续聊，为什么还要引入“只追加事件日志”？</summary>

`messages.json` 只记录“最终发给模型的扁平消息”，丢失了大量决定运行时正确性的结构信息：哪条消息在哪一轮、哪一步发生；工具调用是何时启动的、是否经过审批；压缩摘要到底覆盖了哪一段原始记录；以及当时的模型配置和工具 schema。事件日志把运行轨迹当成唯一事实源，消息列表只是日志派生出来的一个视图。

</details>

<details>
<summary>思考题 2：在 <code>Session.append</code> 里，为什么要先执行 <code>snapshotAppend</code> 拍快照，再进入 <code>this.commit</code>？</summary>

JavaScript 对象是按引用传递的。如果调用方把一个对象传进 `session.append(...)` 后，又在外部或监听器回调里原地修改了它的字段，日志里的历史事件就会被静默污染。先拍成脱离原引用的不可变快照，才能守住只追加日志不可篡改的前提。

</details>

---

## 1.7 接下来会发生什么？

现在我们手里有了一台能跑起来的最小引擎。在接下来的五章里，我们不会凭空提前引入任何复杂设计，而是把它逐一放进真实工程里最棘手的五个问题现场：

1. 对话跑到几十步把上下文窗口撑爆时，怎么既压缩历史又不破坏只追加日志？
2. 插件在发请求前可能改写内存、进程重启后可能丢失配置，怎么把每次发给模型的请求彻底锁成日志的纯函数？
3. 工具需要人工审批、需要并发加速，或者跑到一半进程崩溃时，怎么保证日志不留悬空断尾？
4. 运行中途工具热更新、用户中途插话打断时，怎么保证单步内部前后一致？
5. 工具来自跨进程的外部 MCP 服务器时，怎么防止断线重连把工具表撕成半截？

我们先从长任务最先撞上的那堵墙开始：上下文窗口撑爆了怎么办？
