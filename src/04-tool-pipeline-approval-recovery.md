# 第 4 章：工具不是纯函数——审批、并发与崩溃断尾的收口

前两章我们都在和“发给模型的请求”打交道，现在把镜头移到循环的另一半：**模型回复之后，真正动手执行工具的那一段**。

回忆第 1 章最早的实现：拿到模型返回的 `tool-call` 列表后，用一个普通的 `for` 循环从头到尾 `await ctx.tools.execute(...)`，拿到结果就写进日志。在本地玩具脚本里这足够跑通；但一旦工具要操作真实的源码仓库、终端命令或外部 API，这个朴素循环立刻会撞上四堵墙。

---

## 4.1 朴素 `for` 循环在真实世界里遇到的四个麻烦

### 麻烦 1：有些工具不能直接跑，必须先停下来问人

读取文件内容通常可以自动放行，但执行 shell 命令或修改关键文件往往需要用户确认。审批不只是弹一个弹窗那么简单：
- 如果程序刚问完用户、还没拿到回答就挂了，日志里怎么记录？
- 如果允许在对话轮次之外随便发起审批，重启后会留下一条孤零零的“请求审批”记录，谁也说不清它属于哪一步；
- 如果界面没人接管审批请求，或者审批插件本身抛异常了，默认是放行还是拒绝？安全系统必须默认拒绝（fail-closed）；
- 如果用户已经点了“取消本轮”，但两秒后旧的审批窗口又回传了一个“同意”，这个迟到的答案必须作废。

### 麻烦 2：多个独立工具串行太慢，直接并发又会打乱日志顺序

模型经常在一次回复里同时提出 3～5 个工具调用（例如同时读取 4 个不同的文件）。如果按 `for` 循环一个接一个 `await`，总耗时就是所有工具耗时之和；但如果简单套一层 `Promise.all`，谁先跑完谁先写日志，就会把模型原本按顺序提出的 `call_1, call_2, call_3` 写成乱序结果，而且一旦中途被取消，已经跑起来的调用和还没启动的调用会缠成一团。

### 麻烦 3：中途出错、取消或进程被杀，日志会留下“悬空调用”

LLM API 有一条非常严格的协议约束：**只要 `assistant` 消息里发出了一个 `tool-call`，紧随其后的消息里就必须有配对的 `tool-result`；少一个都会被模型提供方直接拒收请求。**

设想模型吐出了 3 个工具调用，`assistant/message` 已经落盘。第 1 个工具跑完了，第 2 个工具跑到一半抛了未捕获异常、用户点了中止，或者整个进程直接崩溃了。此时日志尾部停在半空——第 2 个和第 3 个调用都没有结果。下一次恢复会话再发请求，提供方会直接报错，整条会话彻底卡死。

### 麻烦 4：崩溃恢复时，“没跑”和“跑了但结果未知”绝不能混为一谈

同样是上面那两个缺少结果的调用，它们的现实处境完全不同：
- **第 3 个工具**连 `tool/call` 都没来得及写，根本没启动过——告诉模型“这个工具没启动，可以放心重试”是安全的；
- **第 2 个工具**已经写过 `tool/call` 并且开始执行了，只是结果还没来得及落盘——它可能已经改了文件、发了网络请求，如果恢复时只填一句笼统的“执行失败”，模型很可能盲目再调一次，造成重复副作用。

---

## 4.2 应该怎么设计：先看完整方案全景

把这四个问题放在一起看，核心矛盾非常清晰：**单条工具能不能跑（策略）**、**一批工具怎么并发又不乱序（调度）**、**审批怎么留痕（审计）**、以及**断尾怎么安全补齐（恢复）**，全揉在一个大函数里必乱无疑，必须拆成四个职责分明的层，但用同一条事件日志串起来：

```text
模型返回 [call_1, call_2, call_3]
  │
  ├─ 调度层（batch）：管并发池与提交顺序
  │    1. 按模型顺序逐个记账：先写入 tool/call（拿到 callSeq）
  │    2. 按顺序走每条调用的“准备阶段”（可能需要人工审批）
  │    3. 获准执行的工具体放进并发池重叠运行（受最大并发数限制）
  │    4. 落盘游标 committed 只按模型原序连续推进：
  │       哪怕 call_2 先算完，也要等 call_1 落完 tool/result 再写 call_2
  │
  ├─ 策略流水线（pipeline）：把单条工具拆成三段
  │    prepare（拦截门 → 审批 → 安全守卫）
  │      → 返回明确指令：放行执行 / 已拒绝或取消直接收尾
  │    dispatch（真正并发执行工具体）
  │    complete（后置钩子、内容整理与冻结）
  │
  ├─ 审批服务（user-approval）：成对审计 + 默认拒绝
  │    1. 检查当前是否处于打开的 turn，不在直接报错（绝不产生轮外孤立事件）
  │    2. 先写 approval/asked → 等待回答（或 abort 抢先取消）→ 再写 approval/decided
  │    3. 没人回答、回答非法或回答器抛错，一律按 unavailable（拒绝）收口
  │
  └─ 统一恢复状态机（ToolCallRecovery）：一套折叠逻辑管三种意外
       监听日志里的 assistant/message、tool/call、tool/result：
         - 出现 tool-call → 记入待完成表 pendingCalls
         - 出现 tool/call → 给对应项标上 callSeq（证明“已启动”）
         - 出现匹配的 tool/result → 从 pendingCalls 销账
       一旦发生实时异常、进程崩溃重启、或从打开的轮次分叉：
         - 没有 callSeq → 合成 TOOL_NOT_STARTED（明确告知模型未启动、可重试）
         - 已有 callSeq → 合成 TOOL_OUTCOME_UNKNOWN（明确告知模型结果未知、别盲目重试）
```

