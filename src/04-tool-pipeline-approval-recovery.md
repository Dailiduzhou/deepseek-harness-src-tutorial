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

```mermaid
flowchart TD
    M["模型返回 assistant/message\n[call_1, call_2, call_3]"] --> B1["1. 调度层 batch：按模型顺序记 tool/call\n保存各自 callSeq"]
    B1 --> P["2. 策略流水线 pipeline.prepare (按序串行)\ntools/pre-execute 拦截门 → guards"]
    P -- "需要人工确认 (ask)" --> A["审批服务 ApprovalService\n校验 turnOpen → 写 approval/asked\n默认拒绝 / abort 竞速 → 写 approval/decided"]
    A --> P2{"准入结果"}
    P -- "直接放行 / 拒绝 / 取消" --> P2
    P2 -- "dispatch" --> D["3. 并发池 inFlight：pipeline.dispatch\n受 maxParallelToolCalls 限制，结果写入 slots[i]"]
    P2 -- "post-result / final-result" --> S["跳过工具体，直接写入 slots[i]"]
    D --> C["4. 有序落盘 commitReady (游标 committed)\npipeline.complete → 写 tool/result (sourceEventSeqs: [callSeq])"]
    S --> C
    M -. "边跑边监听 session/event" .-> R["统一恢复状态机 ToolCallRecovery\n实时异常 / 崩溃重启 / 分叉补齐\n无 callSeq → TOOL_NOT_STARTED\n有 callSeq → TOOL_OUTCOME_UNKNOWN"]
```

花半分钟消化一下这张全景图，你会发现最妙的设计在于**收口的一致性**：
- 正常执行时，`tool/result` 通过 `sourceEventSeqs: [callSeq]` 锚回自己的 `tool/call`；
- 中途用户取消时，已启动的先收尾，还没启动的逐个按序补齐“调度前取消”的结果；
- 无论是实时抛错、进程崩溃后重启，还是从进行中的会话分叉，全都复用**同一套** `ToolCallRecovery` 折叠逻辑来补齐缺失的 `tool/result`，模型提供方永远不会见到悬空调用。

---

## 4.3 落到 DeepSeek Harness 源码里怎么实现

光看全景图还不够扎实。为了把这几层如何咬合看得清清楚楚，我们设想一个具体的运行时场景，**按真实执行的时间顺序从头跟拍到尾**：

> 假设模型在一次回复里同时吐出了 3 个调用：
> - 三个都属于显式声明了**并发安全**的只读工具（`pipeline.ts:170-175` 规定只有分类器明确返回 `true` 才能并行）：`call_1`（读大文件，耗时较长）、`call_2`（读受保护路径，命中策略需要人工审批）、`call_3`（读小文件，很快返回）；
> - 同时别忘了还有另一类**非并发安全（排他）工具**，例如持久 shell `bash`（`packages/shell/tool-bash-persistent/src/index.ts:417-441` 未声明并发安全）——一旦批次里夹杂了 `bash`，批调度器会自动在它前后切出独立的串行执行组（排他屏障），等前面的并行组全部落盘后再独占运行 `bash`，之后才启动后面的并行组（参见 `packages/core/agent-loop/tests/tool-calls.spec.ts:145`）。

接下来顺着这三个并行组内调用（`call_1`、`call_2`、`call_3`）的生命周期，分四步看 DeepSeek Harness 的真实代码是怎么一步步接力处理的。

---

### 4.3.1 入口记账与准入准备：先落 `tool/call`，再走 `pipeline.prepare`

模型返回 `assistant/message` 后，主循环把 `[call_1, call_2, call_3]` 交给 `ctx.tools.execute`，进入批调度器（`packages/core/tools/src/batch.ts`）。

这里有一个很容易被忽略、但对容错至关重要的先后顺序：**调度器不是等工具真正跑起来才写日志，而是在进入准备阶段之前，就先按模型顺序调用 `BatchSettlement.start` 写入 `tool/call`，并把日志返回的序号存进 `callSeqs[index]`**。这样做有两个好处：第一，万一后续在审批等待或准备阶段发生崩溃，日志里已经留下了“该调用已进入处理流程”的明确痕迹；第二，提前拿到 `callSeq`，后面写入 `tool/result` 时就能精准指回它。

