# 第 9 章：能力接缝与执行世界迁移

在 Part I 中，我们聊工具执行时默认了一件事：文件就在当前电脑的硬盘上，shell 命令就在当前进程所在的机器上跑。

但只要把编码 Agent 放到真实研发环境里，你会立刻遇到另一个常态：**Harness 主程序跑在开发者笔记本或控制节点上，而真正要读写的代码仓库和要执行的测试命令，却在远端 SSH 服务器、容器或者独立的受限沙箱守护进程（`exec-host`）里。**

这时候最关键的架构问题来了：怎么让 `read`、`write`、`edit`、`bash`、PTY 终端、LSP 甚至下一章的程序化工具调用（PTC），**不需要复制重写一套远程版，就能整体迁移到另一个执行世界？**

---

## 9.1 四个直觉做法为什么都会把系统拆散？

当需要支持“远程执行”时，最容易滑进去的四条弯路分别是：

1. **弯路一：给每个工具加 `if (remote)` 分支，或者复制一套 `remote_read` / `remote_bash`**。
   只要工具实现直接调 `node:fs` 或 `child_process`，每新增一种远程载体（SSH、容器、守护进程），所有工具的 schema、权限校验、错误码和前端展示就会各自漂移。
2. **弯路二：让路径解析直接返回远端绝对路径，再塞给本地子进程去打开**。
   本地机和远端机根本不在同一个文件系统命名空间里。如果把 `/app/src/index.ts` 直接当成通用字符串跨边界传递，要么把远端路径错当成本地路径去读，要么不同执行世界之间的目标身份互相碰撞。
3. **弯路三：在 `FileSystem` 抽象上给读写方法硬加一个 `timeoutMs`**。
   看起来很贴心，实际是伪保证：对于本地文件系统的 `fsync`、`rename` 等系统调用，运行时至多尽力发出中止信号，根本无法强制掐断进行中的内核调用。一个接缝自己兑现不了的超时契约，只会误导上层调用者；只有进程支撑的命令（如 `bash`、`glob`、`grep`）才具备可真正强杀进程的超时语义。
4. **弯路四：在发起调用的本地工具里做沙箱路径校验**。
   符号链接和 `..` 究竟指向哪里，只有文件真正所在的那台目标机器才能解析真实路径（realpath）。沙箱围栏必须跟着每一次写操作一起传到目标端，由目标执行世界自己执行判定。

---

## 9.2 应该怎么设计：能力接缝（Capability Seams）与执行世界边界

DeepSeek Harness 把“文件在哪、进程在哪、沙箱规则在哪”从全部工具实现里抽出来，收敛为三条彼此正交的能力接缝：

- **`FileSystem`（`ctx.fs`）**：提供文件解析、读写、编辑、补丁、删除、移动和监视。消费方只展示 `displayPath`，**严禁解析不透明的 `FsTarget.targetKey` 与 `version`**；当需要把文件交给同一执行世界里的子进程打开时，必须调用 `processPath(target)`；当试图把 Harness 宿主机上的绝对路径映射到当前执行世界时，通过 `processPathFromHostPath(hostPath)` 显式查询（默认返回 `undefined`——不共享文件系统就绝不瞎猜）。文件访问策略则通过 `fs/*` 拦截链（`waterfall`）挂接，不往服务上乱堆方法。
- **`SubprocessRuntime`（`ctx.subprocess`）**：只暴露最纯粹的执行世界原语——`resolveExecutable`（解析可执行文件，拒绝模糊相对路径）、`terminalEnvironment`（探测平台与默认 shell）、`spawn`（接收完整显式 spec，不在接缝内偷偷填默认值）与 `spawnTerminal`。命令超时、拆卸阶梯和输出渲染全部归上层消费方自己管理。
- **执行宿主注册表（`ctx.execHosts`）与共享 `fileOperation` 规则**：
  - 本地 `fs-local` 和远端守护进程 `fs-exec-host` **运行的是同一份 `fileOperations` 业务代码**——远端通过 `ctx.execHosts.define()` 把它发布到守护进程，因此本地与远端的文件读写和编辑规则不会分叉；
  - 每次变更操作（写、编辑、补丁、删、移）都随当次调用携带 `sandboxPolicy` 一起送到目标端，守护进程按自己的真实路径执行围栏，越权拒绝统一映射为 `FS_SANDBOX_DENIED`；
  - 执行宿主握手时显式协商协议版本与沙箱能力——如果守护进程缺少可用的命令沙箱 runner，受限运行中的文件围栏依然生效，但其中试图启动的命令会直接以 `SANDBOX_UNAVAILABLE` 拒绝（fail-closed），绝不降级成无约束执行。

