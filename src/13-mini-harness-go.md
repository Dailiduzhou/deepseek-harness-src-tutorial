# 第 13 章：Mini-Harness 实战（Go 版五步递增构建）

上一章我们用零依赖 TypeScript 把 Part I 的五层不变量逐层搭了一遍。这一章我们换到 **Go 标准库**（`examples/mini-harness/go/`，零第三方依赖），沿着完全相同的五步路线重新实现一遍这套内核。

为什么要专门用 Go 再写一版？因为把同一套架构不变量翻译到另一门语言，最能照出哪些是**跨语言的本质约束**，哪些只是**某一门语言的惯用表达**：
- TypeScript 靠运行期 `deepFreeze` 阻止下游原地篡改，Go 没有运行时对象冻结，必须靠**值语义 + 递归防御克隆**守住内部缓存与日志；
- TypeScript 靠单线程事件循环 + `Promise.race` 调度并发工具，Go 则是真正的多线程并发，必须用 **`sync.RWMutex`、带缓冲 `channel` 信号量、`select` 多路复用**，并经受原生 **`go test -race`** 竞态检测器的拷打；
- TypeScript 用 `AbortSignal.any` 合并取消信号，Go 则用 **`context.Context` + `context.AfterFunc`** 联动轮次取消与调用取消，并且还要显式防范应答器 goroutine 泄漏和工具体 `panic`。

---

## 13.1 目录结构与运行方式

Go 版按完全对应的 5 个独立 Go 包组织在同一个 `module mini-harness` 下（需要 **Go ≥ 1.24**），`step-05-toolstep-inbox` 直接 `import` 复用 `step-04-tool-recovery` 的完整内核：

```text
examples/mini-harness/go/
├── go.mod                               # module mini-harness (go 1.24，零第三方依赖)
├── step-01-loop/                        # 第 1 章：深拷贝不可变日志 + RWMutex + Turn/Step 循环
│   ├── harness.go
│   └── harness_test.go
├── step-02-surface/                     # 第 2 章：+ Surface 原子 plan/apply + sourceEventSeqs + 并发测试
│   ├── harness.go
│   └── harness_test.go
├── step-03-reconstructable-request/     # 第 3 章：+ request/header + json.Marshal 规范对比 + 增量缓存
│   ├── harness.go
│   └── harness_test.go
├── step-04-tool-recovery/               # 第 4 章：+ 会话审批 + context.AfterFunc + channel 增量提交 + Recovery
│   ├── harness.go
│   └── harness_test.go
└── step-05-toolstep-inbox/              # 第 5 章：+ ToolStep 指针快照 + 事件折叠 Inbox + 五步 E2E
    ├── harness.go
    └── harness_test.go
```

先在教程仓库根目录一键跑完静态检查与全量并发竞态检测（共 5 个包、15 个用例）：

```sh
(cd examples/mini-harness/go && go vet ./... && go test -race -v ./...)
```

也可以按章逐包运行（例如 `(cd examples/mini-harness/go && go test -race -v ./step-01-loop)`）。

```mermaid
flowchart LR
    G1["step-01-loop\nRWMutex + 递归深拷贝\n+ Turn/Step 循环"]
    G2["step-02-surface\n+ 临界区内原子 plan/apply\n+ 多 goroutine -race 测试"]
    G3["step-03-reconstructable-request\n+ json.Marshal 规范对比\n+ 值拷贝缓存隔离"]
    G4["step-04-tool-recovery\n+ context.AfterFunc 审批\n+ channel 增量按序 + recover()"]
    G5["step-05-toolstep-inbox\n+ 指针身份 ToolStep\n+ 折叠 Inbox + E2E"]

    G1 --> G2 --> G3 --> G4 --> G5
```

---

## 13.2 Step 01：递归深拷贝不可变日志与最小循环

对应目录：`examples/mini-harness/go/step-01-loop/`

### 这一步要解决什么问题

