# 第 7 章：系统提示词的增量组装与 KV Prefix Cache 保护

在 Part I 里，我们看到每一步在 `preStep()` 中都会调用 `systemPrompt.assemble(...)`，但一直把它当成一个返回系统提示词的黑盒。现在把镜头拉近：在一个真实运行着的编码 Agent 里，系统提示词远不是一段写死的字符串——里面混着角色设定（persona）、各工具的使用指引、动态加载的技能说明，还经常跟着当前工作目录、日期、运行策略这些每步都可能变化的运行时信息。

一旦这些动态内容开始在对话中途频繁变动，你很快就会撞上一个直接关系到**延迟和账单**的底层机制：**大模型的 KV Prefix Cache（前缀缓存）**。

---

## 7.1 为什么“每步重新渲染系统提示词”会把缓存打穿？

先看清每次发给大模型的 `messages` 数组长什么样：

```text
messages = [
  [0] system:    角色设定 + 工具使用指引 + 技能说明   ← 整场对话最开头的一条（头节点）
  [1] user:      "帮我查一下 package.json"
  [2] assistant: 调用 read_file ...
  [3] tool:      { ... }
  ...
  [20] user:     "再改一下测试"
]
```

这里的 **`messages[0]` 是整条对话列表排在最前面的系统提示词（对应第 2 章 `Surface` 的节点 0）**。它在 KV Prefix Cache 里扮演着“整段前缀的锚点”角色。

原因在于大模型的注意力计算是从左到右逐个 token 推进的：后面每一个 token 的计算结果，都依赖前面所有 token 的状态。推理服务做前缀缓存时，会从 `messages[0]` 的第 1 个 token 开始往后逐一比对——只要前几万个 token 和上一次请求完全一致，服务端就直接复用缓存，大幅降低首字延迟和输入费用。

可反过来说，**只要最开头的 `messages[0]` 改动哪怕几个字，整条前缀在起跑线上就对不上了**：后面的 `messages[1]` 到 `messages[20]`（哪怕全都没变、动辄几万 token）都会瞬间失效，被迫从头重算；而如果能保持 `[0..20]` 原封不动、只把新内容追加在末尾的 `[21]`，前面整段历史就能继续保持一致。

理解了 `messages[0]` 的位置意义，再回头看最朴素的三种做法，就能一眼看穿它们为什么都会踩坑：

1. **做法一：每步把所有提示词重新拼成一整段，直接覆盖 `messages[0]`**。
   哪怕只是对话中途多加载了一个技能、或者某条工具指引改了两行，覆盖 `messages[0]` 都会让后面整段长对话的前缀缓存瞬间作废。更麻烦的是，把所有来源混成一整块字符串后，系统根本不知道哪一段改了、哪一段已经下线。
2. **做法二：把工作目录、运行策略这类高频变动信息也塞进 `messages[0]`，或者发请求前临时偷改**。
   塞进 `messages[0]`，等于让每次切目录都把前缀缓存从头砸穿；放到发请求前的钩子里临时偷改，又违背了第 3 章的“模型可见即落盘”，重启和分叉后根本重建不出来。
3. **做法三：历史被压缩之后，只在末尾继续追加新提示**。
   第 2 章讲过，历史压缩会把中间一大段旧消息折叠成一条摘要。此时如果只管在末尾追加新提示，之前散落在历史里的旧系统补丁还会残留下来，新旧指令互相打架；如果只换 `messages[0]` 而不清后面的旧补丁，同样会留下过期指令。

归根结底，这里有三股互相拉扯的力量：**高频环境信息要从系统提示词里剥出去**、**平时规则微调要尽量保住开头的 `messages[0]`**、**而历史压缩后又必须彻底清场并重建干净的 `messages[0]`**。

---

## 7.2 应该怎么设计：把不变的放开头，把变的追加到末尾

先不急着记代码里的类名和函数名，我们用四步大白话把整个方案的流程走通：

1. **第一步：把“稳定指令”和“高频环境信息”分家**。
   工作目录、当前状态这类经常变化的信息，干脆不写进系统提示词，而是打包成一条普通的“环境提醒”用户消息放进对话末尾。下一步如果环境没变，就什么也不发；只有环境真的变了（或旧提醒被压缩折叠掉了），才在末尾补发一条新提醒——全程不碰开头的 `messages[0]`。

