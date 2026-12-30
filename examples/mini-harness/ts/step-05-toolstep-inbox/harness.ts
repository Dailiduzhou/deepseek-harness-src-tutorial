// Step 05: Cumulative full Mini-Harness — combines Steps 01–04 (atomic Surface, RequestBuilder,
// Session-bound Approval, bounded/exclusive tool pipeline, ToolCallRecovery) with
// ToolStep immutable per-step snapshots and event-folded DurableInbox (next-step priority,
// returnClaims, restoreInterrupted deduplication, and fork isolation).

import {
  ApprovalService,
  ErrorCode,
  RequestBuilder,
  Session,
  deepFreeze,
  executeBatch,
  recoverDanglingToolCalls,
  type PreExecuteHook,
  type RequestHeader,
  type ToolCall,
  type ToolDefinition,
} from '../step-04-tool-recovery/harness.ts'

export {
  ApprovalService,
  ErrorCode,
  RequestBuilder,
  Session,
  deepFreeze,
  executeBatch,
  recoverDanglingToolCalls,
}
export type { PreExecuteHook, RequestHeader, ToolCall, ToolDefinition }

// ── 1. ToolRegistry & ToolStep: per-step snapshot with live reference-identity check ──

export class ToolRegistry {
  private readonly live = new Map<string, ToolDefinition>()

  register(def: ToolDefinition): () => void {
    this.live.set(def.name, def)
    return () => {
      if (this.live.get(def.name) === def) this.live.delete(def.name)
    }
  }

  get(name: string): ToolDefinition | undefined {
    return this.live.get(name)
  }

  snapshot(): Map<string, ToolDefinition> {
    return new Map(this.live)
  }
}

export class ToolStep {
  private readonly entries: ReadonlyMap<string, ToolDefinition>
  private readonly registry: ToolRegistry

  private constructor(entries: ReadonlyMap<string, ToolDefinition>, registry: ToolRegistry) {
    this.entries = entries
    this.registry = registry
  }

  static capture(registry: ToolRegistry): ToolStep {
    return new ToolStep(registry.snapshot(), registry)
  }

  // Tool is callable iff it was captured in this step AND is still the exact same live object.
  resolve(name: string): ToolDefinition | undefined {
    const entry = this.entries.get(name)
    if (!entry) return undefined
    return this.registry.get(name) === entry ? entry : undefined
  }

  callableNames(): string[] {
    const out: string[] = []
    for (const [name, entry] of this.entries) {
      if (this.registry.get(name) === entry) out.push(name)
    }
    return out
  }

  // Build an immutable tool map for executeBatch honoring live revocation on every lookup.
  toLiveToolMap(): Record<string, ToolDefinition> {
    const map: Record<string, ToolDefinition> = {}
    for (const name of this.entries.keys()) {
      const def = this.resolve(name)
      if (def) map[name] = def
    }
    return map
  }
}

// ── 2. Event-folded DurableInbox ──

export type InboxQueue = 'next-turn' | 'next-step'

export interface InboxMessage {
  readonly receiptId: string
  readonly text: string
  readonly queue: InboxQueue
}

export type InboxEvent =
  | { type: 'agent/inbox/spliced'; queue: InboxQueue; remove?: readonly string[]; insert?: readonly InboxMessage[] }
  | { type: 'agent/inbox/claimed'; receiptIds: readonly string[] }
  | { type: 'agent/inbox/returned'; receiptIds: readonly string[] }
  | { type: 'agent/inbox/consumed'; receiptIds: readonly string[] }
  | { type: 'agent/inbox/interrupted' }
  | { type: 'agent/inbox/restored' }
  | { type: 'session/end-seed'; queues: Record<InboxQueue, readonly InboxMessage[]> }

export interface InboxProjection {
  queues: Record<InboxQueue, InboxMessage[]>
  pending: InboxMessage[]
  interrupted: InboxMessage[]
}

