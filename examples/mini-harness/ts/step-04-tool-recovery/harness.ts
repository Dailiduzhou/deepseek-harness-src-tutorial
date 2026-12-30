// Step 04: Cumulative over Step 03 — preserves atomic Surface + RequestBuilder + immutable log,
// adds Session-bound ApprovalService, full 4-kind PreToolDecision pipeline, bounded concurrency +
// exclusive barriers, incremental model-order result commit, and ToolCallRecovery.

export type EventType =
  | 'system/message'
  | 'user/message'
  | 'assistant/message'
  | 'assistant/attempt'
  | 'tool/call'
  | 'tool/result'
  | 'approval/asked'
  | 'approval/decided'
  | 'turn/start'
  | 'turn/end'
  | 'compaction/summary'
  | 'request/header'

export type SurfaceOp =
  | { readonly kind: 'append' }
  | { readonly kind: 'replace'; readonly startSeq: number; readonly endSeq: number }

export interface SessionEvent<T extends Record<string, unknown> = Record<string, unknown>> {
  readonly seq: number
  readonly type: EventType
  readonly data: T
  readonly surfaceOp?: SurfaceOp
  readonly sourceEventSeqs?: readonly number[]
}

export interface ToolCall {
  readonly id: string
  readonly name: string
  readonly arguments: Record<string, unknown>
}

export interface ChatMessage {
  readonly role: 'system' | 'user' | 'assistant' | 'tool'
  readonly content: string
  readonly toolCalls?: readonly ToolCall[]
  readonly toolCallId?: string
  readonly isError?: boolean
}

export interface RequestHeader {
  readonly model: string
  readonly maxTokens: number
  readonly tools: readonly { readonly name: string; readonly schema: Record<string, unknown> }[]
}

export type HeaderReason = 'initial' | 'resume' | 'change' | 'series'

export interface ModelRequest {
  readonly header: RequestHeader
  readonly messages: readonly ChatMessage[]
}

export type ApprovalOutcome = 'allowed-once' | 'rejected' | 'cancelled' | 'unavailable'

export type PreToolDecision =
  | { kind: 'allow' }
  | { kind: 'deny'; reason: string }
  | { kind: 'cancel'; reason?: string }
  | { kind: 'ask'; reason: string }

export interface ToolDefinition {
  readonly name: string
  readonly concurrencySafe: boolean
  execute(args: Readonly<Record<string, unknown>>, signal: AbortSignal): Promise<string>
}

export type PreExecuteHook = (
  call: { readonly id: string; readonly name: string; readonly arguments: Readonly<Record<string, unknown>> },
  signal: AbortSignal,
) => Promise<PreToolDecision>

export const ErrorCode = {
  APPROVAL_REJECTED: 'APPROVAL_REJECTED',
  APPROVAL_CANCELLED: 'APPROVAL_CANCELLED',
  APPROVAL_UNAVAILABLE: 'APPROVAL_UNAVAILABLE',
  POLICY_DENIED: 'POLICY_DENIED',
  TOOL_CANCELLED: 'TOOL_CANCELLED',
  TOOL_EXECUTION_ERROR: 'TOOL_EXECUTION_ERROR',
  TOOL_OUTCOME_UNKNOWN: 'TOOL_OUTCOME_UNKNOWN',
  TOOL_NOT_STARTED: 'TOOL_NOT_STARTED',
} as const

const MESSAGE_TYPES = new Set<EventType>([
  'system/message',
  'user/message',
  'assistant/message',
  'tool/result',
])

export function deepFreeze<T>(value: T): T {
  if (value !== null && typeof value === 'object' && !Object.isFrozen(value)) {
    Object.freeze(value)
    for (const v of Object.values(value as Record<string, unknown>)) {
      deepFreeze(v)
    }
  }
  return value
}

