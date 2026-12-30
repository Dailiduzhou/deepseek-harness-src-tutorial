# 第 2 章：对话太长塞不下怎么办？不删日志也能改写模型视角

上一章我们刚刚确立了核心底线：**把整个 Agent 循环记成一条只追加的 `Session` 事件日志，每一步由 `session.deriveMessages()` 从日志派生出 `messages` 发给大模型。**

现在把这套最小内核放进一个再平常不过的编码场景：你让 Agent 排查一个棘手的线上 bug。它先读了十几个源代码文件，又跑了三轮测试并吞进几千行报错日志，接着还看了几张前端页面截图。走到第 40 步时，累计发送给模型的 `messages` 已经逼近大模型的上下文窗口上限——即使还没撞墙，每次请求都带着几十步前早已过时的长日志和大截图，不仅响应越来越慢、费用飙升，模型的注意力也会被陈旧噪音稀释。

这时候，Agent 必须做 **上下文压缩（compaction）** 或者 **图片卸载**：把前面几十步零碎的读写过程压缩成一段精炼的摘要，或者把早期消息里沉重的截图替换成轻量的占位描述，然后再继续往下干活。

---

## 2.1 直觉做法为什么都会撞墙？

如果你手里只有一个普通的 `messages` 数组，面对这个问题，你的第一反应几乎肯定是：

> “把数组前面 30 条删掉（`messages.splice(1, 30, summaryMessage)`），把摘要塞到原位不就行了吗？”

很简单，对吧？但在“只追加日志即真相”的前提下，把上面那句直觉放进真实系统，三条看起来最顺手的路全都会出问题：

1. **路子一：日志不动，只在发请求前的内存里偷偷把 `messages` 裁短**。  
   这是最容易想到的偷懒办法，但它直接破坏了“模型可见内容必须有据可查”的底线：磁盘日志里还是那 40 步原文，发出去的却是内存里临时裁过的摘要；如果同时挂了两个插件（一个做摘要压缩、一个做图片卸载），它们谁先跑、谁后跑顺序极其敏感，事后翻日志也查不出哪一次压缩覆盖了哪几条原始记录。
2. **路子二：直接修改或删除磁盘日志里的旧事件**。  
   物理删改日志同样不可接受：
   - **用户界面和审计历史会丢失**：压缩是为了给模型省窗口，不是要把用户聊天记录抹掉；用户依然需要向上滚动查看第 12 步工具到底输出了什么报错。
   - **无法回溯和分叉（fork）**：如果模型生成的那段摘要不小心漏掉了一个关键线索，你想回到压缩前的某个节点分叉重试，物理日志一旦被覆盖就彻底回不去了。
3. **路子三：日志里追加一条“摘要事件”，然后去改 `deriveMessages()` 的代码，写死 `if (遇到摘要事件) 就跳过前面若干条`**。  
   今天加一个摘要压缩的 `if`，明天加一个图片卸载的 `if`，后天再加一个单条工具结果改写的 `if`——每出现一种新的历史改写策略，核心存储引擎的 `deriveMessages()` 就被迫长出一堆互相缠绕的特判逻辑。

仔细看这三条死路，它们背后指向的是同一个设计盲区：**我们把“物理上曾经发生过什么”和“模型此刻应该看到什么”，硬绑在了同一条数组上。**

---

## 2.2 应该怎么设计：把“物理真相”和“模型视图”拆开

一旦把这两件事分开，解法就变得非常干净——而且完全不破坏只追加日志：

- **物理日志（`log`）只增不减**：就像会计的流水账本，每一笔历史事件永远留在磁盘上，按 `0, 1, 2, ...` 顺序编号，一字节不删。
- **逻辑视图（叫做 `Surface`）维护一份“活跃编号列表”（`nodes`）**：它本身只是一串轻量的整数编号，回答一个单一的问题——**“此时此刻，发给模型的 `messages` 应该由日志里的哪几条事件组成？”**

怎么更新这张活跃编号列表？不是让存储引擎去猜每个插件的业务语义，而是**让每一条需要进入模型对话的消息事件在写入日志时，自带一条极简的视图指令（`surfaceOp`）**：

- **`append`（追加）**：把我自己的编号放到活跃列表末尾；
- **`replace`（替换 `[startSeq, endSeq]`）**：把活跃列表中从 `startSeq` 到 `endSeq` 这一闭区间全部摘掉，原位换成我自己的编号——同时，我必须在事件元数据里用 `sourceEventSeqs` 完整列出被我遮蔽掉的所有编号，留下可追溯的账目。

