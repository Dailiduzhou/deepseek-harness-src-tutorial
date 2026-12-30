# 第 3 章：别让请求在内存里“走样”——把每次 LLM 请求变成日志的纯函数

上一章我们把“物理日志（`log`）”和“模型视图（`Surface`）”拆开了：历史既可以安全压缩，物理日志又一字节不删，而且每次视图改写都会递增 `surface.contentGeneration`。

现在我们顺着主循环再往前走半步，盯紧**真正组装并发送一次 LLM API 请求的那一刻**。只要系统里接入了扩展插件，或者需要支持进程崩溃重启（resume）和历史分叉（fork），你很快就会发现：光有消息日志还不够，发出去的 HTTP 请求仍然会在内存里悄悄“走样”。

---

## 3.1 当扩展点和重启把“日志即真相”撕开两道口子

在实际开发 Agent 框架时，几乎都会提供一个“发请求前拦截一下”的扩展钩子（`agent/request` 拦截链）。最初引入它很自然：比如某个插件想临时改一下 `maxTokens`，或者往消息列表末尾塞一条当前时间提醒。

问题恰恰出在“顺手改一下消息”上：

1. **内存里偷偷改了消息，日志里却毫无记录**。  
   如果拦截器拿到拼好的 `request` 对象后，直接往 `request.messages` 里插了一条消息、或者删改了某条历史消息的内容，这个改动只存在于当前这次内存调用里。模型确实看到了这段内容并据此做出了决策，但磁盘上的 Session 日志里根本没有这条记录。事后做排查、回放测试（replay）或者审计时，你会看到模型凭空做出一个无法解释的动作——因为触发它的输入从未落盘。
2. **模型配置与工具清单只活在内存里**。  
   回忆第 1 章我们拆解过的 LLM API 请求：发给模型的除了 `messages`，还有**模型与采样参数**以及**当时暴露给模型的全部 `tools` 定义**。在最初的实现里，这些信息是每一步临时从启动选项和内存注册表里现拼出来的，从来没有写进日志。一旦进程重启后再恢复会话，或者把一份日志拷贝到另一台机器上复现 bug，你根本无法还原“第 5 步发请求时，模型看到的到底是哪几个工具、用的哪个模型和什么采样参数”。

还有第三个更隐蔽的问题：如果外部在当前步准备请求的异步间隙里，往会话里静默注入了一条新消息，而我们没有一个明确的同步“截断线”，这条刚进来的消息就可能滑进当前步的请求里，导致日志里标记的“一步开始”和实际发出去的输入错位。

另外，当一次模型流式调用中途出错、触发自动重试（`agent/request-finish` 返回 `retry`），或在还没产出任何正文块时就被取消，如果把这次失败的尝试当成普通 `assistant/message` 写进模型视图，下一次重试就会把残缺的错误回复喂回模型。因此，DeepSeek Harness 在日志里严格区分两种事件：**失败、重试或无正文中止的调用落盘为 `assistant/attempt`**（不带 `surfaceOp`，仅留在物理日志里备查，绝不进入 `Surface` 与 `deriveMessages()`）；只有真正完成的回复（或已产出部分内容块后中止的回复）才会写成带 `surfaceOp: 'append'` 的 **`assistant/message`**。

---

## 3.2 应该怎么设计：先看完整方案全景

要把每一次 LLM 请求彻底变成日志的纯函数（意思是：**只要给定同一份日志，不需要外部内存状态，就能算出完全一致的请求内容**），我们需要在发请求之前立起四道护栏：