在 Go 里实现“不可变只追加日志”，第一个新手陷阱是以为 `maps.Clone(data)` 就够了。事实上标准库的 `maps.Clone` 和 `slices.Clone` 都只是**浅拷贝**——只要 `data` 里嵌套了 `[]ToolCall` 或 `Arguments: map[string]any{...}`，调用方在 `Append()` 之后修改原 map，或者修改 `Events()` / `DeriveMessages()` 返回的切片元素，照样会直接把 `Session` 内部日志改烂，而且在并发读场景下还会立刻触发 data race。

### 核心实现拆解

Step 01 用一组简洁的递归深拷贝函数（`cloneValue` / `cloneMap` / `cloneToolCalls` / `cloneEvent`）把进出 `Session` 的边界全部封死，并用 `sync.RWMutex` 保护内部日志：

```go
// examples/mini-harness/go/step-01-loop/harness.go
func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneValue(item)
		}
		return out
	case []ToolCall:
		return cloneToolCalls(x)
	case []string:
		return slices.Clone(x)
	case []int:
		return slices.Clone(x)
	default:
		return v
	}
}

func (s *Session) Append(typ EventType, data map[string]any) SessionEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := SessionEvent{
		Seq:  len(s.log),
		Type: typ,
		Data: cloneMap(data),
	}
	s.log = append(s.log, stored)
	return cloneEvent(stored)
}
```

留意 `Append` 的进出双向隔离：
- **写入时**调用 `cloneMap(data)`，脱离调用方手里的入参；
- **返回时**再调用 `cloneEvent(stored)`，确保调用方哪怕改了返回的 `SessionEvent`，也碰不到 `s.log` 里的真身；
- `Events()` 和 `DeriveMessages()` 在 `RLock()` 保护下同样返回深拷贝副本。

在 `RunTurn` 中，模型函数签名为 `ModelFunc func(ctx context.Context, messages []ChatMessage) (ModelReply, error)`——与 Go 生态一致地把 `context.Context` 作为首参贯穿全程；当模型返回 `err != nil` 时，立刻补写 `turn/end (reason: "error")` 再把错误返回给调用方。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/go && go test -race -v ./step-01-loop)
```

3 个测试分别验证：
1. `TestStep01Loop`：完整工具调用闭环与 8 条事件序列；
2. `TestStep01Immutability`：依次篡改原始入参中的嵌套 `Arguments`、篡改 `Append()` 返回事件的 `ToolCalls`、篡改 `Events()` 与 `DeriveMessages()` 的返回切片，断言重新读取日志时原值分毫未动；
3. `TestStep01ModelErrorClosesTurn`：Mock 模型返回 `upstream 503` 时，断言 `turn/end (reason: "error")` 正确闭合轮次。

---

## 13.3 Step 02：临界区内的两段式 `plan / apply` 与 `-race` 并发验证

对应目录：`examples/mini-harness/go/step-02-surface/`

### 这一步要解决什么问题

Step 02 在 Step 01 的不可变日志与 `RunTurn` 之上引入 `Surface` 逻辑视图。在多线程 Go 程序里，两段式 `plan / apply` 有一个额外的并发不变量：**校验阶段（`plan`）与提交阶段（`log = append` + `surface.apply`）必须在同一个写锁临界区内原子完成**——如果在解锁状态下算完 `plan` 再加锁 `apply`，别的 goroutine 可能已经插队写入，导致 `seq` 错位或 `replace` 区间失效。

### 核心实现拆解

看 `Session.Append()` 如何把 Phase 1 和 Phase 2 严密锁进同一个 `s.mu.Lock()` 中：

```go
// examples/mini-harness/go/step-02-surface/harness.go
func (s *Session) Append(typ EventType, data map[string]any, opt AppendOption) (SessionEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var opCopy *SurfaceOp
	if opt.SurfaceOp != nil {
		cp := *opt.SurfaceOp
		opCopy = &cp
	}
	hasSource := opt.SourceEventSeqs != nil
	ev := SessionEvent{
		Seq:             len(s.log),
		Type:            typ,
		Data:            cloneMap(data),
		SurfaceOp:       opCopy,
		SourceEventSeqs: slices.Clone(opt.SourceEventSeqs),
	}

	// Phase 1: validate before mutating log or surface.
	plan, err := s.surface.plan(ev, hasSource, s.log)
	if err != nil {
		return SessionEvent{}, err
	}
	// Phase 2: commit atomically under lock.
	s.log = append(s.log, ev)
	s.surface.apply(plan)
	return cloneEvent(ev), nil
}
```

这里还有一个非常地道的 Go 细节：`hasSource := opt.SourceEventSeqs != nil`。在 Go 中，“未传入切片（`nil`）”与“显式传入了空切片（`[]int{}`）”含义不同——前者代表普通事件没有来源引用，后者则是显式传了空引用数组，必须被 `validateSourceEventSeqs` 当场拒绝，避免悄悄绕过校验。

节点 0 保护、遮蔽节点完整引用检查以及 `slices.Replace(slices.Clone(sf.nodes), startIdx, endIdx+1, ev.Seq)` 全部在 `plan()` 中完成，确保只有通过全部检查的 `surfacePlan` 才会进入 `apply()`。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/go && go test -race -v ./step-02-surface)
```

