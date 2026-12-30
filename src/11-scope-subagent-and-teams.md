# 第 11 章：多 Agent 协作与作用域隔离（Subagent & Agent Teams）

前十章我们一直在打磨单个 Agent 实例。但在真实的复杂工程任务里（例如同时探索代码库、修改后端接口、补齐前端页面和跑测试），把所有工作全塞进一个上下文窗口既慢又容易互相干扰——主 Agent（Lead）自然需要派生出若干个子 Agent（Subagent）并行推进，甚至组成一个带共享任务板的 **Agent Team**。

可一旦进程里同时跑着一棵甚至多棵 Agent 树，四个多实例协作独有的麻烦立刻迎面撞来：

1. **工具、提示词和事件全局串味**：子 Agent A 加载了一套只属于它的权限、persona 或工具过滤器，如果注册表和事件监听全是上下文全局可见的，立刻会污染主 Agent 和兄弟子 Agent B。
2. **分叉（fork）与委派（subagent）傻傻分不清**：如果拿同一个 `parentSession` 字段既表达“用户手工分叉出的独立分支”，又表达“主 Agent 派生的子代理”，下游消费方就会对普通 fork 发假的子代理启动事件、或者在停止原会话时误杀用户独立分叉出去的新对话。
3. **停止父会话时，要么误杀兄弟树，要么漏杀深层孙子代理**：子代理还可能继续派生孙子代理，而且有的子代理正在初始化物化（materialization）途中、有的处于托管驻留态、有的则是未托管运行中子孙。一刀切全局 `dispose` 会把不相关的对话树一起杀掉，只停直接子级又会把深层孙子漏成孤儿。
4. **多人并发认领共享任务板，状态互相覆盖、依赖成环**：如果把团队任务板放进内存 `Map` 用“后写入覆盖前写入”，两个 teammate 同时认领同一个任务就会撞车，进程重启任务全丢，还可能写出 `A 依赖 B、B 依赖 A` 的死锁依赖环。

---

## 11.1 四种直觉修法为什么都会在多代理场景下失控？

面对上面四个问题，最容易想到的四种修法都有硬伤：

1. **修法一：在每个注册表和监听器里手工写 `if (event.agentId === myId)`**。
   系统里有工具注册表、提示词注册表、审批拦截、生命周期事件十几个入口，只要漏写一个过滤判断就会悄悄泄漏；必须用统一的作用域原语把“可见性”和“生命周期所有权”绑在一起。
2. **修法二：用 `parentSession` 同时表达 fork 血缘和 subagent 委派**。
   两者的生命周期语义截然不同：普通 fork 诞生后是完全独立的根会话，而 subagent 的生死从属于创建它的父树。必须把普通 fork 剥离源 ID，仅在 `origin === 'subagent'` 时保留委派父链。
3. **修法三：停止父会话时全局 dispose 全部子代理，或只取消直接子级**。
   前者误伤其他正在工作的兄弟树；后者漏掉孙子层和尚未完成初始化的在途 materialization。必须围绕“树根（`root`）与祖先链（`ancestors`）”精确划定级联范围。
4. **修法四：任务板用内存 `Map` + last-write-wins**。
   无法跨重启、无法防止并发覆盖，也缺乏依赖图合法性检查；必须把每次变更以完整快照追加进 Lead Session 的持久日志，用版本号做乐观锁（CAS），并在写入前强制校验有向无环图（DAG）。

---

## 11.2 应该怎么设计：三层隔离与协作体系

DeepSeek Harness 用三块严密咬合的积木搭起了多 Agent 架构：

### 积木 1：统一作用域原语（`dsh-scope`）

