# 第 10 章：程序化工具调用（PTC / Code Mode）

经过前九章的打磨，单个工具调用已经非常可靠：它有 `ToolStep` 快照、有审批与守卫、有并发池、有崩溃恢复，还能跨 `exec-host` 迁到远端执行世界。

但只要把 Agent 放到“批量重构 20 个文件”或“先查 10 个接口再做聚合筛选、按结果决定下一步修改”这类存在多步数据依赖的任务里，原生工具调用的瓶颈立刻显现出来：**哪怕模型单轮能并行发出多个互不依赖的工具调用，每一层依赖依然需要一轮完整的 LLM 往返，且海量中间结果必须全量回灌进 `messages` 消耗上下文**。

如果让模型不再一次次手动点工具，而是直接写一小段 TypeScript 代码——在代码里用 `for` 循环、条件分支、`Promise.all` 并发 fan-out 调起生成的工具 SDK，最后只把真正需要看的那一小块汇总结果通过 `inspect()` 吐回上下文——效率就能上一个量级。这就是 **PTC（Programmatic Tool Calling / Code Mode）**。

---

## 10.1 把工具放进代码里跑，为什么四种直觉做法都会把系统搞破？

让模型写一段代码调用工具听起来很诱人，但如果直接动手硬接，四种最直觉的做法立刻会击穿前九章守住的不变量：

1. **做法一：在 `system-prompt/assemble` 或 `agent/request` 里临时把工具列表改写成 `run_code`**。
   这会导致谁先注册监听器、谁后注册监听器直接决定模型看到什么工具，还会让 `request/header` 记录的工具 schema 与实际注册表呈现脱节，破坏第 3 章的“请求可重建”。
2. **做法二：让代码里的工具绑定直接调底层工具函数体（或直接调 `ctx.tools`）**。
   一旦绕开共享的 `ToolExecutionPipeline`，第 4 章的 `tools/pre-execute` 拦截门、人工审批、guards 守卫、并发分类，第 5 章的 `ToolStep` 快照，第 9 章的 `exec-host` 宿主继承，以及子调用审计日志全都会形同虚设——模型只要写段代码就能绕过所有安全防线。
3. **做法三：程序内所有工具调用要么全串行，要么直接 `Promise.all` 无上限并发**。
   全串行失去了程序内 fan-out 的意义；无上限并发则没有背压保护，模型写个死循环 `while (true)` 就能在几秒内把日志、内存和下游服务全部打爆。
4. **做法四：既暴露 `run_code`，又允许模型直接按原名调用单个工具绑定**。
   这会让模型绕开 `run_code` 的协议约束和 `inspect()` 结果筛选，把原始大输出直接灌回上下文。

---

## 10.2 应该怎么设计：根注册表呈现 + 共享流水线 + 有界调度器

DeepSeek Harness 把 PTC 做成了一个**一等公民的根工具注册表（`PtcToolRegistry`）**，而不是事后补丁：

1. **根注册表决定呈现，绑定不是可直调条目**：
   - 每个 Agent 的当前作用域（`ScopeKey`，下一章会完整展开作用域链）选择最近的 `ToolRegistry` 根；
   - 原生根把每个可见工具直接声明给模型；而 `PtcToolRegistry` 对外只声明**唯一保留条目 `run_code`**（位于可过滤能力层之外，不能被工具过滤器误移除），并在系统提示词中自动生成 TypeScript SDK 定义段（`tools:ptc-only` 与 `tools:sdk`）；
   - 其他注册或引入的工具全都降为**绑定（bindings）**——只能在 `run_code` 的 TypeScript 程序里调用，如果模型企图直接调用绑定名，直接以 `UNKNOWN_TOOL` 失败。
