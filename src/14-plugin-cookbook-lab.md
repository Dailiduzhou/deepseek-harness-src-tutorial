# 第 14 章：DeepSeek Harness 插件开发实战（Cookbook 精编）

第 12 章与第 13 章我们分别用 TypeScript 和 Go 脱离框架从零手写了内核；这一章回到真实的 `deepseek-harness` 仓库，做两套端到端的插件实战实验：

- **实验 A**：通过 Python SDK 启动独立极简运行时 `dsh --profile sdk-minimal`，按 `docs/cookbook/adding-a-tool.zh.md` 的约定挂载一个自定义工具插件，并验证正常调用与非法参数返回 `INVALID_ARGS`；
- **实验 B**：编写监听 `tools/pre-execute` 的权限拦截器插件，在 `sdk-minimal` 上挂载 `@deepseek-ai/dsh-user-approval`，分别触发策略拒绝（`deny`）、人工拒绝（`rejected`）、无应答器 fail-closed（`unavailable`）与单独演示的批准分支（`allowed-once`），最后直接核对 `$DSH_HOME/sessions/<projectKey>/<encodedSessionId>/session.v4.jsonl` 中的原始事件日志。

---

## 14.1 前置准备：构建、认识 `sdk-minimal` 与双目录隔离

在 `deepseek-harness` 的随附 profile 中，`sdk-minimal`（定义位于 `packages/bundle/sdk-minimal/cordis.patch.yml`）最适合做最小插件实验：

1. **配置树完全显式**：它不继承 `dsh-base`，只包含最小核心（SDK stdio JSON-RPC 服务、DeepSeek 适配器、本地文件系统、自动压缩、持久 shell、`read_image` 和 JSONL 持久化），没有无关插件干扰观察；
2. **日志默认未压缩直出 JSONL**：`sdk-minimal` 将 JSONL 后端配置为 `compression: none`，所有事件明文保存在 `$DSH_HOME/sessions/<projectKey>/<encodedSessionId>/session.v4.jsonl`，便于直接用 `jq` 审计；
3. **不隐式读取 `~/.dsh`**：Python SDK 强制要求显式传入 `dsh_home`（或非空 `DSH_HOME`），避免污染本机状态。

> **两条安全与协议红线（务必先看）**：
> 1. **`stdout` 专供 JSON-RPC 分帧**：`dsh --profile sdk-minimal` 通过 `stdout` 与 SDK 客户端通信。挂载在其上的插件**禁止调用 `console.log(...)`**，调试日志请一律写到 `ctx.logger.info(...)` 或 `console.error(...)`。
> 2. **必须同时隔离 `DSH_HOME` 与一次性工作目录**：`sdk-minimal` 的 shell 权限为 `mode: danger-full-access` 且 `workspaceRoot: process.cwd()`，仅隔离 `DSH_HOME` **无法**限制 shell 访问仓库或宿主机的其他文件。请务必把 SDK 的 `cwd` 指向独立的一次性临时目录（并在有需要时放在容器内运行），切勿直接把仓库根目录作为实验工作目录。

先在 `deepseek-harness` 仓库根目录完成依赖安装、产物构建与隔离目录准备：

```sh
# 1. 安装依赖并构建 CLI 与 workspace 产物（Node 要求见上游 package.json engines）
export REPO_ROOT="$(pwd)"
pnpm install
pnpm run build

# 2. 安装本地 Python SDK（若尚未安装，使用当前激活的 Python / venv）
pip install -e "$REPO_ROOT/python/sdk"

# 3. 准备独立的 DSH_HOME、一次性工作目录与临时插件目录
export LAB_ROOT="/tmp/dsh-part3-lab"
export DSH_HOME="$LAB_ROOT/home"
export LAB_WORKSPACE="$LAB_ROOT/workspace"
mkdir -p "$DSH_HOME" "$LAB_WORKSPACE" "$REPO_ROOT/scratch-plugin/src"

# 4. 校验 CLI 与 sdk-minimal 配置树可读（纯本地检查，不联网）
pnpm dsh --profile sdk-minimal --dump-default-config > /dev/null

# 5. 配置模型凭据（也可放在环境变量中）
export DEEPSEEK_API_KEY="sk-your-key-here"
```

---