3 个测试覆盖功能、原子性与真实并发：
1. `TestStep02SurfaceReplaceAndNode0`：压缩 `[1..4]` 后核对物理日志保持 8 条、活跃节点为 `[0, 7, 5]`、`ContentGeneration() == 1`，再验证单节点 `system/message` 改写节点 0 成功且后续 `RunTurn` 读取到 `SYS-v2`；
2. `TestStep02RejectsInvalidWritesAtomically`：完整覆盖缺 `surfaceOp`、非消息带 `surfaceOp`、吞掉节点 0（`user/message` 与多节点 `system/message`）、以及空/重复/未来/漏引遮蔽节点的 `sourceEventSeqs`，每次错误后断言日志、节点和 generation 全部不变；
3. `TestStep02ConcurrentAccessRaceFree`：启动 4 个 goroutine 并发执行 80 次 `Append`、`ActiveNodes()` 与 `DeriveMessages()`，直接交由 `go test -race` 实测无竞态且总事件数精准为 81。

---

## 13.4 Step 03：值拷贝缓存隔离与 `encoding/json` 规范比对

对应目录：`examples/mini-harness/go/step-03-reconstructable-request/`

### 这一步要解决什么问题

Step 03 完整保留 Step 02 的原子 `Surface.plan/apply`（特别注意在 `plan()` 校验完 `startIdx`/`endIdx` 之前绝不触碰 `slices.Replace`，防止非法下标 `-1` 引发 Go runtime panic），叠加第 3 章的 `RequestBuilder` 与增量缓存。

这里恰好能看到 Go 与 TypeScript 在两个细节上的有趣差异：
1. **规范化 map 对比**：TypeScript 必须自己递归排序对象键；Go 标准库的 `encoding/json.Marshal` 规范保证**序列化 map 时自动按键名字典序排序**，因此 `RequestHeader.Equal()` 只需逐字段比较 `Model`、`MaxTokens`、工具名与 `json.Marshal(Schema)` 即可彻底避免伪 `change`；
2. **读缓存也要防并发竞争**：`Session.DeriveMessages()` 会惰性更新内部缓存 `s.derived` / `s.derivedGen` / `s.derivedCount`，因此它必须获取写锁 `s.mu.Lock()`（不能用 `RLock`），并在返回时用 `cloneMessages(s.derived)` 交付调用方独立副本——即便调用方改写了 `req1.Messages[0].Content = "tampered"`，缓存里的 `"SYS"` 依然完好无损。

### 核心实现拆解