2. **首次查询按 `ToolStep` 钉死本步声明，执行时复核活跃定义**：
   - `PtcToolRegistry` 用 `WeakMap<ToolStep, ReadonlyMap<string, ToolDefinition>>` 把每一步的声明绑定集合与第 5 章的 `ToolStep` 绑定在一起（`declaredBindings()`），确保 SDK 渲染与程序执行看到同一份声明清单；
   - 真正通过 `binding()` 查找到绑定准备执行时（`packages/core/tool-registry-ptc/src/index.ts:200-212`），仍会同时复核当前注册表中的活跃定义与快照对象身份——遵循与原生 `ToolStep` 一致的规则：**本步声明固定，撤销立即生效，同名替换与新增等到下一步**。
3. **所有绑定子调用全部走共享 `ToolExecutionPipeline` + 受超时约束的调用预算**：
   - 每次调用绑定函数，在参数校验和排队**之前**就先递增 `++toolCallAttempts`——哪怕反复传错参数也会消耗总额度；当本步配置了有限执行超时（`timeoutMs !== null`）时，预算上限 `maxSubCalls` 由速率上限 `maxSubCallsPerMinute` 与 `timeoutMs` 共同算出，超限即触发 `runController.abort(error)` 终止整段程序并放弃所有排队调用；若未设置超时（`timeoutMs === null`，无 deadline），`maxSubCalls` 为 `Infinity`（见 `ptc.ts:841-842`、`tests/ptc.spec.ts:963`）；
   - 每个子调用分配唯一身份 `<parentCallId>:ptc:<n>`，参数经过无损 JSON 规范化生成**两份独立副本**（`dispatched` 交给工具体、`logged` 留给日志，防止工具体原地修改参数导致日志与实收不一致）；
   - 子调用显式携带 `parent: { token: exec.token, host: exec.host }`，无缝继承第 9 章的执行宿主、工作目录以及已批准的执行级沙箱升级。
4. **有界并发调度 + log-only 审计 + `inspect()` 精选回传**：
   - 单次 `run_code` 内置有界调度器，维护提交序队列 `pendingQueue` 与结算序队列 `commitQueue`：**只让 `dispatch` 并发重叠，而 `prepare`（含审批）与 `complete` 在有序通道内串行执行**；
   - 按工具的 `executionMode` 区分 `parallel`（最多 `maxParallelSubCalls` 个，默认 10）和 `exclusive`（等并发池清空并阻塞后续启动直到自己提交完成）；
   - 每个实际启动的子调用成对写入 `tool/ptc-dispatch-start` 与 `tool/ptc-dispatch`（纯日志审计事件，**`deriveMessages()` 自动忽略，不占模型上下文**）；只有程序显式调用 `inspect()` 选出的值或图片才会放进外层 `run_code` 的结果喂回模型。

整条执行流如下：

```mermaid
flowchart TD
    M["模型在一步内只看到唯一工具 run_code\n+ 系统提示中的 TypeScript SDK"] --> R["调用 run_code({ code, description })\n经 PtcRuntime 运行 TypeScript 程序"]
    R --> B["程序调用绑定函数 (如 tools.read(...) / tools.bash(...))\n1. ++toolCallAttempts 预算检查 (超限即 abort 整程序)\n2. 分配 subCallId = parentCallId:ptc:n\n3. 参数双份归一化 (dispatched / logged)\n4. 继承 parent: { token, host }"]
    B --> Q["有界调度器 (pendingQueue → commitQueue)\nparallel: 最多 maxParallel 个重叠 dispatch\nexclusive: 等池清空并阻塞后续"]
    Q --> P["复用共享 ToolExecutionPipeline\n有序 prepare (审批/守卫) → 并发 dispatch → 有序 complete"]
    P --> L["成对写入 tool/ptc-dispatch-start / tool/ptc-dispatch\n(log-only，不进入 deriveMessages)"]
    P --> V["返回值交回 TypeScript 程序继续编排"]
    V --> I["仅 inspect() 选中的结果进入外层 run_code 返回值\n反馈给模型进入下一步"]
```

---

## 10.3 落到 DeepSeek Harness 源码里怎么实现

我们跟拍一个具体执行现场，把源码按运行顺序拆成四小段看透：

