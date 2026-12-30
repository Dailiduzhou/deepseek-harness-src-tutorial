# 第 3 章：对话太长塞不下怎么办？不删日志也能改写模型视角

想象一个再平常不过的编码场景：你让 Agent 排查一个棘手的线上 bug。它先读了十几个源代码文件，又跑了三轮测试并吞进几千行报错日志，接着还看了几张前端页面截图。走到第 40 步时，累计发送给模型的 `messages` 已经逼近大模型的上下文窗口上限——即使还没撞墙，每次请求都带着几十步前早已过时的长日志和大截图，不仅响应越来越慢、费用飙升，模型的注意力也会被陈旧噪音稀释。

这时候，Agent 必须做**上下文压缩（compaction）**或者**图片卸载**：把前面几十步零碎的读写过程压缩成一段精炼的摘要，或者把早期消息里沉重的截图替换成轻量的占位描述，然后再继续往下干活。

---

## 3.1 直觉做法为什么都会撞墙？

如果你手里只有一个普通的 `messages` 数组，面对这个问题，你的第一反应几乎肯定是：

> “把数组前面 30 条删掉（`messages.splice(1, 30, summaryMessage)`），把摘要塞到原位不就行了吗？”

很简单，对吧？但现在我们手里有一条在第 2 章刚刚立稳的底线：**Session 日志是只追加的，而且每次发给模型的请求必须是日志的纯函数。** 在这条底线下，把上面那句直觉放进真实系统，三条看起来最顺手的路全都会出问题：

1. **路子一：日志不动，只在发请求前的内存里偷偷把 `messages` 裁短**。  
   这是最容易想到的偷懒办法，但它直接推翻了第 2 章的全部努力：磁盘日志里还是那 40 步原文，内存里发出去的却是裁过的摘要；如果同时挂了两个插件（一个做摘要压缩、一个做图片卸载），它们谁先跑、谁后跑顺序极其敏感，而且事后翻日志根本不知道哪一次压缩覆盖了哪几条原始记录。
2. **路子二：直接修改或删除磁盘日志里的旧事件**。  
   物理删改日志同样不可接受：
   - **用户界面和审计历史会丢失**：压缩是为了给模型省窗口，不是要把用户聊天记录抹掉；用户依然需要向上滚动查看第 12 步工具到底输出了什么报错。
   - **无法回溯和分叉（fork）**：如果模型生成的那段摘要不小心漏掉了一个关键线索，你想回到压缩前的某个节点分叉重试，物理日志一旦被覆盖就彻底回不去了。
3. **路子三：日志里追加一条“摘要事件”，然后去改 `deriveMessages()` 的代码，写死 `if (遇到摘要事件) 就跳过前面若干条`**。  
   今天加一个摘要压缩的 `if`，明天加一个图片卸载的 `if`，后天再加一个单条工具结果改写的 `if`——每出现一种新的历史改写策略，核心存储引擎的 `deriveMessages()` 就被迫长出一堆互相缠绕的特判逻辑。

仔细看这三条死路，它们背后指向的是同一个设计盲区：**我们把“物理上曾经发生过什么”和“模型此刻应该看到什么”，硬绑在了同一条数组上。**

---

## 3.2 应该怎么设计：把“物理真相”和“模型视图”拆开

一旦把这两件事分开，解法就变得非常干净——而且完全不破坏只追加日志：

- **物理日志（`log`）只增不减**：就像会计的流水账本，每一笔历史事件永远留在磁盘上，按 `0, 1, 2, ...` 顺序编号，一字节不删。
- **逻辑视图（叫做 `Surface`）维护一份“活跃编号列表”（`nodes`）**：它本身只是一串轻量的整数编号，回答一个单一的问题——**“此时此刻，发给模型的 `messages` 应该由日志里的哪几条事件组成？”**

怎么更新这张活跃编号列表？不是让存储引擎去猜每个插件的业务语义，而是**让每一条会进入模型对话的事件在写入日志时，自带一条极简的视图指令（`surfaceOp`）**：

