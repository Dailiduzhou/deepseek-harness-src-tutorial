# 附录：正文剥离的工程基础设施清单

为了防止更底层的外围实现打断主线数据流，Part I 与 Part II 正文将若干基础设施细节统一剥离到这里。读完前 11 章的架构主线、掌握核心不变量之后，可以按下面的分类清单逐项对照源码延伸阅读。

> 说明：在 Part I 阶段暂时作为“黑盒”略过的系统提示词组装、持久化句柄与 V0→V4 迁移、能力接缝与远程执行宿主、PTC、以及 Scope/Subagent/Team，已在 Part II 第 7–11 章展开其核心契约与机制；本附录仅保留全书仍未展开的更底层实现与运维外壳。

---

## 一、插件容器与事件分发底层

| 机制 | 说明（为何不放进主线） |
|---|---|
| **Cordis 插件容器、`ctx.effect`、HMR 热重载、fiber 树** | 所有服务与注册项的托管和拆卸基础设施；正文第 11 章只保留 `scope` 作为隔离原语，其余属于“谁持有服务”的容器外壳。 |
| **事件总线 `waterfall` / `serial` / `emit` 的调度实现** | 正文只关心扩展点语义与 `next()` 委托；事件总线的内部优先级、调度队列与异常隔离实现不改变各章核心不变量。 |

## 二、驱动调度、取消传播与请求层容错

| 机制 | 说明（为何不放进主线） |
|---|---|
| **Phase 状态机、`wakeDriver` latch、`runMaintenance`** | 驱动器单例控制与维护期唤醒锁存（`packages/core/agent-loop/src/agent.ts:111-289`）；属于并发驱动调度，不属于单步语义。 |
| **AbortSignal 融合与协作式取消细节** | 取消信号贯穿 turn / step / tool / PTC / subagent 多层；正文已点出其收口效果与 `AbortSignal.any` 传播，不展开每层清理样板。 |
| **LLM 适配器路由、`systemPromptUpdate: 'in-history'` 协商、重试与 `agent/request-finish`** | 属于具体模型提供方能力协商与网络层容错；准入层独立决定“追加还是重建”，适配器层再将系统更新投影为该路由支持的线缆格式（如 `in-history` 或合并回头部），重试失败则落 `assistant/attempt`。 |
| **compaction 的阈值、token 估算、摘要 prompt 与 prune 策略** | 正文只取 `compaction/summary` 标记、`surfaceOp: replace` 动作与系统头节点重建，不展开压缩策略算法。 |

## 三、存储后端物理编码与读模型

| 机制 | 说明（为何不放进主线） |
|---|---|
| **SQLite 后端、Zstd 帧格式、冷归档、会话上传/导出、删除保留实现** | 具体存储引擎与归档运维实现；第 8 章聚焦 `SessionHandle`、准备/发布分离与流式迁移契约，不展开底层字节帧格式。 |
| **V0→V1→V2→V3→V4 每条边的逐字段转换表与历史 schema** | 第 8 章只取“相邻不可变迁移边 + 有状态 Stage + 严格/可转换校验”的机制，逐字段历史映射归各迁移包 README 维护。 |
| **`SessionMessageProjection`、session-data State Map、Session query / Web 列表 / 会话标题读模型** | 插件自有事件解释器与 UI 读模型缓存；正文只保留 `stat().revision` 与冷读缓存作为代价说明。 |

## 四、远程执行驱动、PTC 运行时与外部多代理后端

| 机制 | 说明（为何不放进主线） |
|---|---|
| **沙箱后端（bwrap / landlock）、`exec-host` daemon 启动/升级、SSH 引导与文件复制进度** | 目标机器上的操作系统级驱动与部署细节；第 9 章只取“策略随调用下沉目标端、失败 fail-closed”的能力接缝契约。 |
| **PTC 运行时内部（Node worker、源码剥离、控制通道帧、图片解码、REPL 状态保留）** | 执行引擎内部协议；第 10 章只取 `run_code` 的绑定快照、预算、有界调度与审计契约。 |
| **工具输出 spill 策略与 `tools/ptc-dispatch-log` 预览裁剪** | 大输出溢写到文件的存储细节；正文只点出其不改变程序内存实收值的隔离原则。 |
| **Subagent 的 ACP / Codex / Claude Code 外部后端、模型选择投影与父级完成通知格式** | 外部代理传输与呈现适配；第 11 章只取树根所有权、祖先校验、作用域事件与级联取消。 |
| **Agent Teams 的 Web 投影、菜单、历史成员名册兼容与任务工具文案** | 前端展示与历史兼容；第 11 章只取共享任务板日志、CAS、DAG 与 flush 确认语义。 |
| **typert / Web / Desktop / ACP 远程传输面** | 把 Session 状态投影到浏览器或外部协议的传输层。 |

## 五、运维外壳与开发期质量门禁

| 机制 | 说明（为何不放进主线） |
|---|---|
| **MCP OAuth、凭据模板、重连退避与状态面板** | 外部连接管理的运维外壳；第 6 章只抽取“两阶段代际切换”与按需加载。 |
| **approval 的 UI answerer、超时与策略 override 投影** | 交互界面层的回答机制；第 4 章只抽取 `approval/asked` / `approval/decided` 审计对与默认拒绝原则。 |
| **telemetry / coverage / invariants / 快照 golden / 各类 gate 脚本** | 开发期质量保证与回归测试资产，运行时不存在。 |