## 14.2 实验 A：编写并挂载自定义工具插件

在 DeepSeek Harness 中，面向模型的工具遵循一套固定约定（详见 `docs/cookbook/adding-a-tool.zh.md`）：
- 插件导出 `name`、`inject = ['tools']` 和 `apply(ctx)`；
- 用 `defineTool(...)` 声明 `parameters`、`output.schema`、`output.render` 与 `execute(args, exec)`；
- **参数 schema 校验由工具流水线自动完成**，schema 表达不了的业务规则（例如拒绝纯空白字符串）应抛出 `new ToolArgsError([message])`——注意构造函数接收的是**字符串数组 `string[]`**（见 `packages/core/tools/src/schema.ts:462-470`），流水线会将其错误码保持为 `INVALID_ARGS`；
- **`execute` 返回规范 JSON 值**（让第 10 章的 PTC / Code Mode 也能拿到强类型字段），面向模型阅读的文本放进 `output.render`；
- 注册本身是一个 Cordis 副作用（`ctx.effect`），卸载插件时自动注销，schema 会自动进入 `ToolStep` 与 `request/header`。

### 步骤 A1：编写工具插件 `scratch-plugin/src/text-stats-tool.ts`

下面这段代码首行使用合法的 TypeScript 注释，可直接保存运行：

```ts
// scratch-plugin/src/text-stats-tool.ts
import type { Context } from '@deepseek-ai/cordis'
import { ToolArgsError, defineTool } from '@deepseek-ai/dsh-tools'

export const name = 'lab-text-stats-tool'
export const inject = ['tools']

export function apply(ctx: Context) {
  ctx.tools.register(defineTool({
    name: 'text_stats',
    description: 'Count lines, words, and characters in a given text snippet.',
    parameters: {
      text: { type: 'string', required: true, description: 'Non-empty text to analyze' },
    },
    output: {
      schema: {
        type: 'object',
        additionalProperties: false,
        properties: {
          lines: { type: 'number', required: true },
          words: { type: 'number', required: true },
          chars: { type: 'number', required: true },
        },
      },
      render: (_args, value) => [
        { type: 'text', text: `lines=${value.lines}, words=${value.words}, chars=${value.chars}` },
      ],
    },
    async execute(args, exec) {
      exec.signal.throwIfAborted()
      if (args.text.trim().length === 0) {
        throw new ToolArgsError([
          'text must not be empty or whitespace-only',
        ])
      }
      const lines = args.text.split(/\r?\n/).length
      const words = args.text.trim().split(/\s+/).length
      const chars = args.text.length
      return { lines, words, chars }
    },
  }))
}
```

留意三处细节：
- `output.schema` 声明了 `additionalProperties: false`，返回 `{ lines, words, chars }` 规范 JSON；
- `execute` 开头先调用 `exec.signal.throwIfAborted()`，遵守协作式取消；
- 遇到纯空白字符串时传入字符串数组给 `new ToolArgsError([...])`，流水线会记录 `isError: true` 且 `data.error.code === 'INVALID_ARGS'` 的 `tool/result`。

### 步骤 A2：编写 `cordis.patch.yml` 并准备 Python SDK 驱动脚本

先在 `scratch-plugin/tool-lab.patch.yml` 中插入插件（**本地插件路径必须写成绝对路径**，因为 patch 文件不会改变 loader 的解析基准目录）：

```yaml
# scratch-plugin/tool-lab.patch.yml
- insert:
    - id: lab-text-stats
      name: '/absolute/path/to/deepseek-harness/scratch-plugin/src/text-stats-tool.ts'
```

将 `/absolute/path/to/deepseek-harness` 替换为你的 `$REPO_ROOT`。

需要注意：**直接执行 `pnpm dsh --profile sdk-minimal --patch ...` 只会启动一个等待 stdin 输入的 JSON-RPC 服务端**，它不会自己发提示词，也不会被另一个 Python SDK 进程复用——Python SDK 会在进入 `with DeepSeekHarness(...)` 时自行拉起并管理一个 `dsh` 子进程。因此，我们可以先用裸命令验证配置树能否干净启动（按 `Ctrl+C` 退出），再通过下面的 Python SDK 驱动脚本真正跑完一轮对话并拿到 `session_id`：

