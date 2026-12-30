# 第 8 章：事件溯源的落盘真相——持久化句柄、Fork 与 V0→V4 迁移

在整个 Part I 里，我们一直把 `Session.append(...)` 当成一个“调用完就安全落盘”的黑盒。但在真实生产环境里，日志一旦写到磁盘上，就立刻脱离了单进程内存环境，四个具体的存储难题会同时找上门来：

1. **谁有权写同一个会话？** 两个窗口、两个进程或一个后台任务同时打开同一个会话 ID 时，怎么防止双方互相踩坏磁盘文件？
2. **父会话还在写，怎么安全分叉（fork）？** 如果父会话刚调用了 `append` 还没刷盘，子会话就急着复制前缀，或者把普通 fork 和 subagent 委派混为一谈，血缘和前缀都会乱套。
3. **只读查看一份旧格式历史会话，凭什么要花 2 秒还偷偷改盘？** 当会话格式从 V0 演进到 V4，用户在侧边栏点开一条半年前的历史记录只想看一眼，如果读操作顺手去转码、起 Worker 校验、发布新版本文件，不仅白等几秒，在只读介质上还会直接报错。
4. **百兆级大历史日志迁移，为什么会把 16 GB 内存直接打爆？** 如果把整份旧日志文件一次性读成大数组、展开所有压缩帧、逐个版本深拷贝冻结再写回，一份 116 MB 的真实会话就足以让 Node 进程 OOM 崩溃。

---

## 8.1 四个直觉做法为什么都会在存储层埋雷？

面对上面四个问题，最容易想到的四条捷径，在真实运行里全都被证明是死路：

1. **捷径一：在存储服务上直接暴露 `persistence.append(sessionId, events)`**。
   表面上省事，但任何人拿着一个字符串 ID 就能往日志里塞事件，彻底绕开了“按会话的唯一写者所有权”，将来做跨进程租约（lease）时根本找不到唯一的控制闸门。
2. **捷径二：只读打开旧版本会话时，顺便把迁移后的新代际文件写回磁盘**。
   这会把“看历史”悄悄变成“修改存储”；如果为了加速而提前把临时迁移文件当写句柄返回，新追加的事件就会写进未经校验的临时文件，在磁盘上制造出第二套耐久状态；如果改成后台异步发布，又要额外维护后台所有权、取消与失败清理。
3. **捷径三：整份日志读进内存数组，一次性跑完 `V0 → V1 → V2 → V3 → V4`**。
   面对包含大量 Zstd 压缩帧和打包流式块（packed runs）的大日志，整份数组展开 + 逐边深拷贝冻结会瞬间吃光 16 GB 内存，而且接口设计把“流式直通”的快路径彻底堵死了。
4. **捷径四：读日志遇到不认识的事件类型，默认跳过算了**。
   这是最隐蔽的数据损坏方式——如果某个新版本写入了关键事件，旧版本构建却默默跳过它，用户会得到一份“表面成功打开、实际被掏空”的残缺会话。默认策略必须反过来：**所有未知事件默认视为必需（required）并拒绝读取，只有事件信封显式标了 `ignorable: true` 才允许跳过**。

---

## 8.2 应该怎么设计：句柄所有权、准备/发布分离与流式迁移链

DeepSeek Harness 的持久化架构围绕四根支柱重构了整个落盘边界：

### 支柱 1：每会话唯一入口——`SessionHandle` 与单写者所有权

存储服务 `SessionPersistence` 不再暴露全局的按 ID 写入方法，核心存取收敛为 `create` / `open` / `stat` / `list` / `flush`。无论是创建还是打开，返回的都是持有会话身份与权限（`access: 'read' | 'write'`）的 **`SessionHandle`**。
- 读写共用同一句柄接口，读句柄上调用写操作会在运行时抛出 `SessionReadOnlyError`；
- 同一会话的第二个写打开会被立刻以 `SessionAlreadyOwnedError` 拒绝，跨进程由写租约（lease）守护；
- 明确区分可见性与耐久性：`create` 后进程内立刻可见，物理物化可延迟到首次 `append` 或 `flush`；**`append` 只保证尽力接收（best-effort），`flush` 才是真正的崩溃耐久屏障**；`read` 保证永远不返回撕裂的物理残尾，且同一句柄上的重复读绝不会看到比之前更旧的状态。

### 支柱 2：原子前缀交接的 `parentSource` Fork 协议