```go
// examples/mini-harness/go/step-03-reconstructable-request/harness.go
func (h RequestHeader) Equal(other RequestHeader) bool {
	if h.Model != other.Model || h.MaxTokens != other.MaxTokens || len(h.Tools) != len(other.Tools) {
		return false
	}
	for i := range h.Tools {
		if h.Tools[i].Name != other.Tools[i].Name {
			return false
		}
		// encoding/json sorts map keys canonically.
		a, _ := json.Marshal(h.Tools[i].Schema)
		b, _ := json.Marshal(other.Tools[i].Schema)
		if string(a) != string(b) {
			return false
		}
	}
	return true
}

func (s *Session) DeriveMessages() []ChatMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.derivedGen != s.surface.contentGeneration || s.derivedCount > len(s.surface.nodes) {
		s.derived = s.derived[:0]
		s.derivedGen = s.surface.contentGeneration
		s.derivedCount = 0
		s.deriveRebuilds++
	}
	for s.derivedCount < len(s.surface.nodes) {
		ev := s.log[s.surface.nodes[s.derivedCount]]
		s.derived = append(s.derived, project(ev))
		s.derivedCount++
	}
	return cloneMessages(s.derived)
}
```

`RequestBuilder.Build()` 的四种 reason 判定（`initial` / `resume` / `series` / `change`）与 TS 版完全镜像，写入日志时同样存入 `header.Clone()`，防止外部修改入参影响落盘快照。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/go && go test -race -v ./step-03-reconstructable-request)
```

两个用例验证：
1. `TestStep03ReconstructableRequests`：篡改返回的 `req1.Messages[0].Content` 与 `req1.Header.Tools[0].Schema` 不污染缓存 → 写入 `assistant/attempt` 且传入不同键序的相同 schema 不产生伪 `change` → 真实修改模型产出 `change` → `replace` + 修改 `MaxTokens` 产出 `series` 且 `DeriveRebuilds() == 1` → 新 `RequestBuilder` 模拟进程重启产出 `resume`；
2. `TestStep03PreservesAtomicSurfaceValidation`：对空 `Surface` 发起非法 `replace`（验证既不 panic 也不写脏日志）以及尝试吞掉节点 0，验证原子回滚。

---

## 13.5 Step 04：`context.AfterFunc` 审批、channel 增量按序提交与 `recover()` 兜底

对应目录：`examples/mini-harness/go/step-04-tool-recovery/`

### 这一步要解决什么问题

Step 04 是 Go 版最能体现并发原语威力的章节。在完整保留 Step 03 的基础上，我们要用纯 Go 标准库解决四个极易出并发坑的难题：
1. **双上下文取消联动且不泄漏 goroutine**：一次审批既可能被调用方的 `ctx` 取消，也可能被 `ApprovalService.EndTurn()` 强行收尾。如果靠额外起一个 goroutine 阻塞监听 `<-turnCtx.Done()`，一旦应答器忽略 `ctx` 就会泄漏 goroutine；Go 1.21+ 提供的 **`context.AfterFunc(turnCtx, cancel)`** 可以零 goroutine 开销把 `turnCtx` 的取消传导给单次审批的 `reqCtx`，再配合 `sync.WaitGroup` 让 `EndTurn()` 等到所有 `approval/decided` 都落盘后才写 `turn/end`；
2. **既要限制最大并发 `maxParallel`，又要每完成一个就增量按序提交**：如果在等信号量 `sem <- struct{}{}` 时只傻等信号量，万一槽位满了且早序调用已经完成，就无法趁机把已完成的早序结果推进日志；在 `select` 里同时监听 `sem <- struct{}{}`、`res := <-doneCh` 和 `<-ctx.Done()`，就能一边释放并发槽位一边推进 `committed` 游标；
3. **防御 `preExecute` 篡改参数与工具体 `panic`**：先从入参拍出不可共享的 `loggedArgs` 快照，分别传独立克隆给 `preExecute` 与 `tool.Execute`；再用 `safePreExecute` / `safeExecute` 中的 `defer recover()` 接住任何意外 panic，确保日志绝不留下悬空 `tool/call`；
4. **并发安全组与排他屏障 + 统一大写错误码**：连续 `ConcurrencySafe: true` 合并为并发组、`false` 形成排他单调用屏障；拒绝 `maxParallel < 1` 与跨 Session 的审批服务；错误码常量与 TS 版及上游完全一致（`APPROVAL_REJECTED`、`TOOL_OUTCOME_UNKNOWN`、`TOOL_NOT_STARTED` 等）。

### 核心实现拆解

先看 `ApprovalService` 如何用 `context.AfterFunc` 与 `sync.WaitGroup` 守住轮内审批边界：

```go
// examples/mini-harness/go/step-04-tool-recovery/harness.go
	reqCtx, cancel := context.WithCancel(ctx)
	stopTurnLink := context.AfterFunc(turnCtx, cancel)
	defer func() {
		stopTurnLink()
		cancel()
	}()

	outcome := ApprovalUnavailable
	if reqCtx.Err() != nil {
		outcome = ApprovalCancelled
	} else if a.answerer != nil {
		outcome = a.answerer(reqCtx, ApprovalRequest{
			ID:       id,
			CallID:   callID,
			ToolName: toolName,
			Reason:   reason,
		})
		if reqCtx.Err() != nil {
			outcome = ApprovalCancelled
		}
	}
