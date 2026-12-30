# 第 6 章：接入外部 MCP 服务器——断线重连与海量工具的原子切换

上一章的 `ToolStep.capture` 守住了一个前提：**只要工具注册表在抓拍那一瞬间是完整的，这一步里模型声明和实际执行的工具就完全一致。**

当工具来自本地插件时，注册和卸载都是进程内同步完成的，这个前提几乎不会出岔子。但一旦通过 **MCP（Model Context Protocol）** 接入跨进程甚至跨网络的外部工具服务器，事情就变了——拉取工具列表是一次慢网络请求，连接随时可能断开重连，服务器还会主动推送工具列表变更通知（`ToolListChanged`），大型服务器甚至一口气挂出几百个工具。

---

## 6.1 朴素 MCP 接入为什么会在长连接里撕裂工具表？

最初写 MCP 客户端时，最直白的流程只有三步：连上服务器 → 调用 `listTools` 拉取工具列表 → 循环注册进 `ToolRegistry`，收到变更通知就再跑一遍。

把它放进长时间运行的真实环境，四个问题很快浮现出来：

1. **半套工具被抓拍进 `ToolStep`**：如果在逐条注册新工具的中途遇到命名冲突报错，或者先卸载了旧工具再慢慢等网络拉新工具，刚好在中间触发了 `ToolStep.capture`，模型拿到的就是残缺的一半工具，甚至新旧混杂。
2. **慢请求乱序覆盖新连接**：`listTools` 是一次可能耗时几秒的异步等待。如果等待途中旧连接断了、supervisor 迅速拉起了新一代连接并完成同步，旧连接迟到返回的 `listTools` 若不加拦阻地写进注册表，就会把新连接的合法工具覆盖成废品。
3. **重连窗口里的旧闭包抛出晦涩错误**：已经进入当前步的工具调用，如果恰好遇上服务器断线重连，旧调用闭包还握着已经失效的底层 `Client` 实例，继续发请求只会从底层 SDK 炸出难以归类的内部错或误报成普通超时。
4. **几百个工具的大服务器撑爆每步请求**：如果一台 MCP 服务器暴露了上百个工具，全量注册意味着每个 Agent 在每一步都要把上百份 JSON Schema 全塞进 prompt 和 `request/header`，瞬间吞掉大量上下文预算。

---

## 6.2 应该怎么设计：先看完整方案全景

把上面四个麻烦串起来，核心原则其实只有一句话：**慢网络拉取绝不能碰本地注册表；本地注册表的切换必须发生在最后那一瞬间的同步提交点上，要么整代生效，要么整代不动。**

整套设计把一次工具同步拆成**两阶段“代际（generation）”切换**，再加上针对大服务器的**按需加载模式**：

```text
Phase 1：离岸准备（慢异步，完全不触碰注册表）
  1. 异步调用 client.listTools() 拉取远端清单
  2. 在内存中逐条校验重名、加上 mcp__<server>__ 命名空间前缀、编译输出校验器
  3. 为每个工具构造 send 闭包，把“本次连接代际的 AbortSignal”绑死在闭包里：
       - 代际一旦关闭 → 入口直接抛出 MCP_SERVER_UNAVAILABLE，不再把请求发给失效 SDK
       - 调用期间若遇服务端 session 过期拒绝 → 走 sendAgain 等待替代连接或超时
  （哪怕这一步耗时 5 秒或中途报错，注册表里的旧代际纹丝不动）

                     │
                     ▼ 慢 await 返回，进入同步提交点

Phase 2：原子切换（纯同步，无 await）
  1. 第一时间检查 eligible()：本代际还有发布资格吗？
       - 已经被重连淘汰 → 直接返回，绝不覆盖新代际
  2. 一次性 dispose 掉旧代际全部工具
  3. 在 try / catch 中一次性注册新代际全部工具：
       - 全部成功 → 发布完成
       - 任一条发生命名冲突 → 立即把本轮已注册的 disposer 全部回滚
       （模型看到的永远只有“完整的一代”或“全空”，绝不会出现半套）
```