整条抽象与迁移路径可以一图看全：

```mermaid
flowchart TD
    T["上层工具与子系统\nread / write / edit / bash / PTY / LSP / PTC\n(只依赖抽象接缝，不含远程分支)"]
    SEL{"tool-fs 按 exec.host 选择文件入口"}
    FS["ctx.fs (FileSystem)\nresolve / processPath / read / write"]
    EH["ctx.execHosts → ExecHostFiles (fs-exec-host)\n共享 fileOperations，变更随调用携带 sandboxPolicy\n目标端执行沙箱围栏 → FS_SANDBOX_DENIED"]
    SP["ctx.subprocess (SubprocessRuntime)\nresolveExecutable / terminalEnvironment / spawn"]

    T --> SEL
    SEL -- "无 exec.host" --> FS
    SEL -- "有 exec.host" --> EH
    T --> SP

    FS --> L1["本机执行世界\nfs-local (运行共享 fileOperations)"]
    FS --> S1["SSH 远端执行世界\nSshFileSystem (依赖 ctx.ssh + sandbox-ssh)\nprocessPathFromHostPath = undefined"]

    SP --> L2["本机进程运行时"]
    SP --> S2["SSH 远端进程运行时\nSshSubprocessRuntime → RemoteProcess\n断线不自动重放未确认操作"]
```

---

## 9.3 落到 DeepSeek Harness 源码里怎么实现

为了看清“同一套工具怎样在不同执行世界间切换”，我们跟拍一个统一场景：

> Agent 先要读、改一个目标仓库里的配置文件，再在那个环境里解析并运行测试命令。我们沿着 **抽象接缝定义 → `exec-host` 共享文件操作 → SSH 远端文件与进程实现** 的顺序，逐段看源码如何把执行世界隔干净。

---

### 9.3.1 文件接缝：`FileSystem` 如何把两套路径命名空间切开

先看 `packages/fs/fs/src/index.ts:160-183` 里最能体现“执行世界隔离”的三个方法：

```ts
# packages/fs/fs/src/index.ts:160-183
  160    abstract resolve(path: string, opts?: { cwd?: string; signal?: AbortSignal }): Promise<FsTarget>
  161
  162    /**
  163     * Return the canonical absolute path a subprocess in this filesystem's
  164     * execution world can open. The path is deliberately separate from
  165     * {@link FsTarget.targetKey}: consumers may pass this value to another OS
  166     * capability, but must continue treating the target key as opaque.
  167     * @param target - the resolved target whose process path is required.
  168     * @returns an absolute path in the backend's execution world.
  169     */
  170    abstract processPath(target: FsTarget): string
  171
  172    /**
  173     * Map an absolute path from the harness host into this filesystem's
  174     * execution world when both paths identify the same file. The base provider
  175     * exposes no mapping; host-backed or explicitly shared backends override it.
  176     * @param hostPath - absolute path in the harness host filesystem.
  177     * @returns the process path for the same file, or undefined when this
  178     *   execution world cannot read that host file.
  179     */
  180    processPathFromHostPath(hostPath: string): string | undefined {
  181      void hostPath
  182      return undefined
  183    }
```

这三个签名把上层消费方的手脚规矩立得清清楚楚：
- **`resolve` 返回不透明的 `FsTarget`**：上层只能拿它去调同一个 provider 的读写方法，不能自己切字符串拼接路径；
- **`processPath(target)` 与 `targetKey` 刻意分离**：只有当你要把目标交给**同一个执行世界里的另一个 OS 能力**（比如 `ctx.subprocess`）去打开时，才显式取回该世界里的规范绝对路径；
- **`processPathFromHostPath` 默认返回 `undefined`（第 180–183 行）**：除非后端明确知道自己就是宿主机本地盘或显式挂载共享目录，否则默认拒绝“把宿主机路径直接当远端路径用”，彻底防住跨机路径泄漏。

---

### 9.3.2 进程接缝：`SubprocessRuntime` 拒绝隐式猜测与默认参数

再看进程接缝 `SubprocessRuntime`（`packages/subprocess/subprocess/src/index.ts:124-151`）：