- **`append`（追加）**：把我自己的编号放到活跃列表末尾；
- **`replace`（替换 `[startSeq, endSeq]`）**：把活跃列表中从 `startSeq` 到 `endSeq` 这一闭区间全部摘掉，原位换成我自己的编号——同时，我必须在事件元数据里用 `sourceEventSeqs` 完整列出被我遮蔽掉的所有编号，留下可追溯的账目。

我们用一个具体例子走一遍完整的数据变化，不用任何术语也能一眼看懂：

```text
假设第 0~5 条事件已经正常追加进日志：
  物理日志 log : [0: system, 1: user, 2: assistant, 3: tool/result, 4: assistant, 5: user]
  模型视图 nodes: [0, 1, 2, 3, 4, 5]     （contentGeneration = 0）

现在触发上下文压缩，决定把 [1..4] 四条历史折叠成一条摘要检查点：
  1. 追加第 6 条事件：compaction/summary（纯审计记录，不带 surfaceOp，不进模型视图）
  2. 追加第 7 条事件：user/message（摘要正文）
       - surfaceOp: { op: 'replace', startSeq: 1, endSeq: 4 }
       - sourceEventSeqs: [..., 6, 1, 2, 3, 4]

写入完成后的状态：
  物理日志 log : [0, 1, 2, 3, 4, 5, 6, 7]   ← 原始事件 1~4 一个字节都没删！
  模型视图 nodes: [0, 7, 5]                  ← 模型下次只会看到 0、7、5 三条消息！
  contentGeneration: 0 → 1                  ← 视图换代，自动触发第 2 章缓存失效！
```

看看这套方案一举解决了多少问题：
1. **物理日志绝对只追加**：界面展示、审计回放、压缩前分叉全部完好无损；
2. **核心存储不再耦合业务**：不管是上下文摘要压缩、图片卸载还是其他历史改写，对存储层来说全都只是“写入一条带 `surfaceOp: replace` 的普通事件”；
3. **与第 2 章自动咬合**：只要发生 `replace`，`contentGeneration` 递增——第 2 章的 `deriveMessages()` 自动清空缓存重算，`buildRequest()` 也自动检测到 `surfaceGeneration` 变化并在 `request/header` 上标记新消息系列（`startsSeries` / `reason: 'series'`）。

### 还有一个不能漏的细节：写进日志之前必须先校验

如果允许随便往日志里写一条 `replace`，很容易写出把整个会话搞坏的脏数据：比如替换了一个根本不在当前视图里的编号、忘了把被遮蔽的编号填进 `sourceEventSeqs`、或者一不小心把位于 `nodes[0]` 的系统提示词（`system/message`）给压缩吞掉了。

因此，**校验必须卡在事件真正进入 `log` 之前**，拆成“两段式”：
1. **先只读规划（plan）**：检查序号连续性、视图元数据、替换区间合法性、引用完整性和系统头节点保护，生成一份变更计划；任何一条规则不满足直接抛错，**此时日志和视图纹丝未动**。
2. **再原子提交（apply + push）**：校验通过后，在同一个同步代码段里把事件写入日志、更新视图、持久化并通知观察者。

---

## 3.3 落到 DeepSeek Harness 源码里怎么实现

带着上面的清晰心智模型，我们把源码拆成四个短切片，逐一验证它们是如何落地的。

### 3.3.1 只读规划：`planSurfaceEvent` 守住所有不变量

在 `packages/core/session-store/src/surface.ts` 中，任何一条即将入库的事件都要先过 `planSurfaceEvent`。先看它对 `append` 和 `replace` 的核心分流与校验（`surface.ts:216-231`）：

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