function canonicalStringify(value: unknown): string {
  if (value === null || typeof value !== 'object') return JSON.stringify(value)
  if (Array.isArray(value)) return `[${value.map(canonicalStringify).join(',')}]`
  const entries = Object.entries(value as Record<string, unknown>).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
  return `{${entries.map(([k, v]) => `${JSON.stringify(k)}:${canonicalStringify(v)}`).join(',')}}`
}

export function headersEqual(a: RequestHeader, b: RequestHeader): boolean {
  if (a.model !== b.model || a.maxTokens !== b.maxTokens) return false
  if (a.tools.length !== b.tools.length) return false
  for (let i = 0; i < a.tools.length; i++) {
    if (a.tools[i]!.name !== b.tools[i]!.name) return false
    if (canonicalStringify(a.tools[i]!.schema) !== canonicalStringify(b.tools[i]!.schema)) return false
  }
  return true
}

interface SurfacePlan {
  readonly nextNodes: readonly number[]
  readonly bumpGeneration: boolean
}

function validateSourceEventSeqs(
  sourceEventSeqs: readonly number[] | undefined,
  nextSeq: number,
): Set<number> | undefined {
  if (sourceEventSeqs === undefined) return undefined
  if (sourceEventSeqs.length === 0) {
    throw new Error('sourceEventSeqs must not be empty when provided')
  }
  const seen = new Set<number>()
  for (const seq of sourceEventSeqs) {
    if (!Number.isInteger(seq) || seq < 0 || seq >= nextSeq) {
      throw new Error(`sourceEventSeqs entry ${seq} must reference an earlier event in [0, ${nextSeq})`)
    }
    if (seen.has(seq)) {
      throw new Error(`sourceEventSeqs contains duplicate seq ${seq}`)
    }
    seen.add(seq)
  }
  return seen
}

export class Surface {
  private nodes: number[] = []
  private _contentGeneration = 0

  get contentGeneration(): number {
    return this._contentGeneration
  }

  activeNodes(): readonly number[] {
    return Object.freeze([...this.nodes])
  }

  plan(event: SessionEvent, log: readonly SessionEvent[]): SurfacePlan {
    const isMessage = MESSAGE_TYPES.has(event.type)
    const sourceSet = validateSourceEventSeqs(event.sourceEventSeqs, event.seq)

    if (isMessage && !event.surfaceOp) {
      throw new Error(`message event "${event.type}" requires explicit surfaceOp`)
    }
    if (!isMessage && event.surfaceOp) {
      throw new Error(`non-message event "${event.type}" must not declare surfaceOp`)
    }
    if (!event.surfaceOp) {
      return { nextNodes: this.nodes, bumpGeneration: false }
    }
    if (event.surfaceOp.kind === 'append') {
      return { nextNodes: [...this.nodes, event.seq], bumpGeneration: false }
    }

    const { startSeq, endSeq } = event.surfaceOp
    const startIdx = this.nodes.indexOf(startSeq)
    const endIdx = this.nodes.indexOf(endSeq)
    if (startIdx < 0 || endIdx < 0 || startIdx > endIdx) {
      throw new Error(`invalid replace range [${startSeq}..${endSeq}]`)
    }
    const shadowedSeqs = this.nodes.slice(startIdx, endIdx + 1)
    if (startIdx === 0 && log[this.nodes[0]!]?.type === 'system/message') {
      if (event.type !== 'system/message' || shadowedSeqs.length !== 1) {
        throw new Error('node 0 system/message may be rewritten only by a system/message over that node alone')
      }
    }
    if (!sourceSet) {
      throw new Error('replace requires sourceEventSeqs covering every shadowed node')
    }
    for (const shadowed of shadowedSeqs) {
      if (!sourceSet.has(shadowed)) {
        throw new Error(`replace must cite shadowed seq ${shadowed} in sourceEventSeqs`)
      }
    }

    const nextNodes = [...this.nodes]
    nextNodes.splice(startIdx, shadowedSeqs.length, event.seq)
    return { nextNodes, bumpGeneration: true }
  }