```

注意契约约定：`ApprovalAnswerer` 必须响应 `ctx.Done()` 并及时退出——这样取消时不仅等待者立刻收到 `ApprovalCancelled`，应答器本身也不会在后台残留。

再看 `ExecuteBatch` 在并发调度循环中如何同时兼顾“有界信号量、取消感知与增量按序提交”：

```go
// examples/mini-harness/go/step-04-tool-recovery/harness.go
			for !acquired {
				if ctx.Err() != nil {
					slots[item.index] = &slotResult{
						index: item.index, callSeq: item.callSeq,
						content: "cancelled before execution", isError: true, errorCode: ErrToolCancelled,
					}
					commitReady()
					break
				}
				select {
				case sem <- struct{}{}:
					acquired = true
				case res := <-doneCh:
					inFlight--
					cp := res
					slots[res.index] = &cp
					commitReady()
				case <-ctx.Done():
					slots[item.index] = &slotResult{
						index: item.index, callSeq: item.callSeq,
						content: "cancelled before execution", isError: true, errorCode: ErrToolCancelled,
					}
					commitReady()
					acquired = false
					goto nextItem
				}
			}
```

即使在 `select` 拿到信号量 `sem` 的同一瞬间 `ctx` 恰好被取消，紧随其后的 `if ctx.Err() != nil` 也会立即归还 `<-sem` 并直接记 `TOOL_CANCELLED`，绝不会再启动已取消的工具体。循环结束后，`for inFlight > 0 { drainOne() }` + `wg.Wait()` 保证所有已启动 goroutine 全部收口落盘。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/go && go test -race -v ./step-04-tool-recovery)
```

4 个单测全部使用确定性的 `chan struct{}` 同步闸门（零 `time.Sleep`），在 `-race` 下运行：
1. `TestStep04BoundedConcurrencyIncrementalCommitAndBarrier`：3 个并发安全 `read`（`maxParallel=2`）后跟 1 个排他 `bash`——先等 `<-started1`、`<-started2`，再 `close(gate2)` 观察 `<-started3` 启动且此时日志中 `tool/result` 数为 0，随后放行 `gate1`/`gate3`，用 `atomic.Int32` 断言峰值并发不超过 2、`bash` 在 `inFlight == 0` 时独占最后执行，并逐项断言 `toolCallId` 顺序与 `SourceEventSeqs` 指向各自 `tool/call.Seq`；
2. `TestStep04ApprovalSessionBoundCancelAndResponderExit`：验证轮外审批拒绝、跨 Session 拒绝、`maxParallel=0` 拒绝、无应答器 `unavailable`；并专门用 `responderStarted` / `responderExited` 两个 channel 证实 `EndTurn("interrupted")` 后应答器 goroutine 确实响应 `<-ctx.Done()` 退出，且日志顺序严格为 `turn/start → approval/asked → approval/decided → turn/end`；
3. `TestStep04CancelThrowAbortAndFrozenArgs`：覆盖 `cancel` 决策、`preExecute` 返回 error、`tool.Execute` 触发 `panic("sync boom")`、`preExecute` 试图改写 `call.Arguments["cmd"] = "modified"`（断言工具实收仍为 `"logged"`），以及 `preExecute` 阻塞期间取消 `ctx` 后再放行返回 `allow`——确认 0 次误执行且全部产出精确错误码；
4. `TestStep04Recovery`：精确断言 `c2` 恢复为 `TOOL_OUTCOME_UNKNOWN`（带 `SourceEventSeqs: [c2Call.Seq]`），`c3` 恢复为 `TOOL_NOT_STARTED`（无 `SourceEventSeqs`）。