花半分钟消化一下这张全景图，你会发现最妙的设计在于**收口的一致性**：
- 正常执行时，`tool/result` 通过 `sourceEventSeqs: [callSeq]` 锚回自己的 `tool/call`；
- 中途用户取消时，已启动的先收尾，还没启动的逐个按序补齐“调度前取消”的结果；
- 无论是实时抛错、进程崩溃后重启，还是从进行中的会话分叉，全都复用**同一套** `ToolCallRecovery` 折叠逻辑来补齐缺失的 `tool/result`，模型提供方永远不会见到悬空调用。

---

## 4.3 落到 DeepSeek Harness 源码里怎么实现

全景清楚了，我们分五小块看 DeepSeek Harness 的真实代码，每一块都不超过二十几行。

### 4.3.1 策略流水线的第一关：`pipeline.prepare`

调度器准备发起一条工具调用时，先把控制权交给 `pipeline.prepare`（`packages/core/tools/src/pipeline.ts:313-331`）：

```ts
# packages/core/tools/src/pipeline.ts:313-331
  313        const carrier = scopeTarget(this.tools, exec.agent)
  314        const gate = await this.ctx.waterfall(
  315          carrier, 'tools/pre-execute', exec,
  316          () => Promise.resolve<PreToolDecision>({ kind: 'allow' }),
  317        )
  318        const askResolution = gate.kind === 'ask'
  319          ? await this.serviceAsk(exec, gate)
  320          : { decision: gate, approvalCancelled: false }
  321        const { decision } = askResolution
  322        if (this.callerCancelled(exec) && askResolution.approvalCancelled) {
  323          return { kind: 'post-result', exec, result: toolAbortedBeforeDispatchResult() }
  324        }
  325        if (decision.kind === 'cancel') {
  326          return { kind: 'post-result', exec, result: toolAbortedBeforeDispatchResult() }
  327        }
  328        const denial = decision.kind === 'allow' ? this.tools.checkGuards(exec) : decision
  329        if (denial !== undefined) {
  330          const { reason: denialReason, info: denialInfo } = denial
  331          return {
```

这段代码的职责一目了然：
1. 先过 `tools/pre-execute` 拦截门，默认放行（`allow`），也可以返回 `ask`、`cancel` 或拒绝；
2. 如果需要询问人工（`gate.kind === 'ask'`），调用 `this.serviceAsk` 进入审批服务；
3. 如果被取消或被拒绝（包括最后的 `checkGuards` 守卫拦截），直接返回 `{ kind: 'post-result', ... }` 跳过工具体执行；只有全部放行，末尾才会返回 `{ kind: 'dispatch', exec }`（`pipeline.ts:344`），交给调度器放进并发池跑 `pipeline.dispatch`。

### 4.3.2 审批闭环：强制轮内成对记录与默认拒绝

进入审批服务后，先看外层入口 `request`（`packages/interaction/user-approval/src/index.ts:243-262`）：

```ts
# packages/interaction/user-approval/src/index.ts:243-262
  243    async request(req: ApprovalRequest): Promise<ApprovalOutcome> {
  244      const session = req.agent.session
  245      if (!this.approvalStateOf(session).turnOpen) {
  246        throw new Error(
  247          'approval.request() outside an open turn: the approval/asked + approval/decided audit pair '
  248          + 'must be turn-enclosed (a bare event between turns is crash-tail garbage on reload). '
  249          + 'Ask from inside the turn that needs the decision.',
  250        )
  251      }
  252      const id = brandString<ApprovalRequestId>(randomUUID())
  253      session.append('approval/asked', {
  254        id,
  255        toolName: req.toolName,
  256        ...req.callId !== undefined ? { callId: req.callId } : {},
  257        ...req.reason !== undefined ? { reason: req.reason } : {},
  258      })
  259      const outcome = await this.decide(req, session)
  260      session.append('approval/decided', { id, outcome })
  261      return outcome
  262    }
```