  apply(plan: SurfacePlan): void {
    this.nodes = [...plan.nextNodes]
    if (plan.bumpGeneration) this._contentGeneration += 1
  }
}

export class Session {
  private readonly log: SessionEvent[] = []
  readonly surface = new Surface()
  private derived: ChatMessage[] = []
  private derivedGen = 0
  private derivedCount = 0

  append<T extends Record<string, unknown>>(
    type: EventType,
    data: T,
    opts?: { surfaceOp?: SurfaceOp; sourceEventSeqs?: number[] },
  ): SessionEvent<T> {
    const event: SessionEvent<T> = deepFreeze({
      seq: this.log.length,
      type,
      data: structuredClone(data),
      ...(opts?.surfaceOp ? { surfaceOp: structuredClone(opts.surfaceOp) } : {}),
      ...(opts?.sourceEventSeqs !== undefined ? { sourceEventSeqs: [...opts.sourceEventSeqs] } : {}),
    })
    const plan = this.surface.plan(event, this.log)
    this.log.push(event)
    this.surface.apply(plan)
    return event
  }

  events(): readonly SessionEvent[] {
    return Object.freeze([...this.log])
  }

  deriveMessages(): readonly ChatMessage[] {
    const nodes = this.surface.activeNodes()
    if (this.derivedGen !== this.surface.contentGeneration || this.derivedCount > nodes.length) {
      this.derived = []
      this.derivedGen = this.surface.contentGeneration
      this.derivedCount = 0
    }
    while (this.derivedCount < nodes.length) {
      const ev = this.log[nodes[this.derivedCount]!]!
      this.derived.push(this.project(ev))
      this.derivedCount += 1
    }
    return Object.freeze([...this.derived])
  }

  private project(ev: SessionEvent): ChatMessage {
    if (ev.type === 'system/message') return deepFreeze({ role: 'system', content: String(ev.data.content) })
    if (ev.type === 'user/message') return deepFreeze({ role: 'user', content: String(ev.data.content) })
    if (ev.type === 'assistant/message') {
      return deepFreeze({
        role: 'assistant',
        content: String(ev.data.content ?? ''),
        toolCalls: structuredClone(ev.data.toolCalls as ToolCall[] | undefined),
      })
    }
    return deepFreeze({
      role: 'tool',
      content: String(ev.data.content ?? ''),
      toolCallId: String(ev.data.toolCallId),
      isError: Boolean(ev.data.isError),
    })
  }
}

export class RequestBuilder {
  private lastHeader?: RequestHeader
  private requestSurfaceGeneration?: number

  build(session: Session, rawHeader: RequestHeader): ModelRequest {
    const header = deepFreeze(structuredClone(rawHeader))
    const gen = session.surface.contentGeneration
    const hadPriorHeader = session.events().some((e) => e.type === 'request/header')
    const startsSeries =
      this.requestSurfaceGeneration !== undefined && this.requestSurfaceGeneration !== gen

    let reason: HeaderReason | undefined
    if (!this.lastHeader) reason = hadPriorHeader ? 'resume' : 'initial'
    else if (startsSeries) reason = 'series'
    else if (!headersEqual(this.lastHeader, header)) reason = 'change'

    if (reason) {
      session.append('request/header', {
        reason,
        startsSeries: reason === 'series' ? true : undefined,
        header,
      })
      this.lastHeader = header
    }
    this.requestSurfaceGeneration = gen
    return Object.freeze({ header, messages: session.deriveMessages() })
  }
}

// ApprovalService is permanently bound to a single Session and enforces in-turn boundaries.
export class ApprovalService {
  readonly session: Session
  private readonly answerer?: (
    req: { id: string; callId: string; toolName: string; reason: string },
    signal: AbortSignal,
  ) => Promise<ApprovalOutcome>
  private turnOpen = false
  private turnAbort?: AbortController
  private nextId = 1
  private readonly pending = new Set<Promise<unknown>>()

