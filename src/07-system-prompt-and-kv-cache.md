# 第 7 章：系统提示词的增量组装与 KV Prefix Cache 保护

在 Part I 里，我们看到每一步在 `preStep()` 中都会调用 `systemPrompt.assemble(...)`，但一直把它当成一个返回系统提示词的黑盒。现在把镜头拉近：在一个真实运行着的编码 Agent 里，系统提示词远不是一段写死的字符串——里面混着角色设定（persona）、各工具的使用指引、动态加载的技能说明，还经常跟着当前工作目录、日期、运行策略这些每步都可能变化的运行时信息。

一旦这些动态内容开始在对话中途频繁变动，你很快就会撞上一个直接关系到**延迟和账单**的底层机制：**大模型的 KV Prefix Cache（前缀缓存）**。

---

## 7.1 为什么“每步重新渲染系统提示词”会把缓存打穿？

大多数现代 LLM 推理服务都会对发过来的 `messages` 做前缀缓存：只要这次请求的前半段 token 序列和上一次完全一致（从 `messages[0]` 系统提示词开始逐 token 匹配），服务端就无需重新计算这几万个 token 的注意力状态，直接命中缓存，首字延迟和输入费用都能大幅下降。

问题在于，**前缀缓存极度敏感——只要 `messages[0]` 里的第 10 个 token 变了一个字符，后面整段几万 token 的对话历史都会从头失效。**

回头看最初最朴素的实现：每走一步都把所有来源重新拼成一整段文本，覆盖写进 `messages[0]`（`Surface` 节点 0）。把它放进长对话，三种看似顺手的做法全都会踩坑：

1. **做法一：每步重新渲染完整 system prompt 并覆盖头节点**。
   哪怕只是新加载了一个技能、或者某条工具指引改了两行，覆盖 `messages[0]` 都会让提供方的 KV Prefix Cache 从第 1 个变化 token 起全线失效。更糟的是，把所有来源压扁成一段没有归属的字符串后，系统根本分不清“到底是哪一段变了、哪个来源已经下线退役”。
2. **做法二：把工作目录、策略等高频动态上下文塞进 system prompt，或者在 `agent/request` 里临时裁剪**。
   塞进 system prompt，等于让高频抖动的环境信息天天去砸固定前缀的缓存；放到 `agent/request` 里临时改写，又直接违背第 3 章的“模型可见即落盘”，监听器顺序敏感，重启和分叉后根本重建不出来。
3. **做法三：发生 compaction（历史压缩）之后，只在末尾追加一段新提示**。
   第 2 章讲过，compaction 会用 `surfaceOp: replace` 遮蔽一大段旧历史。如果压缩之后只管在末尾追加新提示，之前散落在历史里的旧 system 增量节点或者旧通知可能还在视图中残留，新旧指令打架；而如果只清头节点，又会漏掉此前追加出来的增量 system 节点。

归根结底，这里有三股互相拉扯的力量：**高频动态信息要与固定指令解耦**、**普通变更要尽量保住已提交前缀**、**而历史压缩后又必须彻底重建干净的头节点**。

---

## 7.2 应该怎么设计：来源化、增量准入与压缩后重建

DeepSeek Harness 用四条清晰的分层边界把这三股力量理顺了：

1. **把“系统指令（`PromptSection`）”和“运行时上下文（`PromptContext`）”彻底分家**：
   - 每个 `PromptSection` 拥有稳定的唯一名字 `name`、有限排序值 `order`、可选的替换/退役提示（`replacement` / `retirement`）以及独占标志 `complete`；
   - 工作目录、环境状态这类高频变化的 `PromptContext` 根本不进 `system/message`，而是由 `RuntimeContextProjection` 打包成带来源标记的 **user-role 快照消息**（`<system-reminder>`）放进对话历史——内容没变就不重复发，只有内容变化或旧快照被压缩遮蔽时才追加一条新快照。
2. **把“组装（`assemble()`）”和“准入写入（`systemUpdates()`）”拆成惰性两步**：
   - `preStep()` 先跑 `assemble()`，捕获当前各来源渲染出来的文本和生命周期，但**绝不立刻写日志**；它只返回一个惰性回调 `systemUpdates(retry)`；
   - 直到这一步真的跨过准备边界准备落盘时，才调用 `systemUpdates(retry)` 把捕获到的文本和 Session 已提交投影做 diff。这样就算 `preStep` 中途被取消、被拒绝或抛错，已提交状态绝不会被提前推进。
