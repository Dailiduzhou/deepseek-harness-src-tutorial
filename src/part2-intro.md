# Part II 导读：从单 Agent 内核迈向生产级 Runtime

在 Part I（第 1–6 章）里，我们把单个 Agent 的核心循环彻底打通了：事件只追加进 `Session`，`Surface` 负责在不删日志的前提下改写模型视图，`request/header` 与深度冻结守住请求纯函数，工具流水线兼顾审批、并发与崩溃断尾收口，`ToolStep` 与事件折叠式 `Inbox` 锁死了步前一致性，外部 MCP 服务器也通过两阶段代际切换纳入了注册表。

但如果你现在就把 Part I 的内核拿去支撑一个完整的生产级编码平台，五个在 Part I 里被我们刻意按住的“黑盒接口”立刻会浮出水面：

1. **系统提示词怎么演进？** Part I 里我们只看到 `preStep()` 调用了 `systemPrompt.assemble(...)`，但没问：工作目录、技能说明、工具指引、部署 persona 每一步都在动态变化，如果每次重算都去改 `messages[0]`，大模型的 KV Prefix Cache 就会步步失效；
2. **日志怎么跨进程、跨版本落盘？** Part I 把 `Session.append` 当成“已经持久化的黑盒”，但真实系统里会有多个进程抢写同一个会话、有父会话还没刷盘就被 fork、有只读查看历史格式日志、还有百兆级旧版本文件要做 V0→V4 迁移；
3. **工具怎么离开本机执行？** Part I 默认工具跑在当前机器上，但真实工程经常需要把文件读写、终端命令和沙箱边界迁到 SSH 远端主机或独立守护进程（`exec-host`），同时不能把所有工具复制重写一遍；
4. **怎么突破多步依赖工具链的往返吞吐天花板？** 尽管原生模型在单次回复里可以并行提出多个互不依赖的工具调用，但当任务需要先读十几个文件、按内容过滤筛选再决定改写哪几个时，每一层数据依赖依然要付一次完整的模型往返延迟，并把海量中间输出全量回灌进上下文——如果让模型直接写一段 TypeScript 编排工具，又怎么保证它不绕过审批、守卫和 `ToolStep` 快照？
5. **一个 Agent 干不过来，派生多个子 Agent 协作怎么办？** 主 Agent 启动多个子 Agent 并行工作，甚至组成带共享任务板的 Agent Team 时，怎么防止它们的工具注册表和事件互相污染、父会话停止时怎么精确级联取消、多个成员并发认领任务怎么避免覆盖和依赖死锁？

## 一条贯穿 Part II 的共同不变量

这五章看似横跨提示词、存储、远程执行、代码编排和多代理协作五个不同领域，底层却守着同一条一以贯之的原则：

> **模型前缀、持久化日志、执行世界、程序化工具调用和子代理作用域，都必须拥有单一可审计真相，并且旧状态永远可被无损解释。**

把这句话拆成五章的具体落脚点，就构成了 Part II 的演进地图：

```mermaid
flowchart LR
    P1["Part I 单 Agent 内核\nSession / Surface / Request\nPipeline / ToolStep / MCP"]
    C7["第 7 章：系统提示词\n增量准入保护 KV 前缀\ncompaction 后安全重建头节点"]
    C8["第 8 章：持久化与迁移\nSessionHandle 单写者所有权\n安全 Fork + V0→V4 流式迁移"]
    C9["第 9 章：能力接缝\nctx.fs / ctx.subprocess / exec-host\n执行世界与沙箱下沉迁移"]
    C10["第 10 章：PTC / Code Mode\nrun_code 编排多工具\n复用 ToolStep 与共享流水线"]
    C11["第 11 章：多 Agent 协作\nScope 隔离 + Subagent 树\nCAS + DAG 持久任务板"]

    P1 --> C7
    P1 --> C8
    P1 --> C9
    C9 --> C10
    C10 --> C11
```

## 阅读 Part II 之前的 30 秒前置回顾

继续往下读之前，确认脑子里还留着 Part I 的三个锚点就够了：
- **`Surface` 与 `surfaceOp`（第 2 章）**：`append` 追加活跃节点，`replace` 遮蔽区间并递增 `contentGeneration`；`compaction/summary` 标记压缩发生，物理日志一字节不删。
- **`ToolStep` 与 `request/header`（第 3、5 章）**：每步开始抓拍不可变的 `ToolStep` 快照；`request/header` 记录实际请求的基线与 `series` 重置边界。
- **`scopeTarget`、`waterfall` 与 `AbortSignal`（第 1、4 章）**：`scopeTarget` 把事件或工具查找限定到单 Agent 作用域，`waterfall` 监听器需要调用 `next()` 委托，协作式取消信号贯穿 turn / step / tool，在 Part II 中还会经 `AbortSignal.any` 继续向下穿过 PTC 与子代理树。

准备好了，我们就从最直接影响响应速度和成本的一环开始：**系统提示词的增量组装与 KV Prefix Cache 保护**。