记完账后，调度器**按模型顺序逐个调用 `pipeline.prepare`**。注意：虽然工具体本身可以并发跑，但准备阶段是串行有序推进的——否则 3 个工具同时弹出 3 个审批窗口、或者前一个工具已经触发取消而后面的还在弹审批，交互和状态都会彻底失控。

看 `pipeline.prepare` 里决定一条调用“放行、询问还是拦下”的核心分流（`packages/core/tools/src/pipeline.ts:313-328`）：

```ts
# packages/core/tools/src/pipeline.ts:313-328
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
```

顺着这 16 行把我们的例子代入进去：
- **`call_1`（读文件）** 进来后，`tools/pre-execute` 拦截链默认返回 `{ kind: 'allow' }`，跳过审批、再过一遍 `checkGuards` 也没被拒，函数末尾就会返回 `{ kind: 'dispatch', exec }`——意思是告诉调度器：“准入通过，可以放进并发池跑真正的工具体了。”
- 如果某条调用在拦截门里被取消（第 322–327 行）或在 `checkGuards` 被拒（第 328 行之后包装成错误结果），`prepare` 会直接返回 `{ kind: 'post-result', exec, result }`，完全跳过工具体执行，直接等待按序落盘。
- **`call_2`（读受保护路径）** 则在第 314 行被权限规则拦下，拦截链返回 `{ kind: 'ask', ... }`，于是第 319 行停下来调用 `this.serviceAsk(exec, gate)`，把流程交给了审批服务。

---

### 4.3.2 审批闭环：`ApprovalService` 如何做到成对留痕、默认拒绝与防迟到

现在镜头切进 `call_2` 触发的审批服务（`packages/interaction/user-approval/src/index.ts`）。

把“问用户同不同意”放进生产环境，最怕三种意外：在没有打开对话轮次时乱发审批留下孤儿事件；没有任何弹窗接管或者弹窗报错时误放行；用户已经点了取消，但过两秒旧弹窗又传来一个“同意”。

先看外层入口 `request` 是怎么把“轮内约束”和“成对审计”钉死的（`user-approval/src/index.ts:243-262`）：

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

这里的顺序不能倒置：
1. **第 245 行先验 `turnOpen`**：把审批严格关在已打开的 turn 边界内。否则一旦进程崩溃重启，两轮对话之间多出一条孤立的 `approval/asked`，恢复逻辑根本不知道该归属哪一轮。
2. **第 252–260 行成对落盘**：生成唯一 `id`，问人之前先写 `approval/asked`，等 `decide()` 返回最终裁决后，再用同一个 `id` 写 `approval/decided`。哪怕审批中途进程被杀，日志里也能一眼看出有一条尚未决断的审批请求。

真正等待用户回答的 `decide()`（`user-approval/src/index.ts:296-346`）则藏着三道务实的防御：
- **策略硬短路**：如果当前会话的审批策略是 `'never'`，在分发给任何外部监听器**之前**就直接返回 `'rejected'`（第 302 行）——这样做是为了防止后面注册的高优先级监听器抢先插队放行。
- **异常与非法值默认拒绝（fail-closed）**：审批分发被包在 `Promise.resolve().then(() => this.ctx.waterfall(..., 'approval/request', ..., () => Promise.resolve('unavailable')))` 里，连同步抛错也能接住；下游无论没人接管、抛出异常，还是返回了词表之外的奇怪字符串，一律归一为 `'unavailable'`（拒绝），绝不把失败错误地当成放行。
- **与取消信号竞速，迟到答案自动作废**：`decide()` 用 `new Promise` 把 `answer` 和 `req.signal` 的 `abort` 事件放进同一场竞速（`user-approval/src/index.ts:326-338`）：

