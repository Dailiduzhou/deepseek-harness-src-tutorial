# DeepSeek Harness 架构演进教程：从极简 Agent 循环到生产级 Runtime

本仓库是一套标准的 **mdBook** 多文件技术教程，根目录本身即为 mdBook 工程根，可直接用 `mdbook` 预览或构建为静态站点，也方便迁移至 VitePress、MkDocs 等文档工具部署。

教程从最基础的 LLM API 请求与极简编码 Agent 骨架讲起，沿着真实工程问题由浅入深地推演 DeepSeek Harness 的五大核心域（Agent Runtime、Session 日志、工具执行、审批闭环、MCP 外部工具接入），先讲清问题与方案全景，再结合关键源码切片逐段拆解，并在每章末尾附上可直接运行的 `vitest` 验证命令与思考题。

## 目录结构

```text
deepseek-harness-src-tutorial/
├── book.toml                                 # mdBook 站点配置
├── README.md                                 # 构建与部署说明
├── .github/workflows/deploy.yml              # GitHub Pages 自动构建部署
├── theme/
│   └── mermaid-init.js                       # Mermaid 图表渲染脚本（支持亮/暗主题）
└── src/
    ├── SUMMARY.md                            # 目录大纲
    ├── 00-preface.md                         # 前言：基线版本、阅读路径与全书脉络
    ├── 01-minimal-kernel.md                  # 第 1 章：什么是 Agent Harness？从极简编码助手的骨架说起
    ├── 02-surface-and-replace.md             # 第 2 章：对话太长塞不下怎么办？不删日志也能改写模型视角
    ├── 03-reconstructable-requests.md        # 第 3 章：别让请求在内存里“走样”——把每次 LLM 请求变成日志的纯函数
    ├── 04-tool-pipeline-approval-recovery.md # 第 4 章：工具不是纯函数——审批、并发与崩溃断尾的收口
    ├── 05-toolstep-and-inbox.md              # 第 5 章：运行中途改了工具、插了新话，怎么保证这一步不乱套？
    ├── 06-mcp-generation-swap.md             # 第 6 章：接入外部 MCP 服务器——断线重连与海量工具的原子切换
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

构建生成的 `book/` 不纳入版本控制。推送到 `main` 分支后，GitHub Actions（`.github/workflows/deploy.yml`）会自动构建并部署到 GitHub Pages；也可将 `book/` 目录部署至 Cloudflare Pages、Nginx 或任意静态文件托管服务。