创建分叉会话时，`SessionPersistence.create` 接收 `parentSource: { sessionId, endSeq, continuation }`：
- 后端**先等待父会话的活跃写者把已接受的事件全部落盘**，再校验父日志确实至少存有 `endSeq` 个事件；
- 然后共享或复制父日志的前 `endSeq` 个事件，并在其后紧接子会话自己的 `continuation`（若 `header.isSeeded` 为真，以 `session/end-seed` 开头），全部落定后才返回子写句柄；
- `inheritedEventCount` 与 `isSeeded` 存放在 header / 存储元数据里，不混进事件日志；普通 fork 不记录源 ID（彻底独立，避免被误认成 subagent），`origin` 只做粗粒度分类（`subagent` / `side` / `rewind`）。

### 支柱 3：相邻不可变迁移边 + 有状态流式 `Stage`

当前会话格式版本为 **`SESSION_FORMAT_VERSION = 4`**，已发布的旧代际文件永远不可原地改写。每条相邻版本升级边（如 V0→V1、V1→V2、V2→V3、V3→V4）都声明为一个不可变的 `SessionFormatMigration`，由 `CompiledSessionFormatChain` 在构造期校验无缺口连续链：
- 每次还原时，每条边创建独立的**有状态流式 `SessionFormatMigrationStage`**；
- 逐行读取物理日志，单条事件走 `transformEvent`，打包的紧凑事件块直接走 `transformRun`——**无需先把压缩块展开成百万级事件数组**，同步向下游发射目标事件或目标块；
- 到达文件尾调用 `finish()`，返回转换后精确的新继承切点 `inheritedEventCount`。

### 支柱 4：历史格式的“准备（Prepare）与发布（Publish）分离”

处理旧版本磁盘文件时，把**只读解码验证**和**写盘发布新代际**彻底切开：

```mermaid
flowchart TD
    O["open(id, access)"] --> F{"磁盘上是历史格式吗？\n(sourceVersion < currentVersion)"}
    F -- "否 (已是当前版本)" --> CUR["直接返回读或写句柄"]
    F -- "是 (历史格式)" --> PREP["prepareJsonlMigration()\n只读稳定快照 → 流式 Stage 链解码\n产出 PreparedJsonlMigration (含幂等 publish)"]
    PREP --> ACC{"本次打开模式"}
    ACC -- "access = 'read'" --> RH["返回带 primed 状态的读句柄\n(不拿写租约、不碰磁盘、只读介质可用)"]
    ACC -- "access = 'write'" --> WL["claimWrite + acquireLease\n调用幂等 publish()"]
    WL --> PUB["流式编码到同目录临时文件 → fsync\n→ Worker 校验 → 核对源身份\n→ 排他发布 session.vN.jsonl\n(源文件路径、字节与 inode 保持不变)"]
    PUB --> WH["返回当前代际写句柄"]
```

---

## 8.3 落到 DeepSeek Harness 源码里怎么实现

我们按一个真实连贯的生命周期场景，分五小段跟拍源码：

> 1. 进程持有一个写句柄正常写入；
> 2. 从父会话的第 `endSeq` 条事件安全分叉出子会话；
> 3. 用户在界面上**只读**点开一份旧版本历史会话；
> 4. 随后用户决定在这条历史会话里继续发消息，系统升级为**写模式**打开并安全发布新代际文件。

---

### 8.3.1 唯一门户：`SessionHandle` 的只读/读写与前缀不变量

先看持久层最核心的接口契约 `SessionHandle`（`packages/session/session-persistence/src/handle.ts:59-83`）：

```ts
# packages/session/session-persistence/src/handle.ts:59-83
   59  export interface SessionHandle extends AsyncDisposable {
   60    /** The stored session this handle addresses. */
   61    readonly id: SessionId
   62    /** The immutable stored header, fixed at `create`/`open`. */
   63    readonly header: SessionHeader
   64    /**
   65     * Exact fork-inherited prefix length stored with the log; `0` when
   66     * `header.isSeeded` is false. Storage metadata paired with the header for
   67     * every body read, never part of the replayable event log.
   68     */
   69    readonly inheritedEventCount: SessionLogOffset
   70    /** Whether this handle may mutate the log. */
   71    readonly access: SessionAccess
   72
   73    /**
   74     * Read a slice of the valid contiguous logical log. The slice is a legal log
   75     * prefix segment: a torn physical tail is never returned, and repeated reads
   76     * on this handle never observe an older state than a prior read.
   77     * @param offset - first logical event seq to include; defaults to `0`.
   78     * @param length - maximum number of events to return; defaults to the rest
   79     *   of the log. An offset at or past the end returns an empty list.
   80     * @param options - optional cancellation.
   81     * @returns the caller-owned outer slice plus the ownership state of its event values.
   82     */
   83    read(offset?: number, length?: number, options?: SessionHandleReadOptions): Promise<SessionHandleReadResult>
```