```ts
# packages/interaction/user-approval/src/index.ts:326-338
  326        return await new Promise<ApprovalOutcome>((resolve) => {
  327          const onAbort = () => {
  328            signal.removeEventListener('abort', onAbort)
  329            resolve('cancelled')
  330          }
  331          signal.addEventListener('abort', onAbort, { once: true })
  332          void answer.then((outcome) => {
  333            signal.removeEventListener('abort', onAbort)
  334            // After an abort won the race this resolve is a settled-promise no-op:
  335            // the late answer is discarded by construction.
  336            resolve(outcome)
  337          })
  338        })
```

因为一个 Promise 一旦 settled 就不可再改，只要用户先点了取消，`onAbort` 立刻以 `'cancelled'` 胜出并释放等待；两秒后旧 UI 弹窗哪怕再传回一个 `'allowed-once'`，第 336 行的 `resolve(outcome)` 也只是空操作，迟到的批准绝不会让已取消的 `call_2` 偷偷启动。

---

### 4.3.3 并发执行与按序落盘：`inFlight` 并发池如何配合 `commitReady`

回到我们的 3 个调用。假设用户批准了 `call_2`，随后 `call_3` 也顺利通过 `prepare`。现在三个调用都拿到了 `{ kind: 'dispatch', exec }`，镜头切回批调度器（`packages/core/tools/src/batch.ts`）。

调度器把它们各自的 `pipeline.dispatch(exec)` 扔进并发池 `inFlight`（受 `maxParallelToolCalls` 上限控制），三个工具体开始**真正并发地重叠执行**。每个调用结束时，只做一件事：把自己的结果放进按模型下标排好的槽位数组 `slots[index]`，**绝不直接写日志**。

谁来写日志？每次并发池里有任意一个调用完成（`await Promise.race(inFlight.values())`），调度器就调用一次 `commitReady()`。让我们把三个并发安全只读调用的完成时间代入下面这 12 行代码里走一遍（`packages/core/tools/src/batch.ts:134-145`）：

```ts
# packages/core/tools/src/batch.ts:134-145
  134    const commitReady = async (): Promise<void> => {
  135      while (committed < group.length) {
  136        const slot = slots[committed]
  137        if (slot === undefined) break
  138        const call = group[committed]
  139        const result = await pipeline.complete(slot.exec, slot)
  140        // oxlint-disable-next-line typescript/no-non-null-assertion -- bounded index
  141        settlement.commit(call!.block, result, callSeqs[committed])
  142        concluded ||= result.concludesTurn === true
  143        committed++
  144      }
  145    }
```

看看游标 `committed` 是怎么把“乱序完成”整理成“严格有序落盘”的：
1. **第 10ms**：`call_3` 最快读完小文件，填入 `slots[2]`。`commitReady()` 启动，检查 `slots[0]`（`call_1`）还是 `undefined`，第 137 行直接 `break`——`call_3` 乖乖在槽位里等着，绝不抢跑；
2. **第 50ms**：`call_1` 读完大文件，填入 `slots[0]`。`commitReady()` 跑完 `pipeline.complete` 并把 `call_1` 落盘，`committed` 推进到 `1`，一看 `slots[1]`（`call_2`）还空着，再次 `break`；
3. **第 120ms**：`call_2` 读完受保护路径，填入 `slots[1]`。`commitReady()` 进入循环，先落盘 `call_2`（`committed` → `2`），紧接着发现早已就绪的 `slots[2]`，顺手一并把 `call_3` 落盘（`committed` → `3`）。

最终日志里的顺序依然严格保持 `call_1 → call_2 → call_3`，而实际总耗时接近最慢的那一个，而不是三者相加。（如果其中夹入一条非并发安全的 `bash`，批调度器会按执行组屏障自动切分：`[call_1]` 组落盘 → `[bash]` 独占运行并落盘 → `[call_3]` 组再启动，避免副作用与读操作交错。）

落盘本身由第 141 行的 `settlement.commit` 完成（`packages/core/tools/src/batch.ts:247-261`）：