面对暴露几百个工具的大型服务器，在 Phase 2 还可以切换为 **on-demand（按需加载）模式**：
- 不把几百个工具直接铺进全局注册表，而是只注册**一个**轻量加载器工具 `mcp__<server>__load_tools`，并在 system prompt 里附一份简短的工具名称与摘要目录；
- 模型觉得需要哪几个工具时，主动调用这个加载器，把那几个工具注册到**当前 Agent 自己的隔离作用域**中；
- 当 MCP 服务器断线重连进入新一代时，加载器自动记住每个 Agent 之前加载过的工具名，把新代际里仍然存在的工具无缝重注册一遍，已经下线的自动清理。

---

## 6.3 落到 DeepSeek Harness 源码里怎么实现

同样找一个真实的重连现场来穿起这一节的三段源码：

> 假设 Agent 连着一个叫 `github` 的外部 MCP 服务器（提供上百个工具）。此刻第 1 代连接正在工作，突然网络闪断：
> - 第 1 代连接关闭（它的 `opts.signal` 被触发中止），而它之前发出的一次慢 `listTools` 此时还在网络上飘着；
> - 与此同时，supervisor 迅速建立第 2 代连接并同步新工具表；
> - 就在这几百毫秒的切换间隙里，模型恰好发起了一次对旧代际工具的调用。

顺着 Phase 1 准备、Phase 2 原子切换、以及大服务器按需加载三个环节，逐段看代码怎么把这几件事同时处理干净。

---

### 6.3.1 Phase 1 离岸构造：把代际信号焊死在每个工具的 `send` 闭包里

进入 `syncTools`（`packages/mcp/mcp-client/src/tools.ts:185-266`）后，整个 Phase 1 都只操作局部变量，绝不触碰 `ToolRegistry`：先异步调用 `client.listTools(...)` 拉回工具清单，检查服务器有没有吐出重名工具，统一加上 `mcp__<server>__` 命名空间前缀，并为带 `outputSchema` 的工具提前编译本地校验器。

最关键的一步，是为每个工具生成绑定了**当次连接代际 `opts.signal`** 的 `send` 闭包（`packages/mcp/mcp-client/src/tools.ts:218-239`）：

```ts
# packages/mcp/mcp-client/src/tools.ts:218-239
  218      const send: McpToolSend = async (args, execution) => {
  219        // The generation closed and its tools await re-sync; the SDK would refuse the request unsent.
  220        if (opts.signal.aborted) {
  221          throw new McpToolError(`mcp-client(${opts.serverName}): server is disconnected`, 'MCP_SERVER_UNAVAILABLE')
  222        }
  223        if (outputCheck !== undefined && 'compileError' in outputCheck) {
  224          throw invalidResult(`its output schema cannot be compiled: ${outputCheck.compileError}`)
  225        }
  226        let result: Awaited<ReturnType<Client['callTool']>>
  227        try {
  228          result = await client.callTool(
  229            { name: tool.name, arguments: args },
  230            { signal: AbortSignal.any([execution.signal, opts.signal]),
  231              timeout: opts.toolCallTimeoutMs, toolDefinition: callDefinition },
  232          )
  233        } catch (error) {
  234          // The SDK reports an aborted signal as a request timeout; cancellation
  235          // and generation closure are reported as their own reasons instead.
  236          execution.signal.throwIfAborted()
  237          opts.signal.throwIfAborted()
  238          throw opts.recovery?.refusal(error) ?? mcpRequestError(error, `tool "${tool.name}"`, opts.redact)
  239        }
```

把刚才闪断现场里的那次调用代入这 22 行，三层防线立刻生效：
1. **调用前拦截失效代际（第 220–222 行）**：第 1 代连接已经关闭，它的 `opts.signal.aborted` 为真——调用刚进门就直接抛出带错误码 `MCP_SERVER_UNAVAILABLE` 的 `McpToolError`，根本不把过期请求发进底层 SDK，第 4 章的批结算会顺理成章把它记成一条语义清晰的错误 `tool/result`。
2. **在途调用双向融合取消（第 230 行）**：如果调用发出去了才遇上闪断，或用户主动点取消，`AbortSignal.any([execution.signal, opts.signal])` 让任意一方的中止都能立刻打断等待。
3. **还原真实失败原因（第 236–238 行）**：底层 SDK 收到 aborted signal 时会统一报成超时错误，这里在 `catch` 里优先检查并抛出 `execution.signal` 或 `opts.signal` 的真实中止原因，不把断线和取消误判成超时。外层调用包装（`tools.ts:256-263`）还会接住服务端 session 过期抛出的 `McpSessionRefused`，通过 `sendAgain` 等待替代连接恢复或直至超时。