2. **第二步：把系统提示词按来源拆段记账，“先算好，真正发请求前再写日志”**。
   角色设定、每个工具的使用说明、每个技能的规则，不再糊成一团，而是各自带着固定名字单独管理。每一步开始准备时，系统先把当前各来源的最新文本算出来暂存着，**先不写日志**——这样万一这一步在审批、压缩或用户取消环节半路夭折，日志状态不会被提前弄脏；等到真正准备发请求时，再把算好的各段文本和“日志里已经提交给模型的版本”逐段比对。

3. **第三步：常规变动走“尾部追加”，保住 `messages[0]` 不动**。
   平时如果只是某个技能更新了两行、或者某个工具下线了，绝不回去修改开头的 `messages[0]`，而是只把真正发生变化的这一小段作为一条新的系统消息，**追加到当前对话的末尾**（顺带写明“替代旧版”或“已下线”）。如果所有段落都没变，就一条也不写，零额外 token。这样在会话日志层，从 `messages[0]` 到上一轮的整段历史前缀始终保持不动。

4. **第四步：历史被压缩后，走“先清旧补丁，最后换 `messages[0]`”**。
   一旦日志里发生了历史压缩，前面的对话前缀本来就已经被重写，正好借这个时机做一次彻底整理：先把历史上零散追加在后面的旧系统消息逐个替换清空，**直到最后一步，才把开头的 `messages[0]` 替换成一份完整、干净的新版系统提示词**。之所以一定要把“换掉 `messages[0]`”放在最后，是因为哪怕清理到一半进程意外中断，系统重启后依然能看出“还没完成换头重置”，下一次直接接着把清理和换头重跑完，绝不留半成品。

整条流程可以用下面这张图一次看清：

```mermaid
flowchart TD
    A["每步准备阶段\n收集各来源文本与当前环境信息\n(先暂存，不写日志)"] --> B{"环境信息变了吗？\n(工作目录 / 运行状态等)"}
    A --> C["真正发请求前：对比日志里已提交的各段指令"]

    B -- "没变" --> B0["不写入，零冗余"]
    B -- "变了 / 旧提醒被压缩" --> B1["在对话末尾追加一条\n普通环境提醒消息 (不动 messages[0])"]

    C --> D{"刚发生过历史压缩，\n需要彻底重建吗？"}
    D -- "否（常规步骤）" --> E["按段名找出新增 / 改写 / 下线的段落"]
    E -- "有变化" --> E1["只把变化段落追加到对话末尾\n(保住开头的 messages[0] 与历史前缀)"]
    E -- "无变化" --> E0["不写入，零额外开销"]

    D -- "是（压缩后重建）" --> R1["1. 逐个清空历史上零散追加的旧系统补丁"]
    R1 --> R2["2. 最后一步才把 messages[0] 换成完整新版\n(中途中断则标记未消，下次可安全重跑)"]
```

在进入源码前，还有一个容易混淆的边界需要先点清：**“尾部追加”直接保住的是会话日志的逻辑前缀不变**；但最终发到模型服务端能不能命中 KV Cache，中间还隔着两层——所选模型适配器是否支持在对话历史中间携带系统更新，以及服务端自身的缓存策略与过期时间。下面我们看这些机制在 DeepSeek Harness 源码里各自落到了哪个类与函数上。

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
- **第 2 步（常规增量，第 875–881 行）**：只返回一条带 `{ surfaceOp: 'append' }` 的增量 `system/message`，保住节点 0 与之前所有 Session 前缀不变。注意准入层与适配器层是解耦的：具体线缆请求能否原样保留这条中插系统消息，取决于模型路由是否声明支持 `systemPromptUpdate: 'in-history'`（见 `packages/llm/llm/src/types.ts:444-450`；不支持该能力的路由会在序列化阶段将多条系统文本合并回头部，见 `packages/llm/llm-deepseek/src/serialize.ts:107-115`）；只有在支持 `in-history` 的路由上，线缆前缀才同步保持稳定，具备复用服务端 KV Cache 的条件；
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