```python
# scratch-plugin/run_lab.py
"""Run one plugin lab prompt via Python SDK and print the resulting session_id."""

from __future__ import annotations

import argparse
import os
from pathlib import Path

from deepseek_harness import DeepSeekHarness


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("prompt")
    parser.add_argument("--patch", action="append", default=[], help="Absolute path to cordis.patch.yml")
    parser.add_argument("--dsh-bin", default=os.environ.get("DSH_BIN"))
    parser.add_argument("--dsh-home", default=os.environ["DSH_HOME"])
    parser.add_argument("--workspace", default=os.environ["LAB_WORKSPACE"])
    parser.add_argument("--provider", default="deepseek-official")
    parser.add_argument("--model", default=os.environ.get("DSH_MODEL", "deepseek-v4-flash"))
    args = parser.parse_args()

    with DeepSeekHarness(
        dsh_bin=args.dsh_bin,
        profile="sdk-minimal",
        patches=tuple(str(Path(p).resolve()) for p in args.patch),
        cwd=str(Path(args.workspace).resolve()),
        dsh_home=str(Path(args.dsh_home).resolve()),
        provider=args.provider,
        model=args.model,
    ) as harness:
        result = harness.run(args.prompt)

    print(f"SESSION_ID={result.session_id}")
    print(f"FINISH_REASON={result.finish_reason}")
    print(result.final_response)


if __name__ == "__main__":
    main()
```

现在依次运行正常输入与空白输入两轮实验（`DSH_BIN` 指向刚才构建好的 `$REPO_ROOT/apps/cli/lib/bin.js`；若你安装了带预编译运行时的 `deepseek-harness-runtime-bin` wheel，可省略 `--dsh-bin`）：

```sh
export DSH_BIN="$REPO_ROOT/apps/cli/lib/bin.js"

# 1. 可选：先做一次纯配置装载检查（看到无报错启动即可 Ctrl+C 结束）
# pnpm dsh --profile sdk-minimal --patch "$REPO_ROOT/scratch-plugin/tool-lab.patch.yml"

# 2. 正常调用 text_stats
python "$REPO_ROOT/scratch-plugin/run_lab.py" \
  --patch "$REPO_ROOT/scratch-plugin/tool-lab.patch.yml" \
  "Call the text_stats tool with text 'DeepSeek Harness\nEvent Sourced Runtime' and report the counts."

# 3. 触发参数业务校验：让模型传入纯空白文本，验证 INVALID_ARGS 错误码
python "$REPO_ROOT/scratch-plugin/run_lab.py" \
  --patch "$REPO_ROOT/scratch-plugin/tool-lab.patch.yml" \
  "Call the text_stats tool with text '   ' (three spaces) and tell me the exact error it returned."
```

> 若要将自定义插件持久化安装为外部包，而不是每次传 `--patch`，可使用官方命令：
> `dsh plugin --profile sdk-minimal add file:/absolute/path/to/my-plugin-bundle`

### 步骤 A3：按 `session_id` 精确定位并核验落盘 JSONL

JSONL 持久化后端的真实物理路径格式为 `$DSH_HOME/sessions/<projectKey>/<encodedSessionId>/session.v4.jsonl`（不是扁平放在 `sessions/*.jsonl` 下）。用上一步输出的 `SESSION_ID` 匹配每个 `session.v4.jsonl` 首行的 `.id` 字段，即可精准锁定本次会话文件：

```sh
export SESSION_ID="把上一步输出的 SESSION_ID 填在这里"

SESSION_FILE=$(
  find "$DSH_HOME/sessions" -type f -name 'session.v4.jsonl' -print0 \
  | xargs -0 -I{} sh -c 'head -n 1 "$1" | jq -e --arg id "$2" ".id == \$id" >/dev/null && printf "%s\n" "$1"' _ {} "$SESSION_ID" \
  | head -n 1
)
echo "Auditing: $SESSION_FILE"

# 1. 确认 request/header 已把 text_stats 的 schema 写入请求基线
jq -c 'select(.type == "request/header") | .data.tools[]? | select(.name == "text_stats")' "$SESSION_FILE"

# 2. 按 callId 与 sourceEventSeqs 核对 tool/call 与 tool/result（注意 tool/result 本身不携带 .data.name）
jq -c '
  select(.type == "tool/call" or .type == "tool/result")
  | {
      seq,
      type,
      turn: .data.turn,
      step: .data.step,
      toolName: .data.name,
      callId: (.data.callId // .data.message.toolCallId),
      isError: .data.message.isError,
      errorCode: .data.error.code,
      sourceEventSeqs
    }
' "$SESSION_FILE"
```