export function foldInbox(events: readonly InboxEvent[]): InboxProjection {
  let queues: Record<InboxQueue, InboxMessage[]> = { 'next-turn': [], 'next-step': [] }
  let pending: InboxMessage[] = []
  let interrupted: InboxMessage[] = []

  for (const ev of events) {
    if (ev.type === 'session/end-seed') {
      // Fork inherits queued items only; never inherits in-flight claims or interrupted slots.
      queues = {
        'next-turn': ev.queues['next-turn'].map((m) => ({ ...m })),
        'next-step': ev.queues['next-step'].map((m) => ({ ...m })),
      }
      pending = []
      interrupted = []
      continue
    }
    if (ev.type === 'agent/inbox/spliced') {
      const removeSet = new Set(ev.remove ?? [])
      const kept = queues[ev.queue].filter((m) => !removeSet.has(m.receiptId))
      const existingIds = new Set(kept.map((m) => m.receiptId))
      const toAdd = (ev.insert ?? []).filter((m) => !existingIds.has(m.receiptId))
      queues[ev.queue] = [...kept, ...toAdd]
    } else if (ev.type === 'agent/inbox/claimed') {
      const ids = new Set(ev.receiptIds)
      const moved: InboxMessage[] = []
      for (const q of ['next-step', 'next-turn'] as const) {
        const stay: InboxMessage[] = []
        for (const m of queues[q]) {
          if (ids.has(m.receiptId)) moved.push(m)
          else stay.push(m)
        }
        queues[q] = stay
      }
      pending = [...pending, ...moved]
    } else if (ev.type === 'agent/inbox/returned') {
      const ids = new Set(ev.receiptIds)
      const returned: InboxMessage[] = []
      pending = pending.filter((m) => {
        if (ids.has(m.receiptId)) {
          returned.push(m)
          return false
        }
        return true
      })
      // Put returned messages back at the front of their originating queue.
      for (const q of ['next-step', 'next-turn'] as const) {
        const qReturned = returned.filter((m) => m.queue === q)
        if (qReturned.length > 0) queues[q] = [...qReturned, ...queues[q]]
      }
    } else if (ev.type === 'agent/inbox/consumed') {
      const ids = new Set(ev.receiptIds)
      pending = pending.filter((m) => !ids.has(m.receiptId))
    } else if (ev.type === 'agent/inbox/interrupted') {
      interrupted = [...interrupted, ...pending]
      pending = []
    } else if (ev.type === 'agent/inbox/restored') {
      // Re-enqueue interrupted messages back at the head of their queues, deduplicated by receiptId.
      const existing = new Set([
        ...queues['next-step'].map((m) => m.receiptId),
        ...queues['next-turn'].map((m) => m.receiptId),
        ...pending.map((m) => m.receiptId),
      ])
      for (const q of ['next-step', 'next-turn'] as const) {
        const toRestore = interrupted.filter((m) => m.queue === q && !existing.has(m.receiptId))
        if (toRestore.length > 0) queues[q] = [...toRestore, ...queues[q]]
      }
      interrupted = []
    }
  }
  return { queues, pending, interrupted }
}

export class DurableInbox {
  private readonly log: InboxEvent[] = []
  private seq = 1

  submit(mode: 'followup' | 'steer' | 'inject', text: string, opts?: { aborting?: boolean }): string {
    const receiptId = `rcpt_${this.seq++}`
    // Steer while aborting is routed to next-turn so it does not get lost mid-abort.
    const queue: InboxQueue = mode === 'followup' || (mode === 'steer' && opts?.aborting)
      ? 'next-turn'
      : 'next-step'
    this.log.push({ type: 'agent/inbox/spliced', queue, insert: [{ receiptId, text, queue }] })
    return receiptId
  }

  // Matches production inbox.ts: claim('next-turn') drains ALL next-step messages first,
  // then pops at most ONE next-turn message.
  claim(kind: InboxQueue): InboxMessage[] {
    const state = this.projection()
    let picked: InboxMessage[]
    if (kind === 'next-step') {
      picked = [...state.queues['next-step']]
    } else {
      picked = [
        ...state.queues['next-step'],
        ...(state.queues['next-turn'].length > 0 ? [state.queues['next-turn'][0]!] : []),
      ]
    }
    if (picked.length > 0) {
      this.log.push({ type: 'agent/inbox/claimed', receiptIds: picked.map((m) => m.receiptId) })
    }
    return picked
  }

