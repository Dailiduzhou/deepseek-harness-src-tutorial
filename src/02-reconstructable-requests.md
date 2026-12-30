# 第 2 章：别让请求在内存里“走样”——把每次 LLM 请求变成日志的纯函数

上一章我们跑通了最朴素的循环：把用户消息、模型回复、工具调用和结果不断追加进 `Session` 日志，每一步调用 `session.deriveMessages()` 组装消息列表发给大模型。

看起来“日志就是一切”的原则已经立住了。但只要我们往这个最小循环上叠加两个真实需求——**给系统加插件扩展**，以及**进程重启后接着跑（resume）或从历史分叉（fork）**——就会发现日志里记录的东西和真正发出去的 HTTP 请求悄悄对不上号了。

---

## 2.1 当扩展点和重启把“日志即真相”撕开两道口子

在实际开发 Agent 框架时，几乎都会提供一个“发请求前拦截一下”的扩展钩子（在 DeepSeek Harness 里是一条串行流水线式的拦截链，叫做 `agent/request`）。最初引入它很自然：比如某个插件想临时改一下 `maxTokens`，或者往消息列表末尾塞一条当前时间提醒。

问题恰恰出在“顺手改一下消息”上：

1. **内存里偷偷改了消息，日志里却毫无记录**。  
   如果拦截器拿到拼好的 `request` 对象后，直接往 `request.messages` 里插了一条消息、或者删改了某条历史消息的内容，这个改动只存在于当前这次内存调用里。模型确实看到了这段内容并据此做出了决策，但磁盘上的 Session 日志里根本没有这条记录。事后做排查、回放测试（replay）或者审计时，你会看到模型凭空做出一个无法解释的动作——因为触发它的输入从未落盘。
2. **模型配置与工具清单只活在内存里**。  
   回忆第 1 章我们拆解过的 LLM API 请求：发给模型的除了 `messages`，还有**模型与采样参数**以及**当时暴露给模型的全部 `tools` 定义**。在最初的实现里，这些信息是每一步临时从启动选项和内存注册表里现拼出来的，从来没有写进日志。一旦进程重启后再恢复会话，或者把一份日志拷贝到另一台机器上复现 bug，你根本无法还原“第 5 步发请求时，模型看到的到底是哪几个工具、用的哪个模型和什么采样参数”。

还有第三个更隐蔽的边界问题：如果外部在当前步准备请求的异步间隙里，往会话里静默注入了一条新消息，而我们没有一个明确的同步“截断线”，这条刚进来的消息就可能滑进当前步的请求里，导致日志里标记的“一步开始”和实际发出去的输入错位。

归根结底，只要**发给模型的任何字节可以不经过日志就凭空出现**，那么“日志即真相”就只是一句空话。

---

## 2.2 应该怎么设计：先看完整方案全景

要把每一次 LLM 请求彻底变成日志的纯函数（意思是：**只要给定同一份日志，不需要外部内存状态，就能算出完全一致的请求内容**），我们需要在数据流上立起四道护栏。先不看代码，把整张图在脑子里拼完整：

```text
[准备一步的边界]
   1. 确定本步使用的模型与控制参数，把拦截钩子限制为“只许调配置，不许碰消息和模型身份”
   2. 写入 step/start，作为本步输入的同步截断线（之后新来的消息只能等下一步）
   3. 把本步实际要发的请求头（模型、采样参数、工具列表）规范化为 header：
        - 对比日志里上一次记下的基线（baseline）
        - 首次发送、进程恢复、内容有变、或消息序列换代时 → 追加一条 request/header 事件
        - 如果完全没变 → 跳过写入，不刷无意义重复记录
        - 如果工具列表相比上一次有增删 → 额外记一条工具变更消息进日志，模型也能明确感知
   4. 从日志派生出 messages（内部带增量缓存），把 header、messages 和整个 request 全部深度冻结
        - 下游适配器只能只读消费，任何企图原地修改对象的代码直接报错
```

这里有三个设计上的取舍值得提前想明白：

- **为什么请求头变化时直接写全量快照，而不是只写“差异补丁（delta）”？**  
  理论上可以只记录“这次相比上次改了哪个字段”来省一点磁盘空间。但实际上，模型配置和工具列表并不是每条消息都会剧烈变动；维护一套增量 diff、补丁回放和失败兜底逻辑，反而让日志重放器复杂一大截。直接只在变化时记录一份完整的 `request/header` 快照，读取当前请求头只需要折叠出最后一条快照即可，简单得多。
- **为什么既要限制拦截钩子，还要在发请求前做深度冻结（`deepFreeze`）？**  
  只靠文档约定“下游不要改 `messages`”在多人协作或第三方插件生态里是守不住的。把 `messages` 和 `header` 冻结成只读对象，任何不小心执行原地修改（例如 `request.messages.push(...)`）的代码都会在测试阶段立刻抛出异常，而不是静默制造日志与真实请求的偏差。