> 当前 Agent 挂载了 `PtcToolRegistry`。在某一步里，模型调用 `run_code` 提交了一段 TypeScript 代码，里面同时发起 3 个只读文件查询（`parallel`）和 1 个写操作（`exclusive`），并在循环结束后只对汇总摘要调用 `inspect()`。

---

### 10.3.1 根注册表与单步绑定钉死：`PtcToolRegistry`

先看 `packages/core/tool-registry-ptc/src/index.ts:39-57` 和 `:111-131` 的类结构与 `bindings` 查询：

```ts
# packages/core/tool-registry-ptc/src/index.ts:39-57
   39   * included entries are bindings that programs call through the shared
   40   * invocation pipeline; they are not entries, so a model-direct call to a
   41   * binding fails as `UNKNOWN_TOOL`.
   42   */
   43  export class PtcToolRegistry implements ToolRegistry {
   44    /** Program call allowance and concurrency, shared by root and included registries. */
   45    static readonly Config = Config
   46
   47    private readonly bindingEntries: ToolEntries
   48    private readonly stepBindings = new WeakMap<ToolStep, ReadonlyMap<string, ToolDefinition>>()
   49    private readonly pipeline: ToolExecutionPipeline
   50    private readonly calls: PtcCalls
   51    private readonly entry: ProgramTool
   52
   53    /**
   54     * @param ctx - owning context: policy events, runtime and working-directory lookup, and program cleanup on disposal.
   55     * @param options - entry name, optional description and fixed runtime, and program call limits.
   56     * @throws Error when the limits are invalid.
   57     * @throws ToolContextUnavailableError when a fixed runtime is not TypeScript.
```

```ts
# packages/core/tool-registry-ptc/src/index.ts:111-131
  111    /**
  112     * List the bindings programs receive. With a model step, the first query
  113     * pins the step's bindings, so its declarations and program calls agree.
  114     * @param scope - viewing scope without a model step.
  115     * @param toolStep - model step whose Agent views the bindings.
  116     * @returns binding definitions in registration order, then inclusion order.
  117     * @throws ToolCompositionError when a binding name has several definitions or an inclusion cycles.
  118     */
  119    bindings(scope?: ScopeKey, toolStep?: ToolStep): readonly ToolDefinition[] {
  120      return toolStep === undefined ? this.bindingEntries.resolveAll(scope) : [...this.declaredBindings(toolStep).values()]
  121    }
  122
  123    /**
  124     * Test whether a model step declares this registry's program entry, or an
  125     * entry an execution host registry derived from it.
  126     * @param toolStep - assembled step, or undefined outside a model step.
  127     * @returns whether prompt guidance for this entry applies.
  128     */
  129    declaredBy(toolStep: ToolStep | undefined): boolean {
  130      return toolStep?.declarations.some(declared => derivesFrom(declared, this.entry)) === true
  131    }
```

这里有三个一以贯之的设计：
- **第 48、119–121 行**：`stepBindings` 是一个以 `ToolStep` 为键的 `WeakMap`。系统提示词生成 TypeScript SDK 时首次调用 `bindings(scope, toolStep)`（内部经 `declaredBindings(toolStep)`）把本步声明的绑定列表钉进 `stepBindings`，随 `ToolStep` 结束自动垃圾回收；真正执行子调用时，`binding(name, toolStep)` 还会同时比对当前注册表里的活跃定义与快照对象身份（`packages/core/tool-registry-ptc/src/index.ts:200-212`），因此**步中撤销会立即生效，而同名替换与新增统一延后到下一步**；
- **第 49 行**：持有共享 `ToolExecutionPipeline`，保证程序内的子调用和原生工具调用走同一套准入、审批与守卫逻辑；
- **第 57 行**：运行时严格限定为 TypeScript（`language: 'typescript'`），拒绝非 TypeScript 运行时，绝不静默降级回原生模式；此外绑定对象用 null-prototype + `defineProperty` 构造，防止 `__proto__` 这类特殊工具名污染或丢失。