在正常调用会话里，你会看到 `tool/call`（`toolName: "text_stats"`）和对应的 `tool/result`（相同的 `callId`，且 `sourceEventSeqs` 指向该 `tool/call` 的 `seq`）；在纯空白输入会话里，你会看到 `tool/result` 携带 `isError: true` 与 `errorCode: "INVALID_ARGS"`。

---

## 14.3 实验 B：编写 `tools/pre-execute` 拦截器触发审批与拒绝

接下来不改动任何工具实现，只通过监听 `tools/pre-execute` 的钩子插件，演练 **策略直接拒绝（`deny`）**、**无应答器时的 fail-closed（`unavailable`）**、**人工审批拒绝（`rejected`）** 以及 **单独演示的批准分支（`allowed-once`）**，并在日志里按 `id` 和 `callId` 逐条对账。

### 关键前置：`sdk-minimal` 默认不挂载审批服务

`packages/bundle/sdk-minimal/cordis.patch.yml` 为了保持极简，默认**没有**挂载 `@deepseek-ai/dsh-user-approval`。因此本实验在 `sdk-minimal` 的 patch 里需要显式插入：
1. `@deepseek-ai/dsh-user-approval`（审批服务，负责落盘 `approval/asked` 与 `approval/decided`）；
2. 我们编写的 `tools/pre-execute` 拦截器插件；
3. 实验用可控应答器插件（默认不自动批准，显式传环境变量才切换裁决）。

> **如果你想在 `dsh web` 里体验审批插件**：`web` profile 继承了 `base`，**已经自带 `@deepseek-ai/dsh-user-approval` 与 Web 审批弹窗**，且 `base` 默认把 JSONL 压缩设为 `zstd`（文件名后缀 `.jsonl.zstd`）。因此在 `web` 下只需单独写一份只包含 `lab-text-stats` 与 `lab-approval-gate` 的 overlay patch，**不要**重复插入 `@deepseek-ai/dsh-user-approval` 和 CLI 应答器；审计 Web 日志时，请用 `zstdcat <file>.v4.jsonl.zstd | jq ...` 解压读取，或在实验 overlay 中显式配置 `compression: none`。

### 步骤 B1：编写 `tools/pre-execute` 拦截器（`scratch-plugin/src/approval-gate.ts`）

为了避免演示过程让模型尝试真实破坏性命令，我们用无害的标记前缀 `LAB_DENY_DEMO:` 来触发 `deny` 分支（真实生产环境的命令防护应使用结构化策略或沙箱，示例里的正则仅用于教学演示）：

```ts
// scratch-plugin/src/approval-gate.ts
import type { Context } from '@deepseek-ai/cordis'
import type { PreToolDecision } from '@deepseek-ai/dsh-tools'

export const name = 'lab-approval-gate'
export const inject = ['tools']

export function apply(ctx: Context) {
  ctx.on('tools/pre-execute', async (exec, next): Promise<PreToolDecision> => {
    if (exec.name === 'bash') {
      const cmd = String((exec.arguments as Record<string, unknown>).command ?? '')
      // 1. 命中策略禁止标记：直接返回 deny（不进入审批服务，不写 approval/* 事件）
      if (cmd.includes('LAB_DENY_DEMO')) {
        return { kind: 'deny', reason: 'Simulated forbidden command blocked by lab policy.' }
      }
      // 2. 其他 shell 命令：触发人工审批（进入 ApprovalService，成对落盘 approval/asked 与 approval/decided）
      return { kind: 'ask', reason: `Approve shell command: ${cmd}` }
    }

    // 3. 其余工具（如实验 A 的 text_stats）：必须调用 next() 委托给后续监听器
    return next()
  })
}
```

请留意末尾的 `return next()`：在 Cordis waterfall 事件中，不拦截当前工具的监听器必须调用 `next()` 委托，否则会截断整条策略链。

### 步骤 B2：编写默认不自动批准的应答器（`scratch-plugin/src/approval-answerer.ts`）