  // Returns previously claimed messages if the target step/turn never opened.
  returnClaims(receiptIds: readonly string[]): void {
    if (receiptIds.length > 0) {
      this.log.push({ type: 'agent/inbox/returned', receiptIds: [...receiptIds] })
    }
  }

  consume(receiptIds: readonly string[]): void {
    if (receiptIds.length > 0) {
      this.log.push({ type: 'agent/inbox/consumed', receiptIds: [...receiptIds] })
    }
  }

  markInterrupted(): void {
    this.log.push({ type: 'agent/inbox/interrupted' })
  }

  // Restores interrupted items back to their queues and clears interrupted (idempotent on repeat calls).
  restoreInterrupted(): InboxMessage[] {
    const before = this.projection().interrupted
    if (before.length === 0) return []
    this.log.push({ type: 'agent/inbox/restored' })
    return before
  }

  fork(): DurableInbox {
    const snap = this.projection()
    const child = new DurableInbox()
    child.log.push({
      type: 'session/end-seed',
      queues: {
        'next-turn': snap.queues['next-turn'].map((m) => ({ ...m })),
        'next-step': snap.queues['next-step'].map((m) => ({ ...m })),
      },
    })
    return child
  }

  projection(): InboxProjection {
    return foldInbox(this.log)
  }
}

// ── 3. Cumulative end-to-end Turn driver uniting Steps 01–05 ──

export async function runMiniHarnessTurn(opts: {
  session: Session
  builder: RequestBuilder
  registry: ToolRegistry
  inbox: DurableInbox
  approval: ApprovalService
  preExecute: PreExecuteHook
  modelName: string
  maxTokens: number
  maxParallel: number
  signal: AbortSignal
  model: (req: ReturnType<RequestBuilder['build']>, step: ToolStep) => Promise<{
    content: string
    toolCalls?: ToolCall[]
  }>
}): Promise<string | undefined> {
  const { session, builder, registry, inbox, approval, preExecute, modelName, maxTokens, maxParallel, signal, model } = opts

  const turnMessages = inbox.claim('next-turn')
  if (turnMessages.length === 0) return undefined
  if (signal.aborted) {
    inbox.returnClaims(turnMessages.map((m) => m.receiptId))
    return undefined
  }

  for (const m of turnMessages) {
    session.append('user/message', { content: m.text }, { surfaceOp: { kind: 'append' } })
  }
  inbox.consume(turnMessages.map((m) => m.receiptId))

  approval.beginTurn()
  try {
    while (true) {
      // Drain mid-turn next-step injections before capturing the next ToolStep.
      const stepInjects = inbox.claim('next-step')
      if (stepInjects.length > 0) {
        for (const m of stepInjects) {
          session.append('user/message', { content: m.text }, { surfaceOp: { kind: 'append' } })
        }
        inbox.consume(stepInjects.map((m) => m.receiptId))
      }

      const toolStep = ToolStep.capture(registry)
      const header: RequestHeader = {
        model: modelName,
        maxTokens,
        tools: toolStep.callableNames().map((name) => ({ name, schema: {} })),
      }
      const req = builder.build(session, header)
      const reply = await model(req, toolStep)
      const calls = reply.toolCalls ?? []
      session.append('assistant/message', { content: reply.content, toolCalls: calls }, { surfaceOp: { kind: 'append' } })

      if (calls.length === 0) {
        await approval.endTurn('completed')
        return reply.content
      }

      await executeBatch({
        session,
        calls,
        tools: toolStep.toLiveToolMap(),
        approval,
        preExecute,
        maxParallel,
        signal,
      })
    }
  } catch (err) {
    await approval.endTurn('error')
    throw err
  }
}
