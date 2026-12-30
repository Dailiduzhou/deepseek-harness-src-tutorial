# Summary

[前言：如何读懂一个生产级 Agent Runtime](00-preface.md)

---

# 核心演进主线

- [第 1 章：什么是 Agent Harness？从极简编码助手的骨架说起](01-minimal-kernel.md)
- [第 2 章：对话太长塞不下怎么办？不删日志也能改写模型视角](02-surface-and-replace.md)
- [第 3 章：别让请求在内存里“走样”——把每次 LLM 请求变成日志的纯函数](03-reconstructable-requests.md)
- [第 4 章：工具不是纯函数——审批、并发与崩溃断尾的收口](04-tool-pipeline-approval-recovery.md)
- [第 5 章：运行中途改了工具、插了新话，怎么保证这一步不乱套？](05-toolstep-and-inbox.md)
- [第 6 章：接入外部 MCP 服务器——断线重连与海量工具的原子切换](06-mcp-generation-swap.md)

---

# 延伸阅读

- [附录：正文剥离的工程基础设施清单](appendix-stripped-shells.md)