```ts
# packages/subprocess/subprocess/src/index.ts:124-151
  124  export abstract class SubprocessRuntime extends Service {
  125    constructor(ctx: Context) {
  126      super(ctx, 'subprocess')
  127    }
  128
  129    /**
  130     * Resolve one configured executable in this provider's execution world.
  131     * Absolute paths are verified; bare names use the provider's scrubbed PATH
  132     * plus explicit environment overrides. Relative paths containing separators
  133     * are rejected: the resolution base is undefined, so providers fail loud
  134     * instead of guessing.
  135     * @param command - absolute executable path or bare PATH name.
  136     * @param env - explicit environment entries used for lookup.
  137     * @param signal - aborts remote or local lookup.
  138     * @returns a canonical executable path.
  139     */
  140    abstract resolveExecutable(
  141      command: string,
  142      env?: Readonly<Record<string, string>>,
  143      signal?: AbortSignal,
  144    ): Promise<string>
  145
  146    /**
  147     * Inspect shell-selection facts in the provider's execution environment.
  148     * @param signal - cancellation of remote environment inspection.
  149     * @returns platform and preferred shell; executable lookup and allocation remain separate operations.
  150     */
  151    abstract terminalEnvironment(signal?: AbortSignal): Promise<SubprocessTerminalEnvironment>
```

注意两条非常典型的“显式大于隐式”约束：
- `resolveExecutable` 只接受绝对路径或裸命令名（走清洗后的 `PATH` 加显式 `env`），一旦传入带斜杠的相对路径就直接 fail-loud 报错，因为跨执行世界没有隐含的基准目录可以猜；
- 探测目标端平台与默认 shell（`terminalEnvironment`）、解析可执行文件（`resolveExecutable`）、以及真正拉起进程（`spawn`）拆成三个独立原语，每个调用只做一件事。

---

### 9.3.3 共享规则与沙箱下沉：`fs-exec-host` 的 `ExecHostFiles`

现在把我们的场景切到远端守护进程（`exec-host`）。看 `packages/fs/fs-exec-host/src/index.ts:192-220` 如何既复用与本机一模一样的 `fileOperations`，又把每次写操作的 `sandboxPolicy` 一起送到目标端：

```ts
# packages/fs/fs-exec-host/src/index.ts:192-220
  192      /** The operations whose runs carry `sandbox`, or no policy when it is undefined. */
  193      const operations = (sandbox: SandboxExecutionPolicy | undefined) => fileOperations(
  194        async <R extends FileOperationRequest>(request: R, signal?: AbortSignal): Promise<FileOperationResults[R['op']]> => {
  195          const runner = runners[request.op] as ExecHostRunner<FileOperationRequest, FileOperationResults[R['op']]>
  196          try {
  197            const options = { signal: signal ?? new AbortController().signal, ...sandbox === undefined ? {} : { sandbox } }
  198            return await runner(handle, request, options)
  199          } catch (error) {
  200            throw runError(error, request, signal)
  201          }
  202        },
  203        { keyOf: real => `${handle}\u0000${real}`, pathOf, cwd: undefined, basisMaxBytes: capacity, maxTextUnits: capacity },
  204      )
  205      const reads = operations(undefined)
  206      return {
  207        ...reads,
  208        writeText: (target, content, expected, signal, sandboxPolicy) =>
  209          operations(sandboxPolicy).writeText(target, content, expected, signal),
  210        writeBytes: (target, data, expected, signal, sandboxPolicy) =>
  211          operations(sandboxPolicy).writeBytes(target, data, expected, signal),
  212        editText: (target, edit, expected, signal, sandboxPolicy) => operations(sandboxPolicy).editText(target, edit, expected, signal),
  213        patchText: (target, hunks, expected, signal, sandboxPolicy) =>
  214          operations(sandboxPolicy).patchText(target, hunks, expected, signal),
  215        deleteFile: (target, expected, signal, sandboxPolicy) => operations(sandboxPolicy).deleteFile(target, expected, signal),
  216        moveFile: (source, destination, moveOptions, signal, sandboxPolicy) =>
  217          operations(sandboxPolicy).moveFile(source, destination, moveOptions, signal),
  218        streamText: (target, signal) => Promise.resolve(streamText(reads, target, Math.max(1, Math.min(64 * 1024, 2 * capacity)), signal)),
  219        readBytes: (target, signal, maxBytes) => reads.readBytes(target, signal, Math.min(maxBytes, 2 * capacity)),
  220      }
```

