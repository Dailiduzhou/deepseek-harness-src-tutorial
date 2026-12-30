# 附录：正文剥离的工程基础设施清单

为了防止外围基础设施打断主线数据流，正文将 15 项重要但相对独立的工程外壳统一剥离到这里。读完前六章、掌握核心不变量之后，可以按下面的分类清单逐项对照源码延伸阅读。

---

## 一、插件容器与事件分发

| 机制 | 说明（为何不放进主线） |
|---|---|
| **Cordis 插件容器 / `ctx.effect` / scope** | 所有服务与注册项的生命周期和热重载基础设施；解决的是“由谁来持有和回收这些对象”，不改变核心数据流。 |
| **waterfall / serial / emit 事件总线** | 扩展点的分发机制（如 `agent/pre-step`、`tools/pre-execute` 等）；主线只关心在哪个节点允许插入什么逻辑。 |

## 二、驱动调度、取消语义与请求层容错

| 机制 | 说明（为何不放进主线） |
|---|---|
| **Phase 状态机、wakeDriver latch、runMaintenance** | 驱动器单例控制与维护期唤醒锁存（`packages/core/agent-loop/src/agent.ts:111-289`）；属于并发调度，不属于单步语义。 |
| **AbortSignal 融合与协作式取消** | 取消信号贯穿 turn / step / tool 三层；主线只需掌握“取消会在日志里收口为带错误标记的结果”。 |
| **LLM 重试与 `agent/request-finish`** | 有界请求恢复、上下文溢出自动重试；属于网络与请求层容错。 |
| **compaction 的阈值、策略与摘要生成** | 主线只聚焦“用 `surfaceOp: replace` 在不删日志的前提下改写模型视图”这一动作，不展开 token 估算和摘要提示词。 |

## 三、存储层、格式兼容与旁路投影

| 机制 | 说明（为何不放进主线） |
|---|---|
| **SQLite / JSONL 持久化、zstd、cold archive、`SCHEMA_VERSION` 迁移** | 底层存储与归档引擎；主线把 `Session.append` 当作“已持久化”的黑盒。 |
| **Session 格式版本演进（V0 → V4）与迁移边** | 已发布历史数据的读取兼容层，与当前运行时语义解耦。 |
| **`SessionMessageProjection` / session-data State Map** | 插件自有事件的消息解释器与派生状态表，可视为 Surface 的旁路缓存。 |

## 四、远程面、注册表组合与具体工具宿主

| 机制 | 说明（为何不放进主线） |
|---|---|
| **typert / Web / Desktop / ACP 远程面** | 把 Session 状态投影到浏览器客户端或外部协议的传输层。 |
| **PTC（`run_code`）、Code Mode、scoped tool registries 的 root/include 组合** | 程序化工具调用与注册表组合代数；主线只抽取 `ToolStep` 这一单步快照抽象。 |
| **sandbox、exec-host、CUA、subagent、jobs** | 各类工具的具体执行环境与远程宿主；对核心循环而言，它们都是普通的 `ToolDefinition`。 |

## 五、运维外壳与质量门禁

| 机制 | 说明（为何不放进主线） |
|---|---|
| **MCP OAuth、凭据模板、重连退避、状态面板** | 外部连接管理的运维外壳；主线只抽取“两阶段代际切换”与按需加载。 |
| **approval 的 UI answerer、超时、策略 override 投影** | 解决“由谁在界面上回答、等多久”的交互问题；主线只抽取 `approval/asked` 与 `approval/decided` 审计对和默认拒绝原则。 |
| **telemetry / coverage / invariants / 各类 gate 脚本** | 开发期测试与静态检查门禁，运行时不存在。 |