---

### 10.3.2 子调用入场：总额度硬截断、双份参数与宿主继承

当 TypeScript 程序调用某个绑定工具时，先经过入场包装（`packages/core/tool-registry-ptc/src/ptc.ts:581-609`）：

```ts
# packages/core/tool-registry-ptc/src/ptc.ts:581-609
  581            // Count before validation and queuing so repeated failed calls also exhaust the allowance.
  582            const n = ++toolCallAttempts
  583            if (n > maxSubCalls) {
  584              const error = new ToolCallLimitExceededError(maxSubCalls, n, maxSubCallsPerMinute, toolName)
  585              runController.abort(error)
  586              throw error
  587            }
  588            const normalized = jsonNormalizeArgs(rawArgs)
  589            const subCallId = brandString<ToolCallId>(`${String(exec.callId)}:ptc:${n}`)
  590            // The host tool that committed a workspace switch can still report its result.
  591            // Caller cancellation, a mode change, reset, or registry disposal can still stop it.
  592            const controller = new AbortController()
  593            const stopDispatch = (): void => {
  594              if (workspaceSwitch !== controller) controller.abort(runController.signal.reason)
  595            }
  596            runController.signal.addEventListener('abort', stopDispatch, { once: true })
  597            const input = {
  598              callId: subCallId,
  599              rootCallId: exec.rootCallId,
  600              name,
  601              schema,
  602              arguments: normalized.dispatched,
  603              ...exec.agent ? { agent: exec.agent } : {},
  604              ...exec.toolStep !== undefined ? { toolStep: exec.toolStep } : {},
  605              // The token correlates nested calls and carries any approved execution-scoped sandbox escalation;
  606              // the target travels with it so the child inherits the parent's host and directory.
  607              parent: { token: exec.token, host: exec.host },
  608              signal: AbortSignal.any([toolSignal, controller.signal]),
  609            }
```

逐行看透这 29 行守住了哪四道防线：
1. **第 582–587 行（死循环熔断）**：在参数校验和排队**之前**就先 `++toolCallAttempts`，防止模型写出“反复用非法参数死循环调用”却不计次的漏洞；在有限超时配置下（`timeoutMs !== null`），一旦超过按 `maxSubCallsPerMinute` 与 `timeoutMs` 折算出的 `maxSubCalls`，直接 `runController.abort(error)` 掐断整段程序（当 `timeoutMs === null` 时 `maxSubCalls` 为 `Infinity`，不设总额度截断）；
2. **第 588–589 行（身份与隔离参数）**：生成形如 `<parentCallId>:ptc:<n>` 的子调用 ID；`jsonNormalizeArgs(rawArgs)` 产生字节完全一致但对象完全分离的 `normalized.dispatched`（交给工具执行）与 `normalized.logged`（留给日志）；
3. **第 604、607 行（串联第 5 章与第 9 章）**：向下透传同一份 `toolStep` 快照，并通过 `parent: { token: exec.token, host: exec.host }` 把第 9 章的执行宿主、工作目录和已获批的沙箱升级一并继承给子调用；
4. **第 608 行（取消融合）**：用 `AbortSignal.any([toolSignal, controller.signal])` 把外层取消和本轮程序中止合并进子调用信号。

---

### 10.3.3 有界并发调度：`parallel` 与 `exclusive` 如何在池内共存

子调用进入 `pendingQueue` 后，由单次 run 的驱动循环统一放行（`packages/core/tool-registry-ptc/src/ptc.ts:521-548`）：