---

### 6.3.2 Phase 2 原子提交：`eligible()` 挡住旧代际，单帧切换或全量回滚

慢异步的 `listTools` 返回、整套 `definitions` 在内存里全部造好之后，代码才迈进 Phase 2 的提交点（`packages/mcp/mcp-client/src/tools.ts:267-292`）：

```ts
# packages/mcp/mcp-client/src/tools.ts:267-292
  267    // Phase 2: swap generations — but only for a generation still entitled to
  268    // publish. The listing above is the slow await an abandonment can overtake;
  269    // state is published at its commit point or not at all.
  270    if (!eligible()) return previous
  271    for (const dispose of previous.values()) dispose()
  272    const disposers: ToolDisposers = new Map()
  273    try {
  274      if (opts.loader === undefined) {
  275        for (const [publicName, { definition }] of definitions) {
  276          disposers.set(publicName, opts.registrar.register(ctx, definition))
  277        }
  278      } else {
  279        const offered = new Map([...definitions.values()].map(({ rawName, definition }) => [rawName, definition]))
  280        disposers.set(opts.loader.name, opts.loader.publish(offered))
  281      }
  282    } catch (error) {
  283      // A conflict on an `mcp__<serverName>__`-qualified name means a foreign
  284      // registration occupies this server's namespace. Roll back so the model
  285      // sees either the full generation or none of it — never a partial set.
  286      for (const dispose of disposers.values()) dispose()
  287      ctx.logger.error(`mcp-client(${opts.serverName}): tool registration failed, no tools registered: ${String(error)}`)
  288      throw new McpToolRegistrationError('MCP tool registration failed', { cause: error })
  289    }
  290    opts.recovery?.publish(sends)
  291    return disposers
  292  }
```

看看我们场景里新旧两代在这里分别会经历什么：
- **第 1 代迟到的 `listTools` 终于返回了**：一进门撞上第 270 行的 `if (!eligible()) return previous`。因为第 1 代早已被淘汰，资格校验失败，函数直接原样返回，丝毫不惊动已经生效的新注册表。
- **第 2 代通过 `eligible()` 校验**：从第 271 行到第 291 行全程**没有任何 `await`**。在单线程事件循环里，卸载旧代际（第 271 行）和注册新代际（第 274–281 行）锁在同一个不可被打断的同步帧中——任何并发发生的 `ToolStep.capture` 都不可能抓到“旧的一半 + 新的一半”。
- **万一注册中途撞上命名冲突（第 282–289 行）**：`catch` 立刻把本轮已经放进去的 `disposers` 逐个 `dispose()` 回滚，确保模型看到的要么是完整的一代工具，要么整服全空，绝不留半成品。

---

### 6.3.3 大服务器分支：on-demand 模式下 `McpToolLoader.publish` 如何跨代续接

回到我们开头设定的 `github` 服务器——它足足有上百个工具，因此走的是第 280 行的 `opts.loader.publish(offered)` 分支。假如闪断之前，当前 Agent 已经按需加载了其中 3 个工具，现在第 1 代退场、第 2 代发布，这 3 个工具怎么不让模型重新加载一遍、又不会悬空失效？

看 `McpToolLoader.publish` 的对称设计（`packages/mcp/mcp-client/src/tool-loading.ts:82-100`）：