```ts
# packages/core/tools/src/batch.ts:247-261
  247    commit(block: ToolCallBlock, result: ToolExecutionResult, callSeq: SessionSeq | undefined): void {
  248      if (this.input.log !== undefined) {
  249        const { agent, log: { turn, step } } = this.input
  250        // oxlint-disable-next-line typescript/no-non-null-assertion -- ToolBatchInput requires agent whenever log is provided
  251        agent!.session.append('tool/result', {
  252          turn, step,
  253          message: createToolResultMessage({ callId: block.id, content: result.content, isError: result.isError }),
  254          ...result.error?.info ? { error: result.error.info } : {},
  255          ...result.meta !== undefined ? { meta: result.meta } : {},
  256        }, {
  257          surfaceOp: 'append',
  258          // oxlint-disable-next-line typescript/no-non-null-assertion -- start records a call seq whenever this batch logs results
  259          sourceEventSeqs: [callSeq!],
  260        })
  261      }
```

留意第 257–259 行与前几章的呼应：这条 `tool/result` 一方面通过 `surfaceOp: 'append'` 正式进入第 2 章的 `Surface` 模型视图，另一方面把 `sourceEventSeqs` 牢牢锚回 4.3.1 入口记账时拿到的 `[callSeq!]`。

如果在执行途中用户温和地触发了取消（`signal.aborted`），调度器会先等已经在途的调用收口完毕，然后把后面尚未启动的调用逐个交给 `settlement.skip()`，按序补齐“调度前取消”的 `tool/call` 与 `tool/result`；如果并发池内部炸出调度级异常，调度器也会先执行 `await Promise.allSettled(inFlight.values())` 等所有已发出的在途任务全部落定，再向上抛出，绝不放任孤儿 Promise 在后台继续写日志。

---

### 4.3.4 当步骤半路翻车或进程崩溃：一套 `ToolCallRecovery` 兜底三种意外

上面走完的都是调度器**自己还能控场**的路径。现在把镜头切到最坏的意外现场：假如 `call_1` 已经落盘、`call_2` 刚在 4.3.1 写下 `tool/call` 还没来得及写结果、`call_3` 连 `tool/call` 都没写过——就在这一毫秒，步骤里某个未知环节抛出了异常，或者整个 Node 进程直接被杀死了。

此时批调度器已经中断，谁来把日志尾部悬空的 `call_2` 和 `call_3` 补齐，并且准确区分它们谁启动过、谁没启动过？

答案不是在出错后再去翻内存里的 `slots` 数组（进程崩溃后内存早就没了），而是**早在每一步写入 `step/start` 的那一刻，主循环就已经在 `session/event` 旁边挂了一台纯靠日志驱动的“记账状态机”——`ToolCallRecovery`**。

它平时什么也不改，只安静地观察流过日志的每一条事件，维护一张极小的待办表 `pendingCalls`（`packages/core/session/src/repair.ts:116-144`）：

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

把刚才翻车的瞬间喂给这台状态机，账本里的变化一目了然（注意失败或重试的模型调用落盘的是 `assistant/attempt`，压根不会进入第 124 行的 `assistant/message` 分支，因此不会制造虚假的悬空工具调用）：
1. 看到 `assistant/message`（第 124–130 行）：把 `call_1`、`call_2`、`call_3` 依次记入 `pendingCalls`，此时三者的 `callSeq` 全都是 `undefined`；
2. 看到 `call_1` 的 `tool/call` 再看到它的 `tool/result`（第 136–143 行）：核对 `surfaceOp === 'append'` 且 `turn`、`step` 完全匹配后，把 `call_1` 销账删除；
3. 看到 `call_2` 的 `tool/call`（第 131–135 行）：给 `call_2` 补上 `entry.callSeq = event.seq`；
4. 随后意外发生，`call_2` 没等到结果，`call_3` 甚至没见过 `tool/call`。

这时只要调用 `toolRecovery.results()`（`repair.ts:169-196`），它按 `Map` 插入顺序（也就是模型原本的提出顺序）遍历剩下的 `pendingCalls`，靠一个布尔值 `const started = callSeq !== undefined` 精确分道扬镳：
- **`call_2`（`started === true`）**：合成一条带错误码 `TOOL_OUTCOME_UNKNOWN` 的 `tool/result`，并用 `sourceEventSeqs: [callSeq]` 指向它的 `tool/call`，文案明确提醒模型“该调用已启动但结果未知，不要盲目重试”；
- **`call_3`（`started === false`）**：合成一条带错误码 `TOOL_NOT_STARTED` 的 `tool/result`，文案明确告知模型“尚未启动，可安全重试”。

