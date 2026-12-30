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

全景图已经搭好，现在我们用一个连贯的三幕小场景，**按发一次请求的真实先后顺序**，把 DeepSeek Harness 的源码拆成四小段跟拍到底：

> - **第 1 步（全新对话）**：刚启动会话，带着 3 个工具第一次发请求；
> - **第 2 步（正常续跑）**：工具配置和历史视图都没变，只是日志末尾多了一条工具结果；
> - **第 3 步（重启恢复）**：进程意外重启后重新加载这份日志，且恢复前刚做过一次历史压缩或增删了工具。

下面顺着每一步真正执行的顺序，看请求是怎么一步步被锁成“日志纯函数”的。

---

### 2.3.1 准备配置：`prepareRequest` 把 `agent/request` 锁死在“只调参数”

每一步正式构造请求前，主循环先调用 `prepareRequest` 敲定本次调用的模型与采样参数。这里也是旧扩展钩子 `agent/request` 唯一还能触碰的地方（`packages/core/agent-loop/src/agent.ts:628-645`）：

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

把这 18 行和 2.1 节的隐患对照着看，每一句都在堵后门：
- **从日志里续接参数（第 629–634 行）**：第 1 步还没记过请求头，所以只从构造参数 `this.options.maxTokens` 起步；到了第 2 步，控制参数直接从 `session.requestHeader()` 折叠出的历史快照里读回，克隆后再冻结成 `seedConfig` 交给 `agent/request`——注意传进去的根本没有 `messages`，拦截器想偷偷改消息都拿不到引用；
- **锁死模型身份（第 640–645 行）**：如果某个插件返回了一个新对象、试图在半路偷换 `provider`、`model` 或 `reasoningEffort`，这里会当场抛错拦截，强制要求模型切换必须在步前显式完成。目前 `agent/request` 本身也已标为 `@deprecated`，插件想往对话里加内容必须走步前钩子或正规事件写入日志。

---

### 2.3.2 记录请求头：`buildRequest` 如何判断什么时候落盘 `request/header`

配置敲定、本步的新用户消息也已写入日志后，主循环进入 `buildRequest`。发请求前最核心的动作，是把本次实际要用的模型配置、适配器默认项和工具 schema 规范化成一份 `header`，再和日志里折叠出的基线 `baseline` 做比对（`packages/core/agent-loop/src/agent.ts:670-696`）：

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

把我们开头设定的三幕场景代入这段 `if / else if`，四种 `reason` 立刻活了起来：
- **第 1 步（全新对话）**：`this.requestHeaderLogged` 为假，日志里也还没有任何历史 `baseline`，于是第 682 行写入 `reason: 'initial'` 的首份完整快照，并把 `requestHeaderLogged` 置真；
- **第 2 步（正常续跑）**：`requestHeaderLogged` 为真，`headerEquals(baseline, header)` 相等，且 `startsSeries` 为假——三个分支全部跳过，零冗余落盘；
- **第 3 步（重启恢复，或中途增删了工具 / 做过压缩）**：
  - 进程刚重启后的第一步，`requestHeaderLogged` 重新为假，但日志里已经有旧 `baseline`，于是自动记下 `reason: 'resume'`（若重启后第一步前刚做过压缩，还会顺带标上 `startsSeries: true`）；
  - 如果运行中途增删了工具或改了采样参数，`!headerEquals(baseline, header)` 触发 `reason: 'change'`；
  - 如果配置和工具一字没变，仅仅是底层消息视图换代了（`startsSeries` 为真），第 695 行仍会落盘 `reason: 'series'`，告诉重放器这里开启了一段新的消息序列。

紧跟在这段之后（`agent.ts:697-711`），只要发现新旧工具名列表有增删，还会顺手追加一条 `developer/message` 写明新增或移除了哪些工具，并用 `headerSeq` 指向刚刚落盘的 `request/header`，让模型也能从对话轨迹里直接察觉工具变化。

---

### 2.3.3 派生消息与增量缓存：`session.deriveMessages()`

请求头已经记进日志，下一步就要把日志里的历史消息组装成 `messages` 数组——这正是 `buildRequest` 紧接着要调用的 `session.deriveMessages()`（`packages/core/session-store/src/index.ts:582-603`）：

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

回看第 2 步和第 3 步在这里的差异，就能理解这 22 行是怎么兼顾“纯函数语义”与“长会话性能”的：
- **第 2 步（普通追加）**：`surface.contentGeneration` 和上次一模一样，缓存不清空，`nodes.slice(this.derivedNodes)` 只把刚刚新追加的那一两条事件翻译成 `Message` 推入 `this.derived`，前面几十步的消息一概复用；
- **第 3 步（历史被压缩改写）**：底层视图的版本号 `contentGeneration` 递增了，第 586–590 行立刻把 `derived` 清空、游标 `derivedNodes` 归零，整表按新视图重算一遍；
- 另外注意第 596–599 行的一个小细节：像触发 `max-tokens` 却没有正文、只记录了 token 用量的 `assistant/message`，翻译出来是 `null`，这里会自动过滤掉，避免把空消息发给模型。最后第 602 行返回浅拷贝 `[...this.derived]`，把内部缓存数组隔离开。

---

### 2.3.4 封口出厂：`buildRequest` 对整份请求深度冻结

拿到 `deriveMessages()` 返回的消息列表后，在把请求交出去发给大模型前的最后一刻，`buildRequest` 把整份请求从里到外全部冻结（`packages/core/agent-loop/src/agent.ts:731-748`）：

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

留意三处细心的收尾设计：
1. **避免重复冻结的开销（第 734–738 行）**：因为 `deriveMessages()` 复用着旧消息对象，这里用 `this.frozenMessages` 记住哪些消息已经冻结过，每步只需递归冻结新加入的那几条；
2. **基线读取同样冻结**：在 `Session` 这一侧，每次 `requestHeader()` 返回历史基线前也会执行 `deepFreeze`（`session-store/src/index.ts:520-527`），防止外部拿到基线引用后原地修改，导致后续 `headerEquals` 比对失真；
3. **唯独不冻结 `signal`**：`AbortSignal` 是运行期取消句柄，其余所有决定模型输入的字段（`header.config`、`messages`、`tools`）全部只读锁死，从源头杜绝“发给模型的字节与日志不一致”。

---

## 2.4 锁死请求纯函数之后的代价与新问题

到这里，无论进程重启、从任意历史节点分叉，还是把日志拿到离线环境做回放测试，我们都可以单凭这份只追加日志，分毫不差地重建每一次发给大模型的请求。

当然，这套严格约束也带来了实实在在的代价：
- 插件不能再在发请求前的拦截钩子里顺手改写 `messages`；
- 每一步多了一次 `headerEquals` 对比；
- 所有缓存出来的消息对象都被深度冻结，任何无意间的原地修改都会直接抛错。

但最棘手的新矛盾还在后面。上面 `deriveMessages()` 里你已经瞥见了 `this.surface` 和 `contentGeneration` 这两个名字——先别急着深究它们，先想想一个任何用过编码 Agent 的人都必然会撞上的现实麻烦：**我们的日志是“只追加、永不删”的，而发给模型的消息又是直接从日志派生出来的。如果一个复杂任务连续跑了四五十步，上下文窗口快被撑爆了，我们该怎么把旧对话“变短”？**

这就是第 3 章要解决的核心难题。
