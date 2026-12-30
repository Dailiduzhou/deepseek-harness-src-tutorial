# Part III 导读：从“读懂设计”跃迁到“亲手实现与扩展”

读完 Part I 与 Part II，你已经把 DeepSeek Harness 的核心不变量和源码骨架摸透了。但架构理解真正变成肌肉记忆，通常发生在两个时刻：**亲手把最小内核写出来跑通单元测试**，以及**在真实 `dsh` 运行时上挂载自己写的插件并亲眼核对落盘日志**。

Part III 为此安排了三章动手实战：

```mermaid
flowchart LR
    T1["第 12 章：Mini-Harness 实战（TypeScript 版）\nexamples/mini-harness/ts/\nNode / Bun 零依赖五步递增手写内核"]
    T2["第 13 章：Mini-Harness 实战（Go 版）\nexamples/mini-harness/go/\nGo 标准库 + RWMutex / channel / -race 五步实现"]
    T3["第 14 章：dsh 插件开发实战\n基于 dsh --profile sdk-minimal\n实验 A：自定义工具插件\n实验 B：tools/pre-execute 审批拦截与日志审计"]

    R1["收获 1\n剥离框架，在 TS 与 Go 中验证同一套\n核心不变量的跨语言表达与边界测试"]
    R2["收获 2\n掌握 defineTool / cordis.patch.yml /\napproval 审计对与 JSONL 排障"]

    T1 --> R1
    T2 --> R1
    T3 --> R2
```

## 三章实验怎么选

- **想用 TypeScript 亲手搭内核**：读 [第 12 章（TypeScript 版）](12-mini-harness-ts.md)，对应仓库 [`examples/mini-harness/ts/`](https://github.com/Dailiduzhou/deepseek-harness-src-tutorial/tree/main/examples/mini-harness/ts)（零依赖，支持 `npm test` / `pnpm test` / `bun test` / `node --test`）。
- **想用 Go 亲手搭内核并做 `-race` 并发验证**：读 [第 13 章（Go 版）](13-mini-harness-go.md)，对应仓库 [`examples/mini-harness/go/`](https://github.com/Dailiduzhou/deepseek-harness-src-tutorial/tree/main/examples/mini-harness/go)（纯标准库，支持 `go vet ./... && go test -race -v ./...`，文末附 TS vs Go 实现要点对照）。
- **想立刻给 DeepSeek Harness 写扩展**：直接进入 [第 14 章（插件开发实战）](14-plugin-cookbook-lab.md)。我们在同时隔离 `DSH_HOME` 与一次性工作目录的环境下，通过 Python SDK 启动 `dsh --profile sdk-minimal`，完成自定义工具挂载、权限审批拦截以及 `$DSH_HOME/sessions/<projectKey>/<encodedSessionId>/session.v4.jsonl` 日志审计。

我们先从 TypeScript 版 Mini-Harness 开始。