```mermaid
flowchart TD
    P["1. prepareRequest\n读取历史配置种子，收窄 agent/request\n(只许调参数，禁改消息与模型身份)"]
    S["2. 写入 step/start 同步截断线\n(之后新来的消息只能等下一步)"]
    H["3. buildRequest：规范化 header\n对比日志基线 baseline 与 surface.contentGeneration"]
    D{"需要记录 request/header 吗？"}
    W["追加 request/header 快照\n(initial / resume / change / series)\n工具列表有增删时同步记 developer/message"]
    K["沿用现有基线，跳过冗余写入"]
    M["4. session.deriveMessages()\n按 surface.contentGeneration 增量派生 messages"]
    F["deepFreeze(header / messages / request)\n交付只读请求给 LLM 适配层"]

    P --> S --> H --> D
    D -- "是" --> W --> M
    D -- "否" --> K --> M
    M --> F
```

这里有三个设计上的取舍值得提前想明白：

- **为什么请求头变化时直接写全量快照，而不是只写“差异补丁（delta）”？**  
  理论上可以只记录“这次相比上次改了哪个字段”来省一点磁盘空间。但实际上，模型配置和工具列表并不是每条消息都会剧烈变动；维护一套增量 diff、补丁回放和失败兜底逻辑，反而让日志重放器复杂一大截。直接只在变化时记录一份完整的 `request/header` 快照，读取当前请求头只需要折叠出最后一条快照即可，简单得多。
- **为什么既要限制拦截钩子，还要在发请求前做深度冻结（`deepFreeze`）？**  
  只靠文档约定“下游不要改 `messages`”在多人协作或第三方插件生态里是守不住的。把 `messages` 和 `header` 冻结成只读对象，任何不小心执行原地修改（例如 `request.messages.push(...)`）的代码都会在测试阶段立刻抛出异常，而不是静默制造日志与真实请求的偏差。
- **每次都从日志派生 `messages`，会话长了会不会很慢？**  
  第 2 章留下的 `surface.contentGeneration` 正好派上用场：**按 `contentGeneration` 做增量缓存**——只要旧历史没被改写过，缓存就记住上次算到 `surface.nodes` 的第几个位置，这一步只把新追加的那一两条事件翻译成消息拼到缓存末尾；一旦第 2 章的压缩或投影让 `contentGeneration` 加一，缓存整表清空重算。

---

## 3.3 落到 DeepSeek Harness 源码里怎么实现

全景图已经搭好，现在我们用一个连贯的三幕小场景，**按发一次请求的真实先后顺序**，把 DeepSeek Harness 的源码拆成四小段跟拍到底：

> - **第 1 步（全新对话）**：刚启动会话，带着 3 个工具第一次发请求；
> - **第 2 步（正常续跑）**：工具配置和历史视图都没变，只是日志末尾多了一条工具结果；
> - **第 3 步（重启恢复）**：进程意外重启后重新加载这份日志，且恢复前刚做过一次第 2 章的历史压缩（`contentGeneration` 递增）或增删了工具。

下面顺着每一步真正执行的顺序，看请求是怎么一步步被锁成“日志纯函数”的。

---

### 3.3.1 准备配置：`prepareRequest` 把 `agent/request` 锁死在“只调参数”

每一步正式构造请求前，主循环先调用 `prepareRequest` 敲定本次调用的模型与采样参数。这里也是旧扩展钩子 `agent/request` 唯一还能触碰的地方（`packages/core/agent-loop/src/agent.ts:627-644`）：

```ts
# packages/core/agent-loop/src/agent.ts:627-644
  627      const maxTokens = this.options.maxTokens
  628      const persisted: Partial<LlmCallConfig> = this.requestHeaderLogged
  629        // oxlint-disable-next-line typescript/no-non-null-assertion -- the instance logged the header it now folds
  630        ? requestProposal(session.requestHeader()!)
  631        : maxTokens === undefined ? {} : { maxTokens }
  632      const { provider: _provider, model: _model, reasoningEffort: _effort, ...controls } = persisted
  633      const seedConfig = deepFreeze(structuredClone({ ...controls, ...selection }))
  634      const proposedConfig = await this.dispatch.waterfall(
  635        'agent/request', { turn, step, signal },
  636        () => Promise.resolve(seedConfig),
  637      )
  638      signal.throwIfAborted()
  639      if (proposedConfig.provider !== selection.provider || proposedConfig.model !== selection.model) {
  640        throw new Error(`agent "${this.id}": agent/request proposed "${proposedConfig.provider}/${proposedConfig.model}" after step preparation fixed "${selection.provider}/${selection.model}"; use agent.model.select() before step preparation`)
  641      }
  642      if (proposedConfig.reasoningEffort !== selection.reasoningEffort) {
  643        throw new Error(`agent "${this.id}": agent/request proposed reasoning effort "${proposedConfig.reasoningEffort ?? 'adapter default'}" after step preparation fixed "${selection.reasoningEffort ?? 'adapter default'}"; use agent.model.select() before step preparation`)
  644      }
```