---

## 13.6 Step 05：指针身份 `ToolStep`、事件折叠 Inbox 与五步端到端串联

对应目录：`examples/mini-harness/go/step-05-toolstep-inbox/`

### 这一步要解决什么问题

Step 05 直接 `import step04 "mini-harness/step-04-tool-recovery"` 复用前四步完整内核，叠加 `ToolRegistry` / `ToolStep`、`DurableInbox` 以及端到端驱动 `RunMiniHarnessTurn`。

在 Go 里，`ToolStep` 的活体身份校验显得格外直观——注册表保存的是指针 `*step04.ToolDefinition`，`ToolStep.Resolve()` 只需比较指针地址是否相等：

```go
// examples/mini-harness/go/step-05-toolstep-inbox/harness.go
// Resolve returns the tool iff it was captured in this step AND is still the exact same live pointer.
func (ts *ToolStep) Resolve(name string) *step04.ToolDefinition {
	entry, ok := ts.entries[name]
	if !ok {
		return nil
	}
	if ts.registry.Get(name) != entry {
		return nil
	}
	return entry
}
```

哪怕热更新注册了一个名字、字段完全一样的新结构体实例 `&step04.ToolDefinition{Name: "read_file", ...}`，由于内存地址不同，`ts.registry.Get(name) != entry` 会立刻在当前步把它拦下，直到下一步重新 `CaptureToolStep` 才生效。

再看 `DurableInbox` 的纯函数折叠 `FoldInbox(events []InboxEvent)` 与认领/恢复方法：
- `Claim(QueueNextTurn)` 先把全部 `Queues[QueueNextStep]` 装进 `picked`，再追加最多一条 `Queues[QueueNextTurn][0]`，然后落一条 `agent/inbox/claimed` 事件；
- `ReturnClaims(ids)` 把尚未开启步骤的认领项按原队列放回队头；
- `RestoreInterrupted()` 扫描当前队列与 `Pending` 中已有的 `ReceiptID` 做去重，把 `Interrupted` 放回队头并清空 `Interrupted`，确保重复恢复幂等无重复投递；
- `Fork()` 仅将 `Queues` 写入子实例的 `session/end-seed`，不继承父会话的 `Pending` 与 `Interrupted`。

### 单步验证与测试设计

```sh
(cd examples/mini-harness/go && go test -race -v ./step-05-toolstep-inbox)
```

3 个单测验证全链路闭环：
1. `TestStep05ToolStepSnapshot`：验证步中卸载 `search`、用同名新指针 `readV2` 替换 `readV1`、新增 `deploy` 后，当前步三者均返回 `nil`，下一步 `CaptureToolStep` 后新代际上线；
2. `TestStep05DurableInboxClaimOrderReturnRestoreAndFork`：验证 `Claim(QueueNextTurn)` 返回 `[rInject, rFollow1]` → `ReturnClaims` 退回队头 → 重新认领并 `MarkInterrupted` → `Fork()` 仅保留队列余项且 `Pending`/`Interrupted` 为空 → 连续两次 `RestoreInterrupted()` 确认第二次返回空切片；
3. `TestStep05CumulativeEndToEnd`：跑通完整 `RunMiniHarnessTurn`，一次性串联 Inbox 开轮投递、`read` 并发 + `shell` 审批排他屏障、步中 `steer` 注入 + 热新增工具触发 `request/header (change)`，以及轮后 `Surface.replace` 压缩触发 `request/header (series)`。