我们用一个具体例子走一遍完整的数据变化：假设 `0..5` 六条事件已经正常入库，此时触发压缩，把 `[1..4]` 四条历史折叠成一条摘要检查点：

```mermaid
flowchart LR
    subgraph Before["压缩前 (contentGeneration = 0)"]
        L1["物理日志 log\n0:system, 1:user, 2:asst, 3:tool, 4:asst, 5:user"]
        N1["模型视图 nodes\n[0, 1, 2, 3, 4, 5]"]
    end

    subgraph Ops["只追加两条新事件"]
        E6["seq 6: compaction/summary\n(无 surfaceOp，仅留审计日志)"]
        E7["seq 7: user/message 摘要检查点\nsurfaceOp: replace [1..4]\nsourceEventSeqs: [..., 6, 1, 2, 3, 4]"]
    end

    subgraph After["压缩后 (contentGeneration = 1)"]
        L2["物理日志 log (一字节不删)\n[0, 1, 2, 3, 4, 5, 6, 7]"]
        N2["模型视图 nodes\n[0, 7, 5]"]
    end

    Before --> Ops --> After
```

看看这套方案一举解决了多少问题：
1. **物理日志绝对只追加**：界面展示、审计回放、压缩前分叉全部完好无损；
2. **核心存储不再耦合业务**：不管是上下文摘要压缩、图片卸载还是其他历史改写，对存储层来说全都只是“写入一条带 `surfaceOp: replace` 的普通事件”；
3. **视图版本号自动标记换代**：每发生一次 `replace` 或内容投影，`Surface` 就会把单调递增的整数 **`contentGeneration`** 加一——下游所有依赖模型视图的缓存和请求状态（下一章立刻会用到）只需要盯着这一个数字，就能知道视图什么时候发生了改写。

### 还有一个不能漏的细节：写进日志之前必须先校验

如果允许随便往日志里写一条 `replace`，很容易写出把整个会话搞坏的脏数据：比如替换了一个根本不在当前视图里的编号、忘了把被遮蔽的编号填进 `sourceEventSeqs`、或者一不小心把位于 `nodes[0]` 的系统提示词（`system/message`）给压缩吞掉了。

因此，**校验必须卡在事件真正进入 `log` 之前**，拆成“两段式”：
1. **先只读规划（plan）**：检查序号连续性、视图元数据、替换区间合法性、引用完整性和系统头节点保护，生成一份变更计划；任何一条规则不满足直接抛错，**此时日志和视图纹丝未动**。
2. **再原子提交（apply + push）**：校验通过后，在同一个同步代码段里把事件写入日志、更新视图、持久化并通知观察者。

---

## 2.3 落到 DeepSeek Harness 源码里怎么实现

为了看清这套两段式视图机制是怎么在真实代码里转起来的，我们接着 2.2 节那个具体例子，**按真实调用的时间顺序从外到内走完一遍**：

> 此刻物理日志里有 `0..5` 共 6 条事件，模型视图 `nodes` 是 `[0, 1, 2, 3, 4, 5]`。主循环刚进入下一步准备阶段（`agent/pre-step`），上下文压缩插件算好了一份摘要，准备把 `[1..4]` 四条历史替换成一条新的检查点消息。

下面顺着这次写入经过的四道关卡，逐段拆解源码。

---

### 2.3.1 起点：压缩插件怎样发出一次“逻辑替换”？

站在业务插件的视角，改写模型历史并不需要调用什么神秘的内部删改接口，只需要像写普通日志一样，按顺序调用两次 `session.append`（`packages/compaction/compaction-basic/src/region.ts:749-769`）：

```ts
# packages/compaction/compaction-basic/src/region.ts:749-769
  749    const summaryEvent = session.append('compaction/summary', {
  750      compactionId: startEvent.data.compactionId,
  751      ...startEvent.data.sourceCommandId === undefined
  752        ? {}
  753        : { sourceCommandId: startEvent.data.sourceCommandId },
  754      summary,
  755      ...callRecord,
  756      shadowedRange: { start, end },
  757      shadowedSeqs: [...shadowedSeqs],
  758      ...omittedSeqs.length === 0 ? {} : { omittedSeqs: [...omittedSeqs] },
  759      ...toolResultLimits === undefined ? {} : { toolResultLimits: { ...toolResultLimits } },
  760      shadowedTokenCount,
  761      provider,
  762      model,
  763      ...maxTokens === undefined ? {} : { maxTokens },
  764      ...usage === undefined ? {} : { usage },
  765    })
  766    session.append('user/message', checkpointMessage, {
  767      surfaceOp: { op: 'replace', startSeq: start, endSeq: end },
  768      sourceEventSeqs: [startEvent.seq, summaryEvent.seq, ...shadowedSeqs],
  769    })
```

