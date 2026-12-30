# Mini-Harness 双语五步实战（TypeScript & Go）

本目录剥离了 Cordis 插件容器与磁盘持久化框架，用零第三方依赖的 **TypeScript（Node / Bun 原生运行）** 与 **Go（标准库）** 各自按第 1～5 章的演进顺序拆成 5 个逐层累积、可直接运行单元测试的递增目录：

| 目录 | 对应教程章节 | 累积新增核心不变量 |
|---|---|---|
| `step-01-loop` | 第 1 章 | 不可变只追加 `Session` 日志 + Turn/Step 循环 + 模型错误收口 `turn/end` |
| `step-02-surface` | 第 2 章 | 在 Step 01 之上叠加 `Surface` 逻辑视图 + 两段式原子 `plan / apply` + 完整 `sourceEventSeqs` 校验 + 节点 0 系统提示保护 + Go `RWMutex` 并发测试 |
| `step-03-reconstructable-request` | 第 3 章 | 保留 Step 02 原子校验，叠加 `request/header`（`initial`/`resume`/`change`/`series`）+ 规范化字段比较 + 按 `contentGeneration` 增量缓存 + 请求不可变 + `assistant/attempt` 隔离 |
| `step-04-tool-recovery` | 第 4 章 | 保留 Step 03，叠加绑定单 `Session` 的成对审批 + 完整四类 `PreToolDecision` 与异常/取消收口 + 有界并发与排他屏障 + 增量按序提交 + `ToolCallRecovery` |
| `step-05-toolstep-inbox` | 第 5 章 | 复用 Step 04 内核，叠加 `ToolStep` 单步引用/指针快照 + 事件折叠收件箱（`next-step` 优先、`returnClaims`、`restoreInterrupted` 去重、fork 隔离）+ 贯穿第 1～5 章的端到端测试 |

## 运行 TypeScript 版本（零依赖，无需 `install`）

所有单测基于 `node:test` 与原生 TypeScript 类型擦除编写，在 `examples/mini-harness/ts` 目录下任选以下一种方式即可运行（默认无参数类型擦除需 **Node ≥ 22.18**，或 **Bun ≥ 1.2**；Node 22.6～22.17 需加 `--experimental-strip-types`）：

```sh
cd examples/mini-harness/ts

# 方式 1：npm（调用 package.json 的 test 脚本，底层使用 node --test）
npm test

# 方式 2：pnpm（同上）
pnpm test

# 方式 3：bun（原生测试运行器直接执行 node:test，也可用 bun run test 调用 Node）
bun test
bun run test

# 方式 4：直接调用 Node 原生测试运行器
node --test 'step-*/*.test.ts'
```

## 运行 Go 版本（需 Go ≥ 1.24，含竞态检测 `-race`）

```sh
cd examples/mini-harness/go
go vet ./...
go test -race -v ./...
```