为了在无 UI 的 `sdk-minimal` 环境下复现各种审批结果，编写一个受环境变量 `LAB_APPROVAL_DECISION` 控制的应答器。**默认（未设置环境变量时）绝不自动批准**，而是通过 `next()` 交给审批服务的默认兜底，触发 fail-closed（`unavailable`）：

```ts
// scratch-plugin/src/approval-answerer.ts
import type { Context } from '@deepseek-ai/cordis'
import type { ApprovalOutcome } from '@deepseek-ai/dsh-user-approval'

export const name = 'lab-approval-answerer'
export const inject = ['approval']

export function apply(ctx: Context) {
  ctx.on('approval/request', async (req, next): Promise<ApprovalOutcome> => {
    const mode = process.env.LAB_APPROVAL_DECISION
    console.error(`[lab-approval-answerer] tool=${req.toolName} reason=${req.reason ?? ''} -> ${mode ?? 'delegate'}`)
    if (mode === 'reject') return 'rejected'
    if (mode === 'allow') return 'allowed-once'
    // 默认委托给审批服务兜底，验证无应答器时的 fail-closed ('unavailable')
    return next()
  })
}
```

### 步骤 B3：编写 `scratch-plugin/approval-lab.patch.yml`

```yaml
# scratch-plugin/approval-lab.patch.yml
- insert:
    - id: user-approval
      name: '@deepseek-ai/dsh-user-approval'

    - id: lab-text-stats
      name: '/absolute/path/to/deepseek-harness/scratch-plugin/src/text-stats-tool.ts'

    - id: lab-approval-gate
      name: '/absolute/path/to/deepseek-harness/scratch-plugin/src/approval-gate.ts'

    - id: lab-approval-answerer
      name: '/absolute/path/to/deepseek-harness/scratch-plugin/src/approval-answerer.ts'
```

### 步骤 B4：运行四种场景并核验落盘 JSONL 日志

在隔离好的 `$LAB_WORKSPACE` 下，使用同一个 `run_lab.py` 依次运行四组实验（每组都会打印独立的 `SESSION_ID`）：

```sh
# 场景 1（默认 fail-closed，无应答器裁决）：触发 approval/asked -> approval/decided(unavailable)
unset LAB_APPROVAL_DECISION
python "$REPO_ROOT/scratch-plugin/run_lab.py" \
  --patch "$REPO_ROOT/scratch-plugin/approval-lab.patch.yml" \
  "Run the bash command: echo hello-lab"

# 场景 2（人工审批拒绝）：触发 approval/asked -> approval/decided(rejected)
LAB_APPROVAL_DECISION=reject python "$REPO_ROOT/scratch-plugin/run_lab.py" \
  --patch "$REPO_ROOT/scratch-plugin/approval-lab.patch.yml" \
  "Run the bash command: echo hello-lab"

# 场景 3（策略直接拒绝）：无害模拟命令命中 deny，不经过审批服务，不会产生 approval/* 事件
unset LAB_APPROVAL_DECISION
python "$REPO_ROOT/scratch-plugin/run_lab.py" \
  --patch "$REPO_ROOT/scratch-plugin/approval-lab.patch.yml" \
  "Run the bash command: echo LAB_DENY_DEMO"

# 场景 4（单独演示批准分支，仅在一次性 $LAB_WORKSPACE 中运行只读 echo）：
LAB_APPROVAL_DECISION=allow python "$REPO_ROOT/scratch-plugin/run_lab.py" \
  --patch "$REPO_ROOT/scratch-plugin/approval-lab.patch.yml" \
  "Run the bash command: echo approved-in-disposable-workspace"
```

| 场景 | 环境变量 | 预期执行结果 | 关键事件轨迹（按 `callId` 与审批 `id` 关联） |
|---|---|---|---|
| **场景 1：fail-closed** | 未设置 | 工具体未执行 | `tool/call` → `approval/asked` → `approval/decided (outcome: "unavailable")` → `tool/result (isError: true)` |
| **场景 2：人工拒绝** | `reject` | 工具体未执行 | `tool/call` → `approval/asked` → `approval/decided (outcome: "rejected")` → `tool/result (isError: true)` |
| **场景 3：策略拒绝** | 未设置 | 工具体未执行 | `tool/call` → `tool/result (isError: true)`（**无** `approval/*` 事件） |
| **场景 4：人工批准** | `allow` | `echo` 在临时目录执行成功 | `tool/call` → `approval/asked` → `approval/decided (outcome: "allowed-once")` → `tool/result (isError: false)` |