这两次追加的分工非常清晰，缺一不可：
1. **第一次追加（第 749–765 行，例子里的事件 `6`）**：写入 `compaction/summary`。注意它**没有传第三个参数 `surfaceOp`**，说明这是一条非消息类的纯审计记录——它会被永久记进物理日志，保存摘要正文、被遮蔽区间、压缩耗费的模型和 token 用量，但永远不会进入模型视图 `nodes`。
2. **第二次追加（第 766–769 行，例子里的事件 `7`）**：写入真正要给模型看的检查点 `user/message`。关键就在第三个选项对象：
   - `surfaceOp: { op: 'replace', startSeq: start, endSeq: end }` 明确告诉 `Session`：把当前视图里的 `[1..4]` 闭区间摘掉，原位换成我自己（事件 `7`）；
   - `sourceEventSeqs` 把压缩开始事件、刚落盘的 `summaryEvent.seq`（`6`）以及全部被遮蔽的 `shadowedSeqs`（`[1, 2, 3, 4]`）一并挂上，留出完整的溯源链。

图片卸载等其他改写历史的能力也是完全一样的写法——对存储内核而言，它们都只是向 `session.append` 提交一条带 `replace` 指令的事件。

那么问题来了：万一某个插件算错了区间（比如不小心把 `startSeq` 设成了 `0`，想把系统提示词一起吞掉），或者 `sourceEventSeqs` 漏写了某条被遮蔽的编号，事件 `7` 冲进 `Session` 时，会在哪里被拦下来？

---

### 2.3.2 写入总闸：`Session.commit` 保证“先校验、再落盘、最后通知”

顺着第 766 行的 `session.append(...)` 往下钻，就来到了第 1 章见过的 `Session` 写入口。`append` 先把载荷拍成不可变快照，并按当前日志长度分配连续编号 `seq = 7`，随后立刻把这条候选事件交给 `this.commit(event, entry)`（`packages/core/session-store/src/index.ts:481-501`）：

```ts
# packages/core/session-store/src/index.ts:481-501
  481    private commit(event: SessionEvent, entry: SessionEntry | undefined): void {
  482      this.surfaceManager.validateNext(event)
  483
  484      if (entry !== undefined) entry.appending = true
  485      try {
  486        const callbackArgs: unknown[] = [this, event]
  487        const callbacks = entry === undefined
  488          ? undefined
  489          : collectSessionCallbacks(entry.emitCtx, [entry.carrier, 'session/event', ...callbackArgs])
  490        this.log.push(event)
  491        this.data.append([event])
  492        if (entry !== undefined && callbacks !== undefined) {
  493          invokeContainedSessionObservers(entry.emitCtx, 'session/event', entry.id, callbackArgs, callbacks)
  494        }
  495      } finally {
  496        if (entry !== undefined) {
  497          entry.appending = false
  498          if (entry.detachRequested && entry.announcement !== 'dispatching') entry.detach()
  499        }
  500      }
  501    }
```

这 21 行把一条事件的生死锁死在四个绝不能颠倒的同步步骤里：
1. **第 482 行先体检**：在碰 `this.log` 之前，先调用 `this.surfaceManager.validateNext(event)`。只要校验抛出异常，函数当场中断——内存日志、磁盘存储和观察者全都不受丝毫影响，非法事件根本进不了门。
2. **第 490 行入内存日志**：校验过关后，才执行 `this.log.push(event)`，事件 `7` 正式成为物理真相的一部分。
3. **第 491 行落盘并应用视图**：调用 `this.data.append([event])`，把事件交给底层数据层持久化，并正式执行视图切换。
4. **第 492–494 行同步通知观察者**：最后把事件广播给所有 `session/event` 监听器（例如 UI 更新或第 4 章会见到的恢复状态机），并且做异常隔离——即便某个观察者抛了错，也不会破坏已经落盘的日志状态。