3. **常规变更走“尾部增量追加”，保护 `messages[0]` 前缀**：
   - 通过专门的日志投影 `sectionAdmissionsDefinition` 从历史事件折叠出 `{ sections, complete, needsRebuild }`；
   - 日常只新增、修改或退役了某一个 section 时，绝不动 `messages[0]`，而是把真正发生变化的这一小段作为新的 `system/message` 以 `surfaceOp: 'append'` 追加在尾部（连带附上替换或退役提示）。此前提交的 Session 消息前缀保持不变；
   - 需要注意三个彼此独立的层次：**Session 逻辑前缀稳定**（准入层通过尾部追加保住节点 0 不变）、**实际 wire request 前缀稳定**（取决于具体 LLM 适配器是否支持 `systemPromptUpdate: 'in-history'`——例如不支持历史中插系统消息的路由，适配器会在序列化阶段把多条系统文本合并回头部，见 `packages/llm/llm/src/types.ts:444-450` 与 `packages/llm/llm-deepseek/src/serialize.ts:107-115`），以及**服务端 KV Cache 命中**（还受提供方缓存策略与 TTL 约束）；
   - 即便进入新请求系列（`series`），只要有效文本没变，也不会无谓地清空重写节点 0。
4. **压缩之后（或 `needsRebuild` 置位）走“先清旧增量、再换头节点”的原子顺序**：
   - 一旦日志里出现 `compaction/summary`（或旧格式导入的不带 `source.sections` 的系统消息），投影立刻把 `needsRebuild` 置为 `true`；
   - 下一次 `systemUpdates` 发现 `needsRebuild` 为真，先把 `surface.systemNodes` 里所有排在后面的非空增量 system 节点逐个用 `surfaceOp: replace` 置空清理，**最后一步才替换头节点 `head`**（带上 `source.reset` 标记清除 `needsRebuild`）。把头节点放在最后写，意味着哪怕清理到一半中断了，`needsRebuild` 依然保持为 `true`，下一次恢复会自动重跑重建，绝不留半成品。

整条分流逻辑可以用下面这张图一次看清：

```mermaid
flowchart TD
    A["preStep 调用 systemPrompt.assemble()\n捕获所有 PromptSection 与 PromptContext"] --> B{"运行时上下文 PromptContext"}
    A --> C["惰性回调 systemUpdates(retry)\n读取日志投影 { sections, complete, needsRebuild }"]

    B -- "与上次保留快照 deepEqual" --> B0["不写入，零冗余"]
    B -- "内容变化或旧快照被遮蔽" --> B1["RuntimeContextProjection.project()\n追加 user/message (<system-reminder>)"]

    C --> D{"needsRebuild 为真吗？\n(如刚发生 compaction/summary)"}
    D -- "否 (常规路径)" --> E["assembleSystemAdmission 按 name 做 diff\n仅筛出新增 / 文本或顺序变化 / 退役的 section"]
    E --> E1["以 surfaceOp: 'append' 追加新 system/message\n(保住 Session 节点 0 前缀；在 in-history 路由下可保持线缆前缀稳定)"]

    D -- "是 (重建路径)" --> R1["1. 逐个用 surfaceOp: replace 清空后续非空 system 增量节点"]
    R1 --> R2["2. 最后用 surfaceOp: replace 重写头节点 head (带 source.reset)\n(中途失败则 needsRebuild 仍为 true，可安全重试)"]
```

---

## 7.3 落到 DeepSeek Harness 源码里怎么实现

为了把四段代码自然串起来，我们跟拍一个连贯的三步场景：

> - **第 1 步（全新对话）**：首次提交系统提示，写入节点 0；
> - **第 2 步（动态变更）**：某个技能 section 文本更新，同时当前工作目录变了；
> - **第 3 步（compaction 之后）**：刚落盘一条 `compaction/summary`，系统必须清理旧增量并重建干净的头节点。

顺着“日志如何折叠状态 → 如何算 diff → 如何生成写盘更新 → 动态上下文如何走旁路”的真实数据流逐段拆解。

---

### 7.3.1 状态真相从哪来：`sectionAdmissionsDefinition` 的投影折叠

系统并不在内存里另存一份易失的“当前提示词状态”，而是和第 5 章的 `Inbox` 一样，靠事件日志实时折叠出 `{ sections, complete, needsRebuild }`（`packages/core/system-prompt/src/projection.ts:41-63`）：