三个硬保障全在这 20 行里：不在打开的 turn 内直接抛错（第 245 行）；问之前先落 `approval/asked`（第 253 行）；拿到裁决后立刻用同一个 `id` 落 `approval/decided`（第 260 行）。

再看 `decide` 内部最关键的 fail-closed 与取消竞态（`packages/interaction/user-approval/src/index.ts:304-340` 节选）：

```ts
# packages/interaction/user-approval/src/index.ts:304-340（核心片段）
  304      if (this.effectivePolicy(session) === 'never') return 'rejected'
  ...
  314        const answer: Promise<ApprovalOutcome> = Promise.resolve().then(
  315          () => this.ctx.waterfall(
  316            scopeTarget(req.agent, req.agent), 'approval/request', req,
  317            () => Promise.resolve<ApprovalOutcome>('unavailable'),
  318          ),
  319        ).then(
  322          outcome => OUTCOMES.includes(outcome) ? outcome : 'unavailable',
  325          () => 'unavailable',
  326        )
  327        if (signal === undefined) return await answer
  328        return await new Promise<ApprovalOutcome>((resolve) => {
  329          const onAbort = () => {
  330            signal.removeEventListener('abort', onAbort)
  331            resolve('cancelled')
  332          }
  333          signal.addEventListener('abort', onAbort, { once: true })
  334          void answer.then((outcome) => {
  335            signal.removeEventListener('abort', onAbort)
  336            resolve(outcome)
  337          })
  338        })
```

这里有三个非常实用的防御细节：
- 第 304 行：如果策略设为 `'never'`，在派发任何监听器之前直接短路返回 `'rejected'`，防止外部注册的高优先级监听器绕过禁令；
- 第 314-326 行：把分发包进 `Promise.resolve().then(...)`，连同步抛错也能接住，任何异常或非法返回值一律归一为 `'unavailable'`（默认拒绝）；
- 第 328-338 行：把回答和 `signal` 的 `abort` 事件放进同一个 Promise 竞速，一旦取消先触发，后续迟到的 `resolve(outcome)` 自动变成空操作被丢弃。

### 4.3.3 并行执行 + 按序落盘：`commitReady` 与 `BatchSettlement`

调度层（`packages/core/tools/src/batch.ts`）把每个已通过 `prepare` 的工具体扔进 `inFlight` 并发池，完成后把结果填进按模型下标排列的 `slots[index]` 数组。真正负责写日志的 `commitReady` 只有 12 行（`batch.ts:135-146`）：

```ts
# packages/core/tools/src/batch.ts:135-146
  135    const commitReady = async (): Promise<void> => {
  136      while (committed < group.length) {
  137        const slot = slots[committed]
  138        if (slot === undefined) break
  139        const call = group[committed]
  140        const result = await pipeline.complete(slot.exec, slot)
  141        // oxlint-disable-next-line typescript/no-non-null-assertion -- bounded index
  142        settlement.commit(call!.block, result, callSeqs[committed])
  143        concluded ||= result.concludesTurn === true
  144        committed++
  145      }
  146    }
```

每当并发池里任意一个工具结束（`Promise.race(inFlight.values())`），主循环就会调用一次 `commitReady()`：如果排在最前面的 `slots[committed]` 还没就绪，立刻 `break` 停住；一旦它就绪，就把连续已经就绪的一串结果按原本下标依次收口落盘。

落盘本身由 `BatchSettlement` 负责（`packages/core/tools/src/batch.ts:239-265`），保证每条 `tool/result` 都用 `sourceEventSeqs` 指回当初记账的 `tool/call`：

```ts
# packages/core/tools/src/batch.ts:239-265
  239    start(block: ToolCallBlock): SessionSeq | undefined {
  240      if (this.input.log === undefined) return undefined
  241      const { agent, log: { turn, step } } = this.input
  242      // oxlint-disable-next-line typescript/no-non-null-assertion -- ToolBatchInput requires agent whenever log is provided
  243      return agent!.session.append('tool/call', {
  244        turn, step, callId: block.id, name: block.name, arguments: block.arguments,
  245      }).seq
  246    }
  247  
  248    commit(block: ToolCallBlock, result: ToolExecutionResult, callSeq: SessionSeq | undefined): void {
  249      if (this.input.log !== undefined) {
  250        const { agent, log: { turn, step } } = this.input
  251        // oxlint-disable-next-line typescript/no-non-null-assertion -- ToolBatchInput requires agent whenever log is provided
  252        agent!.session.append('tool/result', {
  253          turn, step,
  254          message: createToolResultMessage({ callId: block.id, content: result.content, isError: result.isError }),
  255          ...result.error?.info ? { error: result.error.info } : {},
  256          ...result.meta !== undefined ? { meta: result.meta } : {},
  257        }, {
  258          surfaceOp: 'append',
  259          // oxlint-disable-next-line typescript/no-non-null-assertion -- start records a call seq whenever this batch logs results
  260          sourceEventSeqs: [callSeq!],
  261        })
  262      }
  263      this.results.push({ callId: block.id, result })
  264      this.contexts.push(...result.additionalContexts ?? [])
  265    }
```