---

### 2.3.3 只读体检：`planSurfaceEvent` 在改视图前设下的四道硬闸门

现在进入第 482 行 `validateNext(event)` 背后的核心规划函数 `planSurfaceEvent`（`packages/core/session-store/src/surface.ts`）。它遵守一条铁律：**全程只读、不改任何状态，只负责把所有不变量检查完并产出一份变更计划**。

在进入具体分支之前（`surface.ts:194-215`），它先做三项通用体检：确认 `event.seq === expectedSeq`（序号不能断档）、用 `validateSurfaceMetadata` 检查事件类型与 `surfaceOp` 是否匹配（消息类事件若漏传 `surfaceOp` 直接拒收），以及确认插件消息投影事件已加载对应的 `SessionMessageProjection` 定义。通过之后，才走到 `append` 与 `replace` 的核心分流（`surface.ts:216-231`）：

```ts
# packages/core/session-store/src/surface.ts:216-231
  216    if (surfaceOp === undefined) return
  217    if (surfaceOp === 'append') {
  218      return { kind: 'append', seq: event.seq }
  219    }
  220    const range = replacementRange(state, surfaceOp)
  221    assertSourceEventReferences(event, range.shadowedSeqs)
  222    assertToolResultRewrite(event, range.shadowedSeqs, read)
  223    assertSystemHeadRewrite(event, state, range.startIdx, range.shadowedSeqs, read)
  224    return {
  225      kind: 'replace',
  226      seq: event.seq,
  227      start: surfaceOp.startSeq,
  228      end: surfaceOp.endSeq,
  229      ...range,
  230    }
  231  }
```

把我们例子里的事件 `6` 和事件 `7` 依次代进去，每一行都各司其职：
- **事件 `6`（`compaction/summary`）**：属于非消息类审计事件，不带 `surfaceOp`，在第 216 行直接 `return undefined`，跳过视图更新；
- **普通对话消息**：`surfaceOp === 'append'`，在第 218 行产出极简计划 `{ kind: 'append', seq }`；
- **事件 `7`（替换检查点）**：走到第 220–223 行，必须连过四道专门为 `replace` 设下的硬闸门：
  1. **`replacementRange`（第 220 行）**：在当前活跃的 `state.nodes`（`[0, 1, 2, 3, 4, 5]`）里查找 `startSeq = 1` 和 `endSeq = 4` 的下标位置（`startIdx = 1, endIdx = 4`），顺便提取出这段闭区间上真实被遮蔽的编号 `shadowedSeqs = [1, 2, 3, 4]`。如果某个端点已经不在当前视图里（例如之前早就被另一次压缩遮蔽掉了），直接抛错拒绝。
  2. **`assertSourceEventReferences`（第 221 行）**：拿着算出来的 `[1, 2, 3, 4]` 去核对事件自带的 `sourceEventSeqs`。只要漏写了一个被遮蔽编号，立刻拒收，确保事后审计永远能对上账。
  3. **`assertToolResultRewrite`（第 222 行）**：校验涉及工具结果的改写是否符合协议约束，防止把工具调用上下文拆残。
  4. **`assertSystemHeadRewrite`（第 223 行，定义在 `surface.ts:175-182`）**：专门死守 `nodes[0]` 的系统提示词——如果压缩插件算错了边界，试图把位于第 0 位的 `system/message` 一起替换掉，这里会当场拦截，只允许用另一条 `system/message` 精准改写单独那 1 个头节点。

四道闸门全部放行，`planSurfaceEvent` 才把算好的下标和替换元数据打包成 `{ kind: 'replace', seq: 7, startIdx: 1, endIdx: 4, ... }` 交出去。

---

### 2.3.4 原子生效与视图换代：`applySurfacePlan` 一行完成替换

回到 `Session.commit` 第 491 行的 `this.data.append([event])`。既然计划已经通过了全部前置体检，真正落地视图变更的 `applySurfacePlan` 就不再需要任何复杂校验，干脆利落地把状态切换做完（`packages/core/session-store/src/surface.ts:247-269`）：