- 每个作用域由一个不透明对象身份 **`ScopeKey`** 标识。每个 Agent 实例在构造时经 `createScope(loopCtx, this)`（`packages/core/agent-loop/src/agent.ts:146`）获得自己的带标签上下文——**注意：创建 Agent 时并不会自动把委派它的父 Agent 设为 scope parent**；
- **显式单向无环父链**：只有显式调用 `bindScopeParent(key, parent)`（或通过 `createScope(..., parent)`）才会建立父链（例如子代理继承某个 agent preset 时，绑定的是该 preset 的 `generation.key`，见 `packages/preset/agent-preset-registry/src/index.ts:309-310,341-353`）。`bindScopeParent` 只允许绑定一次并强制检测成环；只有原始绑定方拿到的唯一 `ScopeParentBinding` 才有权 `rebind`；
- **分层遮蔽与单向事件路由**：
  - `ScopedLayers` 维护全局层与惰性精确作用域层，`merge()` 沿已绑定的 scope 父链物化并让最近作用域覆盖外层；
  - `scopeTarget(base, key)` 生成事件分发载体：无标签的全局监听器正常放行；**带标签监听器只有当它的标签等于分发键或其 scope 祖先时才接收**——事件沿显式 scope 父链向上传播，绝不向下或跨分支泄漏。

### 积木 2：树根所有权与精确级联取消（`SubagentManager`）

- 委派血缘独立于 scope 父链，由 `SubagentManager` 维护：它按树根 `rootOf(caller)` 管理 `ActivationPool`、驻留 `resident` 以及尚在初始化中的 `materializations`，每个 `Activation` 显式记录 `root`、`ancestors`（委派祖先列表，见 `manager.ts:579-582`）、`childId` 和运行资源；
- 生命周期事件的分发范围按事件语义区分（`packages/subagent/subagent/src/lifecycle.ts:15-27,48-50`）：**`subagent/start` 与 `subagent/end`** 经以树根为 key 的 scoped carrier 发射（只通知所属树根与全局监听器），而 **`subagent/provider-removed`** 不传 `parent` 载体，作为**全局通知**到达所有作用域；每个同步/异步监听器的异常彼此隔离；
- 取消与停止按“在途物化 vs 驻留子树”精确制导：
  - 中断单个子代理前先校验 exact live ancestor 与树根，本地子代理调 `agent.cancel({ kind: 'parent' }, { keepInbox: true })`，外部子代理中止 `activation.controller` 并 dispose；
  - 停止某些会话（`workspace/session-stop`）时，先对其余未托管的运行中子孙逐个 `cancel({ kind: 'parent' })`（单个子级抛错只记警告，绝不阻塞兄弟取消），再调用 `disposeStopped`：
    - 对已托管的驻留 `Activation`，只要自身 `id` 或 `ancestors` 命中任意被停会话（无论是树根还是中间节点）就一并释放；
    - 对尚在初始化中的在途 `materializations`，按 `stopped.has(item.root.id)` 判断——即停止树根时一并中止整棵树的在途物化；
  - 祖先链沿 `origin === 'subagent'` 追溯，遇到普通 fork 自动终止；若某祖先会话已被归档，`agent/pre-step` 直接返回 `{ kind: 'reject' }` 阻止后代继续跑步。

### 积木 3：建立在 Lead 日志上的 CAS + DAG 共享任务板（`Agent Team`）

- Team 绑定到根 Session（Lead）的树，所有任务变更以完整快照 `team/task`（version 2）追加进 Lead Session 日志，`revision` 从 1 连续递增；
- `TeamJournal.transact`（`packages/team/agent-team/src/journal.ts:15,45`）按 root ID 串行化写入：先校验 **`expectedRevision`**（乐观锁 CAS，陈旧版本立刻报 `TEAM_TASK_STALE_REVISION`）、删除态和 Lead/owner 权限，再校验状态流转与前置依赖是否全部完成（`taskReady`）；
- 提交前跑 `assertTaskGraphCandidate` 校验整张依赖图，拒绝缺失、重复、自环或闭环依赖；
- 写入落盘调用 `appendAndFlush`，如果 `flush` 失败则抛出 `TEAM_TASK_PERSISTENCE_UNCONFIRMED`，提示调用方先重读任务板再决定是否重试，绝不盲目重复追加。普通 fork 自动开启新的 Team 根并过滤掉继承来的 Team 状态；`writeScopes` 仅作为提示性重叠警告，不做硬锁。