  constructor(
    session: Session,
    answerer?: (
      req: { id: string; callId: string; toolName: string; reason: string },
      signal: AbortSignal,
    ) => Promise<ApprovalOutcome>,
  ) {
    this.session = session
    this.answerer = answerer
  }

  beginTurn(): void {
    if (this.turnOpen) throw new Error('turn is already open')
    this.turnOpen = true
    this.turnAbort = new AbortController()
    this.session.append('turn/start', {})
  }

  // Cancels any still-pending approvals and awaits their approval/decided before writing turn/end.
  async endTurn(reason = 'completed'): Promise<void> {
    if (!this.turnOpen) throw new Error('no open turn to end')
    this.turnAbort?.abort()
    if (this.pending.size > 0) {
      await Promise.allSettled([...this.pending])
    }
    this.turnOpen = false
    this.turnAbort = undefined
    this.session.append('turn/end', { reason })
  }

  request(callId: string, toolName: string, reason: string, signal: AbortSignal): Promise<ApprovalOutcome> {
    if (!this.turnOpen || !this.turnAbort) {
      return Promise.reject(new Error('approval requested outside an active turn'))
    }
    const id = `apr_${this.nextId++}`
    this.session.append('approval/asked', { id, callId, toolName, reason })

    const combined = AbortSignal.any([signal, this.turnAbort.signal])
    const run = (async (): Promise<ApprovalOutcome> => {
      let outcome: ApprovalOutcome = 'unavailable'
      if (combined.aborted) {
        outcome = 'cancelled'
      } else if (this.answerer) {
        outcome = await new Promise<ApprovalOutcome>((resolve) => {
          const onAbort = () => resolve('cancelled')
          combined.addEventListener('abort', onAbort, { once: true })
          Promise.resolve()
            .then(() => this.answerer!({ id, callId, toolName, reason }, combined))
            .then(
              (ans) => {
                combined.removeEventListener('abort', onAbort)
                resolve(combined.aborted ? 'cancelled' : ans)
              },
              () => {
                combined.removeEventListener('abort', onAbort)
                resolve('unavailable')
              },
            )
        })
      }
      this.session.append('approval/decided', { id, callId, outcome })
      return outcome
    })()

    this.pending.add(run)
    run.finally(() => this.pending.delete(run))
    return run
  }
}

function approvalErrorCode(outcome: ApprovalOutcome): string {
  switch (outcome) {
    case 'rejected': return ErrorCode.APPROVAL_REJECTED
    case 'cancelled': return ErrorCode.APPROVAL_CANCELLED
    default: return ErrorCode.APPROVAL_UNAVAILABLE
  }
}