---

## 13.7 TypeScript 与 Go 实现要点对照与思考题

把第 12 章与第 13 章放在一张表里对照，可以清楚看到“相同不变量、不同语言惯用法”的落地边界：

| 核心不变量 | TypeScript 版（第 12 章） | Go 版（第 13 章） |
|---|---|---|
| 日志与请求不可变 | `structuredClone` + 递归 `deepFreeze`（违者运行期抛 `TypeError`） | 递归深拷贝 `cloneValue` / `cloneMessages` + `sync.RWMutex` 隔离 |
| Header 规范等价比较 | 手写 `canonicalStringify` 按键名排序 | `encoding/json.Marshal` 自动按 map 键字典序序列化 |
| 轮次与调用双取消信号 | `AbortSignal.any([signal, turnAbort.signal])` | `context.AfterFunc(turnCtx, cancel)` + `sync.WaitGroup` |
| 有界并发 + 增量按序提交 | `Promise.race(inFlight)` + `slots[]` + `commitReady()` | 带缓冲 `sem` channel + `select` 监听 `doneCh` + `commitReady()` |
| 工具体异常收口 | `try / catch` 包裹 `preExecute` 与 `execute` | 错误返回 + `defer recover()` 防 panic 留下悬空 `tool/call` |
| 单步工具热更新身份校验 | 对象引用相等 `registry.get(name) === entry` | 指针地址相等 `registry.Get(name) == entry` |
| 并发正确性验证 | `node:test` / `bun test` + `deferred()` 同步闸门 | `go test -race` + `chan struct{}` 同步闸门 + `atomic.Int32` |

<details>
<summary>思考题 1：在 Go 版 <code>step-04-tool-recovery</code> 里，为什么 <code>ApprovalService.Request</code> 明确要求应答器必须监听 <code>ctx.Done()</code>，而不是像初版那样另起一个 goroutine 用 <code>select { case &lt;-ctx.Done(): ... case out := &lt;-ch: ... }</code> 直接甩开应答器返回？</summary>

如果另起 goroutine 调用一个忽略 `ctx` 且永久阻塞的应答器，外层 `select` 虽然能在取消时立刻返回 `ApprovalCancelled`，但后台那个 goroutine 会一直阻塞在无缓冲或未关闭的等待上，形成永久 goroutine 泄漏（在长跑服务里会持续吃内存）。直接同步把带取消信号的 `reqCtx` 传给应答器并要求其监听 `<-ctx.Done()`，既零额外 goroutine 开销，又能配合测试里的 `responderExited` 通道验证取消后资源彻底释放。

</details>

<details>
<summary>思考题 2：在 Go 版 <code>step-03-reconstructable-request</code> 中，为什么 <code>Session.DeriveMessages()</code> 看起来像是一个“读方法”，代码里却加了写锁 <code>s.mu.Lock()</code> 而不是读锁 <code>s.mu.RLock()</code>？</summary>

因为 `DeriveMessages()` 内部维护了惰性增量缓存字段 `s.derived`、`s.derivedGen` 和 `s.derivedCount`。如果两个 goroutine 同时调用 `DeriveMessages()` 且只加了 `RLock()`，两者就会并发修改这三个缓存字段，立刻触发 data race 甚至切片越界崩溃。加上写锁（或采用双检锁升级）才能在 `go test -race` 下安全维护惰性派生缓存。

</details>

---

到这里，你已经用 TypeScript 和 Go 两门语言亲手把 DeepSeek Harness 的单 Agent 核心从零搭了一遍。下一章我们回到真实的 `deepseek-harness` 仓库，在 `dsh --profile sdk-minimal` 运行时上编写并验证两个端到端的真实插件。