### 4.3.4 悬空调用收口：`ToolCallRecovery` 如何区分“没跑”与“结果未知”

看 `packages/core/session/src/repair.ts:116-144`，这个状态机只盯着日志里的四种事件，维护一张 `pendingCalls` 表：

```ts
# packages/core/session/src/repair.ts:116-144
  116    observe(event: SessionEvent): void {
  117      this.last = { seq: event.seq, time: event.time }
  118      switch (event.type) {
  119        case 'turn/start':
  120        case 'turn/end':
  121        case 'step/end':
  122          this.pendingCalls.clear()
  123          break
  124        case 'assistant/message':
  125          for (const block of event.data.message.content) {
  126            if (block.type === 'tool-call') {
  127              this.pendingCalls.set(block.id, { turn: event.data.turn, step: event.data.step })
  128            }
  129          }
  130          break
  131        case 'tool/call': {
  132          const entry = this.pendingCalls.get(event.data.callId)
  133          if (entry) entry.callSeq = event.seq
  134          break
  135        }
  136        case 'tool/result': {
  137          const callId = event.data.message.source.callId
  138          const entry = this.pendingCalls.get(callId)
  139          if (event.surfaceOp === 'append' && entry !== undefined
  140            && entry.turn === event.data.turn && entry.step === event.data.step) {
  141            this.pendingCalls.delete(callId)
  142          }
  143          break
  144        }
```

关键就在第 127 行与第 133 行的配合：
- 模型刚输出 `assistant/message` 时，`pendingCalls` 里记下了 `callId`，此时 `callSeq` 是空的；
- 一旦真正开始执行并落盘 `tool/call`，第 133 行补上了 `entry.callSeq = event.seq`；
- 等匹配的 `tool/result` 追加进来，第 141 行把它从表里删掉。

因此，在输出合成结果时（`repair.ts:169-196`），只需要判断 `const started = callSeq !== undefined`：
- `started === false` → 生成 `TOOL_NOT_STARTED` 错误结果（不带 `sourceEventSeqs`），文案明确告知模型工具没启动过；
- `started === true` → 生成 `TOOL_OUTCOME_UNKNOWN` 错误结果，并带上 `sourceEventSeqs: [callSeq]`，提醒模型不要盲目重试。

### 4.3.5 挂回主循环：实时失败如何即时补盘

在 `agent.ts` 的 `turn()` 主循环里，每当写入 `step/start`，立刻挂上一个 `ToolCallRecovery` 实例监听 `session/event`；如果这一步中途抛错，在重新抛出之前把未销账的调用一次性补齐（`packages/core/agent-loop/src/agent.ts:366-377`）：

```ts
# packages/core/agent-loop/src/agent.ts:366-377
  366          } catch (error: unknown) {
  367            try {
  368              for (const event of toolRecovery.results()) {
  369                this.session.append('tool/result', event.data, {
  370                  surfaceOp: 'append',
  371                  ...event.sourceEventSeqs === undefined ? {} : { sourceEventSeqs: event.sourceEventSeqs },
  372                })
  373              }
  374            } catch (recoveryError: unknown) {
  375              throw new AggregateError([error, recoveryError], 'Step failed and its pending tool results could not be recorded', { cause: error })
  376            }
  377            throw error
```

崩溃重启后的恢复流程（`interruptedTurnClosers`）和会话分叉（`buildForkSeed`）调用的也是这同一个 `ToolCallRecovery`，确保在线异常处理和离线崩溃恢复的语义完全一致。

---

## 4.4 代价与下一步：步内已闭环，但步前入口还在漂移

这一套工具与恢复体系当然有自己的成本：
- 每条工具调用至少写入 2 条事件（`tool/call` 与 `tool/result`），若走人工审批再加 2 条；
- 并发调度因为坚持按模型顺序落盘，排在前面的慢工具会阻塞排在后面已完成结果的写入（尽管它们的执行过程本身仍然并发重叠）；
- `ToolCallRecovery` 依赖从 step 开始连续监听每一条 `session/event`，漏掉任何一条都会导致待完成计数失真。

现在，**进入一步之后**的所有关键动作——请求重建、视图改写、工具审批并发、异常断尾修复——全都站稳了。接下来我们往回退半步，把视线移到**进入一步之前**：如果运行中途有插件热更新了工具列表，或者用户在 Agent 正忙着跑步骤时中途插了新话，怎么保证这一步的“输入”不会在半路被改乱、也不会在重启时弄丢？