每次运行结束后，用上一步的 `SESSION_ID` 定位 `session.v4.jsonl`，并用下面的 `jq` 命令核对事件字段与关联关系：

```sh
export SESSION_ID="填入待审计的 SESSION_ID"
SESSION_FILE=$(
  find "$DSH_HOME/sessions" -type f -name 'session.v4.jsonl' -print0 \
  | xargs -0 -I{} sh -c 'head -n 1 "$1" | jq -e --arg id "$2" ".id == \$id" >/dev/null && printf "%s\n" "$1"' _ {} "$SESSION_ID" \
  | head -n 1
)

jq -c '
  select(.type | IN("turn/start", "turn/end", "tool/call", "approval/asked", "approval/decided", "tool/result"))
  | {
      seq,
      type,
      turn: .data.turn,
      step: .data.step,
      approvalId: .data.id,
      callId: (.data.callId // .data.message.toolCallId),
      toolName: (.data.toolName // .data.name),
      outcome: .data.outcome,
      isError: .data.message.isError,
      errorCode: .data.error.code,
      sourceEventSeqs
    }
' "$SESSION_FILE"
```

对照第 4 章的架构不变量，逐条核对输出（注意：并发调用或穿插其他事件时，这些事件不必物理相邻，应按标识符关联核对）：
1. 每一条 `approval/asked` 与 `approval/decided` 拥有**相同的 `approvalId`**，且都落在同一个 `turn/start` 与 `turn/end` 区间内；`approval/asked` 记录了 `id`、`toolName`、可选 `callId` 与 `reason`（审批协议记录的是待裁决事实与裁决结果，不额外记录应答者身份）；
2. 哪怕工具因 `deny`、`rejected` 或 `unavailable` 从未进入 `execute()`，日志中依然为该 `callId` 补齐了成对的 `tool/call` 与 `tool/result`，且 `tool/result.sourceEventSeqs` 精准指向对应 `tool/call` 的 `seq`。

---

## 14.4 实战排障思考题

<details>
<summary>思考题 1：为什么在挂载到 <code>sdk-minimal</code> 的插件里写 <code>console.log(...)</code> 会导致 SDK 客户端直接报错断开，而在 <code>approval-answerer.ts</code> 里我们改成了 <code>console.error(...)</code>？</summary>

`dsh --profile sdk-minimal` 通过进程的 `stdout` 向 SDK 客户端传输 JSON-RPC 帧协议。任何插件往 `stdout` 打印普通文本都会夹杂在 JSON-RPC 消息流里，导致对端 JSON 解析立刻失败并断开连接。因此 SDK profile 下的插件日志必须写入 `stderr`（`console.error`）或走 `ctx.logger`。

</details>

<details>
<summary>思考题 2：在实验 B 中，<code>tools/pre-execute</code> 直接返回 <code>{ kind: 'deny' }</code> 与返回 <code>{ kind: 'ask' }</code> 后由用户返回 <code>'rejected'</code>，在最终落盘日志上有什么核心区别？各自适用什么场景？</summary>

直接返回 `deny` 属于**确定性策略拒绝**，不经过 `ApprovalService`，不会暂停 Agent（不触发 `agent/paused` / `agent/resumed`），日志里只有 `tool/call` 与 `tool/result (isError: true)`；而返回 `ask` 会进入 `ApprovalService`，在日志里成对留下同 `id` 的 `approval/asked` 与 `approval/decided (outcome: "rejected")`，把“询问了哪次工具调用及其原因、最终得到什么裁决”固化进审计日志。确定性禁止的操作适合 `deny`（以及更严格的 `ctx.tools.guard()` 单调拒绝），而需要按上下文由人工拍板的操作适合 `ask`。

</details>

---

到这里，从 Part I 的单 Agent 最小内核、Part II 的生产级五大进阶专题，到 Part III 的双语 Mini-Harness 实现与真实 `dsh` 插件实验，整本教程已经形成完整的理论与实践闭环。