拆解这 29 行里的三个设计要点：
1. **读与写分道携带策略（第 205–217 行）**：所有只读操作复用同一个 `reads = operations(undefined)`；而 `writeText`、`writeBytes`、`editText`、`patchText`、`deleteFile`、`moveFile` 六个变更方法，每次调用都把当次的 `sandboxPolicy` 放进 `options.sandbox` 发给远端 `runner`，由守护进程按目标机真实路径执行沙箱围栏，拒绝时由 `runError` 映射为 `FS_SANDBOX_DENIED`；
2. **用 `handle + NUL + realpath` 防止跨宿主碰撞（第 203 行）**：`keyOf` 把目标宿主句柄和远端真实路径用 `\u0000` 拼成不透明 `targetKey`，即使两个远端容器里都有 `/workspace/a.ts`，它们的 `targetKey` 也绝不会撞车；
3. **工具层按 `exec.host` 走旁路并共享文件业务规则**：注意 `fs-exec-host` 并非直接挂在 `ctx.fs` 下的普通 provider，而是由 `tool-fs`（`packages/fs/tool-fs/src/index.ts:3-6` 与 `exec-host.ts:111-119`）在调用带有 `exec.host` 时旁路选择 `ExecHostFiles`。它与本机 `fs-local` 共享同一套 `fileOperations` 业务规则（行号切分、文本编辑、基础版本检查保持一致）；但需要留意，跨两次运行的操作（如 `patchText` / `moveFile`，见 `fs-exec-host/src/index.ts:180-183`）在读入校验与真正提交之间不持跨网锁，存在并发修改漏检窗口。

---

### 9.3.4 远端 SSH 落地：`SshFileSystem` 与 `SshSubprocessRuntime`

如果目标不是 `exec-host` 守护进程，而是直接通过 SSH 连上一台远端 POSIX 主机呢？上层工具依然不用改写远程分支，但在运行时装配上除了把 `ctx.fs` 和 `ctx.subprocess` 换成 SSH provider，还需要配套挂载 SSH 连接与远端 helper 服务（`ctx.ssh`）以及远端沙箱策略提供方（`sandbox-ssh`，参见 `packages/ssh/README.zh.md:25-29`）。

先看 `SshFileSystem`（`packages/ssh/fs-ssh/src/index.ts:16-34`）：

```ts
# packages/ssh/fs-ssh/src/index.ts:16-34
   16  export class SshFileSystem extends FileSystem {
   17    static inject = ['ssh', 'sandboxPolicy']
   18
   19    override get sandboxMode(): SandboxMode { return this.ctx.sandboxPolicy.defaultMode }
   20
   21    override async resolve(path: string, opts?: { cwd?: string; signal?: AbortSignal }): Promise<FsTarget> {
   22      return await this.call('fs.resolve', { path, cwd: opts?.cwd }, targetSchema, opts?.signal) as FsTarget
   23    }
   24
   25    override processPath(target: FsTarget): string { return String(target.targetKey) }
   26
   27    override fileUrl(target: FsTarget): string {
   28      return pathToFileURL(this.processPath(target)).href
   29    }
   30
   31    override contains(parent: FsTarget, child: FsTarget): boolean {
   32      const path = posix.relative(this.processPath(parent), this.processPath(child))
   33      return path === '' || (!path.startsWith('../') && path !== '..' && !posix.isAbsolute(path))
   34    }
```

注意它直接继承了基类 `FileSystem`——既没有覆写 `processPathFromHostPath`（保持返回 `undefined`，拒绝宿主机路径直通），又用 `posix.relative` 在远端 POSIX 语义下判断 `contains`（绝不混用宿主机 Windows/macOS 路径规则）。

再看配套的 `SshSubprocessRuntime`（`packages/ssh/subprocess-ssh/src/index.ts:255-282`）：

```ts
# packages/ssh/subprocess-ssh/src/index.ts:255-282
  255    override async resolveExecutable(command: string, env?: Readonly<Record<string, string>>, signal?: AbortSignal): Promise<string> {
  256      try {
  257        return await this.ctx.ssh.request('executable', { command, env }, remotePath, signal)
  258      } catch (error) {
  259        if (error instanceof RemoteOperationError && error.code === 'SUBPROCESS_EXECUTABLE_NOT_FOUND') {
  260          throw new SubprocessExecutableNotFoundError(error.message, { cause: error })
  261        }
  262        throw error
  263      }
  264    }
  265
  266    override terminalEnvironment(signal?: AbortSignal): Promise<SubprocessTerminalEnvironment> {
  267      return this.ctx.ssh.request('terminal.environment', {}, z.object({
  268        platform: z.enum(['posix', 'windows']), defaultShell: z.string().optional(),
  269      }).strict().transform(value => ({ platform: value.platform,
  270        ...(value.defaultShell === undefined ? {} : { defaultShell: value.defaultShell }),
  271      })), signal)
  272    }
  273
  274    override spawn(spec: SubprocessSpawnSpec): SubprocessHandle {
  275      this.lifetime.signal.throwIfAborted()
  276      spec.signal?.throwIfAborted()
  277      const handle = new RemoteProcess(this.ctx.ssh, spec)
  278      this.live.add(handle)
  279      void handle.done.then(() => handle.waitForExit()).then(() => handle.streamsClosed)
  280        .then(() => { this.live.delete(handle) }).catch(() => {})
  281      return handle
  282    }
```