```ts
# packages/core/tool-registry-ptc/src/ptc.ts:521-548
  521                  const head = pendingQueue[0]
  522                  if (head !== undefined) {
  523                    if (runController.signal.aborted) {
  524                      pendingQueue.shift()
  525                      head.abandon()
  526                      continue
  527                    }
  528                    // Reclassify at start time (fail-closed on registry changes).
  529                    const mode = head.classify()
  530                    const capacity = !exclusiveActive
  531                      && (mode === 'exclusive' ? inFlight.size === 0 : inFlight.size < maxParallel)
  532                    if (capacity) {
  533                      if (mode === 'exclusive') exclusiveActive = true
  534                      head.mode = mode
  535                      pendingQueue.shift()
  536                      // Joined before start() so the commit cursor sees submission
  537                      // order; nothing commits it until `settled` flips.
  538                      commitQueue.push(head)
  539                      await head.start()
  540                      const flight: Promise<void> = head.flight.finally(() => {
  541                        inFlight.delete(flight)
  542                        wakeup()
  543                      })
  544                      inFlight.add(flight)
  545                      continue
  546                    }
  547                  }
  548                  if (pendingQueue.length === 0 && commitQueue.length === 0 && inFlight.size === 0) return
```

代入我们开头场景里的“3 个 `parallel` 读文件 + 1 个 `exclusive` 写文件”，节奏一览无余：
- 前 3 个读调用依次在启动前调用 `head.classify()`（重查执行模式，遇到未声明或异常配置时 fail-closed 归为 `exclusive`），因为 `!exclusiveActive && inFlight.size < maxParallel`，依次移入 `commitQueue` 并在第 539 行有序跑完 `await head.start()`（里面会记启动日志并跑有序 `prepare`），然后把它们真正的 `flight` 放进 `inFlight` 并发重叠运行；
- 轮到第 4 个 `exclusive` 写调用时，第 531 行要求 `inFlight.size === 0`，于是它自动停在 `pendingQueue[0]` 等前面 3 个读调用全部结束；一旦池空，它把 `exclusiveActive` 置为 `true` 独占执行，并挡住后面任何新调用，直到自己提交结算完毕才放行；
- 如果期间 `runController.signal.aborted` 触发（例如预算超限或外部取消），第 523–526 行立刻把队列里尚未启动的调用逐个 `abandon()`。

---

### 10.3.4 纯日志审计：`tool/ptc-dispatch-start` 与 `tool/ptc-dispatch`

最后看每个子调用在启动与结算时怎么留痕，又不污染发给模型的 `messages`（`packages/core/tool-registry-ptc/src/ptc.ts:640-673`）：

```ts
# packages/core/tool-registry-ptc/src/ptc.ts:640-673
  640                  agent.session.append('tool/ptc-dispatch', {
  641                    rootCallId: exec.rootCallId,
  642                    parentCallId: exec.callId,
  643                    subCallId,
  644                    name,
  645                    // The SIBLING parse of the dispatched value: byte-identical JSON,
  646                    // but a separate object — a tool mutating its args cannot desync
  647                    // this record from what it actually received.
  648                    arguments: normalized.logged,
  649                    isError: result.isError,
  650                    ...result.error?.info === undefined ? {} : { error: result.error.info },
  651                    content: logged,
  652                    ...result.meta === undefined ? {} : { meta: result.meta },
  653                  })
  654                })().finally(() => { logWork.delete(task) })
  655                logWork.add(task)
  656              }
  657              pendingQueue.push({
  658                flight: Promise.resolve(),
  659                settled: false,
  660                // Re-read per driver pass against the same agent view the SDK
  661                // declared; fail-closed exclusive when undeclared/invalid.
  662                classify: () => executor.executionMode(input).kind,
  663                abandon: () => {
  664                  reject(new Error(`${toolName} run is over (${String(runController.signal.reason)}); ${name} tool call abandoned`))
  665                },
  666                async start(): Promise<void> {
  667                  exec.agent?.session.append('tool/ptc-dispatch-start', {
  668                    rootCallId: exec.rootCallId,
  669                    parentCallId: exec.callId,
  670                    subCallId,
  671                    name,
  672                    arguments: normalized.logged,
  673                  })
```