下面三张图分别把 **Scope 绑定关系**、**Subagent 委派树与取消范围** 以及 **团队任务板提交链** 拆开画清（特别注意前两者是两张不同的图）：

```mermaid
flowchart TD
    G["全局层 (无 scope 标签监听器，始终放行)"]
    P["Preset Generation Scope (generation.key)"]
    A1["Agent Scope A\n(bindScopeParent → generation.key)"]
    A2["Agent Scope B\n(独立 createScope，未绑定 A)"]

    P --> A1
    A1 -- "scopeTarget(base, A) 向上匹配\n仅 A、generation.key 与全局监听器可见\nA2 监听器不可见" --> P
    P -. "无标签全局监听器" .- G
```

```mermaid
flowchart TD
    Root["Tree Root (Lead Agent)"] --> SubA["Subagent A\n(root = Root, ancestors = [Root])"]
    Root --> SubB["Subagent B\n(root = Root, ancestors = [Root])"]
    SubA --> GrandA["Grandchild A1\n(root = Root, ancestors = [Root, SubA])"]
    Other["另一棵独立树 Root2\n(或普通 fork 新根)"] -. "完全隔离，互不干扰" .- Root

    SubA -- "停止中间节点 SubA：\n取消/释放 SubA + GrandA 驻留资源\n不影响 SubB 与 Root2" --> GrandA
    Root -- "停止树根 Root：\n同时中止整树在途 materializations\n并释放全树驻留资源" --> SubB
```

```mermaid
flowchart LR
    C["Lead 或 Teammate\n发起任务变更 (action, expectedRevision)"] --> T["TeamJournal.transact\n按 root ID 串行排队"]
    T --> V1["1. 校验存在性、expectedRevision (CAS)\n与 deleted / owner 权限"]
    V1 --> V2["2. 校验状态流转与 taskReady 依赖就绪"]
    V2 --> V3["3. assertTaskGraphCandidate\n拒绝自环 / 重复 / 缺失 / 成环依赖"]
    V3 --> F["4. 追加 team/task (revision + 1) 到 Lead 日志并 flush\n(flush 失败抛 TEAM_TASK_PERSISTENCE_UNCONFIRMED)"]
```

---

## 11.3 落到 DeepSeek Harness 源码里怎么实现

我们跟拍一个完整的多代理协作现场，按从底层原语到上层团队协作的顺序拆解源码：

> Lead Agent 派生出 Subagent A 与 Subagent B 组成 Team，协作认领任务板上存在依赖关系的任务；随后用户停止了 Subagent A 所在子树，观察隔离、事件上报、精确级联取消以及任务板防并发冲突是如何协同生效的。

---

### 11.3.1 作用域父链与事件单向路由：`bindScopeParent` 与 `scopeTarget`

先看 `packages/core/scope/src/index.ts:53-82` 如何防止父链成环并锁死重绑所有权：

```ts
# packages/core/scope/src/index.ts:53-82
   53  /** Cycle-checked write shared by the bind and every rebind. */
   54  function linkScopeParent(key: ScopeKey, parent: ScopeKey): void {
   55    for (let cursor: ScopeKey | undefined = parent; cursor !== undefined; cursor = scopeParents.get(cursor)) {
   56      if (cursor === key) throw new Error('dsh-scope: scope parent link would form a cycle')
   57    }
   58    scopeParents.set(key, parent)
   59  }
   60
   61  /**
   62   * Bind `parent` as `key`'s enclosing scope, once.
   63   *
   64   * A key that already has a parent throws: there is no open re-link path, so a
   65   * scope's ancestry cannot be moved by anyone but the original binder, who
   66   * alone receives the {@link ScopeParentBinding}. A link that would close a
   67   * cycle is rejected, because every chain consumer walks parents to the root.
   68   * @param key - the child scope key.
   69   * @param parent - its enclosing scope key.
   70   * @returns the binding that alone may re-link this key.
   71   */
   72  export function bindScopeParent(key: ScopeKey, parent: ScopeKey): ScopeParentBinding {
   73    if (scopeParents.has(key)) {
   74      throw new Error('dsh-scope: scope key is already bound to a parent; re-linking requires the binding returned by the original bind')
   75    }
   76    linkScopeParent(key, parent)
   77    return {
   78      rebind(next: ScopeKey): void {
   79        linkScopeParent(key, next)
   80      },
   81    }
   82  }
```