export async function executeBatch(opts: {
  session: Session
  calls: readonly ToolCall[]
  tools: Record<string, ToolDefinition>
  approval: ApprovalService
  preExecute: PreExecuteHook
  maxParallel: number
  signal: AbortSignal
}): Promise<void> {
  const { session, calls, tools, approval, preExecute, maxParallel, signal } = opts
  if (approval.session !== session) {
    throw new Error('approval service is bound to a different session')
  }
  if (!Number.isInteger(maxParallel) || maxParallel < 1) {
    throw new RangeError(`maxParallel must be an integer >= 1, got ${maxParallel}`)
  }

  // Partition calls into contiguous parallel groups (concurrencySafe=true) and exclusive barriers (false).
  const groups: Array<{ parallel: boolean; items: ToolCall[] }> = []
  for (const call of calls) {
    const safe = tools[call.name]?.concurrencySafe === true
    const last = groups.at(-1)
    if (safe && last?.parallel) last.items.push(call)
    else groups.push({ parallel: safe, items: [call] })
  }

  for (const group of groups) {
    const limit = group.parallel ? maxParallel : 1
    const slots: Array<{ callSeq: number; content: string; isError: boolean; errorCode?: string } | undefined> =
      new Array(group.items.length)
    let committed = 0
    const commitReady = () => {
      while (committed < slots.length && slots[committed] !== undefined) {
        const call = group.items[committed]!
        const res = slots[committed]!
        session.append(
          'tool/result',
          {
            toolCallId: call.id,
            content: res.content,
            isError: res.isError,
            ...(res.errorCode ? { errorCode: res.errorCode } : {}),
          },
          { surfaceOp: { kind: 'append' }, sourceEventSeqs: [res.callSeq] },
        )
        committed += 1
      }
    }

    // Prepare every call in the group sequentially, then dispatch within concurrency limit.
    const prepared: Array<{
      index: number
      call: ToolCall
      callSeq: number
      frozenArgs: Readonly<Record<string, unknown>>
      tool?: ToolDefinition
      settled?: { content: string; isError: boolean; errorCode?: string }
    }> = []

    for (let i = 0; i < group.items.length; i++) {
      const call = group.items[i]!
      const frozenArgs = deepFreeze(structuredClone(call.arguments))
      const callEv = session.append('tool/call', {
        callId: call.id,
        name: call.name,
        arguments: frozenArgs,
      })

      const tool = tools[call.name]
      if (!tool) {
        prepared.push({
          index: i,
          call,
          callSeq: callEv.seq,
          frozenArgs,
          settled: { content: `unknown tool: ${call.name}`, isError: true, errorCode: ErrorCode.TOOL_EXECUTION_ERROR },
        })
        continue
      }

      if (signal.aborted) {
        prepared.push({
          index: i,
          call,
          callSeq: callEv.seq,
          frozenArgs,
          settled: { content: 'cancelled before prepare', isError: true, errorCode: ErrorCode.TOOL_CANCELLED },
        })
        continue
      }

      let decision: PreToolDecision
      try {
        decision = await preExecute({ id: call.id, name: call.name, arguments: frozenArgs }, signal)
      } catch (err) {
        prepared.push({
          index: i,
          call,
          callSeq: callEv.seq,
          frozenArgs,
          settled: {
            content: `pre-execute failed: ${err instanceof Error ? err.message : String(err)}`,
            isError: true,
            errorCode: ErrorCode.POLICY_DENIED,
          },
        })
        continue
      }

      if (signal.aborted) {
        prepared.push({
          index: i,
          call,
          callSeq: callEv.seq,
          frozenArgs,
          settled: { content: 'cancelled during prepare', isError: true, errorCode: ErrorCode.TOOL_CANCELLED },
        })
        continue
      }

      if (decision.kind === 'cancel') {
        prepared.push({
          index: i,
          call,
          callSeq: callEv.seq,
          frozenArgs,
          settled: { content: decision.reason ?? 'cancelled by policy', isError: true, errorCode: ErrorCode.TOOL_CANCELLED },
        })
        continue
      }

      if (decision.kind === 'deny') {
        prepared.push({
          index: i,
          call,
          callSeq: callEv.seq,
          frozenArgs,
          settled: { content: decision.reason, isError: true, errorCode: ErrorCode.POLICY_DENIED },
        })
        continue
      }

      if (decision.kind === 'ask') {
        let outcome: ApprovalOutcome
        try {
          outcome = await approval.request(call.id, call.name, decision.reason, signal)
        } catch (err) {
          prepared.push({
            index: i,
            call,
            callSeq: callEv.seq,
            frozenArgs,
            settled: {
              content: err instanceof Error ? err.message : String(err),
              isError: true,
              errorCode: ErrorCode.APPROVAL_UNAVAILABLE,
            },
          })
          continue
        }
        if (outcome !== 'allowed-once') {
          prepared.push({
            index: i,
            call,
            callSeq: callEv.seq,
            frozenArgs,
            settled: { content: `approval ${outcome}`, isError: true, errorCode: approvalErrorCode(outcome) },
          })
          continue
        }
        if (signal.aborted) {
          prepared.push({
            index: i,
            call,
            callSeq: callEv.seq,
            frozenArgs,
            settled: { content: 'cancelled after approval', isError: true, errorCode: ErrorCode.TOOL_CANCELLED },
          })
          continue
        }
      } else if (decision.kind !== 'allow') {
        // Unknown decision fails closed.
        prepared.push({
          index: i,
          call,
          callSeq: callEv.seq,
          frozenArgs,
          settled: { content: 'unknown policy decision', isError: true, errorCode: ErrorCode.POLICY_DENIED },
        })
        continue
      }

      prepared.push({ index: i, call, callSeq: callEv.seq, frozenArgs, tool })
    }

    // Dispatch with bounded concurrency and incremental model-order commit.
    const inFlight = new Set<Promise<void>>()
    for (const item of prepared) {
      if (item.settled) {
        slots[item.index] = { callSeq: item.callSeq, ...item.settled }
        commitReady()
        continue
      }
      while (inFlight.size >= limit) {
        await Promise.race(inFlight)
      }
      if (signal.aborted) {
        slots[item.index] = {
          callSeq: item.callSeq,
          content: 'cancelled before execution',
          isError: true,
          errorCode: ErrorCode.TOOL_CANCELLED,
        }
        commitReady()
        continue
      }

      const task = (async () => {
        try {
          const out = await item.tool!.execute(item.frozenArgs, signal)
          slots[item.index] = { callSeq: item.callSeq, content: out, isError: false }
        } catch (err) {
          slots[item.index] = {
            callSeq: item.callSeq,
            content: err instanceof Error ? err.message : String(err),
            isError: true,
            errorCode: signal.aborted ? ErrorCode.TOOL_CANCELLED : ErrorCode.TOOL_EXECUTION_ERROR,
          }
        }
        commitReady()
      })()
      inFlight.add(task)
      task.finally(() => inFlight.delete(task))
    }

    // Always wait for already-started executions to settle before leaving the group.
    if (inFlight.size > 0) {
      await Promise.allSettled([...inFlight])
    }
    commitReady()
  }
}