留意两处严谨的边界细节：
- 第 259–261 行把远端错误码 `SUBPROCESS_EXECUTABLE_NOT_FOUND` 精准映射回接缝标准的 `SubprocessExecutableNotFoundError`，上层消费方感知不到本地与远端的错误类型差异；
- 第 274–281 行在 `spawn` 入口同步校验插件生命周期与调用取消信号，拉起 `RemoteProcess` 并纳入 `this.live` 追踪直至流与退出码全部收尾；一旦 SSH 连接中途丢失，客户端不会盲目自动重放未确认的远端操作。

---

## 9.4 代价、动手验证与下一步

通过能力接缝实现执行世界整体迁移，需要接受以下工程权衡：
- `FileSystem` 刻意不提供 `timeoutMs`，取消只能在系统调用边界尽力中止；
- 远程 provider 不支持 `watch()`（直接以 `FS_IO_ERROR` 拒绝，绝不悄悄做低效轮询）；
- 补丁/移动跨越两次运行，版本检查与发布之间不持跨网锁；
- SSH 断线时，客户端无法确认远端进程是否已停或是否已提交，结果处于不确定状态且绝不自动重试；
- `processPathFromHostPath` 在远端为 `undefined`，依赖可执行文件的工具必须显式在目标端提供产物；
- 本地与远端必须同步演进共享的 `fileOperation` 规则，且每次远程调用都伴随 RPC 与编解码开销。

### 动手验证与思考题

在 `deepseek-harness` 仓库根目录运行以下规格测试，验证抽象 `FileSystem` 契约、`fs-exec-host` 沙箱与共享操作，以及 SSH 远端文件/进程 provider：

```sh
pnpm exec vitest run packages/fs/fs/tests/service.spec.ts packages/fs/fs-exec-host/tests/exec-host.spec.ts packages/ssh/fs-ssh/tests/provider.spec.ts packages/ssh/subprocess-ssh/tests/process-behavior.spec.ts
```

<details>
<summary>思考题 1：为什么 <code>FileSystem.processPathFromHostPath</code> 默认返回 <code>undefined</code>，而不直接原样返回传入的宿主机路径？</summary>

宿主机与远端容器/SSH 主机处于两套独立的文件系统命名空间。如果默认原样返回 `/tmp/foo.txt`，上层工具以为远端进程也能读到宿主机上的这个文件，结果要么找不到文件，要么误读了远端同名但内容完全不同的文件。默认返回 `undefined` 逼迫消费方显式处理“不共享文件系统”的场景（例如走独立文件复制通道），而不是静默跨界错读。

</details>

<details>
<summary>思考题 2：为什么沙箱路径校验必须随每次写调用传到目标执行世界去跑，而不能放在本地工具层提前校验完事？</summary>

本地进程看不到目标机器上的真实目录树和符号链接。即便一个相对路径在字符串层面看起来位于工作目录内，它在目标机器上仍可能通过软链接逃逸到系统敏感目录。把 `sandboxPolicy` 随每次变更调用送往目标端，由目标机解析 realpath 后执行围栏判定，才能守住真正的安全边界。

</details>

---

现在，我们的工具不仅能在本地、SSH 和远端守护进程之间自由迁移，而且每次工具调用都带着明确的执行宿主与沙箱上下文。接下来要解决的是多步依赖编排的吞吐天花板：**当模型需要连续读取 15 个文件、按内容做交叉过滤后再决定改写其中 3 个时，即便单轮能并行发出互不依赖的调用，每一层依赖依然要等一轮完整 LLM 往返并把中间大输出回灌进上下文——如果让模型直接写一段 TypeScript 代码一次编排多个工具，又该如何保证它不破坏我们在 Part I 和第 9 章立下的全部安全防线？**