因为所有消费者都要顺着 `scopeParents` 一路向上走到根，第 55–57 行在每次写父链前都先向上走一遍防死循环；第 73–81 行保证外部插件不能擅自挪动别人的作用域父链——只有最初绑定的调用方握着返回的 `ScopeParentBinding` 才能调用 `rebind`。

有了无环父链，再看 16 行代码实现的 `scopeTarget` 事件过滤器（`packages/core/scope/src/index.ts:170-185`）：

```ts
# packages/core/scope/src/index.ts:170-185
  170  export function scopeTarget<T extends object>(base: T, key: ScopeKey | undefined): Scoped<T> {
  171    const baseFilter = (base as { [CordisContext.filter]?: (ctx: Context) => boolean })[CordisContext.filter]
  172    const carrier = {
  173      [CordisContext.filter](ctx: Context): boolean {
  174        if (baseFilter !== undefined && !baseFilter.call(base, ctx)) return false
  175        const tag = scopeOf(ctx)
  176        if (tag === undefined) return true
  177        for (let cursor = key; cursor !== undefined; cursor = scopeParents.get(cursor)) {
  178          if (cursor === tag) return true
  179        }
  180        return false
  181      },
  182    }
  183    carrierKeys.set(carrier, key)
  184    return carrier as unknown as Scoped<T>
  185  }
```

看第 175–180 行就能明白“事件沿 scope 父链向上匹配、绝不向下或跨分支泄漏”的机制：
- `tag` 是**监听器所在上下文**的作用域标签，`key` 是**本次事件发生方**的作用域键；
- 如果监听器没有标签（`tag === undefined`），说明它是全局基础设施监听器，第 176 行放行；
- 如果监听器带了标签，第 177–179 行从事件源 `key` 沿 `scopeParents` 链一路向上找——只有 `tag` 等于 `key` 自己或者 `key` 的某个 scope 祖先（例如其绑定的 preset `generation.key`）时才返回 `true`。未绑定父子关系的其他作用域监听器看不到该事件；反过来，外层作用域发出的事件也绝不会向下灌给子作用域。

---

### 11.3.2 生命周期广播隔离与精确级联取消：`lifecycle`、`archive-admission` 与 `manager`

当 Lead 派生出 Subagent A 时，`subagent/start` 与 `subagent/end` 经 `createLifecycleEmitter` 传入 `parent` 并挂载在以树根为 key 的 scoped carrier 上发射，而 `subagent/provider-removed` 不传 `parent`（第 48–49 行），直接全局广播；同时函数对每个监听器做独立的同步/异步异常隔离（`packages/subagent/subagent/src/lifecycle.ts:39-62`）：