这个接口短小却把所有权契约钉得死死的：
- `header` 在 `create`/`open` 时就已固定不可变，`inheritedEventCount` 作为配套存储元数据与日志正文同行，不污染可重放事件本身；
- `read()` 承诺两个极强的读一致性保证：**绝不吐出崩溃撕裂的半行物理尾部**，且同一句柄多次读取单调不回退；
- 写权限完全收敛在 `access === 'write'` 的句柄上，后端按 ID 把事件路由到有界 write-behind 窗口，直到 `flush()` 才跨过崩溃耐久屏障。

---

### 8.3.2 安全分叉：`parentSource` 如何在父写者存活时无缝交接前缀

现在场景走到第 2 步：从父会话的 `endSeq` 处分叉。看 `SessionPersistence.create` 的 `parentSource` 契约定义（`packages/session/session-persistence/src/index.ts:83-100`）：

```ts
# packages/session/session-persistence/src/index.ts:83-100
   83    /**
   84     * Fork history durably stored before creation resolves; omission creates an
   85     * empty stored session. The child's log is the parent's first `endSeq`
   86     * stored events followed by `continuation`. Every backend first waits for an
   87     * open writer of the parent to store its accepted events, then requires the
   88     * parent to exist with at least `endSeq` stored events; it shares that
   89     * prefix or copies it from the parent's stored log. When `header.isSeeded`
   90     * is true, `continuation` starts with the inherited `session/end-seed`
   91     * marker and `inheritedEventCount` equals `endSeq`.
   92     */
   93    readonly parentSource?: {
   94      /** Parent Session identity. */
   95      readonly sessionId: SessionId
   96      /** Number of leading stored parent events the child inherits. */
   97      readonly endSeq: SessionLogOffset
   98      /** The child's own first events, contiguous from seq `endSeq`; empty when the child adds none. */
   99      readonly continuation: readonly SessionEvent[]
  100    }
```

注意注释里对所有后端提出的强制顺序：
1. **先等父写者落盘**：如果父会话此刻正被一个活跃写句柄握着，后端必须先等它把已接受事件存入磁盘，绝不拿着滞后的旧文件做分叉；
2. **校验前缀长度**：确认父日志确实存有至少 `endSeq` 条事件，然后共享或拷贝前 `endSeq` 条，并在其后紧接 `continuation`（承接第 5 章看到的 `session/end-seed` 分叉边界标记，使 `inheritedEventCount === endSeq`）；
3. **普通 fork 不留源血缘**：一旦创建完成，普通分叉会话就是一个完全独立的新会话，不记录源 ID，彻底杜绝下游把普通分叉误判成 subagent。

---

### 8.3.3 流式迁移的积木：`SessionFormatMigrationStage`

场景进入第 3 步：磁盘上躺着一份历史版本日志（比如几十 MB 的旧版本文件）。为了避免整份数组展开引发 OOM，每一条相邻版本升级边都实现这个有状态流式接口（`packages/session/session-format/src/types.ts:134-157`）：

```ts
# packages/session/session-format/src/types.ts:134-157
  134  export interface SessionFormatMigrationContext {
  135    /** Deliver one settled event to the next stage before returning. */
  136    emitEvent(event: SessionFormatEvent): void
  137    /** Deliver one compact event run to the next stage before returning. */
  138    emitRun(run: SessionFormatEventRun): void
  139  }
  140
  141  /** Stateful adjacent migration stage used by streaming persistence restores. */
  142  export interface SessionFormatMigrationStage {
  143    /** Target inherited cut when it is unchanged and known before EOF. */
  144    readonly headerInheritedEventCount?: number
  145    /** Transform one source event and synchronously emit every settled target item. */
  146    transformEvent(
  147      event: SessionFormatEvent,
  148      context: SessionFormatMigrationContext,
  149    ): void
  150    /** Transform one compact source run without requiring an intermediate expansion array. */
  151    transformRun(
  152      run: SessionFormatEventRun,
  153      context: SessionFormatMigrationContext,
  154    ): void
  155    /** Emit trailing target items and return the exact target inherited cut. */
  156    finish(context: SessionFormatMigrationContext): number
  157  }
```