// Recover dangling tool calls after crash:
// - tool/call already persisted -> TOOL_OUTCOME_UNKNOWN (citing tool/call seq)
// - only in assistant/message toolCalls, never started -> TOOL_NOT_STARTED (no sourceEventSeqs)
export function recoverDanglingToolCalls(session: Session): number {
  const events = session.events()
  const startedSeq = new Map<string, number>()
  const resolved = new Set<string>()
  const declared: ToolCall[] = []

  for (const ev of events) {
    if (ev.type === 'assistant/message') {
      const calls = (ev.data.toolCalls as ToolCall[] | undefined) ?? []
      declared.push(...calls)
    } else if (ev.type === 'tool/call') {
      startedSeq.set(String(ev.data.callId), ev.seq)
    } else if (ev.type === 'tool/result') {
      resolved.add(String(ev.data.toolCallId))
    }
  }

  let recovered = 0
  for (const call of declared) {
    if (resolved.has(call.id)) continue
    const callSeq = startedSeq.get(call.id)
    if (callSeq !== undefined) {
      session.append(
        'tool/result',
        { toolCallId: call.id, content: 'interrupted after start', isError: true, errorCode: ErrorCode.TOOL_OUTCOME_UNKNOWN },
        { surfaceOp: { kind: 'append' }, sourceEventSeqs: [callSeq] },
      )
    } else {
      session.append(
        'tool/result',
        { toolCallId: call.id, content: 'never started before crash', isError: true, errorCode: ErrorCode.TOOL_NOT_STARTED },
        { surfaceOp: { kind: 'append' } },
      )
    }
    recovered += 1
  }
  return recovered
}