```ts
# packages/core/session-store/src/surface.ts:247-269
  247  function applySurfacePlan(
  248    state: SurfaceFoldState,
  249    plan: SurfacePlan | undefined,
  250  ): SurfaceFoldReplacement | undefined {
  251    if (plan?.kind === 'append') {
  252      state.nodes.push(plan.seq)
  253    } else if (plan?.kind === 'replace') {
  254      state.nodes.splice(plan.startIdx, plan.endIdx - plan.startIdx + 1, plan.seq)
  255      state.replaceGeneration += 1
  256      state.contentGeneration += 1
  257    } else if (plan?.kind === 'project') {
  258      for (const [seq, message] of plan.messages) state.projectedMessages.set(seq, message)
  259      state.projections.add(plan.projection)
  260      state.contentGeneration += 1
  261    }
  262    if (plan?.kind !== 'replace') return
  263    return {
  264      seq: plan.seq,
  265      start: plan.start,
  266      end: plan.end,
  267      shadowedSeqs: plan.shadowedSeqs,
  268    }
  269  }
```

代入事件 `7` 的计划（`startIdx = 1, endIdx = 4, seq = 7`）：
- **第 254 行**：`state.nodes.splice(1, 4, 7)` 这一行代码瞬间把活跃视图从 `[0, 1, 2, 3, 4, 5]` 改写成 `[0, 7, 5]`，而物理日志 `this.log` 里依然完好保留着全部 8 条事件 `0..7`；
- **第 255–256 行**：`replaceGeneration` 和 `contentGeneration` 同步加一（`0 → 1`），明确对外宣告“模型看到的逻辑视图换代了”；
- **第 257–260 行**：除了“替换节点”，插件还可以通过 `project` 分支在不增删 `nodes` 列表的前提下，对已有历史节点做内容投影覆写，同样递增 `contentGeneration` 通知下游刷新。

---

## 2.4 这套方案的新代价、动手验证与下一道关卡

引入 `Surface` 视图层，同样不是免费的午餐：
- 每条进入模型视图的消息事件都要额外记录 `surfaceOp` 等元数据；
- `replace` 定位起止端点时，必须在当前 `nodes` 数组上做 `indexOf` 线性查找；
- 被遮蔽的旧历史永远保留在物理日志中，压缩节省的是模型上下文窗口，磁盘占用依然只增不减；
- 凡是属于**消息类事件**（需要进入模型视图的事件类型）却未携带合法的 `surfaceOp`，或者属于插件消息投影事件却缺少对应 `SessionMessageProjection` 定义时，都会在写入总闸被直接拒绝（而非消息类的纯审计事件，如 `compaction/summary`，不带 `surfaceOp` 即可正常落盘）。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证 `Surface` 的 `append` / `replace`、引用完整性校验、system head 保护以及消息投影行为：

```sh
pnpm vitest run packages/core/session-store/tests/surface.spec.ts packages/core/session-store/tests/message-projections.spec.ts
```

<details>
<summary>思考题 1：为什么 <code>planSurfaceEvent</code> 与 <code>applySurfacePlan</code> 要拆成两段式，而不是边校验边 <code>splice</code>？</summary>

如果边校验边修改 `state.nodes`，一旦前面改了一半、后面的断言（如 `assertSourceEventReferences` 或批量写入的第 3 条事件）抛错，内存里的视图就已经处于半损坏状态，与未写入的物理日志脱节。拆成纯只读的 `plan` 和确定性的 `apply`，可以保证任何校验失败时日志和视图都零副作用。

</details>

<details>
<summary>思考题 2：为什么 <code>assertSystemHeadRewrite</code> 要专门死守 <code>nodes[0]</code>？</summary>

系统提示词位于会话视图最前端（`nodes[0]`），承载着整个 Agent 的基础角色与安全约束。如果上下文压缩计算区间时出现越界 bug，把 `startSeq` 误算成 `0` 并用一条 `user/message` 摘要覆盖掉了 `nodes[0]`，后续所有步骤就会永久丢失系统提示词。在写入总闸强行拦截，能把这类高危 bug 挡在落盘之前。

</details>

---

现在，我们既有只追加的物理日志，也有了带版本号 `contentGeneration` 的可改写逻辑视图 `Surface`。接下来要面对的是一个更隐蔽的问题：**除了对话消息，发给大模型的完整 HTTP 请求里还有模型配置、采样参数、工具清单，以及各种插件拦截器——如果进程重启、会话分叉，或者某个插件在发请求前顺手改了内存里的对象，日志还能还原当时发出去的每一个字节吗？**

下一章，我们就把每一次发给模型的请求彻底锁死成日志的纯函数，并把本章留下的 `contentGeneration` 用在增量缓存和请求系列标记上。