这个设计之所以能把百兆日志迁移的内存峰值压下来，全靠两个方法：
- **`transformEvent` 与 `transformRun` 同步向下游 `emit`**：几条相邻迁移边像 Unix 管道一样串成一条流水线，数据逐条/逐块穿过整条链，中间不堆积整份历史副本；
- **`transformRun` 直通紧凑块**：历史上把大量流式块打包存储的 run 可以直接作为紧凑单元穿过迁移边，不必先展开成巨型事件数组；文件末尾调用 `finish()` 冲出尾部待定项并算出新版本下精确的 `inheritedEventCount`。同时，历史迁移边对未知事件默认拒绝（抛出 `SessionFormatUnsupportedError`），绝不静默跳过。

---

### 8.3.4 只读准备：`prepareJsonlMigration` 解码但不写盘

在 JSONL 后端中，打开任何低于 `currentVersion` 的历史文件都会先调用 `prepareJsonlMigration`（`packages/session/session-persistence-jsonl/src/generation.ts:957-981`）：

```ts
# packages/session/session-persistence-jsonl/src/generation.ts:957-981
  957    if (sourceVersion >= format.currentVersion) {
  958      throw new Error(`migration preparation requires a historical source, got v${sourceVersion}`)
  959    }
  960    const source = await readStableSnapshot(sourcePath, signal, internals.fs)
  961    let artifact: SessionFormatArtifact
  962    try {
  963      artifact = await decodeStreamingMigration(
  964        source.bytes,
  965        compression,
  966        sourceVersion,
  967        format,
  968        options.validateHistoricalHeader,
  969        signal,
  970      )
  971    } catch (error: unknown) {
  972      if (format.isUnsupportedMigrationError?.(error) === true) {
  973        throw new JsonlGenerationUnsupportedMigrationError(sourceVersion, error)
  974      }
  975      throw error
  976    }
  977    if (artifact.header.version !== format.currentVersion) {
  978      throw new Error(`format migration returned v${artifact.header.version}, expected v${format.currentVersion}`)
  979    }
  980    await options.validateRelatedSources?.()
  981    const sourceIdentity = source.identity
```

看这 25 行如何做到“零副作用预备”：
1. 第 960 行先读取一份稳定快照 `readStableSnapshot`，顺带记下源文件的物理身份 `source.identity`；
2. 第 963–979 行跑完整个流式迁移链 `decodeStreamingMigration`，把历史日志还原成版本等于 `format.currentVersion` 的 `artifact`（若遇到不支持的未知事件或版本，第 972 行明确抛出不支持迁移错误）；
3. 随后函数返回一个 `PreparedJsonlMigration` 对象，里面打包着 `{ sourceIdentity, artifact, publish() }`——**此时磁盘上连一个临时文件都没建**，真正的落盘发布被延迟封装在幂等的 `publish()` 闭包里。

---

### 8.3.5 读写分道：`open()` 如何让只读秒开、写打开才持租约发布

最后看场景的第 3 步与第 4 步在 `open()` 里是怎么分道扬镳的（`packages/session/session-persistence-jsonl/src/index.ts:578-606`）：

```ts
# packages/session/session-persistence-jsonl/src/index.ts:578-606
  578        if (stored.status === 'prepared') {
  579          state = {
  580            cursor: 0,
  581            materialized: true,
  582            inheritedEventCount: stored.inheritedEventCount,
  583            primed: stored,
  584          }
  585        } else {
  586          state = {
  587            cursor: 0,
  588            materialized: true,
  589            inheritedEventCount: stored.inheritedEventCount,
  590          }
  591        }
  592        return this.tracker.adopt(new JsonlSessionHandle(this, id, stored.meta, 'read', state))
  593      }
  594      // A pending entry always belongs to an ACTIVE creator handle (close erases
  595      // it), so the claim below rejects that case as already owned.
  596      this.tracker.claimWrite(id)
  597      let lease: SessionWriteLease | undefined
  598      try {
  599        const resolved = await this.findLog(id, options?.signal)
  600        if (resolved === undefined) throw new SessionPersistenceNotFoundError(id)
  601        lease = await this.acquireLease(id, undefined, dirname(resolved.currentPath))
  602        const prepared = await this.requireStoredLog(id, options?.signal)
  603        options?.signal?.throwIfAborted()
  604        let stored: CurrentStoredLog
  605        if (prepared.status === 'prepared') {
  606          stored = await this.publishStoredMigration(id, prepared)
```