在这之前（`surface.ts:194-215`），它还会先校验事件序号连续（`event.seq === expectedSeq`）、元数据格式合法（如果某条消息事件漏传了 `surfaceOp` 直接拒收）以及扩展投影定义存在。到了 `replace` 分支，连续四道断言全部跑完才产出计划：
- `replacementRange`：确认 `startSeq` 和 `endSeq` 确实在当前活跃的 `state.nodes` 中，且起止合法；
- `assertSourceEventReferences`：强制 `event.sourceEventSeqs` 必须包含全部被遮蔽的 `shadowedSeqs`；
- `assertToolResultRewrite`：守住工具结果改写的协议约束；
- `assertSystemHeadRewrite`（`surface.ts:175-182`）：保护 `nodes[0]` 的系统提示词——如果要改写第 0 号节点，新事件也必须是 `system/message` 且只覆盖这 1 个节点，杜绝压缩时误把 system prompt 一起吞掉。

### 3.3.2 确定性应用：`applySurfacePlan` 一行完成替换

校验通过后，`applySurfacePlan` 执行真正的状态更新（`packages/core/session-store/src/surface.ts:248-262`）：

```ts
# packages/core/session-store/src/surface.ts:248-262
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
```

整套逻辑异常克制：
- `append` 就是 `state.nodes.push(plan.seq)`；
- `replace` 就是第 254 行那一句 `state.nodes.splice(...)`，紧接着递增 `replaceGeneration` 和 `contentGeneration`；
- `project` 则支持插件在不改动 `nodes` 结构的情况下对已有消息做投影覆盖，同样递增 `contentGeneration` 让缓存失效。

### 3.3.3 卡在写入总闸：`Session.commit`

这套校验挂在什么位置？正是第 1 章提到的 `Session.append` 内部的 `commit` 方法（`packages/core/session-store/src/index.ts:481-494`）：

```ts
# packages/core/session-store/src/index.ts:481-494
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
```

留意这四步的严格先后次序：
1. **先校验**（第 482 行）：`validateNext(event)` 失败直接抛异常，下面三行完全不会执行，非法事件进不了日志；
2. **再写内存日志**（第 490 行：`this.log.push(event)`）；
3. **再写数据层**（第 491 行：`this.data.append([event])`，内部应用 surface 更新并持久化）；
4. **最后同步通知观察者**（第 492-494 行），而且包在异常隔离里，单个观察者报错不会破坏已提交的日志状态。

### 3.3.4 实战例子：上下文压缩插件如何调用这套机制

在每一步进入 `step/start` 之前（`agent/pre-step` 阶段），压缩插件算好摘要后，只需要按顺序调用两次 `session.append`（`packages/compaction/compaction-basic/src/region.ts:749-769`）：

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

看最后 4 行就能体会解耦的效果：压缩插件先写一条不进模型视图的 `compaction/summary` 留存统计和元数据，再写一条带 `surfaceOp: { op: 'replace', startSeq: start, endSeq: end }` 的 `user/message` 检查点，并把 `startEvent.seq`、`summaryEvent.seq` 和全部 `shadowedSeqs` 填进 `sourceEventSeqs`。图片卸载也是完全一样的写法——不需要改 `Session` 内核一行代码。

---

## 3.4 这套方案的新代价与下一道关卡

引入 `Surface` 视图层，同样不是免费的午餐：
- 每条进入对话的消息事件都要额外记录 `surfaceOp` 等元数据；
- `replace` 定位起止端点时，必须在当前 `nodes` 数组上做 `indexOf` 线性查找；
- 被遮蔽的旧历史永远保留在物理日志中，压缩节省的是模型上下文窗口，磁盘占用依然只增不减；
- 任何第三方插件如果发出了未带 `surfaceOp` 的消息事件，会在写入总闸直接被拒绝。

至此，日志记录、请求纯函数重建、不删日志的历史改写，三块最核心的数据地基已经严丝合缝。但接下来，我们必须直面 Agent 循环里最容易“出事故”的环节：**当模型真的吐出一批工具调用，而工具要在真实世界里读写文件、执行命令时，人工审批、并发执行、用户取消和进程崩溃会同时袭来。**