```ts
# packages/subagent/subagent/src/lifecycle.ts:39-62
   39  export function createLifecycleEmitter(
   40    ctx: Context,
   41    carrier: (parent: Agent) => object,
   42  ): LifecycleEmitter {
   43    return (
   44      name: 'subagent/start' | 'subagent/end' | 'subagent/provider-removed',
   45      info: SubagentRunInfo | SubagentRunEndInfo | string,
   46      parent?: Agent,
   47    ): void => {
   48      const dispatchArgs: unknown[] = parent === undefined
   49        ? [name, info]
   50        : [carrier(parent), name, info]
   51      for (const callback of ctx.events.dispatch('emit', dispatchArgs)) {
   52        try {
   53          const returned: unknown = callback(info)
   54          void Promise.resolve(returned).catch((error: unknown) => {
   55            ctx.logger.warn(`subagent: ${name} listener rejected: ${renderThrown(error)}`)
   56          })
   57        } catch (error: unknown) {
   58          ctx.logger.warn(`subagent: ${name} listener threw: ${renderThrown(error)}`)
   59        }
   60      }
   61    }
   62  }
```

现在场景走到“用户停止了 Subagent A 所在会话”。看 `archive-admission.ts` 与 `manager.ts` 如何联手把 Subagent A 和它的孙子代理 Grandchild A1 连根清理干净，同时让兄弟 Subagent B 毫发无损（`packages/subagent/subagent/src/archive-admission.ts:44-61` 与 `packages/subagent/subagent/src/manager.ts:322-341`）：

```ts
# packages/subagent/subagent/src/archive-admission.ts:44-61
   44    ctx.on('workspace/session-stop', async ({ sessionIds }) => {
   45      const unmanaged = new Set(sessionIds.flatMap(runningDescendants).filter(child => residentAncestors(child) === undefined))
   46      for (const child of unmanaged) {
   47        try {
   48          child.cancel({ kind: 'parent' })
   49        } catch (error: unknown) {
   50          // One child refusing its cancel must not keep its siblings running for a stopped parent.
   51          ctx.logger.warn(`subagent: cancelling "${child.id}" for a stopped Session failed: ${String(error)}`)
   52        }
   53      }
   54      await disposeStopped(sessionIds)
   55    })
   56    ctx.on('agent/pre-step', ({ agent }, next) => {
   57      const archived = ctx.get('workspaceRegistry')?.archivedSessionIds
   58      return archived !== undefined && ancestorsOf(agent).some(id => archived.includes(id))
   59        ? Promise.resolve({ kind: 'reject' as const })
   60        : next()
   61    })
```

```ts
# packages/subagent/subagent/src/manager.ts:322-341
  322    async disposeStopped(sessionIds: readonly SessionId[]): Promise<void> {
  323      const stopped = new Set(sessionIds)
  324      await this.disposeScoped(
  325        item => stopped.has(item.root.id),
  326        (item, id) => stopped.has(id) || item.ancestors.some(ancestor => stopped.has(ancestor)),
  327      )
  328    }
  329
  330    /** Abort the selected materializations, dispose the selected resident activations, and wait for both. */
  331    private async disposeScoped(
  332      materializing: (item: Materialization) => boolean,
  333      resident: (item: Activation, id: SessionId) => boolean,
  334    ): Promise<void> {
  335      const pending = [...this.materializations].filter(materializing)
  336      for (const item of pending) item.controller.abort()
  337      const targets = [...this.resident].flatMap(([id, item]) => resident(item, id) ? [item] : [])
  338      const disposal = this.disposeRoots(targets, 'scoped activation(s)')
  339      const [disposed] = await Promise.allSettled([disposal, ...pending.map(item => item.settled)])
  340      if (disposed.status === 'rejected') throw disposed.reason
  341    }
```