注意两条关键设计：
- **不带 `surfaceOp`（log-only）**：`tool/ptc-dispatch-start` 与 `tool/ptc-dispatch` 只写进物理日志供 UI 展示和审计重放，绝不进入 `Surface` 和 `deriveMessages()`；如果结果过大，`tools/ptc-dispatch-log` waterfall 还能替换持久日志里的副本（如存成 spill 预览），而不影响程序内存里拿到的完整返回值；
- **独立 `normalized.logged`（第 648、672 行）**：即便某个工具体在执行过程中顺手改写了传入的 `args` 对象，日志里记下的仍是最初解析出的独立副本，绝不失真。程序结束后，只有 `inspect()` 选中的值进入外层 `run_code` 结果，子结果附带的 `additionalContexts` 则经 `exec.deferContext` 在父结果之后追加。

---

## 10.4 代价、动手验证与下一步

PTC 换来多工具单轮编排能力的同时，也带来一组必须直面的代价：
- 需要维护可靠且受限的 TypeScript 运行时与沙箱隔离；
- 程序内的中间值只活在局部作用域里，排障必须依赖 `tool/ptc-dispatch*` 日志或显式 `inspect()`；
- 有超时限制时的调用额度是单次 run 的总额度而非滑动窗口（无 deadline 即 `timeoutMs === null` 时 `maxSubCalls` 为 `Infinity`），超限会中止整段程序，且程序失败后不自动重放，已产生的外部副作用依然生效，模型需要自行核查现场；
- 生成的 TypeScript SDK 本身会占用固定系统提示词 token，在只调一两个简单工具的场景下不一定比原生模式省 token；
- `run_code` 必须作为保留入口存在，不可被工具过滤策略移除，且当前仅支持 TypeScript 运行时。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证 `PtcToolRegistry` 单步绑定快照、直调拒绝、调用额度熔断、并发/排他调度与审计日志：

```sh
pnpm exec vitest run packages/core/tool-registry-ptc/tests/ptc.spec.ts packages/core/tool-registry-ptc/tests/run-code.spec.ts
```

<details>
<summary>思考题 1：为什么 PTC 程序内的绑定调用必须把参数 <code>jsonNormalizeArgs</code> 拆成 <code>dispatched</code> 和 <code>logged</code> 两份独立对象？</summary>

如果把同一个对象引用既交给工具执行体又留着稍后写进 `tool/ptc-dispatch` 日志，一旦某个工具实现在运行中原地修改了 `args`（例如删除了某个字段或就地补全了默认值），日志里落盘的就不再是程序真正传进去的原始入参。构造两份字节相同但内存隔离的副本，可以保证审计记录与实际入参绝对一致。

</details>

<details>
<summary>思考题 2：在 <code>ptc.ts</code> 的有界调度器里，为什么 <code>exclusive</code> 子调用必须等到 <code>inFlight.size === 0</code> 才能启动，并且要置位 <code>exclusiveActive = true</code> 阻塞后续调用？</summary>

`exclusive` 工具通常会产生独占副作用（例如修改共享文件、切换工作区或操作同一状态）。如果不等待已经在途的 `parallel` 读调用全部结束就启动它，读操作可能读到写到一半的撕裂状态；如果启动后不阻塞后续调用，排在后面的新读调用又会冲进来与它并发交错。通过 `inFlight.size === 0` 与 `exclusiveActive` 双向设障，既让只读调用充分重叠，又严格保住了排他操作的串行隔离边界。

</details>

---

至此，**单个 Agent** 的核心子系统已经全部就位：增量提示词与动态上下文分流、句柄化持久层与流式迁移、可迁移的能力接缝与沙箱下沉，以及程序化工具调用（PTC）。现在我们迈向多实例协作的最后一道疆界：**当任务大到一个 Agent 扛不住，主 Agent 需要派生多个子 Agent 并行探索、甚至组成共享任务板的 Agent Team 时，怎么隔离它们的注册表和事件，怎么级联取消而不误伤兄弟树，又怎么让多个成员安全地并发认领同一张任务板？**