把这 18 行和 3.1 节的隐患对照着看，每一句都在堵后门：
- **从日志里续接参数（第 628–633 行）**：第 1 步还没记过请求头，所以只从构造参数 `this.options.maxTokens` 起步；到了第 2 步，控制参数直接从 `session.requestHeader()` 折叠出的历史快照里读回，克隆后再冻结成 `seedConfig` 交给 `agent/request`——注意传进去的根本没有 `messages`，拦截器想偷偷改消息都拿不到引用；
- **锁死模型身份（第 639–644 行）**：如果某个插件返回了一个新对象、试图在半路偷换 `provider`、`model` 或 `reasoningEffort`，这里会当场抛错拦截，强制要求模型切换必须在步前显式完成。目前 `agent/request` 本身也已标为 `@deprecated`，插件想往对话里加内容必须走步前钩子或正规事件写入日志。

---

### 3.3.2 记录请求头：`buildRequest` 如何判断什么时候落盘 `request/header`

配置敲定、本步的新用户消息也已写入日志后，主循环进入 `buildRequest`。发请求前最核心的动作，是把本次实际要用的模型配置、适配器默认项和工具 schema 规范化成一份 `header`，再和日志里折叠出的基线 `baseline` 以及第 2 章的 `session.surface.contentGeneration` 做比对（`packages/core/agent-loop/src/agent.ts:669-695`）：

```ts
# packages/core/agent-loop/src/agent.ts:669-695
  669      const surfaceGeneration = session.surface.contentGeneration
  670      const header = canonicalHeader({
  671        config,
  672        ...preparedCall === undefined ? {} : { adapterDefaults: preparedCall.adapterDefaults },
  673        ...tools.length > 0 ? { tools } : {},
  674      })
  675      const baseline = this.session.requestHeader()
  676      const startsSeries = startsRequestSeries
  677        || this.requestSurfaceGeneration !== surfaceGeneration
  678      let headerSeq: SessionSeq | undefined
  679      if (!this.requestHeaderLogged) {
  680        // Compaction during the first resumed pre-step must still mark a new series.
  681        headerSeq = this.session.append('request/header', {
  682          header,
  683          reason: baseline === undefined ? 'initial' : 'resume',
  684          ...startsSeries ? { startsSeries: true } : {},
  685        }).seq
  686        this.requestHeaderLogged = true
  687      } else if (baseline === undefined || !headerEquals(baseline, header)) {
  688        headerSeq = this.session.append('request/header', {
  689          header,
  690          reason: 'change',
  691          ...startsSeries ? { startsSeries: true } : {},
  692        }).seq
  693      } else if (startsSeries) {
  694        this.session.append('request/header', { header, reason: 'series' })
  695      }
```