把上半段（只读）和下半段（读写）放在一起对比，设计意图一目了然：
- **第 3 步（`open(id, 'read')`，第 578–592 行）**：历史日志处于 `prepared` 状态，直接把准备好的内存结果装进 `primed`，立刻返回一个 `'read'` 句柄——不抢锁、不建临时文件、不起校验 Worker，只读挂载的目录也能畅通无阻地查看历史；
- **第 4 步（`open(id, 'write')`，第 596–606 行）**：先在进程内 `claimWrite(id)`（重复写打开当场报 `SessionAlreadyOwnedError`），再去目录上获取跨进程 `acquireLease`，然后才在确认 `prepared.status === 'prepared'` 后调用 `publishStoredMigration`：流式编码写入同目录临时文件、执行 `fsync`、启动 Worker 校验、核对 `sourceIdentity` 未漂移，最后以排他方式发布 `session.vN.jsonl`；整个过程中**源代际文件的路径、字节与 inode 丝毫不改**。

---

## 8.4 代价、动手验证与下一步

事件溯源存储层守住这些强不变量，同样要付出明确代价：
- 不可变代际意味着旧版本文件常驻磁盘，不会在迁移后自动覆写删除；
- 只读打开历史会话会把 prepared 状态保留在内存中，后续升级为写打开时仍要二次核验与发布；
- 读写共用同一个 `SessionHandle` 接口，把误用读句柄写入的错误推迟到了运行时（`SessionReadOnlyError`）；
- 跨进程 lease 与 Worker 校验会增加写打开历史会话时的首次延迟；
- 未知必需事件默认拒绝，宁可阻止打开也不静默跳过；
- 普通 fork 刻意丢弃源 ID 追踪，需要源血缘关系的功能（如 subagent）必须显式标记；SQLite 后端因共享 Segment 而不支持单个会话删除。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证相邻流式迁移链、历史只读准备与写发布分离、活跃父写者 `parentSource` 交接，以及既有 fork 历史投递归属：

```sh
pnpm exec vitest run \
  packages/session/session-format/tests/chain.spec.ts \
  packages/session/session-persistence-jsonl/tests/generation.spec.ts \
  packages/session/session-persistence-jsonl/tests/catalog-migration.spec.ts \
  packages/session/session-persistence-jsonl/tests/segment-fork-source.spec.ts \
  packages/session/session-persistence-jsonl/tests/fork-delivery.spec.ts
```

<details>
<summary>思考题 1：为什么持久化要坚持“每会话 <code>SessionHandle</code> + 准备/发布分离 + 流式 Stage”，而不是服务级 <code>append(id, events)</code> + 读打开顺便发布？</summary>

`SessionHandle` 把读写权限、单写者 claim/lease 与 `append`/`flush` 边界收敛到唯一对象上，服务级按 ID 写入会直接绕开所有权。读打开只需要内存里已校验的逻辑值（`PreparedJsonlMigration`），写打开才拿租约并发布当前代际，这样既不会把只读浏览变成写操作、也不会把新 append 写进未验证的临时文件。流式 `SessionFormatMigrationStage` 让紧凑 run 直接穿过迁移管道，避免整份大文件展开成百万级事件数组导致 OOM，同时保持源代际字节不变，失败可安全重试。

</details>

<details>
<summary>思考题 2：遇到当前版本不认识的事件类型时，为什么默认拒绝读取，而只允许显式带 <code>ignorable: true</code> 的事件被跳过？</summary>

如果默认静默跳过未知事件，开发者在新增关键事件类型时只要漏做兼容，旧版本构建就会在用户毫无察觉的情况下“成功”打开一份缺失关键语义的残缺会话。默认设为 required（拒绝读取），能把不兼容立刻暴露为可见的 `SessionFormatUnsupportedError`，只有确认为纯装饰性或可安全忽略的扩展事件，才由写方显式标上 `ignorable: true`。

</details>

---

到这里，提示词与持久化日志两条数据脊梁都已经经受住了生产考验。接下来我们把目光转向 Agent 的“手脚”——在 Part I 里，我们默认文件读写、终端命令和沙箱全跑在本机进程里。**如果要让同一套 `read`、`edit`、`bash`、PTY 和 LSP 毫无改动地迁到远程 SSH 服务器或隔离守护进程里执行，抽象边界该切在哪里？**
