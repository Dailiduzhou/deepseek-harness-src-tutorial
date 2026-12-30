# DeepSeek Harness 架构演进教程：从极简 Agent 循环到生产级 Runtime

本仓库是一套标准的 **mdBook** 多文件技术教程，根目录本身即为 mdBook 工程根，可直接用 `mdbook` 预览或构建为静态站点，也方便迁移至 VitePress、MkDocs 等文档工具部署。

全书分为三篇：
- **Part I（第 1–6 章）**：从无状态 LLM API 与极简编码 Agent 骨架讲起，建立只追加事件日志、Surface 逻辑视图、请求纯函数重建、工具审批并发与恢复、单步快照与事件收件箱、MCP 代际切换的单 Agent 核心循环；
- **Part II（第 7–11 章）**：承接 Part I 留下的五个自然架构接口，深入系统提示词增量组装与 KV Prefix Cache 保护、句柄化持久化与流式格式迁移、能力接缝与远程执行世界、程序化工具调用（PTC / Code Mode），以及 Scope / Subagent / Agent Teams 多代理协作；
- **Part III（第 12–14 章 + `examples/mini-harness/`）**：从“读懂设计”跃迁到“亲手实现与扩展”——第 12 章（TypeScript 版）与第 13 章（Go 版）分别详解零第三方依赖的五步递增 Mini-Harness 与全套可运行单测，第 14 章基于 `dsh --profile sdk-minimal` 完成自定义工具与 `tools/pre-execute` 审批拦截器插件实验。

每章均先讲清真实痛点与方案全景（配 Mermaid 架构图），再结合基线提交 `a27af8b272` 的关键源码切片逐段拆解，并在章末附上可直接运行的验证命令与折叠思考题。

## 目录结构

```text
deepseek-harness-src-tutorial/
├── book.toml                                 # mdBook 站点配置
├── README.md                                 # 构建与部署说明
├── .github/workflows/deploy.yml              # GitHub Pages 自动构建部署
├── theme/
│   └── mermaid-init.js                       # Mermaid 图表渲染脚本（支持亮/暗主题）
├── examples/
│   └── mini-harness/                         # Part III 伴随式双语实战代码（TS & Go，零第三方依赖）
│       ├── README.md
│       ├── ts/                               # step-01-loop → step-05-toolstep-inbox（node --test）
│       └── go/                               # step-01-loop → step-05-toolstep-inbox（go test -race ./...）
└── src/
    ├── SUMMARY.md                            # 目录大纲
    ├── 00-preface.md                         # 前言：基线版本、阅读路径与全书脉络
    ├── 01-minimal-kernel.md                  # 第 1 章：什么是 Agent Harness？从极简编码助手的骨架说起
    ├── 02-surface-and-replace.md             # 第 2 章：对话太长塞不下怎么办？不删日志也能改写模型视角
    ├── 03-reconstructable-requests.md        # 第 3 章：别让请求在内存里“走样”——把每次 LLM 请求变成日志的纯函数
    ├── 04-tool-pipeline-approval-recovery.md # 第 4 章：工具不是纯函数——审批、并发与崩溃断尾的收口
    ├── 05-toolstep-and-inbox.md              # 第 5 章：运行中途改了工具、插了新话，怎么保证这一步不乱套？
    ├── 06-mcp-generation-swap.md             # 第 6 章：接入外部 MCP 服务器——断线重连与海量工具的原子切换
    ├── part2-intro.md                        # Part II 导读：从单 Agent 内核迈向生产级 Runtime
    ├── 07-system-prompt-and-kv-cache.md      # 第 7 章：系统提示词的增量组装与 KV Prefix Cache 保护
    ├── 08-persistence-fork-and-migrations.md # 第 8 章：事件溯源的落盘真相——持久化句柄、Fork 与 V0→V4 迁移
    ├── 09-capability-seams-and-exec-hosts.md # 第 9 章：能力接缝与执行世界迁移
    ├── 10-programmatic-tool-calling.md       # 第 10 章：程序化工具调用（PTC / Code Mode）
    ├── 11-scope-subagent-and-teams.md        # 第 11 章：多 Agent 协作与作用域隔离（Subagent & Agent Teams）
    ├── part3-intro.md                        # Part III 导读：从“读懂设计”跃迁到“亲手实现与扩展”
    ├── 12-mini-harness-ts.md                 # 第 12 章：Mini-Harness 实战（TypeScript 版五步递增构建）
    ├── 13-mini-harness-go.md                 # 第 13 章：Mini-Harness 实战（Go 版五步递增构建）
    ├── 14-plugin-cookbook-lab.md             # 第 14 章：DeepSeek Harness 插件开发实战（Cookbook 精编）
    └── appendix-stripped-shells.md           # 附录：正文剥离的工程基础设施清单
```

## 本地预览与构建

在仓库根目录直接执行：

```sh
# 本地热重载预览（默认 http://localhost:3000）
mdbook serve --open

# 构建静态 HTML 产物（输出到 book/）
mdbook build
```

## 运行伴随式 Mini-Harness 单元测试

以下每条命令使用独立子 shell，可直接连续复制执行：

```sh
# TypeScript 版本（零依赖，无需 install；Node >= 22.18 或 Bun >= 1.2，任选其一）
(cd examples/mini-harness/ts && npm test)
(cd examples/mini-harness/ts && pnpm test)
(cd examples/mini-harness/ts && bun test)       # Bun 原生测试运行器（或 bun run test 调用 Node）
(cd examples/mini-harness/ts && node --test 'step-*/*.test.ts')

# Go 版本（Go >= 1.24，含竞态检测）
(cd examples/mini-harness/go && go vet ./... && go test -race -v ./...)
```

构建生成的 `book/` 不纳入版本控制。推送到 `main` 分支后，GitHub Actions（`.github/workflows/deploy.yml`）会自动构建并部署到 GitHub Pages；也可将 `book/` 目录部署至 Cloudflare Pages、Nginx 或任意静态文件托管服务。