把这两段拼在一起，三条边界一清二楚：
1. **未托管子孙逐个隔离取消（`archive-admission.ts:45-53`）**：先找出不在 `resident` 托管池里的运行中后代，逐个 `cancel({ kind: 'parent' })`；即使某一个子代理拒绝取消抛错，也只记警告，绝不卡住其他兄弟的取消；
2. **驻留子树与树根在途物化分条件收口（`manager.ts:322-340`）**：注意 `disposeStopped` 传入了两个不同的筛选谓词——对于已发布托管的驻留 `Activation`（第 326 行），只要自身 `id` 或 `ancestors` 命中被停会话（无论停的是树根还是中间节点 Subagent A），都会被 `disposeRoots` 释放；而对于尚未完成初始化的在途 `materializations`（第 325 行），则按 `stopped.has(item.root.id)` 判断（即停止树根时一并中止整棵树的在途物化），并用 `Promise.allSettled` 等待两边收尾；
3. **归档门禁兜底（`archive-admission.ts:56-61`）**：一旦某个祖先会话进入已归档集合，后代在 `agent/pre-step` 就会被直接 `reject`——而且 `ancestorsOf` 在无托管记录时仅沿 `origin === 'subagent'` 回溯，遇到普通 fork 立即停止，绝不误伤独立的分叉会话。

---

### 11.3.3 团队共享任务板：CAS 乐观锁、权限守卫与 DAG 依赖校验

最后看 Subagent B 在 Team 里尝试认领（`claim`）任务板上的一张任务卡片。所有变更在 `TeamJournal.transact` 按 root ID 串行排队后，进入核心状态机（`packages/team/agent-team/src/task-board.ts:126-157`）：

```ts
# packages/team/agent-team/src/task-board.ts:126-157
  126        const state = this.state(root)
  127        const current = state.tasks.find(task => task.id === request.taskId)
  128        if (current === undefined) throw new TeamError(`team task "${request.taskId}" not found`, 'TEAM_TASK_NOT_FOUND')
  129        if (current.revision !== request.expectedRevision) {
  130          throw new TeamError(
  131            `stale team task "${current.id}" revision ${request.expectedRevision}; current revision is ${current.revision}`,
  132            'TEAM_TASK_STALE_REVISION',
  133          )
  134        }
  135        if (current.status === 'deleted') throw new TeamError(`team task "${current.id}" is deleted`, 'TEAM_TASK_DELETED')
  136        const lead = caller === root
  137        const owner = current.ownerId === caller.id
  138        const authorizeOwner = (): void => {
  139          if (!lead && !owner) throw new TeamError('task mutation requires its owner or Team Lead', 'TEAM_TASK_UNAUTHORIZED')
  140        }
  141        let next: TeamTaskSnapshot
  142        switch (request.action) {
  143          case 'claim': {
  144            if (current.ownerId !== undefined && current.ownerId !== caller.id) {
  145              throw new TeamError(`team task "${current.id}" is owned by another member`, 'TEAM_TASK_ALREADY_CLAIMED')
  146            }
  147            if (current.status !== 'pending') {
  148              throw new TeamError(`team task "${current.id}" is ${current.status}; claim requires pending`, 'TEAM_TASK_BLOCKED')
  149            }
  150            if (!taskReady(state, current)) {
  151              throw new TeamError(`team task "${current.id}" has unfinished dependencies; complete them before claiming`, 'TEAM_TASK_BLOCKED')
  152            }
  153            const name = this.ctx.subagents.namesOf(caller).self
  154            next = { ...this.withoutOwner(current), status: 'in_progress', ownerId: caller.id,
  155              ...name === caller.id ? {} : { ownerName: name } }
  156            break
  157          }
```

如果此时 Subagent A 和 Subagent B 几乎同时读到 `revision = 1` 并并发提交 `claim`：
- 排在前面的成员成功把任务推进到 `in_progress` 并将 `revision` 写到 `2`；
- 排在后面的成员拿着旧的 `expectedRevision = 1` 进来，立刻在第 129–134 行被 `TEAM_TASK_STALE_REVISION` 弹回，绝不会发生悄悄覆盖；
- 如果前置阻塞任务还没完成，第 150–152 行直接以 `TEAM_TASK_BLOCKED` 拒绝认领。

而当任务创建或修改依赖关系（`set_dependencies`）时，在落盘前还会跑一遍 `assertTaskGraphCandidate`（`packages/team/agent-team/src/task-graph.ts:26-52`）：