```ts
# packages/core/system-prompt/src/projection.ts:41-63
   41    if (eventType === 'compaction/summary') {
   42      return state.needsRebuild ? state : { ...state, needsRebuild: true }
   43    }
   44    if (event.type !== 'system/message') return state
   45
   46    const message = event.data.message
   47    const source = message.source
   48    // Earlier releases, format migrations, and importers write whole prompts or placeholders without sections.
   49    if (source.sections === undefined) return { sections: [], complete: false, needsRebuild: true }
   50    if (!source.reset && source.sections.length === 0) return state
   51    const sections = new Map((source.reset ? [] : state.sections).map(section => [section.name, section]))
   52    for (const section of source.sections) {
   53      if (section.state === 'retired') sections.delete(section.name)
   54      else {
   55        sections.set(section.name, { name: section.name, order: section.order, text: textAt(message, section.contentIndex) })
   56      }
   57    }
   58    return {
   59      sections: [...sections.values()],
   60      complete: source.complete === true,
   61      // Only the reset that ends a rebuild is written while one is pending.
   62      needsRebuild: source.reset ? false : state.needsRebuild,
   63    }
```

把我们的三步场景代进这 23 行：
- **第 1、2 步正常写入 `system/message`**：只要消息带有 `source.sections`，第 51–57 行就按 `section.name` 合并进 `Map`（遇到 `state === 'retired'` 就删除该名字），忠实记录每个 section 最后一次提交给模型的文本和 `order`；
- **第 3 步刚写完 `compaction/summary`（第 41–43 行）**：折叠函数立刻把 `needsRebuild` 置为 `true`（如果日志里读到早期版本或导入的、不带 `source.sections` 的整段系统消息，第 49 行也会同样触发 `needsRebuild: true`）；
- **重建完成（第 51、62 行）**：只有当一条带着 `source.reset` 的重建系统消息最终落盘时，`sections` 才从空 `Map` 重新建立，且 `needsRebuild` 才翻转回 `false`。

---

### 7.3.2 决定“追加还是重建”：`assembleSystemAdmission`

拿到投影状态 `state` 和本步新渲染出的 `sections` 后，准入决策完全收口在纯函数 `assembleSystemAdmission` 里（`packages/core/system-prompt/src/admission.ts:87-115`）：

```ts
# packages/core/system-prompt/src/admission.ts:87-115
   87  export function assembleSystemAdmission(
   88    state: SectionAdmissions,
   89    sections: readonly RenderedSection[],
   90  ): SystemAdmission {
   91    const previous = new Map(state.sections.map(section => [section.name, section]))
   92    const eligibleSections = sections.filter(section => section.kind !== 'retired' || previous.has(section.name))
   93
   94    const complete = sections.some(section => section.complete)
   95    if (state.needsRebuild) {
   96      return { kind: 'rebuild', message: rebuildSystemPrompt(previous, eligibleSections, complete) }
   97    }
   98    if (complete !== state.complete) {
   99      return { kind: 'append', messages: [replaceSystemPrompt(state, sections, eligibleSections)] }
  100    }
  101
  102    const updates: RenderedSection[] = []
  103    for (const section of eligibleSections) {
  104      const committed = previous.get(section.name)
  105      if (section.kind === 'retired') {
  106        updates.push(section)
  107        continue
  108      }
  109      if (committed === undefined) {
  110        if (complete || section.text.length > 0) updates.push(section)
  111        continue
  112      }
  113      if (committed.text !== section.text || committed.order !== section.order) updates.push(section)
  114    }
  115    if (updates.length === 0) return { kind: 'append', messages: [] }
```

留意四处关键过滤条件：
1. **退役通知只发给曾准入过的来源（第 92 行）**：如果一个来源从未给当前会话提交过（`!previous.has(section.name)`），即使它退役了也不会无端往对话里塞一条“某来源已移除”的噪音；
2. **`needsRebuild` 优先触发重建（第 95–97 行）**：第 3 步刚做过 compaction，这里直接返回 `{ kind: 'rebuild', message }`；
3. **`complete` 模式切换（第 98–100 行）**：当某个独占 `complete` 段开启或退出时，走整段替换消息；
4. **普通步骤只挑真正变化的那几个段（第 102–115 行）**：第 2 步只有一个技能 section 的 `text` 或 `order` 变了，其他未变的 section 统统跳过；如果一个也没变，第 115 行直接返回空数组 `messages: []`，一步多出来的系统提示 token 是 0（若 `updates.length > 0`，函数后续行会把这些变化段连同替换/退役提示打包成一条追加消息）。