把我们开头设定的三幕场景代入这段 `if / else if`，四种 `reason` 立刻活了起来：
- **第 1 步（全新对话）**：`this.requestHeaderLogged` 为假，日志里也还没有任何历史 `baseline`，于是第 681 行写入 `reason: 'initial'` 的首份完整快照，并把 `requestHeaderLogged` 置真；
- **第 2 步（正常续跑）**：`requestHeaderLogged` 为真，`headerEquals(baseline, header)` 相等，且 `surfaceGeneration` 未变导致 `startsSeries` 为假——三个分支全部跳过，零冗余落盘；
- **第 3 步（重启恢复，或中途增删了工具 / 做过压缩）**：
  - 进程刚重启后的第一步，`requestHeaderLogged` 重新为假，但日志里已经有旧 `baseline`，于是自动记下 `reason: 'resume'`（若重启后第一步前刚做过压缩，第 677 行检测到 `surfaceGeneration` 变化，还会顺带标上 `startsSeries: true`）；
  - 如果运行中途增删了工具或改了采样参数，`!headerEquals(baseline, header)` 触发 `reason: 'change'`；
  - 如果配置和工具一字没变，仅仅是第 2 章的 `Surface` 换代了（`startsSeries` 为真），第 694 行仍会落盘 `reason: 'series'`，告诉重放器这里开启了一段新的消息序列。

紧跟在这段之后（`agent.ts:696-710`），只要发现新旧工具名列表有增删，还会顺手追加一条 `developer/message` 写明新增或移除了哪些工具；其中**包含新增工具时**（`agent.ts:703-708`）才会附带 `headerSeq` 指向刚刚落盘的 `request/header`（纯删除工具不附带 `headerSeq`），让模型也能从对话轨迹里直接察觉工具变化。

---

### 3.3.3 派生消息与增量缓存：`session.deriveMessages()`

请求头已经记进日志，下一步就要把 `Surface` 上的活跃节点组装成 `messages` 数组——这正是 `buildRequest` 紧接着要调用的 `session.deriveMessages()`（`packages/core/session-store/src/index.ts:583-604`）：

```ts
# packages/core/session-store/src/index.ts:583-604
  583    deriveMessages(): Message[] {
  584      const surface = this.surface
  585      const nodes = surface.nodes
  586      const generation = surface.contentGeneration
  587      if (generation !== this.derivedGeneration) {
  588        this.derived = []
  589        this.derivedNodes = 0
  590        this.derivedGeneration = generation
  591      }
  592      for (const seq of nodes.slice(this.derivedNodes)) {
  593        // Surface sequences are built from this.log — seq is always a valid
  594        // index by construction. The non-null assertion expresses that invariant.
  595        // oxlint-disable-next-line typescript/no-non-null-assertion
  596        const msg = this.deriveEventMessage(this.log[seq]!)
  597        // A surface node is one of the five message-producing types, but an
  598        // empty-content assistant/message (a max-tokens step that hosts only
  599        // usage) derives to null and must not enter the transcript.
  600        if (msg) this.derived.push(msg)
  601      }
  602      this.derivedNodes = nodes.length
  603      return [...this.derived]
  604    }
```

回看第 2 步和第 3 步在这里的差异，就能理解第 2 章的 `contentGeneration` 是怎么让“纯函数派生”和“长会话性能”兼得的：
- **第 2 步（普通追加）**：`surface.contentGeneration` 和上次一模一样，缓存不清空，`nodes.slice(this.derivedNodes)` 只把刚刚新追加的那一两条事件翻译成 `Message` 推入 `this.derived`，前面几十步的消息一概复用；
- **第 3 步（历史刚被第 2 章压缩改写）**：`contentGeneration` 递增了，第 587–591 行立刻把 `derived` 清空、游标 `derivedNodes` 归零，整表按新视图重算一遍；
- 另外注意第 597–600 行的一个小细节：像触发 `max-tokens` 却没有正文、只记录了 token 用量的 `assistant/message`，翻译出来是 `null`，这里会自动过滤掉，避免把空消息发给模型（而失败或重试产生的 `assistant/attempt` 压根不在 `surface.nodes` 中，更不会进到这里）。最后第 603 行返回浅拷贝 `[...this.derived]`，把内部缓存数组隔离开。

---

### 3.3.4 封口出厂：`buildRequest` 对整份请求深度冻结

拿到 `deriveMessages()` 返回的消息列表后，在把请求交出去发给大模型前的最后一刻，`buildRequest` 把整份请求从里到外全部冻结（`packages/core/agent-loop/src/agent.ts:730-747`）：