- **每次都从日志派生 `messages`，会话长了会不会很慢？**  
  如果一条会话有 500 条事件，每走一步就从第 0 条重新翻译到第 500 条，确实浪费算力。解决办法很简单：**按日志视图的版本号（`contentGeneration`）做增量缓存**——只要旧历史没被改写过，缓存就记住上次算到第几个位置，这一步只把新追加的那一两条事件翻译成消息拼到缓存末尾；一旦旧历史发生改写（下一章会看到），版本号加一，缓存整表清空重算。

---

## 2.3 落到 DeepSeek Harness 源码里怎么实现

全景图清楚了，我们把 DeepSeek Harness 中对应的实现拆成四小段，逐段对照着看。

### 2.3.1 收窄 `agent/request`：只允许调整控制参数，锁死模型身份

每一步发请求前，主循环先调用 `prepareRequest` 准备本次的模型配置。注意看它如何把 `agent/request` 拦截链限制在安全范围内（`packages/core/agent-loop/src/agent.ts:628-645`）：

```ts
# packages/core/agent-loop/src/agent.ts:628-645
  628      const maxTokens = this.options.maxTokens
  629      const persisted: Partial<LlmCallConfig> = this.requestHeaderLogged
  630        // oxlint-disable-next-line typescript/no-non-null-assertion -- the instance logged the header it now folds
  631        ? requestProposal(session.requestHeader()!)
  632        : maxTokens === undefined ? {} : { maxTokens }
  633      const { provider: _provider, model: _model, reasoningEffort: _effort, ...controls } = persisted
  634      const seedConfig = deepFreeze(structuredClone({ ...controls, ...selection }))
  635      const proposedConfig = await this.dispatch.waterfall(
  636        'agent/request', { turn, step, signal },
  637        () => Promise.resolve(seedConfig),
  638      )
  639      signal.throwIfAborted()
  640      if (proposedConfig.provider !== selection.provider || proposedConfig.model !== selection.model) {
  641        throw new Error(`agent "${this.id}": agent/request proposed "${proposedConfig.provider}/${proposedConfig.model}" after step preparation fixed "${selection.provider}/${selection.model}"; use agent.model.select() before step preparation`)
  642      }
  643      if (proposedConfig.reasoningEffort !== selection.reasoningEffort) {
  644        throw new Error(`agent "${this.id}": agent/request proposed reasoning effort "${proposedConfig.reasoningEffort ?? 'adapter default'}" after step preparation fixed "${selection.reasoningEffort ?? 'adapter default'}"; use agent.model.select() before step preparation`)
  645      }
```

拆开看这 18 行：
- **第 629-634 行**：一旦当前进程记过一次 `request/header`，后续步骤的控制参数种子直接从 `session.requestHeader()` 读回，并克隆后冻结再交给 `agent/request`——它根本拿不到 `messages`，只能看到配置对象；
- **第 640-645 行**：即便某个监听器返回了篡改过 `provider`、`model` 或 `reasoningEffort` 的新配置对象，这里也会当场抛错拒绝。目前 `agent/request` 本身也已标为 `@deprecated`，插件想往上下文加内容必须走步前钩子或正规日志事件。

### 2.3.2 落盘 `request/header`：四种记录时机与基线去重

参数就绪、本步的新用户消息也全部落盘后，主循环进入 `buildRequest`。第一件事就是把本次实际要用的配置和工具 schema 整理成规范化的 `header`，再和日志里折叠出的基线 `baseline` 对比（`packages/core/agent-loop/src/agent.ts:670-696`）：

```ts
# packages/core/agent-loop/src/agent.ts:670-696
  670      const surfaceGeneration = session.surface.contentGeneration
  671      const header = canonicalHeader({
  672        config,
  673        ...preparedCall === undefined ? {} : { adapterDefaults: preparedCall.adapterDefaults },
  674        ...tools.length > 0 ? { tools } : {},
  675      })
  676      const baseline = this.session.requestHeader()
  677      const startsSeries = startsRequestSeries
  678        || this.requestSurfaceGeneration !== surfaceGeneration
  679      let headerSeq: SessionSeq | undefined
  680      if (!this.requestHeaderLogged) {
  681        // Compaction during the first resumed pre-step must still mark a new series.
  682        headerSeq = this.session.append('request/header', {
  683          header,
  684          reason: baseline === undefined ? 'initial' : 'resume',
  685          ...startsSeries ? { startsSeries: true } : {},
  686        }).seq
  687        this.requestHeaderLogged = true
  688      } else if (baseline === undefined || !headerEquals(baseline, header)) {
  689        headerSeq = this.session.append('request/header', {
  690          header,
  691          reason: 'change',
  692          ...startsSeries ? { startsSeries: true } : {},
  693        }).seq
  694      } else if (startsSeries) {
  695        this.session.append('request/header', { header, reason: 'series' })
  696      }
```

这里的 `if / else if` 清晰地分出了四种落盘原因（`reason`）：
- **`initial` / `resume`**（第 680-687 行）：当前进程实例第一次发请求。如果日志里此前从未有过基线，记 `initial`；如果日志里已经有过历史基线，说明这是一次重启恢复，记 `resume`；
- **`change`**（第 688-693 行）：配置或工具定义发生了变化（`!headerEquals(baseline, header)`），记录新的全量快照；
- **`series`**（第 694-696 行）：配置和工具一字未变，但底层消息视图换代了（`startsSeries` 为真，例如刚刚做过历史压缩），仍然落盘标记这里开启了新的请求系列；
- 如果这几个条件全都不满足，就说明沿用上一个基线即可，不写冗余事件。