在在线执行路径里，这套补盘逻辑直接挂在主循环 `turn()` 的 `catch` 块中（`packages/core/agent-loop/src/agent.ts:366-377`）：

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

如果连补写恢复事件自己都失败了，第 375 行会用 `AggregateError` 把原始异常和恢复异常一起向上抛出，不掩盖真正的根因。

更妙的是，因为 `ToolCallRecovery` 只依赖日志事件而不依赖任何内存调度态，**同一套状态机无缝服务了三个场景**：
1. 上面看到的**实时异常收口**（`turn()` 边跑边监听）；
2. **进程崩溃重启后的离线恢复**（`interruptedTurnClosers` 把磁盘上的断尾日志喂一遍 `observe`，立刻吐出同样的闭合事件）；
3. **从打开的轮次中分叉新会话**（`buildForkSeed` 把父日志喂一遍 `observe`，为子分支补齐未决调用）。

无论程序以哪种方式中断，日志里的每一条 `tool-call` 最终都有配对的 `tool/result`，而且给模型的错误语义完全一致。

---

## 4.4 代价、动手验证与下一步

这一套工具与恢复体系当然有自己的成本：
- 每条工具调用至少写入 2 条事件（`tool/call` 与 `tool/result`），若走人工审批再加 2 条；
- 并发调度因为坚持按模型顺序落盘，排在前面的慢工具会阻塞排在后面已完成结果的写入（尽管它们的执行过程本身仍然并发重叠）；
- `ToolCallRecovery` 依赖从 step 开始连续监听每一条 `session/event`，漏掉任何一条都会导致待完成计数失真。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证并发安全分组与排他屏障（`tool-calls.spec.ts`）、请求头工具顺序（`tool-order.spec.ts`）、取消收口、审批审计对与默认拒绝，以及悬空调用恢复：

```sh
pnpm vitest run packages/core/agent-loop/tests/tool-calls.spec.ts packages/core/agent-loop/tests/tool-order.spec.ts packages/core/agent-loop/tests/cancel.spec.ts packages/interaction/user-approval/tests/approval.spec.ts packages/core/session/tests/repair.spec.ts
```

<details>
<summary>思考题 1：为什么 <code>pipeline.prepare</code> 必须按模型顺序串行执行，而 <code>pipeline.dispatch</code> 却可以放进并发池？</summary>

`prepare` 阶段包含人工审批（`serviceAsk`）和前置策略决策，如果多个工具并发进入 `prepare`，界面上会同时弹出多个互相抢焦点的审批框，且前一个调用触发的取消或策略变化无法及时拦住后面的准备动作。把 `prepare` 串行有序化、只让真正耗时且已获准执行的 `dispatch` 工具体并发重叠，再配合 `commitReady` 按序落盘，既拿到了并发提速，又保住了交互与日志秩序。

</details>

<details>
<summary>思考题 2：在崩溃恢复时，为什么 <code>ToolCallRecovery</code> 要严格区分 <code>TOOL_NOT_STARTED</code> 和 <code>TOOL_OUTCOME_UNKNOWN</code>？</summary>

两者的外部副作用风险截然不同。日志里没有对应的 `tool/call` 时，说明工具体根本没启动，告知模型 `TOOL_NOT_STARTED` 可以让它安全重试；一旦日志里已经落了 `tool/call` 却缺少 `tool/result`，说明工具可能已经写过磁盘或调用过外部接口，必须通过 `TOOL_OUTCOME_UNKNOWN` 提醒模型先核查现场状态，绝不要盲目重复执行。

</details>

---

现在，**进入一步之后**的所有关键动作——视图改写、请求重建、工具审批并发、异常断尾修复——全都站稳了。接下来我们往回退半步，把视线移到**进入一步之前**：如果运行中途有插件热更新了工具列表，或者用户在 Agent 正忙着跑步骤时中途插了新话，怎么保证这一步的“输入”不会在半路被改乱、也不会在重启时弄丢？