```ts
# packages/core/agent-loop/src/agent.ts:730-747
  730      // canonicalHeader is shallow; append logs a detached snapshot, not these local values.
  731      deepFreeze(header)
  732      const boundaryMessages = session.deriveMessages()
  733      for (const message of boundaryMessages) {
  734        if (this.frozenMessages.has(message)) continue
  735        deepFreeze(message)
  736        this.frozenMessages.add(message)
  737      }
  738      Object.freeze(boundaryMessages)
  739      const request = markAgentLoopRequest(Object.freeze({
  740        ...header.config,
  741        messages: boundaryMessages,
  742        toolHistory: session.toolHistory(),
  743        ...header.tools !== undefined ? { tools: header.tools } : {},
  744        sessionId: this.session.id,
  745        signal,
  746      }))
  747      return request
```

留意三处细心的收尾设计：
1. **避免重复冻结的开销（第 733–737 行）**：因为 `deriveMessages()` 复用着旧消息对象，这里用 `this.frozenMessages` 记住哪些消息已经冻结过，每步只需递归冻结新加入的那几条；
2. **基线读取同样冻结**：在 `Session` 这一侧，每次 `requestHeader()` 返回历史基线前也会执行 `deepFreeze`（`session-store/src/index.ts:520-527`），防止外部拿到基线引用后原地修改，导致后续 `headerEquals` 比对失真；
3. **唯独不冻结 `signal`**：`AbortSignal` 是运行期取消句柄，其余所有决定模型输入的字段（`header.config`、`messages`、`tools`）全部只读锁死，从源头杜绝“发给模型的字节与日志不一致”。

---

## 3.4 代价、动手验证与下一道关卡

到这里，无论进程重启、从任意历史节点分叉，还是把日志拿到离线环境做回放测试，我们都可以单凭这份只追加日志，分毫不差地重建每一次发给大模型的请求。

这套严格约束也带来了实实在在的代价：
- 插件不能再在发请求前的拦截钩子里顺手改写 `messages`；
- 每一步多了一次 `headerEquals` 对比；
- 所有缓存出来的消息对象都被深度冻结，任何无意间的原地修改都会直接抛错。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证请求重建、深度冻结保护以及 `deriveMessages()` 增量缓存失效逻辑：

```sh
pnpm vitest run packages/core/agent-loop/tests/request-reconstruction.spec.ts packages/core/agent-loop/tests/request-freeze.spec.ts packages/core/session-store/tests/derived-cache.spec.ts
```

<details>
<summary>思考题 1：为什么模型请求失败或重试时落盘的是 <code>assistant/attempt</code>，而不是 <code>assistant/message</code>？</summary>

`assistant/attempt` 不携带 `surfaceOp`，只保存在物理日志中供排查与重放，不会进入 `surface.nodes` 和 `deriveMessages()`。如果直接把失败或重试的残缺输出写成 `assistant/message`，下一次重发请求时模型就会把自己的报错残片当成合法历史读进去，污染推理上下文。

</details>

<details>
<summary>思考题 2：如果 <code>header</code> 一字未变，只是刚做过一次历史压缩，为什么 <code>buildRequest</code> 还要额外写一条 <code>reason: 'series'</code> 的 <code>request/header</code>？</summary>

历史压缩用 `surfaceOp: replace` 改写了模型视角，从这一步起发给模型的消息前缀已经和之前断代（形成新的请求系列）。显式落盘 `reason: 'series'`（或在变化时附带 `startsSeries: true`），可以让日志重放器与缓存统计工具直接按事件定位系列边界，无需逆向猜测上下文何时重置。

</details>

---

至此，日志、逻辑视图与请求重建三道数据地基全部严丝合缝。接下来，我们要直面 Agent 循环里最容易“出事故”的另一半：**当模型真的吐出一批工具调用，而工具要在真实世界里读写文件、执行命令时，人工审批、并发执行、用户取消和进程崩溃会同时袭来。**