紧接着（`agent.ts:697-711`），如果 `baseline` 与新 `header` 的工具名集合有增删，还会追加一条 `developer/message` 显式把工具增减记录进对话轨迹，并用 `headerSeq` 指回刚写好的那条 `request/header`。

### 2.3.3 派生消息并全部冻结

在 `buildRequest` 的收尾（`packages/core/agent-loop/src/agent.ts:731-748`），把 `header`、从日志派生的 `boundaryMessages` 和整个 `request` 依次封死：

```ts
# packages/core/agent-loop/src/agent.ts:731-748
  731      // canonicalHeader is shallow; append logs a detached snapshot, not these local values.
  732      deepFreeze(header)
  733      const boundaryMessages = session.deriveMessages()
  734      for (const message of boundaryMessages) {
  735        if (this.frozenMessages.has(message)) continue
  736        deepFreeze(message)
  737        this.frozenMessages.add(message)
  738      }
  739      Object.freeze(boundaryMessages)
  740      const request = markAgentLoopRequest(Object.freeze({
  741        ...header.config,
  742        messages: boundaryMessages,
  743        toolHistory: session.toolHistory(),
  744        ...header.tools !== undefined ? { tools: header.tools } : {},
  745        sessionId: this.session.id,
  746        signal,
  747      }))
  748      return request
```

注意第 735 行的小优化：`this.frozenMessages` 记录已经冻结过的消息引用，避免每一步都对前面几百条老消息重复执行递归 `deepFreeze`。而在 `Session` 一侧，读取 `requestHeader()` 时同样在返回前调用了 `deepFreeze`（`session-store/src/index.ts:520-527`），确保调用方拿到基线引用后也无法原地篡改。

### 2.3.4 增量缓存的消息派生：`deriveMessages()`

最后看 `session.deriveMessages()` 是如何在“纯函数派生”和“不重复翻译历史”之间取得平衡的（`packages/core/session-store/src/index.ts:582-603`）：

```ts
# packages/core/session-store/src/index.ts:582-603
  582    deriveMessages(): Message[] {
  583      const surface = this.surface
  584      const nodes = surface.nodes
  585      const generation = surface.contentGeneration
  586      if (generation !== this.derivedGeneration) {
  587        this.derived = []
  588        this.derivedNodes = 0
  589        this.derivedGeneration = generation
  590      }
  591      for (const seq of nodes.slice(this.derivedNodes)) {
  592        // Surface sequences are built from this.log — seq is always a valid
  593        // index by construction. The non-null assertion expresses that invariant.
  594        // oxlint-disable-next-line typescript/no-non-null-assertion
  595        const msg = this.deriveEventMessage(this.log[seq]!)
  596        // A surface node is one of the five message-producing types, but an
  597        // empty-content assistant/message (a max-tokens step that hosts only
  598        // usage) derives to null and must not enter the transcript.
  599        if (msg) this.derived.push(msg)
  600      }
  601      this.derivedNodes = nodes.length
  602      return [...this.derived]
  603    }
```

读懂这 20 行就能明白缓存是如何工作的：
- 正常对话不断往后追加时，`surface.contentGeneration` 保持不变，`for` 循环只扫描上次没处理过的新节点 `nodes.slice(this.derivedNodes)`；
- 某些特殊事件（比如触发 `max-tokens` 但没输出任何内容、只带了用量统计的 `assistant/message`）会派生为 `null`，第 599 行自动跳过，不让空消息污染模型输入；
- 第 602 行返回一个浅拷贝数组 `[...this.derived]`，配合外层的 `Object.freeze`，既保护了内部缓存数组，又复用了每条已经冻结的消息对象。

---

## 2.4 锁死请求纯函数之后的代价与新问题

到这里，无论进程重启、从任意历史节点分叉，还是把日志拿到离线环境做回放测试，我们都可以单凭这份只追加日志，分毫不差地重建每一次发给大模型的请求。

当然，这套严格约束也带来了实实在在的代价：
- 插件不能再在发请求前的拦截钩子里顺手改写 `messages`；
- 每一步多了一次 `headerEquals` 对比；
- 所有缓存出来的消息对象都被深度冻结，任何无意间的原地修改都会直接抛错。

但最棘手的新矛盾还在后面。上面 `deriveMessages()` 里你已经瞥见了 `this.surface` 和 `contentGeneration` 这两个名字——先别急着深究它们，先想想一个任何用过编码 Agent 的人都必然会撞上的现实麻烦：**我们的日志是“只追加、永不删”的，而发给模型的消息又是直接从日志派生出来的。如果一个复杂任务连续跑了四五十步，上下文窗口快被撑爆了，我们该怎么把旧对话“变短”？**

这就是第 3 章要解决的核心难题。