```ts
# packages/team/agent-team/src/task-graph.ts:26-52
   26  export function assertTaskGraphCandidate(
   27    current: readonly TeamTaskSnapshot[],
   28    candidate: TeamTaskSnapshot,
   29  ): void {
   30    const tasks = new Map(current.map(task => [task.id, task]))
   31    tasks.set(candidate.id, candidate)
   32
   33    for (const task of tasks.values()) {
   34      if (task.status === 'deleted') continue
   35      const seen = new Set<TeamTaskId>()
   36      for (const blockerId of task.blockedBy) {
   37        if (blockerId === task.id) {
   38          throw new TeamTaskGraphError(`team task "${task.id}" cannot block itself`, 'cycle')
   39        }
   40        if (seen.has(blockerId)) {
   41          throw new TeamTaskGraphError(`team task "${task.id}" repeats blocker "${blockerId}"`, 'duplicate')
   42        }
   43        const blocker = tasks.get(blockerId)
   44        if (blocker === undefined || blocker.status === 'deleted') {
   45          throw new TeamTaskGraphError(
   46            `blocker task "${blockerId}" for "${task.id}" is missing or deleted`,
   47            'missing',
   48          )
   49        }
   50        seen.add(blockerId)
   51      }
   52    }
```

自环（第 37 行）、重复依赖（第 40 行）、指向不存在或已删除任务的悬空依赖（第 44 行）以及函数后半段的环路检测，全部卡在写日志之前拦截；最后写入 Lead Session 日志并执行 `appendAndFlush`，一旦刷盘失败就明确报出 `TEAM_TASK_PERSISTENCE_UNCONFIRMED`，提醒调用方先读回最新任务板状态再重试。

---

## 11.4 代价与动手验证

这套多代理隔离与团队协作体系同样带着清晰的边界与成本：
- `scope` 只隔离“scope-aware”的注册表与事件，普通 Cordis 服务仍然是上下文全局的；而且 `scope` **不是沙箱或安全权限边界**——交出 `Scope.ctx` 也就交出了创建者插件的服务解析范围；
- 每个上下文只带最近一层 scope 标签，父链绑定在 key 级，不支持任意多成员策略集合；
- 子代理树要求活跃的 runtime owner，`rootOf` 要求 exact live caller，冷恢复时需要重建 preset、模型与权限；
- Team 任务板每次变更都做全量快照 + DAG/权限校验 + 强制 `flush`，写放大更高，且 `flush` 失败会产生“进程内已可见但磁盘耐久未确认”的窗口；`writeScopes` 只给重叠警告，不提供文件互斥锁。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证 `scope` 路由与成环检测、subagent 归档与停止级联取消，以及 Team 任务板 CAS 与依赖图校验：

```sh
pnpm exec vitest run packages/core/scope/tests/scope.spec.ts packages/subagent/subagent/tests/archive-admission.spec.ts packages/team/agent-team/tests/team.spec.ts
```

<details>
<summary>思考题 1：为什么 <code>scopeTarget</code> 让事件“沿父链向上传播”而不是“向下广播”？</summary>

在挂载了作用域层级的结构里，外层作用域（例如共享的 preset 世代或显式绑定的父作用域）可能需要监听下属作用域发出的事件；而同级互不从属的作用域（例如彼此独立的 Agent）之间必须隔离，外层作用域自己的事件也不应向下泄给子作用域。让带标签监听器仅匹配“事件源等于自己或其 scope 后代”，既让外层能汇聚下属事件，又保持兄弟分支隔离；而在 Subagent 委派树中，`subagent/start` 与 `subagent/end` 则是通过显式以树根为 key 的 scoped carrier 路由到树根与全局监听器。

</details>

<details>
<summary>思考题 2：为什么 Team 共享任务板要采用“全量 <code>team/task</code> 快照 + <code>expectedRevision</code> CAS + 每次变更强制 <code>flush</code>”？</summary>