---

### 7.3.3 真正落盘：`systemUpdates` 如何安排“先清后换头”的写入顺序

回到 `SystemPrompt` 的惰性落盘方法 `systemUpdates`（`packages/core/system-prompt/src/index.ts:870-896`）。注意它在 `step()` 中真正准备发请求前才被调用：

```ts
# packages/core/system-prompt/src/index.ts:870-896
  870    private systemUpdates(session: Session, sections: readonly RenderedSection[], retry: boolean): SystemUpdate[] {
  871      const state = this.admission.stateOf(session)
  872      // System changes that another writer logs between attempts wait for the next assembly.
  873      if (retry && !state.needsRebuild) return []
  874      const admission = assembleSystemAdmission(state, sections)
  875      if (admission.kind === 'append') {
  876        // The first commitment reserves a system head even without instructions.
  877        const messages = admission.messages.length === 0 && session.surface.nodes.length === 0
  878          ? [createMessage({ role: 'system', content: [], source: { kind: 'system-prompt', sections: [] } })]
  879          : admission.messages
  880        return messages.map(message => ({ message, intent: { surfaceOp: 'append' } }))
  881      }
  882
  883      const [head, ...additions] = session.surface.systemNodes
  884      const updates: SystemUpdate[] = []
  885      for (const { seq, isEmpty } of additions) {
  886        if (isEmpty) continue
  887        const message = createMessage({
  888          role: 'system', content: [], source: { kind: 'system-prompt', sections: [] },
  889        })
  890        updates.push({ message, intent: { surfaceOp: { op: 'replace', startSeq: seq, endSeq: seq }, sourceEventSeqs: [seq] } })
  891      }
  892      // A head reset completes recovery; write it last so interrupted cleanup stays pending.
  893      updates.push({ message: admission.message, intent: head === undefined
  894        ? { surfaceOp: 'append' }
  895        : { surfaceOp: { op: 'replace', startSeq: head.seq, endSeq: head.seq }, sourceEventSeqs: [head.seq] } })
  896      return updates
```

对照我们的三步场景，这 27 行覆盖了四个关键分支：
- **第 1 步（全新对话，第 877–879 行）**：哪怕当前没有任何有效系统指令，只要 `session.surface.nodes.length === 0`，也强制在节点 0 预留一条空的 `system/message`，把头节点的位置先占住；
- **请求重试期间（第 873 行）**：如果是同一步里的请求重试（`retry === true`），除非中途发生 compaction 把 `needsRebuild` 置了位，否则直接返回 `[]`，绝不在重试间隙把别的写者带来的系统改动掺进来；
- **第 2 步（常规增量，第 875–881 行）**：只返回一条带 `{ surfaceOp: 'append' }` 的增量 `system/message`，保住节点 0 与之前所有 Session 前缀不变（当所选模型路由支持 `in-history` 系统更新时，实际线缆请求的前缀也随之稳定，从而具备复用服务端 KV Cache 的前提）；
- **第 3 步（compaction 后的重建，第 883–896 行）**：先从 `session.surface.systemNodes` 拆出头节点 `head` 和后面所有增量节点 `additions`。第 885–891 行先逐个用空 `system/message` + `surfaceOp: replace` 把旧增量节点清理掉；**第 893–895 行最后才写入替换 `head` 的重建消息**——回顾 7.3.1，只有这条带 `source.reset` 的消息落盘才会清除 `needsRebuild`，因此万一清理中途中断，下一次恢复依然能接着把剩下的清理与重建跑完。

---

### 7.3.4 高频动态上下文的旁路：`RuntimeContextProjection`

再看第 2 步里同时变化的“工作目录”去哪了——它压根没碰 `system/message`，而是由 `RuntimeContextProjection.project` 转成了一条 user-role 的 `<system-reminder>` 快照消息（`packages/core/agent-loop/src/runtime-context.ts:76-92`）：