```ts
# packages/mcp/mcp-client/src/tool-loading.ts:82-100
   82    publish(tools: ReadonlyMap<string, ToolDefinition>): () => void {
   83      const unregister = this.registrar.register(this.ctx, this.tool)
   84      this.offered = tools
   85      for (const loads of this.loads.values()) {
   86        for (const name of loads.names) {
   87          const definition = tools.get(name)
   88          if (definition === undefined) loads.names.delete(name)
   89          else this.register(loads, name, definition)
   90        }
   91      }
   92      return () => {
   93        unregister()
   94        this.offered = new Map()
   95        for (const loads of this.loads.values()) {
   96          for (const dispose of loads.registered.values()) dispose()
   97          loads.registered.clear()
   98        }
   99      }
  100    }
```

把第 1 代退场和第 2 代发布拼在一起看，节奏非常清晰：
1. **第 1 代退场（第 92–99 行）**：Phase 2 第 271 行调用旧代际返回的 disposer，一次性注销 `mcp__github__load_tools` 加载器本身和所有 Agent 当前的旧注册句柄，并清空 `loads.registered`；但**刻意保留了每个 Agent 的 `loads.names`**（那 3 个曾加载过的工具名）。
2. **第 2 代发布（第 82–91 行）**：Phase 2 第 280 行调用新代际的 `publish(offered)`，先挂上加载器并更新目录，紧接着遍历每个 Agent 记住的 `loads.names`——那 3 个工具里只要新代际还提供，第 89 行就自动把带新连接闭包的版本重新挂进该 Agent 的隔离作用域；如果某个工具在新代际里已经下线，第 88 行顺手把它从 `loads.names` 里清理掉。
3. **Agent 销毁不泄漏**：在构造阶段（`tool-loading.ts:63-68`），加载器还监听了 `agent/disposed`，某个 Agent 结束生命时自动释放它的作用域与记录。

---

## 6.4 代价与全书回望

两阶段代际切换同样带着清晰的工程权衡：
- 重连期间，该 MCP 服务器的全部工具会短暂不可用；
- 因为 `listTools` 是慢异步，发布点必须严格依赖 `eligible()` 挡住旧代际的迟到覆盖；
- 工具名强制加上 `mcp__<server>__` 前缀，会占用一部分 schema token 预算；
- 服务端 session 过期时，调用需要经 `sendAgain` 等待替代连接建立或超时。

---

## 6.5 把整本书拼回一张完整的数据流图

回头看看我们从第 1 章那几十行极简循环一路走来的六层演进，会发现它们并不是六块拼凑的补丁，而是围绕同一条主干环环相扣的一整套系统：

```text
1. 用户输入进入（第 5 章）
   agent.send(msg, target, wakeup) → 写入 agent/inbox/spliced，折叠出 queues 与 pending/interrupted claim

2. 外部工具接入（第 6 章）
   MCP Phase 1 离岸拉取与构造闭包 → Phase 2 经 eligible() 同步原子切换（或 on-demand 加载器）

3. 单步准备（第 5 章 + 第 3 章）
   preStep()：inbox.claim() → ToolStep.capture() 冻结本步工具快照 → 组装 system prompt
   → agent/pre-step（上下文压缩 / 图片卸载在此写入带 surfaceOp: replace 的事件，经 Session.commit 校验）

4. 同步边界与请求构建（第 2 章）
   写入 step/start（清空 claim.pending，挂载 ToolCallRecovery）
   → buildRequest() 落盘 request/header，deriveMessages() 从 Surface 增量派生并深度冻结请求

5. 模型响应与工具闭环（第 4 章）
   流式接收模型输出并落盘 assistant/message
   → ctx.tools.execute()：记 tool/call → prepare（拦截/审批/守卫）→ 并行 dispatch → 按模型顺序落 tool/result
   → 任何实时异常、进程崩溃或分叉，统一由 ToolCallRecovery 区分未启动与结果未知补齐收口

6. 边界收尾
   写入 step/end … finally 写入 turn/end
```

到这里，从最朴素的 LLM 请求循环到生产级 Agent Runtime 的核心骨架已经全部展开。如果你希望继续探索那些被我们刻意剥离在主线之外的插件容器、数据库持久化、取消信号传播、远程前端与测试门禁，可以继续翻阅[附录：正文剥离的工程基础设施清单](appendix-stripped-shells.md)。