多个 teammate 并发认领和更新任务时，内存 `Map` 无法扛住重启，last-write-wins 会静默覆盖别人刚认领的任务。把完整快照追加进 Lead Session 日志，天然复用第 8 章的事件溯源持久层；`expectedRevision` CAS 让并发冲突立刻显式失败为 `TEAM_TASK_STALE_REVISION`；而每次变更都强制 `flush`（失败报 `TEAM_TASK_PERSISTENCE_UNCONFIRMED`），确保任务板状态在多成员协作中以磁盘耐久为准，不因为内存缓冲丢失导致两人重复干同一份活。

</details>

---

## 11.5 架构篇收束：十一个章节汇成一张生产级 Agent Runtime 图景

回头看我们从第 1 章那几十行极简循环一路走完的 Part I 与 Part II，全部 11 章都在死守同一条脊梁——**单一可审计的事件真相 + 显式不可逾越的边界契约**：

| 篇章 | 章节 | 解决的核心工程问题 | 守住的关键不变量 |
|---|---|---|---|
| **Part I** | 第 1 章 | 把有状态循环建模成只追加日志 | 流式块即重放记录；消息由日志派生 |
| **Part I** | 第 2 章 | 只追加日志下如何压缩历史与卸载图片 | 物理日志一字节不删；`Surface` 视图经两段式 `plan/apply` 改写并递增 `contentGeneration` |
| **Part I** | 第 3 章 | 如何防止内存篡改与重启丢参数 | 每次 LLM 请求是日志纯函数（`request/header` + `deepFreeze` + 增量缓存 + `assistant/attempt` 隔离） |
| **Part I** | 第 4 章 | 工具审批、并发与崩溃断尾如何收口 | 三段式流水线 + 轮内成对审批 + 顺序提交 + `ToolCallRecovery` 区分未启动与结果未知 |
| **Part I** | 第 5 章 | 步中工具热更新与中途插话如何不乱套 | `ToolStep` 单步快照（移除即生效、新增等下步）+ 事件折叠式 `Inbox`（`pending`/`interrupted`） |
| **Part I** | 第 6 章 | 外部 MCP 断线重连与海量工具如何隔离 | 两阶段代际切换（`eligible()` 原子发布/全量回滚）+ on-demand 按需加载 |
| **Part II** | 第 7 章 | 动态提示词变化如何保住前缀稳定 | `PromptSection` 增量追加 + `RuntimeContext` 旁路快照 + compaction 后先清增量再换头 |
| **Part II** | 第 8 章 | 跨进程落盘、安全 Fork 与 V0→V4 迁移 | `SessionHandle` 单写者所有权 + 准备/发布分离 + 有状态流式 `Stage`（源文件字节不变） |
| **Part II** | 第 9 章 | 工具如何无感迁移到远端 SSH 与沙箱 | `ctx.fs` / `ctx.subprocess` / `ctx.execHosts` 能力接缝 + 共享规则与沙箱下沉目标端 |
| **Part II** | 第 10 章 | 如何突破多步依赖工具链的往返瓶颈 | `PtcToolRegistry` 仅暴露 `run_code` + 钉死 `ToolStep` + 有界调度 + 共享流水线与 log-only 审计 |
| **Part II** | 第 11 章 | 多 Agent 树与团队如何隔离协作 | `scope` 无环父链与事件路由 + 树根级联取消 + CAS/DAG 持久任务板 |

架构主线的阅读到这里告一段落。接下来进入 **[Part III 实战篇](part3-intro.md)**——先在第 12 章与第 13 章分别用零依赖的 TypeScript 与 Go 亲手五步递增搭出 Mini-Harness，再在第 14 章回到真实 `dsh` 运行时编写自定义工具和审批拦截器插件；如果想查阅被正文剥离的更底层基础设施（物理压缩帧、各版本逐字段转换表、沙箱内核驱动、前端传输协议与开发期门禁），也可随时翻看书末的[附录：正文剥离的工程基础设施清单](appendix-stripped-shells.md)。
