# Summary

[前言：如何读懂一个生产级 Agent Runtime](00-preface.md)

---

# Part I：单 Agent 核心循环

- [第 1 章：什么是 Agent Harness？从极简编码助手的骨架说起](01-minimal-kernel.md)
- [第 2 章：对话太长塞不下怎么办？不删日志也能改写模型视角](02-surface-and-replace.md)
- [第 3 章：别让请求在内存里“走样”——把每次 LLM 请求变成日志的纯函数](03-reconstructable-requests.md)
- [第 4 章：工具不是纯函数——审批、并发与崩溃断尾的收口](04-tool-pipeline-approval-recovery.md)
- [第 5 章：运行中途改了工具、插了新话，怎么保证这一步不乱套？](05-toolstep-and-inbox.md)
- [第 6 章：接入外部 MCP 服务器——断线重连与海量工具的原子切换](06-mcp-generation-swap.md)

---

# Part II：进阶架构专题

- [Part II 导读：从单 Agent 内核迈向生产级 Runtime](part2-intro.md)
- [第 7 章：系统提示词的增量组装与 KV Prefix Cache 保护](07-system-prompt-and-kv-cache.md)
- [第 8 章：事件溯源的落盘真相——持久化句柄、Fork 与 V0→V4 迁移](08-persistence-fork-and-migrations.md)
- [第 9 章：能力接缝与执行世界迁移](09-capability-seams-and-exec-hosts.md)
- [第 10 章：程序化工具调用（PTC / Code Mode）](10-programmatic-tool-calling.md)
- [第 11 章：多 Agent 协作与作用域隔离（Subagent & Agent Teams）](11-scope-subagent-and-teams.md)

---

# Part III：动手实现与插件实战

- [Part III 导读：从“读懂设计”跃迁到“亲手实现与扩展”](part3-intro.md)
- [第 12 章：Mini-Harness 实战（TypeScript 版五步递增构建）](12-mini-harness-ts.md)
- [第 13 章：Mini-Harness 实战（Go 版五步递增构建）](13-mini-harness-go.md)
- [第 14 章：DeepSeek Harness 插件开发实战（Cookbook 精编）](14-plugin-cookbook-lab.md)

---

# 延伸阅读

- [附录：正文剥离的工程基础设施清单](appendix-stripped-shells.md)