```ts
# packages/core/agent-loop/src/runtime-context.ts:76-92
   76    project(sections: readonly ContextSnapshotSection[]): UserMessage | undefined {
   77      const previous = this.retained?.sections
   78      if (this.retained === undefined && sections.length === 0) return
   79      if (previous !== undefined && deepEqualJson(previous, sections)) return
   80      const intro = this.retained === undefined
   81        ? 'The following information describes your current session:'
   82        : 'The following information describes your current session. It replaces earlier versions of this context, including any retained in conversation summaries.'
   83      const body = sections.map(section => section.text).join('\n\n')
   84        .replace(/<\/system-reminder\s*>/gi, tag => `<\\${tag.slice(1)}`)
   85      const snapshot = sections.length === 0
   86        ? CLEARED
   87        : `<system-reminder>\n${intro}\n\n${body}\n</system-reminder>`
   88      return createUserMessage({
   89        content: [{ type: 'text', text: snapshot }],
   90        source: { kind: SOURCE, form: 'snapshot', sections },
   91      })
   92    }
```

留意第 79 行和第 84 行两个实用细节：
- 第 79 行用 `deepEqualJson(previous, sections)` 去重——只要工作目录、环境上下文没变，就返回 `undefined`，不会每步往对话里刷重复的环境提醒；而如果之前的快照被 compaction 遮蔽了，`this.retained` 失效，就会自动重新补发一份带“取代更早版本”导语的快照；
- 第 84 行对正文里可能出现的 `</system-reminder>` 闭合标签做转义，防止动态内容（比如奇怪的目录名或外部文本）提前闭合包裹标签。

---

## 7.4 代价、动手验证与下一步

这套增量提示词组装方案的代价同样明确：
- section 的来源生命周期只在当前进程内存中保留，进程重启后，重启前已经销毁的来源不会补发退役通知；
- 每次 `assemble()` 都要重新求值各 provider、按 `order` 排序并做文本比对；
- `complete` 独占段互斥且会覆盖 `waterfall` 对普通 section 的修改；
- 当动态文本里包含字面花括号时，需要显式使用 `interpolate: false` 避开模板插值；
- compaction 后的第一次请求仍然要付出一次头节点重写——这是为了彻底清除过时指令而刻意换取的一次前缀重置。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证系统提示词增量准入、替换/退役通知、compaction 重建以及空头预留：

```sh
pnpm exec vitest run packages/core/system-prompt/tests/admission.spec.ts packages/core/system-prompt/tests/system-prompt.spec.ts
```

<details>
<summary>思考题 1：为什么普通系统提示词变更采用“尾部追加 <code>system/message</code>”，而 compaction 之后却必须“先清旧增量、最后替换头节点”？</summary>

普通步骤里如果直接覆盖 `messages[0]`，Session 前缀从头改写，提供方的 KV Prefix Cache 会立刻全线失效；把变动的那一两个 section 追加到尾部，可以保住 Session 逻辑前缀不变，在支持 `in-history` 系统更新的路由上使线缆请求前缀保持稳定，为复用服务端前缀缓存创造条件。而 compaction 已经用 `surfaceOp: replace` 改写了历史前缀，此时缓存前缀本来就进入新系列；如果不清理历史中残留的增量 system 节点并重写头节点，过时指令会继续误导模型。把“替换头节点（带 `source.reset`）”放到最后一步写入，则保证了清理过程中若发生中断，`needsRebuild` 仍为真，下次可以安全重跑。

</details>

<details>
<summary>思考题 2：为什么 <code>systemPrompt.assemble()</code> 不直接把变更写进 <code>Session</code>，而是返回一个惰性的 <code>systemUpdates(retry)</code>？</summary>

`assemble()` 运行在 `preStep()` 阶段，在这之后还要跑 `agent/pre-step` 拦截链（可能发生 compaction、拒绝本步或被用户取消）。如果组装时就急着写日志，一旦这一步最终被取消或跳过，已提交状态就会被提前推进，甚至与随后发生的压缩交错。把“渲染组装”与“对照已提交投影真正落盘”拆成两步，就能确保只有真正进入请求的步骤才推进系统提示词状态。

</details>

---

现在，发给模型的提示词前缀与动态上下文都已经各自收口到明确的日志投影边界。接下来，我们要揭开从第 1 章一直按住不表的最大黑盒：**`Session.append` 把事件写进磁盘之后，跨进程争抢写入、父会话正在写时突然要 fork、以及几十上百 MB 的历史版本日志要跨 V0→V4 迁移读取，底层存储究竟是怎么扛住的？**
